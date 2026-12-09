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

// trunkVethLinks holds the two legs of a trunk's veth pair.
type trunkVethLinks struct {
	host   netlink.Link
	router netlink.Link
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

// padTrunkID left-pads a base-trunkIDBase identifier with '0' to the fixed
// width device names rely on: big.Int.Text drops leading zero digits, so a
// small remainder would otherwise produce a shorter string.
func padTrunkID(id string) string {
	if len(id) >= trunkIDLength {
		return id
	}
	return strings.Repeat("0", trunkIDLength-len(id)) + id
}

// TrunkDeviceNamesFor returns the device names of a trunk.
func TrunkDeviceNamesFor(namespace, name string) TrunkDeviceNames {
	return trunkDeviceNamesFromID(TrunkID(namespace, name))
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

func trunkIDFromPEName(name string) (string, error) {
	return trunkIDFromName(name, trunkPEPrefix)
}

func trunkIDFromBridgeName(name string) (string, error) {
	return trunkIDFromName(name, trunkBridgePrefix)
}

func trunkIDFromVXLanName(name string) (string, error) {
	return trunkIDFromName(name, trunkVXLanPrefix)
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

// isTrunkDeviceName reports whether name uses a trunk device prefix and the
// fixed identifier width, without allocating the errors the parsers return.
// The cleanup passes test every link of the node, so this stays allocation-free.
func isTrunkDeviceName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	return len(name)-len(prefix) == trunkIDLength
}

// SetupL2Trunk creates or converges the devices an L2Trunk owns eagerly: the
// veth pair, the shared VLAN-aware bridge and the shared external vnifilter
// VXLAN. Per-L2VNI tagged membership and mappings are added by SetupL2TrunkVNI.
func (c *VNIConfigurator) SetupL2Trunk(ctx context.Context, params L2TrunkParams) error {
	names := TrunkDeviceNamesFor(params.Namespace, params.Name)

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
		// Validation requires an External master for trunks, so no bridge is
		// auto-created and the managed bridge name is unused.
		if err := SetupHostMaster(ctx, c.ovsClient, params.HostMaster, "", hostVeth); err != nil {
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
		masterChanged, err := linkSetMaster(routerVeth, bridge)
		if err != nil {
			return fmt.Errorf("failed to set bridge %s as master of pe veth %s: %w",
				names.Bridge, names.NamespaceSide, err)
		}
		// A port's VLAN memberships belong to its master, so the kernel drops
		// them when the master changes. Forget the snapshot's stale view.
		if masterChanged {
			c.snapshot.ForgetVLANs(routerVeth)
		}
		if err := ensureLinkAlias(routerVeth, params.Namespace, params.Name); err != nil {
			return err
		}
		svd, _, err := ensureSVD(c.snapshot, svdParams{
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

// trunkPortSnapshot caches one trunk's devices and their VLAN membership,
// tunnel mappings and VNI filter entries across the several SetupL2TrunkVNI
// calls needed to bring up every L2VNI on the trunk, so a trunk with many tags
// resolves and reads each device once per reconcile instead of once per tag.
type trunkPortSnapshot struct {
	bridge          *netlink.Bridge
	svd             netlink.Link
	routerVeth      netlink.Link
	routerVethVlans []vlanMembership
	bridgeVlans     []vlanMembership
	svdVlans        []vlanMembership
	vniState        *vniMappingState
}

// trunkSnapshotFor returns the cached snapshot for trunkID, resolving the
// trunk's devices and reading their state the first time it's needed.
// SetupL2Trunk runs before any SetupL2TrunkVNI call in a reconcile and adds no
// VLAN membership of its own, so taking the snapshot lazily on first use is
// safe.
func (c *VNIConfigurator) trunkSnapshotFor(names TrunkDeviceNames, trunkID string) (*trunkPortSnapshot, error) {
	if snapshot, ok := c.trunkSnapshots[trunkID]; ok {
		return snapshot, nil
	}
	bridgeLink, err := netlink.LinkByName(names.Bridge)
	if err != nil {
		return nil, fmt.Errorf("could not find trunk bridge %s: %w", names.Bridge, err)
	}
	bridge, ok := bridgeLink.(*netlink.Bridge)
	if !ok {
		return nil, fmt.Errorf("trunk switching device %s is not a bridge", names.Bridge)
	}
	svd, err := netlink.LinkByName(names.VXLan)
	if err != nil {
		return nil, fmt.Errorf("could not find trunk VXLAN %s: %w", names.VXLan, err)
	}
	routerVeth, err := netlink.LinkByName(names.NamespaceSide)
	if err != nil {
		return nil, fmt.Errorf("could not find trunk veth %s: %w", names.NamespaceSide, err)
	}
	if err := requireVlanTunnelReady(svd); err != nil {
		return nil, err
	}
	routerVethVlans, err := portVlanMemberships(routerVeth)
	if err != nil {
		return nil, err
	}
	bridgeVlans, err := portVlanMemberships(bridge)
	if err != nil {
		return nil, err
	}
	svdVlans, err := portVlanMemberships(svd)
	if err != nil {
		return nil, err
	}
	vniState, err := newVNIMappingState(svd.Attrs().Index)
	if err != nil {
		return nil, err
	}
	snapshot := &trunkPortSnapshot{
		bridge:          bridge,
		svd:             svd,
		routerVeth:      routerVeth,
		routerVethVlans: routerVethVlans,
		bridgeVlans:     bridgeVlans,
		svdVlans:        svdVlans,
		vniState:        vniState,
	}
	if c.trunkSnapshots == nil {
		c.trunkSnapshots = map[string]*trunkPortSnapshot{}
	}
	c.trunkSnapshots[trunkID] = snapshot
	return snapshot, nil
}

// SetupL2TrunkVNI maps one L2VNI's VLAN tag to its VNI on the shared trunk
// devices and creates the br-pe-<vni> endpoint that plays the same SVI role it
// plays for a standalone L2VNI.
func (c *VNIConfigurator) SetupL2TrunkVNI(ctx context.Context, params L2VNIParams) error { // nolint:gocognit
	if params.Trunk == nil || params.Trunk.TrunkID == "" {
		return errors.New("SetupL2TrunkVNI requires a trunk id")
	}
	names := trunkDeviceNamesFromID(params.Trunk.TrunkID)
	vid, err := vlanIDForTag(params.Trunk.VLAN)
	if err != nil {
		return fmt.Errorf("SetupL2TrunkVNI: %w", err)
	}

	var endpointOptions []NetlinkOption
	if len(params.L2GatewayIPs) > 0 {
		mac, err := BridgeFixedMAC(params.VNI)
		if err != nil {
			return fmt.Errorf("SetupL2TrunkVNI: failed to compute gateway MAC: %w", err)
		}
		endpointOptions = append(endpointOptions, bridgeMACOption(mac))
	}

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

// mapTrunkVIDToVNI converges params' VLAN tag onto the trunk's shared devices,
// returning the trunk bridge so the caller can attach params' br-pe-<vni>
// endpoint to it. The devices and their snapshots are resolved once per trunk,
// not once per tag.
func (c *VNIConfigurator) mapTrunkVIDToVNI(names TrunkDeviceNames, params L2VNIParams, vid uint16) (*netlink.Bridge, error) {
	snapshot, err := c.trunkSnapshotFor(names, params.Trunk.TrunkID)
	if err != nil {
		return nil, err
	}
	if err := applyVlanMembership(snapshot.routerVeth, vlanMembership{VID: vid},
		&snapshot.routerVethVlans); err != nil {
		return nil, err
	}
	if err := applyVlanMembership(snapshot.bridge, vlanMembership{VID: vid},
		&snapshot.bridgeVlans, withBridgeInterface()); err != nil {
		return nil, err
	}
	if err := applyVlanToVNI(snapshot.svd, vid, uint32(params.VNI),
		&snapshot.svdVlans, snapshot.vniState); err != nil {
		return nil, err
	}
	return snapshot.bridge, nil
}

// setupTrunkVNIEndpoint creates params' br-pe-<vni> endpoint on bridge and
// configures it as a gateway or an addressless endpoint, the same role the
// endpoint plays for a standalone L2VNI.
func (c *VNIConfigurator) setupTrunkVNIEndpoint(bridge *netlink.Bridge, params L2VNIParams, vid uint16, endpointOptions []NetlinkOption) error {
	endpoint, err := ensureVLANEndpoint(c.snapshot, BridgeName(params.VNI), bridge, vid, endpointOptions...)
	if err != nil {
		return err
	}
	// A gateway-less endpoint carries no addresses and is not enslaved to the
	// VRF, so it cannot forward traffic between domains.
	if len(params.L2GatewayIPs) == 0 {
		if err := removeAddresses(endpoint, netlink.FAMILY_ALL); err != nil {
			return err
		}
		if err := sysctl.Ensure(
			sysctl.DisableIPv4Forwarding(endpoint.Attrs().Name),
			sysctl.DisableIPv6Forwarding(endpoint.Attrs().Name),
		); err != nil {
			return fmt.Errorf("disabling forwarding on gateway-less endpoint %s: %w", endpoint.Attrs().Name, err)
		}
		return nil
	}
	return c.configureL2GatewayEndpoint(endpoint, bridge, vid, params)
}

func vlanIDForTag(tag int32) (uint16, error) {
	if tag < 1 || tag > int32(maxVLANID) {
		return 0, fmt.Errorf("invalid VLAN tag %d", tag)
	}
	return uint16(tag), nil
}

// RemoveAllTrunks removes every trunk device from the router namespace handle
// the caller already opened.
func RemoveAllTrunks(ns netns.NsHandle) error {
	routerLinks, err := LinksInNamespace(ns)
	if err != nil {
		return fmt.Errorf("RemoveAllTrunks: %w", err)
	}
	hostLinks, err := netlink.LinkList()
	if err != nil {
		return fmt.Errorf("RemoveAllTrunks: listing host links: %w", err)
	}
	return RemoveNonConfiguredTrunks(ns, nil, nil, routerLinks, hostLinks)
}

// RemoveNonConfiguredTrunks removes trunk devices that no longer correspond to
// a configured trunk, and converges every surviving trunk to the L2VNIs that
// reference it. It never removes a trunk that still exists as a resource. ns
// and both link listings are those of the reconcile caller, so a reconcile with
// no configured trunks and no trunk devices left does no netlink dump.
func RemoveNonConfiguredTrunks(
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
	if err := netnamespace.In(ns, func() error {
		if err := removeTrunkDevices(keepTrunkIDs, routerLinks); err != nil {
			return err
		}
		// Without surviving trunks there is no VLAN or mapping state to
		// converge, so the bridge VLAN dump is only read when it is needed.
		if len(keepTrunkIDs) == 0 {
			return nil
		}
		snapshot, err := snapshotWithLinks(ns, routerLinks)
		if err != nil {
			return err
		}
		return convergeSurvivingTrunks(snapshot, desired, routerLinks)
	}); err != nil {
		errs = append(errs, err)
	}
	if detachIDs := trunkHostPortsToDetach(hostLinks, keepTrunkIDs); len(detachIDs) > 0 {
		ovsClient := &OVSClient{}
		defer ovsClient.Close()
		if err := detachTrunkPortsFromOVSBridges(context.Background(), ovsClient, detachIDs); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("RemoveNonConfiguredTrunks: %w", err)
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

// vniOwners maps every configured VNI to the device that must own it, and
// reports whether any of them is carried by a trunk.
func vniOwners(l2vnis []L2VNIParams) (map[uint32]string, bool) {
	owner := make(map[uint32]string, len(l2vnis))
	trunkVNI := false
	for _, l2vni := range l2vnis {
		if l2vni.Trunk != nil && l2vni.Trunk.TrunkID != "" {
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
	for _, entry := range entries {
		expectedOwner, configured := owner[entry.Start]
		if !configured || vxlan.Name == expectedOwner {
			continue
		}
		if err := deleteVniFilterEntry(vxlan.Index, entry); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.Info("reclaimed VNI from a device that no longer owns it",
			"device", vxlan.Name, "vni", entry.Start, "owner", expectedOwner)
	}
	return errors.Join(errs...)
}

// desiredTrunkVNIs returns, per surviving trunk ID, the vid -> VNI mapping the
// configured L2VNIs require.
func desiredTrunkVNIs(keepTrunkIDs map[string]struct{}, l2vnis []L2VNIParams) map[string]map[uint16]uint32 {
	desired := make(map[string]map[uint16]uint32, len(keepTrunkIDs))
	for trunkID := range keepTrunkIDs {
		desired[trunkID] = map[uint16]uint32{}
	}
	for _, l2vni := range l2vnis {
		if l2vni.Trunk == nil || l2vni.Trunk.TrunkID == "" {
			continue
		}
		if _, keep := keepTrunkIDs[l2vni.Trunk.TrunkID]; !keep {
			continue
		}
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

func convergeSurvivingTrunks(snapshot *kernelSnapshot, desired map[string]map[uint16]uint32, links []netlink.Link) error {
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

func convergeTrunk(snapshot *kernelSnapshot, trunkID string, desired map[uint16]uint32, trunkEndpoints map[int][]*netlink.Vlan) error {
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
	if err := ensurePortVlans(snapshot, routerVeth, newTrunk(vids)); err != nil {
		return err
	}
	return ensurePortVlans(snapshot, bridge, newTrunk(vids), withBridgeInterface())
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
		switch {
		case isTrunkDeviceName(name, trunkHostPrefix):
			prefix = trunkHostPrefix
		case isTrunkDeviceName(name, trunkPEPrefix):
			prefix = trunkPEPrefix
		default:
			return "", false
		}
	case netlinkTypeFor(BridgeLinkType):
		if !isTrunkDeviceName(name, trunkBridgePrefix) {
			return "", false
		}
		prefix = trunkBridgePrefix
	case VXLanLinkType:
		if !isTrunkDeviceName(name, trunkVXLanPrefix) {
			return "", false
		}
		prefix = trunkVXLanPrefix
	default:
		return "", false
	}
	return name[len(prefix):], true
}

// hasTrunkVXLan reports whether any trunk VXLAN device exists.
func hasTrunkVXLan(links []netlink.Link) bool {
	for _, link := range links {
		if isTrunkDeviceName(link.Attrs().Name, trunkVXLanPrefix) {
			return true
		}
	}
	return false
}

// hasTrunkDevice reports whether links contain any device named by the trunk
// scheme, so a node without trunks skips the trunk cleanup passes.
func hasTrunkDevice(links []netlink.Link) bool {
	for _, link := range links {
		if _, owned := trunkIDOfLink(link); owned {
			return true
		}
	}
	return false
}

// hasTrunkHostLeg reports whether links contain a trunk host-side veth.
func hasTrunkHostLeg(links []netlink.Link) bool {
	for _, link := range links {
		if isTrunkDeviceName(link.Attrs().Name, trunkHostPrefix) {
			return true
		}
	}
	return false
}

// trunkHostPortsToDetach returns the trunk ids whose host leg exists and is no
// longer configured. It lets the OVS cleanup run only when a trunk was actually
// removed: a node without trunks pays no OVS round trip on every reconcile.
func trunkHostPortsToDetach(hostLinks []netlink.Link, keepTrunkIDs map[string]struct{}) map[string]struct{} {
	ids := map[string]struct{}{}
	for _, link := range hostLinks {
		name := link.Attrs().Name
		if !isTrunkDeviceName(name, trunkHostPrefix) {
			continue
		}
		id := name[len(trunkHostPrefix):]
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
		return nil
	}
	var bridges []ovsmodel.Bridge
	if err := ovs.List(ctx, &bridges); err != nil {
		return fmt.Errorf("failed to list OVS bridges: %w", err)
	}
	var errs []error
	for _, bridge := range bridges {
		if bridge.ExternalIDs["created-by"] == "openperouter" {
			continue
		}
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
		if hostLeg, err := netlink.LinkByName(names.HostSide); err == nil {
			if err := netlink.LinkDel(hostLeg); err != nil && !errors.Is(err, unix.ENODEV) {
				return trunkVethLinks{}, fmt.Errorf("deleting stale host leg %s: %w", names.HostSide, err)
			}
		}

		hostVeth, err := setupNamespacedVeth(ctx, VethNames{
			HostSide:      names.HostSide,
			NamespaceSide: names.NamespaceSide,
		}, ns)
		if err != nil {
			return trunkVethLinks{}, err
		}
		err = netnamespace.In(ns, func() error {
			var err error
			routerVeth, err = netlink.LinkByName(names.NamespaceSide)
			return err
		})
		if err != nil {
			return trunkVethLinks{}, fmt.Errorf("could not find peer veth %s in the router namespace: %w", names.NamespaceSide, err)
		}
		return trunkVethLinks{host: hostVeth, router: routerVeth}, nil
	}

	hostVeth, err := netlink.LinkByName(names.HostSide)
	if err != nil {
		return trunkVethLinks{}, fmt.Errorf("failed to get host veth %s: %w", names.HostSide, err)
	}
	return trunkVethLinks{host: hostVeth, router: routerVeth}, nil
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
