// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

const (
	// MinVethMTU is the minimum MTU we will set on the veth.
	// 1280 is the IPv6 minimum MTU (RFC 8200); the kernel will reject
	// or disable IPv6 on the link below this.
	MinVethMTU = 1280
)

// RemoveAllVRFsInNamespace removes all VRFs from the already open router
// namespace handle ns.
func RemoveAllVRFsInNamespace(ns netns.NsHandle) error {
	return removeNonConfiguredVRFs(ns, map[string]bool{})
}

// RemoveNonConfiguredVRFsInNamespace removes from the already open router
// namespace handle ns the leftover VRFs that are not configured anymore.
func RemoveNonConfiguredVRFsInNamespace(ns netns.NsHandle, vrfs map[string]bool) error {
	return removeNonConfiguredVRFs(ns, vrfs)
}

func removeNonConfiguredVRFs(ns netns.NsHandle, vrfs map[string]bool) error {
	return netnamespace.In(ns, func() error {
		links, err := netlink.LinkList()
		if err != nil {
			return fmt.Errorf("RemoveNonConfiguredVRFs: failed to list links: %w", err)
		}
		return errors.Join(removeNamespaceSideVRFs(links, vrfs)...)
	})
}

// RemoveNonConfiguredVRFsFromLinks removes the leftover VRFs using a listing
// the caller already took, so one reconcile does not list the router links
// once per cleanup pass.
func RemoveNonConfiguredVRFsFromLinks(ns netns.NsHandle, links []netlink.Link, vrfs map[string]bool) error {
	return netnamespace.In(ns, func() error {
		return errors.Join(removeNamespaceSideVRFs(links, vrfs)...)
	})
}

// setupHostVeth configures the veth pair that connects the host to the router
// namespace the configurator was built for, for L3VNI and L3VPN.
func (c *VNIConfigurator) setupHostVeth(ctx context.Context, vethNames VethNames, linkIPs *LinkIPs,
	vrfName string, tunnelOverhead int) error {
	hostVethLink, err := setupNamespacedVeth(ctx, vethNames, c.ns)
	if err != nil {
		return fmt.Errorf("failed to setup veth: %w", err)
	}

	err = AssignIPsToInterface(hostVethLink, linkIPs.HostIPv4, linkIPs.HostIPv6)
	if err != nil {
		return fmt.Errorf("failed to assign IPs to host veth: %w", err)
	}

	if err := SetVethMTUForTunnelOverhead(hostVethLink, c.underlayMTU, tunnelOverhead); err != nil {
		return fmt.Errorf("failed to set MTU on host veth %s: %w", vethNames.HostSide, err)
	}

	return netnamespace.In(c.ns, func() error {
		peVethLink, err := netlink.LinkByName(vethNames.NamespaceSide)
		if err != nil {
			return fmt.Errorf("could not find peer veth %s in the router namespace: %w", vethNames.NamespaceSide, err)
		}

		if err := SetVethMTUForTunnelOverhead(peVethLink, c.underlayMTU, tunnelOverhead); err != nil {
			return fmt.Errorf("failed to set MTU on pe veth %s: %w", vethNames.NamespaceSide, err)
		}

		vrfLink, err := netlink.LinkByName(vrfName)
		if err != nil {
			return fmt.Errorf("could not find vrf %s in the router namespace: %w", vrfName, err)
		}

		if _, err := linkSetMaster(peVethLink, vrfLink); err != nil {
			return fmt.Errorf("failed to set vrf %s as master of pe veth %s: %w", vrfName, peVethLink.Attrs().Name, err)
		}
		// Note: since the ipv6 address is removed after attaching the veth to the vrf, this has to
		// be performed after the veth is attached to the vrf.
		err = AssignIPsToInterface(peVethLink, linkIPs.NSIPv4, linkIPs.NSIPv6)
		if err != nil {
			return fmt.Errorf("failed to assign IPs to PE veth: %w", err)
		}
		return nil
	})
}

// AssignIPsToInterface assigns both IPv4 and IPv6 addresses to an interface.
// It fails if no IPs are provided (both IPv4 and IPv6 are empty).
func AssignIPsToInterface(link netlink.Link, ipv4, ipv6 string) error {
	if ipv4 == "" && ipv6 == "" {
		return fmt.Errorf("at least one IP address must be provided (IPv4 or IPv6)")
	}

	if ipv4 != "" {
		if err := AssignIPToInterface(link, ipv4); err != nil {
			return fmt.Errorf("failed to assign IPv4 address %s: %w", ipv4, err)
		}
	}

	if ipv6 != "" {
		if err := AssignIPToInterface(link, ipv6); err != nil {
			return fmt.Errorf("failed to assign IPv6 address %s: %w", ipv6, err)
		}
	}

	return nil
}

// SetVethMTUForTunnelOverhead sets the MTU on a veth interface to account for tunnel overhead.
// If the underlay MTU is not found, or if the resulting MTU would be too small,
// the MTU is left unchanged. Callers pass a link they just looked up or created,
// so its MTU is compared in place: a matching MTU issues no RTM_NEWLINK event.
func SetVethMTUForTunnelOverhead(link netlink.Link, underlayMTU int, overhead int) error {
	if underlayMTU == 0 {
		slog.Debug("No underlay MTU found, leaving veth MTU at default", "veth", link.Attrs().Name)
		return nil
	}
	targetMTU := underlayMTU - overhead
	if targetMTU <= MinVethMTU {
		slog.Warn("Calculated veth MTU is too low, leaving at default",
			"veth", link.Attrs().Name,
			"underlayMTU", underlayMTU,
			"calculatedMTU", targetMTU)
		return nil
	}
	if link.Attrs().MTU == targetMTU {
		return nil
	}
	return netlink.LinkSetMTU(link, targetMTU)
}

// removeHostSideVeths deletes the veths whose name starts with prefix and
// whose interface ID is not in configured. links are the links of the namespace
// the veths live in.
func removeHostSideVeths(links []netlink.Link, prefix string, configured map[int32]bool) []error {
	var failedDeletes []error
	for _, link := range links {
		if link.Type() != VethLinkType {
			continue
		}
		if !strings.HasPrefix(link.Attrs().Name, prefix) {
			continue
		}
		interfaceID, err := interfaceIDFromPrefix(link.Attrs().Name, prefix)
		if err != nil {
			failedDeletes = append(failedDeletes, fmt.Errorf("remove veth: %s %w", link.Attrs().Name, err))
			continue
		}
		if configured[interfaceID] {
			continue
		}
		if err := netlink.LinkDel(link); err != nil {
			failedDeletes = append(failedDeletes, fmt.Errorf("remove veth: %s %w", link.Attrs().Name, err))
		}
	}
	return failedDeletes
}

func removeNamespaceSideVRFs(links []netlink.Link, vrfs map[string]bool) []error {
	var failedDeletes []error
	for _, l := range links {
		if l.Type() != VRFLinkType {
			continue
		}
		if vrfs[l.Attrs().Name] {
			continue
		}
		if err := netlink.LinkDel(l); err != nil {
			failedDeletes = append(failedDeletes, fmt.Errorf("remove non configured interfaces: failed to delete vrf %s %w", l.Attrs().Name, err))
		}
	}
	return failedDeletes
}
