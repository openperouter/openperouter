// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"

	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	"github.com/openperouter/openperouter/internal/hostnetwork/bridgefdb"
	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/openperouter/openperouter/internal/ovsmodel"
	"github.com/openperouter/openperouter/internal/sysctl"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const (
	trunkHostPrefix   = "host-t-"
	trunkPEPrefix     = "pe-t-"
	trunkBridgePrefix = "br-t-"
	trunkVXLanPrefix  = "vxt-"

	// trunkIDLength keeps every device name within IFNAMSIZ: the longest
	// prefix plus the identifier is host-t-<id>, 15 characters.
	trunkIDLength = 8
	// trunkIDBase is as high as Linux interface names and Kubernetes label
	// values both allow (letters and digits only). It packs ~5.95 bits per
	// character instead of hex's 4, so trunkIDLength characters carry ~48 bits
	// of the digest instead of 32, cutting collision probability by roughly
	// four orders of magnitude within the same IFNAMSIZ budget.
	trunkIDBase = 62
)

// trunkIDModulus bounds a TrunkID to exactly trunkIDLength base-trunkIDBase
// digits.
var trunkIDModulus = new(big.Int).Exp(big.NewInt(trunkIDBase), big.NewInt(trunkIDLength), nil)

// TrunkDeviceNames holds the four devices an L2Trunk owns, all derived from
// the trunk's stable identifier.
type TrunkDeviceNames struct {
	HostSide      string
	NamespaceSide string
	Bridge        string
	VXLan         string
}

// TrunkID returns the stable identifier of a trunk. It hashes namespace/name,
// not metadata.name: the reconciler lists trunks cluster-wide, so two trunks
// named "workloads" in different namespaces must not share device names.
func TrunkID(namespace, name string) string {
	digest := sha256.Sum256([]byte(namespace + "/" + name))
	id := new(big.Int).SetBytes(digest[:])
	id.Mod(id, trunkIDModulus)
	return padTrunkID(id.Text(trunkIDBase))
}

// TrunkDeviceNamesFor returns the device names of a trunk.
func TrunkDeviceNamesFor(namespace, name string) TrunkDeviceNames {
	return trunkDeviceNamesFromID(TrunkID(namespace, name))
}

// SetupL2Trunk creates or converges the devices an L2Trunk owns eagerly: the
// veth pair, the shared VLAN-aware bridge and the shared external vnifilter
// VXLAN. Per-L2VNI tagged membership and mappings are added by SetupL2TrunkVNI.
func (c *VNIConfigurator) SetupL2Trunk(ctx context.Context, params L2TrunkParams) error {
	names := TrunkDeviceNamesFor(params.Namespace, params.Name)
	slog.InfoContext(ctx, "SetupL2Trunk: converging trunk devices",
		"trunk", params.Name, "namespace", params.Namespace)

	veths, err := ensureTrunkVeth(ctx, names, c.ns)
	if err != nil {
		return fmt.Errorf("SetupL2Trunk: %w", err)
	}

	hostVeth := veths.host
	if err := SetVethMTUForTunnelOverhead(hostVeth, c.underlayMTU, params.TunnelOverhead); err != nil {
		return fmt.Errorf("SetupL2Trunk: failed to set MTU on host veth %s: %w", names.HostSide, err)
	}
	if err := sysctl.Ensure(sysctl.AddrGenMode(hostVeth.Attrs().Name, "1")); err != nil {
		return err
	}
	if params.HostMaster != nil {
		if err := SetupHostMaster(ctx, c.ovsClient, params.HostMaster, 0, hostVeth); err != nil {
			return err
		}
	}

	if err := netnamespace.In(c.ns, func() error {
		bridge, err := ensureSwitchingBridge(c.snapshot, names.Bridge)
		if err != nil {
			return err
		}
		routerVeth := veths.router
		if err := SetVethMTUForTunnelOverhead(routerVeth, c.underlayMTU, params.TunnelOverhead); err != nil {
			return fmt.Errorf("failed to set MTU on pe veth %s: %w", names.NamespaceSide, err)
		}
		if err := sysctl.Ensure(sysctl.AddrGenMode(routerVeth.Attrs().Name, "1")); err != nil {
			return err
		}
		if err := enslaveAndRefreshVLANs(c.snapshot, routerVeth, bridge); err != nil {
			return fmt.Errorf("failed to set bridge %s as master of pe veth %s: %w",
				names.Bridge, names.NamespaceSide, err)
		}
		if err := ensureLinkAlias(routerVeth, params.Namespace, params.Name); err != nil {
			return err
		}
		svd, err := ensureSVD(c.snapshot, svdParams{
			Name:            names.VXLan,
			Bridge:          bridge,
			VTEPIP:          params.VTEPIP,
			Port:            params.VXLanPort,
			VtepDeviceIndex: c.vtepDeviceIndex,
			HardwareAddr:    bridge.HardwareAddr,
		})
		if err != nil {
			return err
		}
		// Enslaving the SVD can lower the bridge MTU; the cached bridge must
		// carry the current MTU because the VLAN endpoints created later name
		// it as their parent.
		if err := refreshBridgeMTU(bridge); err != nil {
			return err
		}
		if err := ensureLinkAlias(bridge, params.Namespace, params.Name); err != nil {
			return err
		}
		return ensureLinkAlias(svd, params.Namespace, params.Name)
	}); err != nil {
		return fmt.Errorf("SetupL2Trunk: failed to set up trunk devices: %w", err)
	}

	if err := ensureLinkAlias(hostVeth, params.Namespace, params.Name); err != nil {
		return err
	}
	return nil
}

// SetupL2TrunkVNI maps one L2VNI's VLAN tag to its VNI on the shared trunk
// devices and creates the br-pe-<vni> endpoint that plays the same SVI role it
// plays for a standalone L2VNI.
func (c *VNIConfigurator) SetupL2TrunkVNI(ctx context.Context, params L2VNIParams) error {
	if !params.IsTrunkAttached() {
		return errors.New("SetupL2TrunkVNI requires a trunk id")
	}
	names := trunkDeviceNamesFromID(params.Trunk.TrunkID)
	vid, err := vlanIDForTag(params.Trunk.VLAN)
	if err != nil {
		return fmt.Errorf("SetupL2TrunkVNI: %w", err)
	}

	endpointOptions, err := gatewayEndpointOptions(params)
	if err != nil {
		return fmt.Errorf("SetupL2TrunkVNI: %w", err)
	}
	slog.InfoContext(ctx, "SetupL2TrunkVNI: attaching tagged L2VNI to its trunk",
		"l2vni", params.Name, "trunk", params.Trunk.Name, "vni", params.VNI, "vid", vid)

	if err := netnamespace.In(c.ns, func() error {
		bridge, err := c.mapTrunkVIDToVNI(names, params, vid)
		if err != nil {
			return err
		}
		return c.setupTrunkVNIEndpoint(bridge, params, vid, endpointOptions)
	}); err != nil {
		return fmt.Errorf("SetupL2TrunkVNI: %w", err)
	}
	return nil
}

// RemoveAllTrunks removes every trunk device from the router namespace handle
// the caller already opened.
func RemoveAllTrunks(ctx context.Context, ns netns.NsHandle) error {
	routerLinks, err := LinksInNamespace(ns)
	if err != nil {
		return fmt.Errorf("RemoveAllTrunks: %w", err)
	}
	hostLinks, err := netlink.LinkList()
	if err != nil {
		return fmt.Errorf("RemoveAllTrunks: listing host links: %w", err)
	}
	return ConvergeTrunks(ctx, ns, nil, nil, routerLinks, hostLinks)
}

// ConvergeTrunks removes trunk devices that no longer correspond to
// a configured trunk, and converges every surviving trunk to the L2VNIs that
// reference it. It never removes a trunk that still exists as a resource. ns
// and both link listings are those of the reconcile caller, so a reconcile with
// no configured trunks and no trunk devices left does no netlink dump. The
// devices of a removed trunk are kept when its OVS-enslaved host leg cannot
// be detached, so the next reconcile can retry the detach. Legs attached to
// a Linux bridge or to nothing are removed without OVS.
func ConvergeTrunks(
	ctx context.Context,
	ns netns.NsHandle,
	trunks []L2TrunkParams,
	l2vnis []L2VNIParams,
	routerLinks, hostLinks []netlink.Link,
) error {
	if len(trunks) == 0 && !hasTrunkDevice(routerLinks) && !hasTrunkHostLeg(hostLinks) {
		return nil
	}

	keepTrunkIDs := make(map[string]struct{}, len(trunks))
	for _, trunk := range trunks {
		keepTrunkIDs[TrunkID(trunk.Namespace, trunk.Name)] = struct{}{}
	}

	desired := desiredTrunkVNIs(keepTrunkIDs, l2vnis)

	var errs []error
	// Detach the host leg of a removed trunk from its External OVS bridge
	// before the router-side peer is deleted: deleting the peer destroys
	// the host leg, and a leg that is gone can never be detached, leaking
	// the OVS Port row. Only legs enslaved to an OVS bridge are kept for a
	// retry when the detach fails; unmastered legs are swept best-effort,
	// and a Linux bridge or unattached leg is removed without OVS, so an
	// OVS outage does not block withdrawing it.
	detachIDs := trunkHostPortsToDetach(hostLinks, keepTrunkIDs)
	removalKeep, detachErrs := detachRemovedTrunkHostLegs(ctx, hostLinks, detachIDs, keepTrunkIDs)
	errs = append(errs, detachErrs...)

	if err := netnamespace.In(ns, func() error {
		if err := removeTrunkDevices(removalKeep, routerLinks); err != nil {
			return err
		}
		// Without surviving trunks there is no VLAN or mapping state to
		// converge, so the bridge VLAN dump is only read when it is needed.
		if len(keepTrunkIDs) == 0 {
			return nil
		}
		snapshot, err := newKernelSnapshot(ns, routerLinks)
		if err != nil {
			return err
		}
		return convergeSurvivingTrunks(snapshot, desired, routerLinks)
	}); err != nil {
		errs = append(errs, err)
	}
	// Deleting the router-side veth destroys its host leg, so the legs left
	// behind here are orphans whose peer is absent from the router namespace.
	// They are still deleted from the host namespace, unless the OVS detach
	// above failed and kept them for a retry.
	if err := removeTrunkHostLegs(removalKeep, hostLinks); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("ConvergeTrunks: %w", err)
	}
	return nil
}

// ReclaimVNIs releases every configured VNI from any device that should not
// own it before setup. Converting an L2VNI between standalone and
// trunk-attached is a delete-and-recreate (spec.trunk is immutable), so on the
// reconcile where the new form appears the old device still holds the VNI and
// the new owner's VNI add would fail. ns and routerLinks are those of the
// reconcile caller. Only a trunk device can own a VNI that a configured VNI
// needs while being the wrong owner, so a node without trunk-attached L2VNIs
// and without a trunk VXLAN has nothing to reclaim and does no netlink work.
func ReclaimVNIs(ns netns.NsHandle, routerLinks []netlink.Link, l2vnis []L2VNIParams) error {
	owner, isTrunkVNI := vniOwners(l2vnis)
	if !isTrunkVNI && !hasTrunkVXLan(routerLinks) {
		return nil
	}
	if len(owner) == 0 {
		return nil
	}

	return netnamespace.In(ns, func() error {
		var errs []error
		for _, link := range routerLinks {
			vxlan, ok := link.(*netlink.Vxlan)
			if !ok || !vxlan.FlowBased || vxlan.VxlanId != 0 {
				continue
			}
			if err := reclaimVNIFromDevice(vxlan, owner); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	})
}

// trunkVethLinks holds the two legs of a trunk's veth pair.
type trunkVethLinks struct {
	host   netlink.Link
	router netlink.Link
}

// padTrunkID left-pads a base-trunkIDBase identifier with '0' to the fixed
// width device names rely on: big.Int.Text drops leading zero digits, so a
// small remainder would otherwise produce a shorter string.
func padTrunkID(id string) string {
	if len(id) >= trunkIDLength {
		return id
	}
	return strings.Repeat("0", trunkIDLength-len(id)) + id
}

func trunkDeviceNamesFromID(id string) TrunkDeviceNames {
	return TrunkDeviceNames{
		HostSide:      trunkHostPrefix + id,
		NamespaceSide: trunkPEPrefix + id,
		Bridge:        trunkBridgePrefix + id,
		VXLan:         trunkVXLanPrefix + id,
	}
}

func trunkIDFromHostName(name string) (string, error) {
	return trunkIDFromName(name, trunkHostPrefix)
}

func trunkIDFromBridgeName(name string) (string, error) {
	return trunkIDFromName(name, trunkBridgePrefix)
}

func trunkIDFromName(name, prefix string) (string, error) {
	if !strings.HasPrefix(name, prefix) {
		return "", NotRouterInterfaceError{Name: name}
	}
	id := strings.TrimPrefix(name, prefix)
	if len(id) != trunkIDLength {
		return "", fmt.Errorf("interface %s does not use the trunk naming scheme", name)
	}
	return id, nil
}

// trunkIDWithPrefix returns the trunk id encoded in name's tail when name
// uses prefix and the fixed identifier width, or reports false. It returns a
// subslice of name and allocates nothing: the cleanup passes test every link
// of the node.
func trunkIDWithPrefix(name, prefix string) (string, bool) {
	if !strings.HasPrefix(name, prefix) {
		return "", false
	}
	id := name[len(prefix):]
	if len(id) != trunkIDLength {
		return "", false
	}
	return id, true
}

// trunkDevices resolves the trunk's bridge, VXLAN and router-side veth from
// the reconcile snapshot. SetupL2Trunk creates or converges them through the
// same snapshot before any SetupL2TrunkVNI call runs, so they are always
// recorded there.
type trunkDevices struct {
	bridge     *netlink.Bridge
	svd        netlink.Link
	routerVeth netlink.Link
}

func (c *VNIConfigurator) trunkDevices(names TrunkDeviceNames) (trunkDevices, error) {
	var devices trunkDevices
	bridgeLink, found := c.snapshot.linksByName[names.Bridge]
	if !found {
		return devices, fmt.Errorf("could not find trunk bridge %s", names.Bridge)
	}
	bridge, ok := bridgeLink.(*netlink.Bridge)
	if !ok {
		return devices, fmt.Errorf("trunk switching device %s is not a bridge", names.Bridge)
	}
	svd, found := c.snapshot.linksByName[names.VXLan]
	if !found {
		return devices, fmt.Errorf("could not find trunk VXLAN %s", names.VXLan)
	}
	routerVeth, found := c.snapshot.linksByName[names.NamespaceSide]
	if !found {
		return devices, fmt.Errorf("could not find trunk veth %s", names.NamespaceSide)
	}
	if err := requireVlanTunnelReady(svd); err != nil {
		return devices, err
	}
	devices = trunkDevices{bridge: bridge, svd: svd, routerVeth: routerVeth}
	return devices, nil
}

// trunkVNIStateFor returns the cached mapping and filter state of the trunk's
// VXLAN for trunkID, reading it the first time it is needed. SetupL2TrunkVNI
// reuses one state across every L2VNI on the same trunk so a 20-tag trunk
// reads each table once per reconcile instead of once per tag.
func (c *VNIConfigurator) trunkVNIStateFor(svd netlink.Link, trunkID string) (*vniMappingState, error) {
	if state, ok := c.trunkVNIStates[trunkID]; ok {
		return state, nil
	}
	state, err := newVNIMappingState(svd.Attrs().Index)
	if err != nil {
		return nil, err
	}
	if c.trunkVNIStates == nil {
		c.trunkVNIStates = map[string]*vniMappingState{}
	}
	c.trunkVNIStates[trunkID] = state
	return state, nil
}

// mapTrunkVIDToVNI converges params' VLAN tag onto the trunk's shared devices,
// returning the trunk bridge so the caller can attach params' br-pe-<vni>
// endpoint to it. The devices, their VLAN memberships and the VXLAN's mapping
// state are converged through the reconcile snapshot, not once per tag.
func (c *VNIConfigurator) mapTrunkVIDToVNI(
	names TrunkDeviceNames,
	params L2VNIParams,
	vid uint16,
) (*netlink.Bridge, error) {
	devices, err := c.trunkDevices(names)
	if err != nil {
		return nil, err
	}
	if err := c.snapshot.applyPortVlanMembership(devices.routerVeth, vlanMembership{VID: vid},
		false /* bridgeInterface */); err != nil {
		return nil, err
	}
	if err := c.snapshot.applyPortVlanMembership(devices.bridge, vlanMembership{VID: vid},
		true /* bridgeInterface */); err != nil {
		return nil, err
	}
	svdVlans := slices.Clone(c.snapshot.VLANs(devices.svd))
	vniState, err := c.trunkVNIStateFor(devices.svd, params.Trunk.TrunkID)
	if err != nil {
		return nil, err
	}
	if err := applyVlanToVNI(devices.svd, vid, uint32(params.VNI),
		&svdVlans, vniState); err != nil {
		return nil, err
	}
	c.snapshot.setVLANs(devices.svd, svdVlans)
	return devices.bridge, nil
}

// setupTrunkVNIEndpoint creates params' br-pe-<vni> endpoint on bridge and
// configures it as a gateway or an addressless endpoint, the same role the
// endpoint plays for a standalone L2VNI.
func (c *VNIConfigurator) setupTrunkVNIEndpoint(
	bridge *netlink.Bridge,
	params L2VNIParams,
	vid uint16,
	endpointOptions []NetlinkOption,
) error {
	endpoint, err := ensureVLANEndpoint(c.snapshot, BridgeName(params.VNI), bridge, vid, endpointOptions...)
	if err != nil {
		return err
	}
	return c.configureL2GatewayEndpoint(endpoint, bridge, vid, params)
}

func vlanIDForTag(tag int32) (uint16, error) {
	if tag < 1 || tag > int32(maxVLANID) {
		return 0, fmt.Errorf("invalid VLAN tag %d", tag)
	}
	return uint16(tag), nil
}

// vniOwners maps every configured VNI to the device that must own it, and
// reports whether any of them is carried by a trunk.
func vniOwners(l2vnis []L2VNIParams) (map[uint32]string, bool) {
	owner := make(map[uint32]string, len(l2vnis))
	trunkVNI := false
	for _, l2vni := range l2vnis {
		if l2vni.IsTrunkAttached() {
			owner[uint32(l2vni.VNI)] = trunkDeviceNamesFromID(l2vni.Trunk.TrunkID).VXLan
			trunkVNI = true
			continue
		}
		owner[uint32(l2vni.VNI)] = vxLanNameFromVNI(l2vni.VNI)
	}
	return owner, trunkVNI
}

// reclaimVNIFromDevice removes the VNIs the device owns that a configured VNI
// claims for another device.
func reclaimVNIFromDevice(vxlan *netlink.Vxlan, owner map[uint32]string) error {
	enabled, err := vniFilterEnabled(vxlan.Index)
	if err != nil {
		return err
	}
	if !enabled {
		return nil
	}
	entries, err := vniFilterEntries(vxlan.Index)
	if err != nil {
		return err
	}
	var errs []error
	for _, vni := range vnisToReclaim(entries, vxlan.Name, owner) {
		if err := applyVniFilter(unix.RTM_DELTUNNEL, vxlan.Index, vni); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.Info("reclaimed VNI from a device that no longer owns it",
			"device", vxlan.Name, "vni", vni, "owner", owner[vni])
	}
	return errors.Join(errs...)
}

// vnisToReclaim expands the kernel's merged range entries and returns the VNIs
// this device no longer owns: every configured VNI in the table that a VNI on a
// different device needs. A range entry may cover several VNIs, and reclaiming
// only some of them must not drop the rest.
func vnisToReclaim(entries []vniFilterRange, deviceName string, owner map[uint32]string) []uint32 {
	var reclaim []uint32
	for _, entry := range entries {
		for vni := entry.Start; vni <= entry.End; vni++ {
			expectedOwner, configured := owner[vni]
			if !configured || deviceName == expectedOwner {
				continue
			}
			reclaim = append(reclaim, vni)
		}
	}
	slices.Sort(reclaim)
	return reclaim
}

// desiredTrunkVNIs returns, per surviving trunk ID, the vid -> VNI mapping the
// configured L2VNIs require.
func desiredTrunkVNIs(keepTrunkIDs map[string]struct{}, l2vnis []L2VNIParams) map[string]map[uint16]uint32 {
	desired := make(map[string]map[uint16]uint32, len(keepTrunkIDs))
	for trunkID := range keepTrunkIDs {
		desired[trunkID] = map[uint16]uint32{}
	}
	for _, l2vni := range l2vnis {
		if !l2vni.IsTrunkAttached() {
			continue
		}
		if _, keep := keepTrunkIDs[l2vni.Trunk.TrunkID]; !keep {
			continue
		}
		// Validation rejected invalid tags before conversion, so this only
		// triggers on a programming error.
		vid, err := vlanIDForTag(l2vni.Trunk.VLAN)
		if err != nil {
			continue
		}
		desired[l2vni.Trunk.TrunkID][vid] = uint32(l2vni.VNI)
	}
	return desired
}

func removeTrunkDevices(keepTrunkIDs map[string]struct{}, links []netlink.Link) error {
	var errs []error
	trunkEndpoints := trunkEndpointsByParent(links)
	for _, link := range links {
		bridge, ok := link.(*netlink.Bridge)
		if !ok {
			continue
		}
		id, err := trunkIDFromBridgeName(bridge.Attrs().Name)
		if err != nil {
			continue
		}
		if _, keep := keepTrunkIDs[id]; keep {
			continue
		}
		// A VLAN device cannot be removed while its uppers exist, so a trunk
		// bridge is freed only after its br-pe-<vni> endpoints are gone.
		if err := removeTrunkEndpoints(bridge, map[uint16]uint32{}, trunkEndpoints[bridge.Index]); err != nil {
			errs = append(errs, err)
		}
	}
	for _, link := range links {
		id, owned := trunkIDOfLink(link)
		if !owned {
			continue
		}
		if _, keep := keepTrunkIDs[id]; keep {
			continue
		}
		slog.Info("deleting trunk device", "device", link.Attrs().Name)
		if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
			errs = append(errs, fmt.Errorf("deleting trunk device %s: %w", link.Attrs().Name, err))
		}
	}
	return errors.Join(errs...)
}

// removeTrunkHostLegs deletes the host-side trunk legs that are no longer
// configured from the host namespace, including legs whose router-side peer is
// absent. Deleting one end of a veth pair destroys both, so legs whose peer
// still existed are normally already gone after removeTrunkDevices; the
// remaining ones are orphans. Every leg in keep is preserved.
func removeTrunkHostLegs(keepTrunkIDs map[string]struct{}, hostLinks []netlink.Link) error {
	var errs []error
	for _, link := range hostLinks {
		id, ok := trunkIDWithPrefix(link.Attrs().Name, trunkHostPrefix)
		if !ok {
			continue
		}
		if _, keep := keepTrunkIDs[id]; keep {
			continue
		}
		slog.Info("deleting trunk host leg", "device", link.Attrs().Name)
		if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
			errs = append(errs, fmt.Errorf("deleting trunk host leg %s: %w", link.Attrs().Name, err))
		}
	}
	return errors.Join(errs...)
}

func convergeSurvivingTrunks(
	snapshot *kernelSnapshot,
	desired map[string]map[uint16]uint32,
	links []netlink.Link,
) error {
	trunkEndpoints := trunkEndpointsByParent(links)
	var errs []error
	for trunkID, mapping := range desired {
		if err := convergeTrunk(snapshot, trunkID, mapping, trunkEndpoints); err != nil {
			errs = append(errs, fmt.Errorf("converging trunk %s: %w", trunkID, err))
		}
	}
	return errors.Join(errs...)
}

// trunkEndpointsByParent indexes the br-pe-<vni> endpoints from one link listing
// by the bridge they are parented on, so each surviving trunk scans only its own
// endpoints instead of the whole namespace.
func trunkEndpointsByParent(links []netlink.Link) map[int][]*netlink.Vlan {
	endpoints := map[int][]*netlink.Vlan{}
	for _, link := range links {
		endpoint, ok := link.(*netlink.Vlan)
		if !ok {
			continue
		}
		endpoints[endpoint.ParentIndex] = append(endpoints[endpoint.ParentIndex], endpoint)
	}
	return endpoints
}

func convergeTrunk(
	snapshot *kernelSnapshot,
	trunkID string,
	desired map[uint16]uint32,
	trunkEndpoints map[int][]*netlink.Vlan,
) error {
	names := trunkDeviceNamesFromID(trunkID)
	bridgeLink, err := netlink.LinkByName(names.Bridge)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("looking up trunk bridge %s: %w", names.Bridge, err)
	}
	bridge, ok := bridgeLink.(*netlink.Bridge)
	if !ok {
		return nil
	}
	svd, err := netlink.LinkByName(names.VXLan)
	if err != nil {
		return fmt.Errorf("looking up trunk VXLAN %s: %w", names.VXLan, err)
	}
	routerVeth, err := netlink.LinkByName(names.NamespaceSide)
	if err != nil {
		return fmt.Errorf("looking up trunk veth %s: %w", names.NamespaceSide, err)
	}

	if err := removeTrunkEndpoints(bridge, desired, trunkEndpoints[bridge.Index]); err != nil {
		return err
	}
	if err := convergeTrunkMappings(svd, desired); err != nil {
		return err
	}

	vids := make([]uint16, 0, len(desired))
	for vid := range desired {
		vids = append(vids, vid)
	}
	slices.Sort(vids)
	// The SVD is a bridge port like the others: tags that no longer map to
	// a VNI of this trunk must not linger on it.
	if err := snapshot.ensurePortVlans(svd, newTrunk(vids), false /* bridgeInterface */); err != nil {
		return err
	}
	if err := snapshot.ensurePortVlans(routerVeth, newTrunk(vids), false /* bridgeInterface */); err != nil {
		return err
	}
	return snapshot.ensurePortVlans(bridge, newTrunk(vids), true /* bridgeInterface */)
}

func convergeTrunkMappings(svd netlink.Link, desired map[uint16]uint32) error {
	state, err := newVNIMappingState(svd.Attrs().Index)
	if err != nil {
		return err
	}
	for vid, vni := range state.mappings {
		if expected, ok := desired[vid]; ok && expected == vni {
			continue
		}
		if err := state.remove(svd, vid); err != nil {
			return err
		}
	}
	// Cleanup removes stale mappings but leaves adding a missing one to setup,
	// which reports its own per-resource error; the VNI filter table is still
	// converged to the full desired set.
	desiredVNIs := make(map[uint32]struct{}, len(desired))
	for _, vni := range desired {
		desiredVNIs[vni] = struct{}{}
	}
	return state.convergeFilters(desiredVNIs)
}

// removeTrunkEndpoints deletes br-pe-<vni> endpoints parented on the trunk
// bridge whose VNI no longer belongs to this trunk, removing their local FDB
// entries first.
func removeTrunkEndpoints(bridge *netlink.Bridge, desired map[uint16]uint32, endpoints []*netlink.Vlan) error {
	desiredVNIs := map[uint32]struct{}{}
	for _, vni := range desired {
		desiredVNIs[vni] = struct{}{}
	}

	var errs []error
	var fdb *bridgefdb.Cache
	fdbErr := false
	for _, endpoint := range endpoints {
		vni, err := vniFromBridgeName(endpoint.Name)
		if err != nil {
			continue
		}
		if _, keep := desiredVNIs[uint32(vni)]; keep {
			continue
		}
		mac, err := BridgeFixedMAC(vni)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if fdb == nil && !fdbErr {
			fdb, err = bridgefdb.New(bridge)
			if err != nil {
				errs = append(errs, err)
				fdbErr = true
			}
		}
		if fdb != nil {
			if err := fdb.Remove(uint16(endpoint.VlanId), mac); err != nil {
				errs = append(errs, err)
			}
		}
		if err := netlink.LinkDel(endpoint); err != nil && !errors.Is(err, unix.ENODEV) {
			errs = append(errs, fmt.Errorf("deleting trunk endpoint %s: %w", endpoint.Name, err))
		}
	}
	return errors.Join(errs...)
}

func trunkIDOfLink(link netlink.Link) (string, bool) {
	name := link.Attrs().Name
	var prefix string
	switch link.Type() {
	case VethLinkType:
		if id, ok := trunkIDWithPrefix(name, trunkHostPrefix); ok {
			return id, true
		}
		return trunkIDWithPrefix(name, trunkPEPrefix)
	case netlinkTypeFor(BridgeLinkType):
		prefix = trunkBridgePrefix
	case VXLanLinkType:
		prefix = trunkVXLanPrefix
	default:
		return "", false
	}
	return trunkIDWithPrefix(name, prefix)
}

func hasTrunkPrefix(links []netlink.Link, prefix string) bool {
	return slices.ContainsFunc(links, func(link netlink.Link) bool {
		_, ok := trunkIDWithPrefix(link.Attrs().Name, prefix)
		return ok
	})
}

// hasTrunkVXLan reports whether any trunk VXLAN device exists.
func hasTrunkVXLan(links []netlink.Link) bool {
	return hasTrunkPrefix(links, trunkVXLanPrefix)
}

// hasTrunkDevice reports whether links contain any device named by the trunk
// scheme, so a node without trunks skips the trunk cleanup passes.
func hasTrunkDevice(links []netlink.Link) bool {
	return slices.ContainsFunc(links, func(link netlink.Link) bool {
		_, owned := trunkIDOfLink(link)
		return owned
	})
}

// hasTrunkHostLeg reports whether links contain a trunk host-side veth.
func hasTrunkHostLeg(links []netlink.Link) bool {
	return hasTrunkPrefix(links, trunkHostPrefix)
}

// ovsEnslavedTrunkLegs filters the removed trunk host legs in ids to the ones
// attached to an OVS datapath device. A trunk host leg is a veth that is
// either enslaved to a Linux bridge (OpenPERouter's Host trunks attach to
// External bridges), enslaved to an OVS bridge (master kind "openvswitch",
// e.g. ovs-system), or attached to nothing; only the OVS case has an OVS Port
// row that must be detached before the leg is deleted. Legs attached to a
// Linux bridge or to nothing are deleted without OVS, so an OVS outage does
// not block withdrawing a Linux-only attachment. A leg whose master is
// missing from the host links listing is treated as OVS-enslaved, keeping
// the safe keep-and-retry behavior.
func ovsEnslavedTrunkLegs(hostLinks []netlink.Link, ids map[string]struct{}) map[string]struct{} {
	kinds := make(map[int]string, len(hostLinks))
	for _, link := range hostLinks {
		kinds[link.Attrs().Index] = link.Type()
	}
	ovsLegs := make(map[string]struct{}, len(ids))
	for _, link := range hostLinks {
		id, ok := trunkIDWithPrefix(link.Attrs().Name, trunkHostPrefix)
		if !ok {
			continue
		}
		if _, candidate := ids[id]; !candidate {
			continue
		}
		master := link.Attrs().MasterIndex
		if master == 0 {
			continue // attached to nothing; no OVS Port row exists
		}
		kind, found := kinds[master]
		if !found || kind == "openvswitch" {
			ovsLegs[id] = struct{}{}
		}
	}
	return ovsLegs
}

// masterlessTrunkLegs returns the removed trunk host legs with no master.
// They may still own an OVS Port row committed by the attachment transaction
// when vswitchd never enslaved the leg; the caller sweeps those rows
// best-effort before the leg is deleted.
func masterlessTrunkLegs(hostLinks []netlink.Link, ids map[string]struct{}) map[string]struct{} {
	masterless := make(map[string]struct{}, len(ids))
	for _, link := range hostLinks {
		id, ok := trunkIDWithPrefix(link.Attrs().Name, trunkHostPrefix)
		if !ok {
			continue
		}
		if _, candidate := ids[id]; !candidate {
			continue
		}
		if link.Attrs().MasterIndex == 0 {
			masterless[id] = struct{}{}
		}
	}
	return masterless
}

// detachRemovedTrunkHostLegs detaches the removed trunk host legs from
// their External OVS bridges before the router-side peer is deleted. It
// returns the set of trunk ids whose devices may be removed: legs that are
// enslaved to an OVS datapath and could not be detached are kept so the next
// reconcile can retry. Legs with no master may still own an OVS Port row
// committed by the attachment transaction when vswitchd never enslaved the
// leg, so they are swept best-effort: an OVS outage must not block
// withdrawing a genuinely unattached or Linux-only leg, so their failures
// only log.
func detachRemovedTrunkHostLegs(
	ctx context.Context,
	hostLinks []netlink.Link,
	detachIDs, keepTrunkIDs map[string]struct{},
) (map[string]struct{}, []error) {
	ovsDetachIDs := ovsEnslavedTrunkLegs(hostLinks, detachIDs)
	masterlessIDs := masterlessTrunkLegs(hostLinks, detachIDs)
	if len(ovsDetachIDs) == 0 && len(masterlessIDs) == 0 {
		return keepTrunkIDs, nil
	}
	ovsClient := &OVSClient{}
	defer ovsClient.Close()
	sweepMasterlessTrunkLegsFromOVS(ctx, ovsClient, masterlessIDs)
	if len(ovsDetachIDs) == 0 {
		return keepTrunkIDs, nil
	}
	if err := detachTrunkPortsFromOVSBridges(ctx, ovsClient, ovsDetachIDs); err != nil {
		removalKeep := make(map[string]struct{}, len(keepTrunkIDs)+len(ovsDetachIDs))
		for id := range keepTrunkIDs {
			removalKeep[id] = struct{}{}
		}
		for id := range ovsDetachIDs {
			removalKeep[id] = struct{}{}
		}
		return removalKeep, []error{err}
	}
	return keepTrunkIDs, nil
}

// sweepMasterlessTrunkLegsFromOVS removes OVS Port rows of unmastered trunk
// host legs best-effort, leaving the legs to be deleted regardless of the
// outcome.
func sweepMasterlessTrunkLegsFromOVS(ctx context.Context, ovsClient *OVSClient, ids map[string]struct{}) {
	if len(ids) == 0 {
		return
	}
	if err := detachTrunkPortsFromOVSBridges(ctx, ovsClient, ids); err != nil {
		slog.WarnContext(ctx, "best-effort detach of removed trunk host legs from OVS failed; deleting the legs anyway",
			"error", err)
	}
}

// trunkHostPortsToDetach returns the trunk ids whose host leg exists and is no
// longer configured. It lets the OVS cleanup run only when a trunk was actually
// removed: a node without trunks pays no OVS round trip on every reconcile.
func trunkHostPortsToDetach(hostLinks []netlink.Link, keepTrunkIDs map[string]struct{}) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, link := range hostLinks {
		id, ok := trunkIDWithPrefix(link.Attrs().Name, trunkHostPrefix)
		if !ok {
			continue
		}
		if _, keep := keepTrunkIDs[id]; keep {
			continue
		}
		ids[id] = struct{}{}
	}
	return ids
}

// detachTrunkPortsFromOVSBridges detaches the host leg of a removed trunk from
// an External OVS bridge, leaving the bridge itself in place.
func detachTrunkPortsFromOVSBridges(ctx context.Context, ovsClient *OVSClient, trunkIDs map[string]struct{}) error {
	ovs, err := ovsClient.Get(ctx)
	if err != nil {
		// Reporting the failure as an error keeps the caller's trunk
		// devices alive, so the next reconcile can retry the detach
		// instead of losing the only handle to the orphan Port row.
		return fmt.Errorf("OVS unavailable, cannot detach removed trunk host legs: %w", err)
	}
	var bridges []ovsmodel.Bridge
	if err := ovs.List(ctx, &bridges); err != nil {
		return fmt.Errorf("failed to list OVS bridges: %w", err)
	}
	var errs []error
	// Bridges marked created-by=openperouter are not skipped: EnsureBridge
	// marks every bridge it creates, including a named External bridge that
	// did not exist at attach time, and that bridge can hold the trunk's
	// Port row. The filter only matches this trunk's ports by name, and
	// the bridge itself is kept.
	for _, bridge := range bridges {
		filter := func(port *ovsmodel.Port) bool {
			id, err := trunkIDFromHostName(port.Name)
			if err != nil {
				return false
			}
			_, detach := trunkIDs[id]
			return detach
		}
		detached, err := detachPortsFromBridge(ctx, ovs, bridge, filter)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if detached {
			slog.Info("detaching trunk host leg from OVS bridge", "bridge", bridge.Name)
		}
	}
	return errors.Join(errs...)
}

// ensureTrunkVeth creates the trunk veth pair. Existence is keyed on the
// router-side leg: the host-side leg can survive a namespace rebuild as an
// orphan, and checking it would skip recreation.
func ensureTrunkVeth(ctx context.Context, names TrunkDeviceNames, ns netns.NsHandle) (trunkVethLinks, error) {
	var routerVeth netlink.Link
	err := netnamespace.In(ns, func() error {
		link, err := netlink.LinkByName(names.NamespaceSide)
		if err == nil {
			routerVeth = link
			return nil
		}
		if errors.As(err, &netlink.LinkNotFoundError{}) {
			return nil
		}
		return err
	})
	if err != nil {
		return trunkVethLinks{}, fmt.Errorf("looking up trunk veth %s: %w", names.NamespaceSide, err)
	}

	if routerVeth == nil {
		return recreateTrunkVeth(ctx, names, ns)
	}

	hostVeth, err := netlink.LinkByName(names.HostSide)
	if err != nil {
		return trunkVethLinks{}, fmt.Errorf("failed to get host veth %s: %w", names.HostSide, err)
	}
	// An existing pair can survive a namespace rebuild or an admin down with
	// either leg down; converge both legs to up before returning. linkSetUp
	// re-reads each leg and skips the write when it is already up.
	if err := linkSetUp(hostVeth); err != nil {
		return trunkVethLinks{}, fmt.Errorf("ensuring host veth %s is up: %w", names.HostSide, err)
	}
	if err := netnamespace.In(ns, func() error {
		return linkSetUp(routerVeth)
	}); err != nil {
		return trunkVethLinks{}, fmt.Errorf("ensuring trunk veth %s is up: %w", names.NamespaceSide, err)
	}
	return trunkVethLinks{host: hostVeth, router: routerVeth}, nil
}

// recreateTrunkVeth deletes a stale host-side leg that may have survived in
// the host netns and creates a fresh veth pair. An OVS-enslaved leg is
// detached before it is deleted: a deleted leg can never be detached, leaking
// its OVS Port row. Only OVS-enslaved legs need the detach; a Linux-bridge or
// unattached leg keeps working without OVS. A failed detach keeps the leg
// alive so the next reconcile can retry, matching the retry intent in
// ConvergeTrunks.
func recreateTrunkVeth(ctx context.Context, names TrunkDeviceNames, ns netns.NsHandle) (trunkVethLinks, error) {
	id, err := trunkIDFromHostName(names.HostSide)
	if err != nil {
		return trunkVethLinks{}, err
	}
	hostLinks, err := netlink.LinkList()
	if err != nil {
		return trunkVethLinks{}, fmt.Errorf("listing host links: %w", err)
	}
	candidateIDs := map[string]struct{}{id: {}}
	if ovsLegs := ovsEnslavedTrunkLegs(hostLinks, candidateIDs); len(ovsLegs) > 0 {
		ovsClient := &OVSClient{}
		defer ovsClient.Close()
		if err := detachTrunkPortsFromOVSBridges(ctx, ovsClient, ovsLegs); err != nil {
			return trunkVethLinks{}, fmt.Errorf("%w: detaching trunk host leg from OVS before recreation: %w",
				openpeerrors.ErrTransient, err)
		}
	}
	if masterless := masterlessTrunkLegs(hostLinks, candidateIDs); len(masterless) > 0 {
		ovsClient := &OVSClient{}
		defer ovsClient.Close()
		sweepMasterlessTrunkLegsFromOVS(ctx, ovsClient, masterless)
	}
	if err := deleteStaleHostLeg(names.HostSide); err != nil {
		return trunkVethLinks{}, err
	}

	hostVeth, err := setupNamespacedVeth(ctx, VethNames{
		HostSide:      names.HostSide,
		NamespaceSide: names.NamespaceSide,
	}, ns)
	if err != nil {
		return trunkVethLinks{}, err
	}
	var routerVeth netlink.Link
	err = netnamespace.In(ns, func() error {
		var err error
		routerVeth, err = netlink.LinkByName(names.NamespaceSide)
		return err
	})
	if err != nil {
		return trunkVethLinks{}, fmt.Errorf(
			"could not find peer veth %s in the router namespace: %w", names.NamespaceSide, err)
	}
	return trunkVethLinks{host: hostVeth, router: routerVeth}, nil
}

func deleteStaleHostLeg(hostSide string) error {
	hostLeg, err := netlink.LinkByName(hostSide)
	if err != nil {
		return nil
	}
	if err := netlink.LinkDel(hostLeg); err != nil && !errors.Is(err, unix.ENODEV) {
		return fmt.Errorf("deleting stale host leg %s: %w", hostSide, err)
	}
	return nil
}

// ensureLinkAlias records <namespace>/<name> on a device so an operator can map
// a hashed device name back to its trunk during triage.
func ensureLinkAlias(link netlink.Link, namespace, name string) error {
	alias := namespace + "/" + name
	if link.Attrs().Alias == alias {
		return nil
	}
	if err := netlink.LinkSetAlias(link, alias); err != nil {
		return fmt.Errorf("setting alias %q on %s: %w", alias, link.Attrs().Name, err)
	}
	return nil
}
