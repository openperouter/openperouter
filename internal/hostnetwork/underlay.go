// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/openperouter/openperouter/internal/cniinvoker"
	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

const (
	// TunnelLoopback is the interface carrying the tunnel
	// endpoint addresses, which IS-IS advertises to the fabric.
	TunnelLoopback = "vtep-lo"
	// tunnelLoopbackMTU matches the loopback MTU. The kernel caps the MTU of a
	// VXLAN interface to the MTU of its source device minus the encapsulation
	// overhead, so the tunnel endpoint must not be the bottleneck: the
	// underlay interfaces bound the size of the encapsulated packets.
	tunnelLoopbackMTU = 65536
)

// UnderlayGroupID is the link group ID assigned to all underlay interfaces
// moved into the network namespace. This allows us to identify and query
// all underlay interfaces by their group membership.
const UnderlayGroupID = 4242

type UnderlayParams struct {
	// UnderlayInterfaces are the underlay interfaces to provision: either
	// host network devices moved into the namespace or CNI-provisioned
	// interfaces; an underlay uses one mode or the other.
	UnderlayInterfaces []UnderlayInterface
	TargetNS           string
	TunnelEndpoint     *UnderlayTunnelEndpointParams
	// ExistingInterfaces are the underlay interfaces already provisioned in
	// TargetNS, as returned by UnderlayInterfacesInNamespace. Callers must
	// list them before calling SetupUnderlayInNamespace: the removal decision
	// and the setup then use the same listing, so the namespace is listed
	// once per pass. A nil value is a programming error, since it would hide
	// any interface that needs to be removed.
	ExistingInterfaces []UnderlayInterface
}

// UnderlayInterface describes how a single underlay interface is
// provisioned.
type UnderlayInterface struct {
	// InterfaceName tells the nic name inside the router pod.
	InterfaceName string
	// Kind tells how the interface is provisioned.
	Kind UnderlayInterfaceKind
	// CNI holds the CNI provisioning data; set when Kind is
	// UnderlayInterfaceCNIDev.
	CNI *CNIDeviceParams
	// AcceleratedConfig holds optional grout port parameters.
	AcceleratedConfig *AcceleratedConfigParams
}

// AcceleratedConfigParams holds optional grout port parameters. A nil
// RXQueues or QSize keeps grout's default.
type AcceleratedConfigParams struct {
	RXQueues *int32
	QSize    *int32
}

// CNIDeviceParams holds the data needed to provision an underlay interface
// through a CNI plugin.
type CNIDeviceParams struct {
	// Config is the CNI conf or conflist JSON.
	Config []byte
	// CapabilityArgs are the runtime parameters forwarded to the plugin as
	// capability arguments (the CNI runtimeConfig).
	CapabilityArgs map[string]any
}

type UnderlayTunnelEndpointParams struct {
	IPv4CIDR string
	IPv6CIDR string
}

// SetupUnderlayInNamespace sets up the underlay in the already open router
// namespace handle ns.
func SetupUnderlayInNamespace(ctx context.Context, ns netns.NsHandle, params UnderlayParams) error {
	slog.DebugContext(ctx, "setup underlay", "params", params)
	defer slog.DebugContext(ctx, "setup underlay done")

	existing := params.ExistingInterfaces
	if existing == nil {
		return fmt.Errorf("existing underlay interfaces were not listed before setting up the underlay in netns %s", params.TargetNS)
	}
	// If any existing underlay interfaces were removed from the new list,
	// clean them up before setting up the new ones: network devices are
	// restored to the default namespace, CNI-provisioned interfaces are
	// deleted with a CNI DEL. The caller tears down VNIs beforehand since
	// they are bound to the old underlay and would be non-functional.
	if toRemove := UnderlayInterfacesToRemove(existing, params.UnderlayInterfaces); len(toRemove) > 0 {
		slog.InfoContext(ctx, "underlay interfaces changed, removing old interfaces before setup",
			"removed", toRemove, "requested", params.UnderlayInterfaces)
		if err := RestoreUnderlayInNamespace(ctx, ns, toRemove); err != nil {
			return fmt.Errorf("failed to remove old underlay interfaces: %w", err)
		}
	}

	for _, iface := range params.UnderlayInterfaces {
		switch iface.Kind {
		case UnderlayInterfaceNetDev:
			if err := SetupUnderlayNetDevInterface(ctx, ns, iface); err != nil {
				return err
			}
		case UnderlayInterfaceCNIDev:
			if err := SetupUnderlayCNIDevInterface(ctx, params.TargetNS, iface); err != nil {
				return err
			}
		default:
			return fmt.Errorf("underlay interface %s has unsupported kind %q", iface.InterfaceName, iface.Kind)
		}

	}

	if params.TunnelEndpoint == nil {
		return nil
	}

	vtepIPs := make([]string, 0, 2)
	if ip := params.TunnelEndpoint.IPv4CIDR; ip != "" {
		vtepIPs = append(vtepIPs, ip)
	}
	if ip := params.TunnelEndpoint.IPv6CIDR; ip != "" {
		vtepIPs = append(vtepIPs, ip)
	}
	return ensureTunnelLoopback(ctx, ns, vtepIPs...)
}

// SetupUnderlayNetDevInterface provisions a single underlay net dev interface
func SetupUnderlayNetDevInterface(ctx context.Context, ns netns.NsHandle,
	iface UnderlayInterface) error {
	if err := moveInterfaceFromDefaultNetns(ctx, ns, iface.InterfaceName); err != nil {
		return fmt.Errorf("failed to setup underlay net device %s: %w", iface.InterfaceName, err)
	}
	return nil
}

// RestoreUnderlayNetDevInterface moves a single underlay netdev from the
// router namespace back to the default namespace. It is a no-op if the
// device is not in the router namespace, either because it is already back
// in the default namespace or because it is gone.
func RestoreUnderlayNetDevInterface(ctx context.Context, fromNetNSPath, name string) error {
	return restoreUnderlayWithHandles(ctx, fromNetNSPath,
		func(ctx context.Context, fromHandle, defaultHandle *netlink.Handle, defaultNS netns.NsHandle) error {
			if _, err := fromHandle.LinkByName(name); errors.As(err, &netlink.LinkNotFoundError{}) {
				return nil
			}
			return MoveInterfaceToNamespace(ctx, name, fromHandle, defaultHandle, defaultNS, 0)
		})
}

// SetupUnderlayCNIDevInterface provisions a single underlay cni dev interface.
// A CNI CHECK runs first and, if it fails, the interface is torn down so the
// subsequent Add provisions it fresh.
func SetupUnderlayCNIDevInterface(ctx context.Context, ns string,
	iface UnderlayInterface) error {
	if err := cniinvoker.Invoker.Check(ctx, iface.InterfaceName); err != nil {
		slog.WarnContext(ctx, "cni check failed, rebuilding underlay cni device",
			"interface", iface.InterfaceName, "error", err)
		if err := cniinvoker.Invoker.Del(ctx, iface.InterfaceName); err != nil {
			return fmt.Errorf("failed to delete unhealthy underlay cni device %s: %w", iface.InterfaceName, err)
		}
	}

	if err := cniinvoker.Invoker.Add(ctx, cniinvoker.AddParams{
		Config:         iface.CNI.Config,
		NetNS:          ns,
		IfName:         iface.InterfaceName,
		CapabilityArgs: iface.CNI.CapabilityArgs,
	}); err != nil {
		return fmt.Errorf("failed to setup underlay cni device %s: %w", iface.InterfaceName, err)
	}
	return nil
}

// UnderlayInterfaceKind tells how an underlay interface is provisioned.
type UnderlayInterfaceKind string

const (
	// UnderlayInterfaceNetDev is a host network device moved into the
	// namespace and marked with the underlay group ID.
	UnderlayInterfaceNetDev UnderlayInterfaceKind = "netdev"
	// UnderlayInterfaceCNIDev is provisioned by a CNI plugin and recorded
	// in the libcni result cache.
	UnderlayInterfaceCNIDev UnderlayInterfaceKind = "cnidev"
)

// UnderlayInterfacesInNamespace returns all the underlay interfaces currently
// provisioned in the already open namespace handle ns: the network devices
// marked with the underlay group ID and the CNI-provisioned interfaces
// recorded in the libcni result cache (skipped when no invoker is configured).
func UnderlayInterfacesInNamespace(ns netns.NsHandle) ([]UnderlayInterface, error) {
	netdevs, err := FindInterfacesInGroup(ns, UnderlayGroupID)
	if err != nil {
		return nil, err
	}
	res := []UnderlayInterface{}
	for _, name := range netdevs {
		res = append(res, UnderlayInterface{InterfaceName: name, Kind: UnderlayInterfaceNetDev})
	}
	cniIfaces, err := cniUnderlayInterfaceNames()
	if err != nil {
		return nil, err
	}
	for _, name := range cniIfaces {
		res = append(res, UnderlayInterface{InterfaceName: name, Kind: UnderlayInterfaceCNIDev})
	}
	return res, nil
}

// cniUnderlayInterfaceNames returns the names of the CNI-provisioned underlay
// interfaces, or nil when CNI is not in use.
func cniUnderlayInterfaceNames() ([]string, error) {
	if cniinvoker.Invoker == nil {
		return nil, nil
	}
	names, err := cniinvoker.Invoker.CachedIfNames()
	if err != nil {
		return nil, fmt.Errorf("failed to list cni underlay interfaces: %w", err)
	}
	return names, nil
}

// UnderlayInterfacesToRemove returns the existing underlay interfaces that
// are not requested anymore, preserving how they were provisioned. An
// interface whose kind changed is returned too, so it is torn down according
// to its old kind before being provisioned with the new one.
func UnderlayInterfacesToRemove(existing,
	requested []UnderlayInterface) []UnderlayInterface {
	requestedByName := make(map[string]UnderlayInterface, len(requested))
	for _, iface := range requested {
		requestedByName[iface.InterfaceName] = iface
	}
	removed := []UnderlayInterface{}
	for _, iface := range existing {
		if req, found := requestedByName[iface.InterfaceName]; !found || req.Kind != iface.Kind {
			removed = append(removed, iface)
		}
	}
	return removed
}

// ensureTunnelLoopback assigns the tunnel endpoint addresses to a dedicated
// dummy interface, which the VXLAN interfaces use as their source device.
func ensureTunnelLoopback(ctx context.Context, ns netns.NsHandle, vtepIPs ...string) error {
	slog.DebugContext(ctx, "setup underlay", "step", "setting up tunnel endpoint interface")
	defer slog.DebugContext(ctx, "setup underlay", "step", "tunnel endpoint interface set up")

	return netnamespace.In(ns, func() error {
		tunnelLoopback, err := ensureDummyInterface(TunnelLoopback)
		if err != nil {
			return fmt.Errorf("ensureTunnelLoopback: %w", err)
		}

		for _, vtepIP := range vtepIPs {
			if err := AssignIPToInterface(tunnelLoopback, vtepIP); err != nil {
				return err
			}
		}
		if tunnelLoopback.Attrs().MTU != tunnelLoopbackMTU {
			if err := netlink.LinkSetMTU(tunnelLoopback, tunnelLoopbackMTU); err != nil {
				return fmt.Errorf("ensureTunnelLoopback: failed to set MTU on %s: %w",
					TunnelLoopback, err)
			}
		}
		if err := netlink.LinkSetUp(tunnelLoopback); err != nil {
			return fmt.Errorf("ensureTunnelLoopback: failed to bring up %s: %w", TunnelLoopback, err)
		}
		return nil
	})
}

// RestoreUnderlayInNamespace restores the underlay state from the already open
// router namespace handle fromNetNS:
//   - it deletes the tunnel endpoint interface in that namespace.
//   - it moves the interfaces to remove that are identified by the groupID
//     marker from that namespace back to the default network namespace.
func RestoreUnderlayInNamespace(ctx context.Context, fromNetNS netns.NsHandle,
	ifacesToRemove []UnderlayInterface) error {
	// index the interfaces to remove by name for the link list lookup
	toMoveByName := map[string]UnderlayInterface{}
	for _, ifaceToRemove := range ifacesToRemove {
		switch ifaceToRemove.Kind {
		case UnderlayInterfaceNetDev:
			toMoveByName[ifaceToRemove.InterfaceName] = ifaceToRemove
		case UnderlayInterfaceCNIDev:
			if err := cniinvoker.Invoker.Del(ctx, ifaceToRemove.InterfaceName); err != nil {
				return fmt.Errorf("failed to delete cni underlay interfaces %q: %w", ifaceToRemove.InterfaceName, err)
			}
		}
	}
	restoreUnderlay := func(ctx context.Context, fromNetNSHandle, defaultNetNSHandle *netlink.Handle,
		defaultNetNS netns.NsHandle) error {
		if err := deleteLink(fromNetNSHandle, TunnelLoopback); err != nil {
			return fmt.Errorf("RestoreUnderlay: %w", err)
		}

		links, err := fromNetNSHandle.LinkList()
		if err != nil {
			return fmt.Errorf("failed to list links: %w", err)
		}

		var errs []error
		for _, l := range links {
			_, found := toMoveByName[l.Attrs().Name]
			if !found {
				continue
			}
			if err = MoveInterfaceToNamespace(ctx, l.Attrs().Name, fromNetNSHandle, defaultNetNSHandle, defaultNetNS,
				0); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		return errors.Join(errs...)
	}

	return restoreUnderlayWithHandle(ctx, fromNetNS, restoreUnderlay)
}

// restoreUnderlayWithHandles opens the namespace at fromNetNSPath and calls
// restoreFn with handles for it and for the default namespace.
func restoreUnderlayWithHandles(ctx context.Context, fromNetNSPath string,
	restoreFn func(context.Context, *netlink.Handle, *netlink.Handle, netns.NsHandle) error) error {
	fromNetNS, err := netns.GetFromPath(fromNetNSPath)
	if err != nil {
		return fmt.Errorf("RestoreUnderlay: failed to find network namespace %s: %w", fromNetNSPath, err)
	}
	defer func() {
		if err := fromNetNS.Close(); err != nil {
			slog.Error("failed to close namespace", "namespace", fromNetNSPath, "error", err)
		}
	}()

	return restoreUnderlayWithHandle(ctx, fromNetNS, restoreFn)
}

// restoreUnderlayWithHandle sets up the netlink handles for the already open
// router namespace fromNetNS and for the default namespace, then calls
// restoreFn with them.
func restoreUnderlayWithHandle(ctx context.Context, fromNetNS netns.NsHandle,
	restoreFn func(context.Context, *netlink.Handle, *netlink.Handle, netns.NsHandle) error) error {
	defaultNetNS, err := netns.Get()
	if err != nil {
		return fmt.Errorf("RestoreUnderlay: failed to get netns for default namespace: %w", err)
	}
	defer func() {
		if err := defaultNetNS.Close(); err != nil {
			slog.Error("failed to close default namespace", "error", err)
		}
	}()

	fromNetNSHandle, err := netlink.NewHandleAt(fromNetNS)
	if err != nil {
		return fmt.Errorf("RestoreUnderlay: failed to get netlink handle for the router namespace: %w", err)
	}
	defer fromNetNSHandle.Close()

	defaultNetNSHandle, err := netlink.NewHandleAt(defaultNetNS)
	if err != nil {
		return fmt.Errorf("RestoreUnderlay: failed to get netlink handle for default namespace: %w", err)
	}
	defer defaultNetNSHandle.Close()

	return restoreFn(ctx, fromNetNSHandle, defaultNetNSHandle, defaultNetNS)
}

// FindInterfacesInGroup returns a slice of interface names
// for all interfaces in the namespace that belong to the specified group.
func FindInterfacesInGroup(ns netns.NsHandle, groupID uint32) ([]string, error) {
	var result []string
	err := netnamespace.In(ns, func() error {
		links, err := netlink.LinkList()
		if err != nil {
			return fmt.Errorf("failed to list links: %w", err)
		}
		for _, l := range links {
			if l.Attrs().Group == groupID {
				result = append(result, l.Attrs().Name)
			}
		}
		return nil
	})
	return result, err
}

// FindUnderlayMTU retrieves the lowest MTU among all underlay interfaces.
// This ensures that packets can traverse all underlay paths. Both the group
// membership and the MTUs are read from a single link dump.
func FindUnderlayMTU(ns netns.NsHandle) (int, error) {
	cniNames, err := cniUnderlayNames()
	if err != nil {
		return 0, err
	}

	var minMTU int
	err = netnamespace.In(ns, func() error {
		links, err := netlink.LinkList()
		if err != nil {
			return fmt.Errorf("failed to list links: %w", err)
		}
		minMTU = minUnderlayMTU(links, cniNames)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return minMTU, nil
}

// findUnderlayMTUIn returns the lowest MTU among the underlay interfaces in
// snapshot, so a caller that already enumerated the namespace does not list
// every link again.
func findUnderlayMTUIn(snapshot *kernelSnapshot) (int, error) {
	cniNames, err := cniUnderlayNames()
	if err != nil {
		return 0, err
	}
	return minUnderlayMTU(snapshot.Links(), cniNames), nil
}

func cniUnderlayNames() (map[string]struct{}, error) {
	cniIfaces, err := cniUnderlayInterfaceNames()
	if err != nil {
		return nil, fmt.Errorf("failed finding underlay interfaces to calculate MTU: %w", err)
	}
	cniNames := make(map[string]struct{}, len(cniIfaces))
	for _, name := range cniIfaces {
		cniNames[name] = struct{}{}
	}
	return cniNames, nil
}

func minUnderlayMTU(links []netlink.Link, cniNames map[string]struct{}) int {
	minMTU := 0
	for _, l := range links {
		attrs := l.Attrs()
		if !isUnderlayLink(attrs, cniNames) {
			continue
		}
		if minMTU == 0 || attrs.MTU < minMTU {
			minMTU = attrs.MTU
		}
	}
	if minMTU == 0 {
		slog.Info("no underlay link found when finding MTU")
	}
	return minMTU
}

// isUnderlayLink reports whether attrs describes an underlay interface: a
// device in the underlay group or one provisioned by the CNI plugin.
func isUnderlayLink(attrs *netlink.LinkAttrs, cniNames map[string]struct{}) bool {
	if attrs.Group == UnderlayGroupID {
		return true
	}
	_, ok := cniNames[attrs.Name]
	return ok
}

func ensureDummyInterface(name string) (netlink.Link, error) {
	link, err := netlink.LinkByName(name)
	if err == nil {
		return link, nil
	}
	if !errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil, fmt.Errorf("failed to retrieve %s: %w", name, err)
	}
	dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}
	if err := netlink.LinkAdd(dummy); err != nil {
		return nil, fmt.Errorf("failed to create %s: %w", name, err)
	}
	return dummy, nil
}

func deleteLink(nsHandle *netlink.Handle, name string) error {
	link, err := nsHandle.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to find %s: %w", name, err)
	}
	if err := nsHandle.LinkDel(link); err != nil {
		return fmt.Errorf("failed to delete %s: %w", name, err)
	}
	return nil
}

// moveDefaultNamespaceInterface moves the host network device into the
// namespace, marking it with the underlay group ID. It is idempotent: a
// device already in place is left untouched.
func moveInterfaceFromDefaultNetns(ctx context.Context, ns netns.NsHandle, name string) error {
	defaultNetNS, err := netns.Get()
	if err != nil {
		return fmt.Errorf("setupNetworkDeviceInterface: failed to get netns handle for default namespace: %w", err)
	}
	defer func() {
		if err := defaultNetNS.Close(); err != nil {
			slog.Error("failed to close default namespace", "error", err)
		}
	}()

	nsHandle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return fmt.Errorf("setupNetworkDeviceInterface: failed to get netlink handle for namespace %s: %w", ns.String(), err)
	}
	defer nsHandle.Close()
	defaultNetNSHandle, err := netlink.NewHandleAt(defaultNetNS)
	if err != nil {
		return fmt.Errorf("setupNetworkDeviceInterface: failed to get netlink handle for default namespace: %w", err)
	}
	defer defaultNetNSHandle.Close()

	return MoveInterfaceToNamespace(ctx, name, defaultNetNSHandle, nsHandle, ns, UnderlayGroupID)
}
