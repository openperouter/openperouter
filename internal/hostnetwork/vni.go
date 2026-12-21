// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"

	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	"github.com/openperouter/openperouter/internal/hostnetwork/bridgefdb"
	"github.com/openperouter/openperouter/internal/ipvalidation"
	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/openperouter/openperouter/internal/ovsmodel"
	"github.com/openperouter/openperouter/internal/sysctl"
	libovsclient "github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"k8s.io/utils/ptr"
)

const (
	// VXLanOverhead is the number of bytes added by VXLan encapsulation.
	VXLanOverhead = 50
	// IPv6VXLanOverhead is the number of bytes added by VXLan over IPv6 encapsulation.
	IPv6VXLanOverhead = 70
)

type VNIParams struct {
	VRF            string
	TargetNS       string
	VTEPIP         string
	VNI            int32
	VXLanPort      *int32
	TunnelOverhead int
}

type L3VNIParams struct {
	VNIParams
	Name      string
	LinkIPs   *LinkIPs
	RouterMAC net.HardwareAddr
}

type L3PassthroughParams struct {
	TargetNS string
	LinkIPs  LinkIPs
}

type LinkIPs struct {
	HostIPv4 string
	NSIPv4   string
	HostIPv6 string
	NSIPv6   string
}

type L2VNIParams struct {
	VNIParams
	Name         string
	L2GatewayIPs []string
	HostMaster   *HostMaster
	Trunk        *L2VNITrunkParams
}

// L2VNITrunkParams maps an L2VNI to a VLAN tag on an L2Trunk.
type L2VNITrunkParams struct {
	TrunkID string
	Name    string
	VLAN    int32
}

// IsTrunkAttached reports whether the L2VNI is attached to an L2Trunk with a
// usable trunk ID. A Trunk without one is standalone everywhere.
func (p L2VNIParams) IsTrunkAttached() bool {
	return p.Trunk != nil && p.Trunk.TrunkID != ""
}

// L2TrunkParams is the simple trunk shared by every trunk type: the trunk
// identity plus the host attachment the kernel datapath uses.
type L2TrunkParams struct {
	Name           string
	Namespace      string
	TargetNS       string
	HostMaster     *HostMaster
	VTEPIP         string
	VXLanPort      int32
	TunnelOverhead int
}

// SRIOVTrunkParams extends L2TrunkParams with the SR-IOV VF the grout
// datapath binds as the trunk port.
type SRIOVTrunkParams struct {
	L2TrunkParams
	PFName            string
	VFIndex           int32
	AcceleratedConfig *AcceleratedConfigParams
}

// VNIConfigurator sets up VNIs in the router namespace. It borrows the
// namespace handle and the OVS client, so the caller must keep both open for as
// long as the configurator is in use.
type VNIConfigurator struct {
	ns              netns.NsHandle
	ovsClient       *OVSClient
	underlayMTU     int
	vtepDeviceIndex int
	snapshot        *kernelSnapshot
	takenTables     map[uint32]struct{}
	// trunkVNIStates caches each trunk VXLAN's tunnel mappings and VNI filter
	// entries across every L2VNI on the same trunk, keyed by trunk id. The
	// devices and their VLAN memberships are tracked by the reconcile
	// snapshot; this is only the mapping state, which the snapshot does not
	// hold. It lives for the configurator's lifetime, i.e. one datapath
	// reconcile.
	trunkVNIStates map[string]*vniMappingState
	// fdb caches each bridge's FDB for one reconcile pass, so a trunk with many
	// tags does not dump the same table once per tag.
	fdb bridgefdb.Set
	// vrfLinks caches the VRFs resolved during the pass; they cannot change
	// within one reconcile.
	vrfLinks map[string]*netlink.Vrf
}

type HostMaster struct {
	Name       *string
	Type       string
	AutoCreate *bool
}

const (
	VRFLinkType       = "vrf"
	BridgeLinkType    = "LinuxBridge"
	VXLanLinkType     = "vxlan"
	OVSBridgeLinkType = "OVSBridge"
)

type NotRouterInterfaceError struct {
	Name string
}

func (e NotRouterInterfaceError) Error() string {
	return fmt.Sprintf("interface %s is not a router interface", e.Name)
}

// NewVNIConfigurator builds a VNIConfigurator for the router namespace handle
// ns, bound to ovsClient for OVS-backed host masters. links are the router
// namespace links the caller already listed. The caller keeps ownership of both
// and must keep them open for as long as the configurator is in use.
func NewVNIConfigurator(ns netns.NsHandle, ovsClient *OVSClient, routerLinks []netlink.Link) (*VNIConfigurator, error) {
	// One snapshot serves every VNI of the reconcile: the VNIs own disjoint
	// devices, and each step records what it creates or deletes, so sharing it
	// cannot make one VNI observe another's device.
	snapshot, err := newKernelSnapshot(ns, routerLinks)
	if err != nil {
		return nil, fmt.Errorf("could not read the router namespace state: %w", err)
	}

	cniIfaces, err := cniUnderlayInterfaceNames()
	if err != nil {
		return nil, fmt.Errorf("failed finding underlay interfaces to calculate MTU: %w", err)
	}
	underlayMTU := minUnderlayMTU(snapshot.links, cniIfaces)

	vtepDeviceIndex, err := tunnelEndpointIndex(snapshot)
	if err != nil {
		return nil, err
	}
	return &VNIConfigurator{
		ns:              ns,
		ovsClient:       ovsClient,
		underlayMTU:     underlayMTU,
		vtepDeviceIndex: vtepDeviceIndex,
		snapshot:        snapshot,
		takenTables:     takenRoutingTables(snapshot.links),
		trunkSnapshots:  map[string]*trunkPortSnapshot{},
	}, nil
}

func (c *VNIConfigurator) setupVRFInNS(ctx context.Context, vrf string, options ...string) error {
	return netnamespace.In(c.ns, func() error {
		slog.DebugContext(ctx, "setting up vrf", "vrf", vrf)
		return setupVRF(vrf, c.takenTables, options...)
	})
}

// SetupL3VNI sets up a Layer 3 VNI in the router namespace the configurator
// was built for. It creates the VRF, then the private switching bridge, its
// external VXLAN device and the br-pe-<vni> VLAN endpoint that zebra discovers
// as the L3-SVI, and moves the veth to the VRF corresponding to the L3 routing
// domain, exposing it to the default host namespace. The SVI carries
// params.RouterMAC so all the L3VNIs of a node advertise the same RMAC.
func (c *VNIConfigurator) SetupL3VNI(ctx context.Context, params L3VNIParams) error {
	if err := c.setupVRFInNS(ctx, params.VRF); err != nil {
		return fmt.Errorf("SetupL3VNI: failed to setup VRF: %w", err)
	}
	_, endpoint, err := c.setupVNI(ctx, params.VNIParams, l3VNIBridgeOptions(params.RouterMAC)...)
	if err != nil {
		return fmt.Errorf("SetupL3VNI: failed to setup VNI: %w", err)
	}
	if err := netnamespace.In(c.ns, func() error {
		return c.enslaveEndpointToVRF(endpoint, params.VRF)
	}); err != nil {
		return fmt.Errorf("SetupL3VNI: failed to attach L3-SVI to VRF %s: %w", params.VRF, err)
	}

	slog.DebugContext(ctx, "setting up l3 VNI", "params", params)
	defer slog.DebugContext(ctx, "end setting up l3 VNI", "params", params)

	if params.LinkIPs == nil {
		slog.DebugContext(ctx, "no host veth configured, skipping setup")
		return nil
	}

	if err := c.setupHostVeth(
		ctx,
		vethNamesFromVNI(params.VNI),
		params.LinkIPs,
		params.VRF,
		params.TunnelOverhead); err != nil {
		return fmt.Errorf("SetupL3VNI: failed to setup host veth pair: %w", err)
	}
	return nil
}

func l3VNIBridgeOptions(mac net.HardwareAddr) []NetlinkOption {
	options := []NetlinkOption{setAddrGenModeNone}
	if len(mac) == 0 {
		return options
	}
	return append(options, bridgeMACOption(mac))
}

// bridgeMACOption returns an option that sets mac on the endpoint.
func bridgeMACOption(mac net.HardwareAddr) NetlinkOption {
	return func(link netlink.Link) error {
		return ensureBridgeMACAddress(link, mac)
	}
}

// gatewayEndpointOptions returns the options a br-pe-<vni> endpoint needs when
// the VNI has a gateway: the same MAC on every node keeps the distributed
// gateway identity shared. A VNI without gateways needs none. The gateway IPs
// are validated first: both declaration paths compute the options before any
// device is programmed, so an invalid gateway IP is rejected before the SVI
// is touched.
func gatewayEndpointOptions(params L2VNIParams) ([]NetlinkOption, error) {
	if err := ipvalidation.ValidateL2GatewayIPs(params.L2GatewayIPs); err != nil {
		return nil, err
	}
	if len(params.L2GatewayIPs) == 0 {
		return nil, nil
	}
	mac, err := BridgeFixedMAC(params.VNI)
	if err != nil {
		return nil, fmt.Errorf("computing gateway MAC for VNI %d: %w", params.VNI, err)
	}
	return []NetlinkOption{bridgeMACOption(mac)}, nil
}

// SetupL2VNI sets up a Layer 2 VNI in the router namespace the configurator
// was built for. It creates the private switching bridge, its external VXLAN
// device and the br-pe-<vni> VLAN endpoint, then connects the router-side veth
// leg to the bridge as an untagged access port, exposing the L2 domain to the
// default host namespace.
func (c *VNIConfigurator) SetupL2VNI(ctx context.Context, params L2VNIParams) error {
	endpointOptions, err := gatewayEndpointOptions(params)
	if err != nil {
		return fmt.Errorf("SetupL2VNI: %w", err)
	}

	bridge, endpoint, err := c.setupVNI(ctx, params.VNIParams, endpointOptions...)
	if err != nil {
		return fmt.Errorf("SetupL2VNI: failed to setup VNI: %w", err)
	}
	vethNames := vethNamesFromVNI(params.VNI)
	hostVeth, err := setupNamespacedVeth(ctx, vethNames, c.ns)
	if err != nil {
		return fmt.Errorf("SetupL2VNI: failed to setup VNI veth: %w", err)
	}

	slog.DebugContext(ctx, "setting up l2 VNI", "params", params)
	defer slog.DebugContext(ctx, "end setting up l2 VNI", "params", params)

	slog.Info("SetupL2VNI: found host veth", "name", hostVeth.Attrs().Name, "index", hostVeth.Attrs().Index)

	if err := SetVethMTUForTunnelOverhead(hostVeth, c.underlayMTU, params.TunnelOverhead); err != nil {
		return fmt.Errorf("SetupL2VNI: failed to set MTU on host veth %s: %w", vethNames.HostSide, err)
	}

	if params.HostMaster != nil {
		if err := SetupHostMaster(ctx, c.ovsClient, params.HostMaster, params.VNI, hostVeth); err != nil {
			return err
		}
	}

	if err := netnamespace.In(c.ns, func() error {
		return c.setupL2VNIRouterSide(params, vethNames.NamespaceSide, bridge, endpoint)
	}); err != nil {
		return err
	}

	return nil
}

// setupL2VNIRouterSide configures the router side of the veth pair that backs
// an L2VNI and, when the VNI has a gateway, the br-pe-<vni> endpoint that owns
// the gateway addresses, anycast MAC and VRF membership.
func (c *VNIConfigurator) setupL2VNIRouterSide(params L2VNIParams, vethName string, bridge *netlink.Bridge,
	endpoint netlink.Link) error {
	peVeth, err := netlink.LinkByName(vethName)
	if err != nil {
		return fmt.Errorf("could not find peer veth %s in the router namespace: %w", vethName, err)
	}

	if err := SetVethMTUForTunnelOverhead(peVeth, c.underlayMTU, params.TunnelOverhead); err != nil {
		return fmt.Errorf("failed to set MTU on pe veth %s: %w", vethName, err)
	}

	if err := enslaveAndRefreshVLANs(c.snapshot, peVeth, bridge); err != nil {
		return fmt.Errorf("failed to set bridge %s as master of pe veth %s: %w", bridge.Name, peVeth.Attrs().Name, err)
	}
	if err := c.snapshot.ensurePortVlans(peVeth, newAccessPort(), false /* bridgeInterface */); err != nil {
		return fmt.Errorf("failed to configure access VLAN on pe veth %s: %w", peVeth.Attrs().Name, err)
	}

	return c.configureL2GatewayEndpoint(endpoint, bridge, internalVLANID, params)
}

// SetupHostMaster attaches a host leg to its configured host master. vni only
// names an auto-created managed bridge; trunks pass 0.
func SetupHostMaster(ctx context.Context, ovsClient *OVSClient, bridgeConfig *HostMaster, vni int32,
	hostVeth netlink.Link) error {
	switch bridgeConfig.Type {
	case OVSBridgeLinkType:
		lowerDeviceName := ptr.Deref(bridgeConfig.Name, "")
		if ptr.Deref(bridgeConfig.AutoCreate, false) {
			lowerDeviceName = hostBridgeName(vni)
		}
		if err := ensureOVSBridgeAndAttach(ctx, ovsClient, lowerDeviceName, hostVeth.Attrs().Name); err != nil {
			return fmt.Errorf("failed to ensure OVS bridge %s and attach %s: %w", lowerDeviceName, hostVeth.Attrs().Name, err)
		}
	case BridgeLinkType:
		master, err := hostMaster(vni, *bridgeConfig)
		if err != nil {
			return fmt.Errorf("failed to get host master: %w", err)
		}
		if err := linkSetMaster(hostVeth, master); err != nil {
			return fmt.Errorf("failed to set host master %s as master of host veth %s: %w", master.Attrs().Name, hostVeth.Attrs().Name, err)
		}
	default:
		return fmt.Errorf("provided hostmaster.Type %q is not supported", bridgeConfig.Type)
	}
	return nil
}

// setupVNI creates the private VLAN-aware switching bridge that backs a VNI,
// its external vnifilter VXLAN device, the internal VLAN-to-VNI mapping and the
// br-pe-<vni> VLAN endpoint. The endpoint keeps the name downstream code
// depends on while becoming the VLAN device zebra discovers as the SVI. The
// options are applied to the endpoint before it is brought up.
func (c *VNIConfigurator) setupVNI(ctx context.Context, params VNIParams,
	endpointOptions ...NetlinkOption) (*netlink.Bridge, netlink.Link, error) {
	slog.DebugContext(ctx, "setting up VNI", "params", params)
	defer slog.DebugContext(ctx, "end setting up VNI", "params", params)

	var bridge *netlink.Bridge
	var endpoint netlink.Link
	err := netnamespace.In(c.ns, func() error {
		var err error
		bridge, err = ensureSwitchingBridge(c.snapshot, switchingBridgeName(params.VNI))
		if err != nil {
			return err
		}
		if err := c.snapshot.ensurePortVlans(
			bridge,
			newTrunk([]uint16{internalVLANID}),
			true, /* bridgeInterface */
		); err != nil {
			return err
		}
		if params.VXLanPort == nil {
			return errors.New("failed to parse VXLAN information, VXLAN port is nil")
		}
		svd, err := ensureSVD(c.snapshot, svdParams{
			Name:            vxLanNameFromVNI(params.VNI),
			Bridge:          bridge,
			VTEPIP:          params.VTEPIP,
			Port:            *params.VXLanPort,
			VtepDeviceIndex: c.vtepDeviceIndex,
			HardwareAddr:    bridge.HardwareAddr,
		})
		if err != nil {
			return err
		}
		if err := ensureVlanToVNI(c.snapshot, svd, uint32(params.VNI)); err != nil {
			return err
		}
		if err := refreshBridgeMTU(bridge); err != nil {
			return err
		}
		endpoint, err = ensureVLANEndpoint(c.snapshot, BridgeName(params.VNI), bridge, internalVLANID, endpointOptions...)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return bridge, endpoint, nil
}

// enslaveEndpointToVRF binds the VLAN endpoint to its routing domain, or
// detaches it when the VNI has no VRF. The endpoint was resolved during this
// pass, so its cached master index is current and no link re-read is needed.
func (c *VNIConfigurator) enslaveEndpointToVRF(endpoint netlink.Link, vrfName string) error {
	if vrfName == "" {
		if endpoint.Attrs().MasterIndex == 0 {
			return nil
		}
		if err := netlink.LinkSetNoMaster(endpoint); err != nil {
			return fmt.Errorf("detaching VLAN endpoint %s from its master: %w", endpoint.Attrs().Name, err)
		}
		endpoint.Attrs().MasterIndex = 0
		return nil
	}
	vrf, err := c.lookupVRF(vrfName)
	if err != nil {
		return fmt.Errorf("could not find VRF %s for VLAN endpoint %s: %w", vrfName, endpoint.Attrs().Name, err)
	}
	if endpoint.Attrs().MasterIndex == vrf.Attrs().Index {
		return nil
	}
	if err := netlink.LinkSetMaster(endpoint, vrf); err != nil {
		return fmt.Errorf("failed to set VRF %s as master of VLAN endpoint %s: %w", vrfName, endpoint.Attrs().Name, err)
	}
	endpoint.Attrs().MasterIndex = vrf.Attrs().Index
	return nil
}

// RemoveAllVNIsInNamespace removes every VNI from the already open router
// namespace handle ns.
func RemoveAllVNIsInNamespace(ns netns.NsHandle, ovsClient *OVSClient) error {
	return removeNonConfiguredVNIs(ns, ovsClient, []VNIParams{})
}

// RemoveNonConfiguredVNIs removes from the target namespace the
// leftovers corresponding to VNIs that are not configured anymore.
func RemoveNonConfiguredVNIs(ovsClient *OVSClient, targetNS string, params []VNIParams) error {
	ns, err := netns.GetFromPath(targetNS)
	if err != nil {
		// Host cleanup does not need the router namespace, so run it even though
		// the router-side leftovers cannot be reached.
		nsErr := fmt.Errorf("RemoveNonConfiguredVNIs: Failed to get network namespace %s: %w", targetNS, err)
		return joinRouterAndHostErrors(nsErr, removeHostSideVNIsForParams(ovsClient, params))
	}
	defer func() {
		if err := ns.Close(); err != nil {
			slog.Error("failed to close namespace", "namespace", targetNS, "error", err)
		}
	}()

	return removeNonConfiguredVNIs(ns, ovsClient, params)
}

// removeNonConfiguredVNIsInNamespace removes from the already open router
// namespace handle ns the leftovers corresponding to VNIs that are not
// configured anymore.
func removeNonConfiguredVNIsInNamespace(ns netns.NsHandle, ovsClient *OVSClient, params []VNIParams) error {
	return removeNonConfiguredVNIs(ns, ovsClient, params)
}

func removeNonConfiguredVNIs(ns netns.NsHandle, ovsClient *OVSClient, params []VNIParams) error {
	hostLinks, err := netlink.LinkList()
	if err != nil {
		return fmt.Errorf("RemoveNonConfiguredVNIs: failed to list host links: %w", err)
	}
	namespaceLinks, err := LinksInNamespace(ns)
	if err != nil {
		nsErr := fmt.Errorf("RemoveNonConfiguredVNIs: failed to list namespace links: %w", err)
		return joinRouterAndHostErrors(nsErr, removeHostSideVNIs(vnisToKeep(params), ovsClient, hostLinks))
	}
	return RemoveNonConfiguredVNIsFromLinks(ovsClient, ns, params, hostLinks, namespaceLinks)
}

// RemoveNonConfiguredVNIsFromLinks removes the leftovers using the host link
// listing the caller already took, so one reconcile lists the host once
// instead of once per cleanup pass. The namespace-side cleanup re-lists the
// router namespace instead: setup runs before cleanup within a reconcile and
// may have re-parented devices (e.g. a standalone br-pe-<vni> endpoint onto a
// freshly created trunk bridge), so the pre-setup listing can no longer tell
// trunk-owned endpoints apart and would delete the ones setup just attached.
// On re-list failure the pre-setup listing is used as a fallback.
func RemoveNonConfiguredVNIsFromLinks(
	ovsClient *OVSClient,
	ns netns.NsHandle,
	params []VNIParams,
	hostLinks, routerLinks []netlink.Link,
) error {
	vnis := vnisToKeep(params)

	errs := removeHostSideVNIs(vnis, ovsClient, hostLinks)

	namespaceLinks, err := LinksInNamespace(ns)
	if err != nil {
		slog.Warn("failed to re-list router namespace links; falling back to the pre-setup listing", "error", err)
		namespaceLinks = routerLinks
	}

	if err := netnamespace.In(ns, func() error {
		nsErrors := removeNamespaceSideVNIs(vnis, namespaceLinks)
		return errors.Join(nsErrors...)
	}); err != nil {
		errs = append(errs, err)
	}

	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("RemoveNonConfiguredVNIs: %w", err)
	}
	return nil
}

func removeHostSideVNIs(vnis map[int32]bool, ovsClient *OVSClient, hostLinks []netlink.Link) []error {
	var failedDeletes []error

	if err := deleteLinksForType(BridgeLinkType, vnis, hostLinks, vniFromHostBridgeName); err != nil {
		failedDeletes = append(failedDeletes, fmt.Errorf("remove bridge links: %w", err))
	}
	if err := removeOVSBridgesForVNIs(context.Background(), ovsClient, vnis); err != nil {
		failedDeletes = append(failedDeletes, fmt.Errorf("remove OVS bridges: %w", err))
	}

	return append(failedDeletes, removeHostSideVeths(hostLinks, HostEVPNPrefix, vnis)...)
}

// removeHostSideVNIsForParams lists the host links on its own and removes the
// host-side leftovers of the VNIs that are not configured anymore.
func removeHostSideVNIsForParams(ovsClient *OVSClient, params []VNIParams) []error {
	hostLinks, err := netlink.LinkList()
	if err != nil {
		return []error{fmt.Errorf("RemoveNonConfiguredVNIs: failed to list host links: %w", err)}
	}
	return removeHostSideVNIs(vnisToKeep(params), ovsClient, hostLinks)
}

func vnisToKeep(params []VNIParams) map[int32]bool {
	vnis := make(map[int32]bool, len(params))
	for _, p := range params {
		vnis[p.VNI] = true
	}
	return vnis
}

// joinRouterAndHostErrors reports the router-side failure together with the
// host-side cleanup errors, so neither is dropped.
func joinRouterAndHostErrors(routerErr error, hostErrs []error) error {
	return errors.Join(append([]error{routerErr}, hostErrs...)...)
}

func removeNamespaceSideVNIs(vnis map[int32]bool, links []netlink.Link) []error {
	trunkBridges := trunkBridgeIndices(links)

	// Classify every link once, then delete by category so upper devices go
	// before their parents: a previous partial deletion may already have removed
	// some children from this snapshot.
	var vlanLinks, vxlanLinks, bridgeLinks []netlink.Link
	for _, link := range links {
		switch link.Type() {
		case "vlan":
			// br-pe-<vni> endpoints parented on a trunk bridge belong to the
			// trunk's garbage collection, not this one.
			if _, onTrunk := trunkBridges[link.Attrs().ParentIndex]; onTrunk {
				continue
			}
			vlanLinks = append(vlanLinks, link)
		case netlinkTypeFor(VXLanLinkType):
			vxlanLinks = append(vxlanLinks, link)
		case netlinkTypeFor(BridgeLinkType):
			bridgeLinks = append(bridgeLinks, link)
		}
	}

	var failedDeletes []error
	for _, owned := range []struct {
		kind  string
		links []netlink.Link
		parse func(string) (int32, error)
	}{
		// br-pe-<vni> VLAN endpoints.
		{"vlan", vlanLinks, vniFromBridgeName},
		// vni<vni> external VXLAN devices.
		{VXLanLinkType, vxlanLinks, vniFromVXLanName},
		// br-vl-<vni> switching bridges.
		{BridgeLinkType, bridgeLinks, vniFromSwitchingBridgeName},
	} {
		if err := deleteLinksNotInKeepSet(owned.links, vnis, owned.parse, owned.kind); err != nil {
			failedDeletes = append(failedDeletes, fmt.Errorf("remove %s links: %w", owned.kind, err))
		}
	}
	return failedDeletes
}

func trunkBridgeIndices(links []netlink.Link) map[int]struct{} {
	var trunkBridges map[int]struct{}
	for _, link := range links {
		if !isTrunkDeviceName(link.Attrs().Name, trunkBridgePrefix) {
			continue
		}
		if trunkBridges == nil {
			trunkBridges = make(map[int]struct{})
		}
		trunkBridges[link.Attrs().Index] = struct{}{}
	}
	return trunkBridges
}

// deleteLinksNotInKeepSet deletes the links whose parsed VNI is not configured,
// skipping links that do not belong to the router.
func deleteLinksNotInKeepSet(
	links []netlink.Link,
	vnis map[int32]bool,
	vniFromName func(string) (int32, error),
	kind string,
) error {
	var deleteErrors []error
	for _, l := range links {
		vni, err := vniFromName(l.Attrs().Name)
		if errors.As(err, &NotRouterInterfaceError{}) {
			continue
		}
		if err != nil {
			deleteErrors = append(deleteErrors, fmt.Errorf(
				"remove non configured vnis: failed to get vni for %s %w", kind, err))
			continue
		}
		if _, ok := vnis[vni]; ok {
			continue
		}
		if err := netlink.LinkDel(l); err != nil {
			deleteErrors = append(deleteErrors, fmt.Errorf(
				"remove non configured vnis: failed to delete %s %s %w", kind, l.Attrs().Name, err))
			continue
		}
	}
	return errors.Join(deleteErrors...)
}

// deleteLinksForType deletes all the links of the given type that do not
// correspond to any VNI.
func deleteLinksForType(
	linkType string,
	vnis map[int32]bool,
	links []netlink.Link,
	vniFromName func(string) (int32, error),
) error {
	ofType := make([]netlink.Link, 0, len(links))
	for _, l := range links {
		if l.Type() == netlinkTypeFor(linkType) {
			ofType = append(ofType, l)
		}
	}
	return deleteLinksNotInKeepSet(ofType, vnis, vniFromName, linkType)
}

// netlinkTypeFor maps API link type names to netlink link type names.
func netlinkTypeFor(linkType string) string {
	if linkType == BridgeLinkType {
		return "bridge"
	}
	return linkType
}

// removeOVSBridgesForVNIs removes auto-created OVS bridges that are not in the configured VNIs list.
// Only deletes bridges with external_id "created-by: openperouter" (auto-created bridges).
func removeOVSBridgesForVNIs(ctx context.Context, ovsClient *OVSClient, vnis map[int32]bool) error {
	ovs, err := ovsClient.Get(ctx)
	if err != nil {
		// OVS not available, skip cleanup gracefully
		slog.Debug("OVS client not available, skipping OVS bridge cleanup", "error", err)
		return nil
	}
	var bridges []ovsmodel.Bridge
	if err := ovs.List(ctx, &bridges); err != nil {
		return fmt.Errorf("failed to list OVS bridges: %w", err)
	}

	deleteErrors := []error{}
	var ops []ovsdb.Operation
	for _, bridge := range bridges {
		slog.Debug("checking OVS bridge for cleanup", "name", bridge.Name, "uuid", bridge.UUID, "external_ids", bridge.ExternalIDs)

		createdBy, hasMarker := bridge.ExternalIDs["created-by"]
		managedByUs := hasMarker && createdBy == "openperouter"

		if !managedByUs {
			// For non-managed bridges, only detach our veth ports for removed VNIs.
			// vnis is the set of VNIs we want to keep; ports for any other VNI are removed.
			if err := detachOurPortsFromBridge(ctx, ovs, bridge, vnis); err != nil {
				deleteErrors = append(deleteErrors, err)
			}
			continue
		}

		vni, err := vniFromHostBridgeName(bridge.Name)
		if errors.As(err, &NotRouterInterfaceError{}) {
			slog.Debug("skipping bridge - not our naming pattern", "name", bridge.Name)
			continue // Not our bridge naming pattern
		}
		if err != nil {
			deleteErrors = append(deleteErrors, fmt.Errorf("failed to parse VNI from bridge %s: %w", bridge.Name, err))
			continue
		}

		if vnis[vni] {
			slog.Debug("keeping bridge - VNI is configured", "name", bridge.Name, "vni", vni)
			continue // Bridge should be kept
		}

		slog.Info("deleting auto-created OVS bridge", "name", bridge.Name, "vni", vni, "uuid", bridge.UUID)

		// Remove the bridge from the OpenVSwitch table's bridges array
		ovsRow := &ovsmodel.OpenvSwitch{}
		removeFromOVSOp, err := ovs.WhereCache(func(*ovsmodel.OpenvSwitch) bool { return true }).
			Mutate(ovsRow, model.Mutation{
				Field:   &ovsRow.Bridges,
				Mutator: ovsdb.MutateOperationDelete,
				Value:   []string{bridge.UUID},
			})
		if err != nil {
			deleteErrors = append(deleteErrors, fmt.Errorf("failed to create OVS table mutation for bridge %s: %w", bridge.Name, err))
			continue
		}
		ops = append(ops, removeFromOVSOp...)

		// Finally, delete the bridge
		bridgeToDelete := &ovsmodel.Bridge{UUID: bridge.UUID}
		deleteOps, err := ovs.Where(bridgeToDelete).Delete()
		if err != nil {
			deleteErrors = append(deleteErrors, fmt.Errorf("failed to create delete op for bridge %s: %w", bridge.Name, err))
			continue
		}
		ops = append(ops, deleteOps...)
	}

	if len(ops) == 0 {
		return errors.Join(deleteErrors...)
	}

	txResult, err := ovs.Transact(ctx, ops...)
	if err != nil {
		deleteErrors = append(deleteErrors, fmt.Errorf("failed to delete OVS bridges: %w", err))
		slog.Error("failed to batch-delete OVS bridges", "error", err)
		return errors.Join(deleteErrors...)
	}
	if _, err := ovsdb.CheckOperationResults(txResult, ops); err != nil {
		deleteErrors = append(deleteErrors, fmt.Errorf("OVS bridge deletion operations failed: %w", err))
		slog.Error("OVS bridge deletion operations failed", "error", err)
		return errors.Join(deleteErrors...)
	}
	slog.Info("successfully deleted auto-created OVS bridges")

	return errors.Join(deleteErrors...)
}

// removePortsFromBridge generates OVSDB operations to detach and delete ports
// from an OVS bridge. If filter is nil, all ports are removed. If filter is
// provided, each port is fetched and only ports for which filter returns true
// are included. Ports that cannot be fetched are silently skipped.
func removePortsFromBridge(ctx context.Context, ovs libovsclient.Client, bridge ovsmodel.Bridge, filter func(*ovsmodel.Port) bool) ([]ovsdb.Operation, error) {
	var matchingUUIDs []string
	for _, portUUID := range bridge.Ports {
		if filter == nil {
			matchingUUIDs = append(matchingUUIDs, portUUID)
			continue
		}
		port := &ovsmodel.Port{UUID: portUUID}
		if err := ovs.Get(ctx, port); err != nil {
			if errors.Is(err, libovsclient.ErrNotFound) {
				continue
			}
			return nil, fmt.Errorf("failed to get port %s from bridge %s: %w", portUUID, bridge.Name, err)
		}
		if filter(port) {
			matchingUUIDs = append(matchingUUIDs, portUUID)
		}
	}

	if len(matchingUUIDs) == 0 {
		return nil, nil
	}

	var ops []ovsdb.Operation
	bridgeToMutate := &ovsmodel.Bridge{UUID: bridge.UUID}
	mutateOp, err := ovs.Where(bridgeToMutate).Mutate(bridgeToMutate, model.Mutation{
		Field:   &bridgeToMutate.Ports,
		Mutator: ovsdb.MutateOperationDelete,
		Value:   matchingUUIDs,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create port removal op for bridge %s: %w", bridge.Name, err)
	}
	ops = append(ops, mutateOp...)

	for _, portUUID := range matchingUUIDs {
		port := &ovsmodel.Port{UUID: portUUID}
		deleteOp, err := ovs.Where(port).Delete()
		if err != nil {
			return nil, fmt.Errorf("failed to create delete op for port %s: %w", portUUID, err)
		}
		ops = append(ops, deleteOp...)
	}

	return ops, nil
}

// detachOurPortsFromBridge removes openperouter-managed veth ports from a
// non-managed OVS bridge for VNIs that are no longer configured.
func detachOurPortsFromBridge(ctx context.Context, ovs libovsclient.Client, bridge ovsmodel.Bridge, configuredVNIs map[int32]bool) error {
	filter := func(port *ovsmodel.Port) bool {
		if !strings.HasPrefix(port.Name, HostEVPNPrefix) {
			return false
		}
		vni, err := interfaceIDFromPrefix(port.Name, HostEVPNPrefix)
		if err != nil {
			return false
		}
		return !configuredVNIs[vni]
	}

	detached, err := detachPortsFromBridge(ctx, ovs, bridge, filter)
	if err != nil {
		return err
	}
	if detached {
		slog.Info("detaching veth ports from non-managed OVS bridge", "bridge", bridge.Name)
	}
	return nil
}

// detachPortsFromBridge removes from bridge every port matching filter and
// reports whether anything was detached.
func detachPortsFromBridge(ctx context.Context, ovs libovsclient.Client, bridge ovsmodel.Bridge,
	filter func(*ovsmodel.Port) bool) (bool, error) {
	ops, err := removePortsFromBridge(ctx, ovs, bridge, filter)
	if err != nil {
		return false, err
	}
	if len(ops) == 0 {
		return false, nil
	}
	result, err := ovs.Transact(ctx, ops...)
	if err != nil {
		return false, fmt.Errorf("failed to detach ports from bridge %s: %w", bridge.Name, err)
	}
	if _, err := ovsdb.CheckOperationResults(result, ops); err != nil {
		return false, fmt.Errorf("failed to detach ports from bridge %s: %w", bridge.Name, err)
	}
	return true, nil
}

func hostMaster(vni int32, m HostMaster) (netlink.Link, error) {
	if !ptr.Deref(m.AutoCreate, false) {
		name := ptr.Deref(m.Name, "")
		hostMaster, err := netlink.LinkByName(name)
		if err != nil {
			return nil, fmt.Errorf("could not find host master %s: %w", name, err)
		}
		return hostMaster, nil
	}
	bridge, err := createHostBridge(vni)
	if err != nil {
		return nil, fmt.Errorf("getHostMaster: failed to create host bridge %d: %w", vni, err)
	}
	return bridge, nil
}

// tunnelEndpointIndex returns the index of the VTEP source device in snapshot.
func tunnelEndpointIndex(snapshot *kernelSnapshot) (int, error) {
	tunnelEndpoint, found := snapshot.linksByName[TunnelLoopback]
	if !found {
		return 0, fmt.Errorf("failed looking for vtep interface %s", TunnelLoopback)
	}
	return tunnelEndpoint.Attrs().Index, nil
}

// configureL2GatewayEndpoint gives the br-pe-<vni> endpoint its gateway
// identity: VRF membership, gateway addresses, the anycast MAC and the local
// FDB entry that makes the MAC resolvable on the switching bridge. Using the
// same MAC on every node keeps the distributed gateway identity shared. A VNI
// without gateways has any stale gateway state cleared instead. vid selects the
// endpoint's VLAN on bridge: the internal VLAN for a standalone VNI, the trunk
// tag for a trunk-attached one.
func (c *VNIConfigurator) configureL2GatewayEndpoint(endpoint netlink.Link, bridge *netlink.Bridge, vid uint16,
	params L2VNIParams) error {
	if err := c.enslaveEndpointToVRF(endpoint, params.VRF); err != nil {
		return fmt.Errorf("failed to attach gateway endpoint %s to VRF %s: %w", endpoint.Attrs().Name, params.VRF, err)
	}

	if len(params.L2GatewayIPs) > 0 {
		if err := ensureBridgeFixedMacAddress(endpoint, params.VNI); err != nil {
			return fmt.Errorf("failed to set gateway MAC address on %s: %w", endpoint.Attrs().Name, err)
		}
	}

	// The kernel probes a stale IPv6 neighbor with a solicitation sourced from
	// the interface's link-local address: a forwarded packet's source belongs to
	// another host, so it cannot be used. Without the link-local the solicitation
	// is dropped and the neighbor goes FAILED, withdrawing its Type-2 route. The
	// anycast MAC cannot derive a unique link-local, hence the VTEP-derived one.
	linkLocal, err := gatewayLinkLocal(params.VTEPIP)
	if err != nil {
		return err
	}
	if err := convergeL2GatewayAddresses(endpoint, params.L2GatewayIPs, linkLocal); err != nil {
		return fmt.Errorf("failed to converge gateway addresses on %s: %w", endpoint.Attrs().Name, err)
	}
	// A gateway-less endpoint cannot forward between domains, so keep
	// forwarding off; with gateways, undo a previous disable or the
	// per-interface value keeps winning over conf/all/forwarding and the
	// gateway black-holes traffic.
	forwarding := []sysctl.Sysctl{
		sysctl.DisableIPv4Forwarding(endpoint.Attrs().Name),
		sysctl.DisableIPv6Forwarding(endpoint.Attrs().Name),
	}
	if len(params.L2GatewayIPs) > 0 {
		forwarding = []sysctl.Sysctl{
			sysctl.EnableIPv4Forwarding(endpoint.Attrs().Name),
			sysctl.EnableIPv6Forwarding(endpoint.Attrs().Name),
		}
	}
	if err := sysctl.Ensure(forwarding...); err != nil {
		return err
	}

	mac, err := BridgeFixedMAC(params.VNI)
	if err != nil {
		return err
	}
	if len(params.L2GatewayIPs) == 0 {
		return removeGatewayFDB(c, bridge, vid, mac)
	}
	if err := c.fdb.Ensure(bridge, vid, mac); err != nil {
		// A concurrent kernel change can cut the FDB dump short; the entry can be
		// installed on the next reconcile.
		if errors.Is(err, netlink.ErrDumpInterrupted) {
			return fmt.Errorf("%w: %w", openpeerrors.ErrTransient, err)
		}
		return err
	}
	return nil
}

// removeGatewayFDB removes the anycast MAC's FDB entry for a gateway-less
// endpoint. A concurrent kernel change can cut the FDB dump short; the entry
// can be removed on the next reconcile.
func removeGatewayFDB(c *VNIConfigurator, bridge *netlink.Bridge, vid uint16, mac net.HardwareAddr) error {
	if err := c.fdb.Remove(bridge, vid, mac); err != nil {
		if errors.Is(err, netlink.ErrDumpInterrupted) {
			return fmt.Errorf("%w: %w", openpeerrors.ErrTransient, err)
		}
		return err
	}
	return nil
}

// convergeL2GatewayAddresses converges endpoint's addresses. It lists the
// link's addresses once and only re-lists if it removed any. With gateways, it adds the missing gateway IPs, removes permanent
// non-gateway addresses a previous configuration left behind and keeps exactly
// the VTEP-derived link-local; without gateways, it removes the permanent
// non-link-local addresses and the VTEP-derived link-local a previous
// configuration left behind.
func convergeL2GatewayAddresses(link netlink.Link, gatewayIPs []string, linkLocal string) error {
	addresses, err := addrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("listing addresses on %s: %w", link.Attrs().Name, err)
	}
	desiredLinkLocal, err := netlink.ParseAddr(linkLocal)
	if err != nil {
		return fmt.Errorf("failed to parse gateway link-local address %s: %w", linkLocal, err)
	}

	if len(gatewayIPs) == 0 {
		return clearL2GatewayAddresses(link, addresses, desiredLinkLocal)
	}

	desired := make([]netlink.Addr, 0, len(gatewayIPs))
	for _, ip := range gatewayIPs {
		parsed, err := netlink.ParseAddr(ip)
		if err != nil {
			return fmt.Errorf("failed to parse gateway address %s: %w", ip, err)
		}
		desired = append(desired, *parsed)
	}
	// Remove obsolete addresses first: deleting the old primary IPv4 gateway
	// can also drop the desired replacement installed earlier in the same
	// converge, so deletions must happen before the desired addresses are
	// (re)installed.
	deleted, err := removeObsoleteL2GatewayAddresses(link, addresses, desired, desiredLinkLocal)
	if err != nil {
		return err
	}
	// Only deletions can invalidate the listing (the kernel may drop an
	// address as a side effect of removing another one), so pay a re-listing
	// only when one happened; otherwise the listing above is still accurate.
	if deleted {
		addresses, err = addrList(link, netlink.FAMILY_ALL)
		if err != nil {
			return fmt.Errorf("listing addresses on %s: %w", link.Attrs().Name, err)
		}
	}
	for i := range desired {
		if err := addAddressIfMissing(link, &addresses, desired[i]); err != nil {
			return fmt.Errorf("assigning L2 gateway IP %s to %s: %w", desired[i].IPNet, link.Attrs().Name, err)
		}
	}
	return addAddressIfMissing(link, &addresses, *desiredLinkLocal)
}

// clearL2GatewayAddresses removes the addresses a previous gateway configuration
// left behind on a gateway-less endpoint: the permanent non-link-local addresses
// and the VTEP-derived link-local.
func clearL2GatewayAddresses(link netlink.Link, addresses []netlink.Addr, desiredLinkLocal *netlink.Addr) error {
	for _, addr := range addresses {
		remove := matchesAddressFilters(addr, []AddressFilter{permanent(), ExcludeLinkLocal()}) ||
			matchesAddressFilters(addr, []AddressFilter{onlyAddress(*desiredLinkLocal)})
		if !remove {
			continue
		}
		if err := netlink.AddrDel(link, &addr); err != nil {
			return fmt.Errorf("removing address %s from %s: %w", addr.IPNet, link.Attrs().Name, err)
		}
	}
	return nil
}

// removeObsoleteL2GatewayAddresses removes from link the addresses a previous
// configuration left behind that conflict with desired: any permanent
// non-link-local address that is not a desired gateway (the endpoint is owned
// by this converge, and a stale anycast address would black-hole traffic
// forever) and any link-local other than the VTEP-derived desiredLinkLocal. It
// reports whether anything was deleted.
func removeObsoleteL2GatewayAddresses(link netlink.Link, addresses []netlink.Addr, desired []netlink.Addr, desiredLinkLocal *netlink.Addr) (bool, error) {
	deleted := false
	for _, addr := range addresses {
		if !matchesAddressFilters(addr, []AddressFilter{permanent(), ExcludeLinkLocal()}) {
			continue
		}
		if slices.ContainsFunc(desired, func(desiredAddr netlink.Addr) bool {
			return sameAddress(desiredAddr, addr)
		}) {
			continue
		}
		if err := netlink.AddrDel(link, &addr); err != nil {
			return false, fmt.Errorf("removing stale gateway address %s from %s: %w", addr.IPNet, link.Attrs().Name, err)
		}
		deleted = true
	}
	for _, addr := range addresses {
		if !matchesAddressFilters(addr, []AddressFilter{onlyLinkLocal(), excludeAddress(*desiredLinkLocal)}) {
			continue
		}
		if err := netlink.AddrDel(link, &addr); err != nil {
			return false, fmt.Errorf("removing address %s from %s: %w", addr.IPNet, link.Attrs().Name, err)
		}
		deleted = true
	}
	return deleted, nil
}

func (c *VNIConfigurator) lookupVRF(name string) (*netlink.Vrf, error) {
	if vrf, ok := c.vrfLinks[name]; ok {
		return vrf, nil
	}
	vrf, err := lookupVRF(name)
	if err != nil {
		return nil, err
	}
	if c.vrfLinks == nil {
		c.vrfLinks = map[string]*netlink.Vrf{}
	}
	c.vrfLinks[name] = vrf
	return vrf, nil
}
