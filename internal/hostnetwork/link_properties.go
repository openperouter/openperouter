// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net"
	"os"

	"github.com/openperouter/openperouter/internal/sysctl"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// assingIPToInterface assignes the given address to the link.
func AssignIPToInterface(link netlink.Link, address string) error {
	addr, err := netlink.ParseAddr(address)
	if err != nil {
		return fmt.Errorf("AssignIPToInterface: failed to parse address %s for interface %s: %w", address, link.Attrs().Name, err)
	}

	hasIP, err := interfaceHasIP(link, address)
	if err != nil {
		return err
	}
	if hasIP {
		return nil
	}
	// Skip duplicate address detection: the addresses are either allocated per
	// node or, like the anycast L2 gateway, shared on purpose, so DAD only keeps
	// an IPv6 address tentative. FRR cannot use a tentative address, and a BGP
	// session established in that window advertises the link-local address as
	// the IPv6 next hop for its whole lifetime. The kernel ignores the flag on
	// IPv4 addresses.
	addr.Flags |= unix.IFA_F_NODAD
	err = netlink.AddrAdd(link, addr)
	if err != nil {
		return fmt.Errorf("AssignIPToInterface: failed to add address %s to interface %s, err %v", address, link.Attrs().Name, err)
	}
	return nil
}

// GatewayLinkLocal returns the IPv6 link-local address the L2 gateway SVI uses
// as the source for neighbor discovery. The anycast gateway MAC is identical on
// every node, so the EUI-64 address derived from it would be the same across the
// whole L2 domain. Instead of introducing another node identity, the interface
// identifier is derived from the VTEP IP: ipam.TunnelEndpointIP computes it from
// the tunnel endpoint pool and the node index, and an EVPN domain already
// requires it to be unique per node. Hashing it also keeps IPv4 and IPv6 VTEPs
// on the same stable derivation.
func GatewayLinkLocal(vtepIP string) (string, error) {
	ip, _, err := net.ParseCIDR(vtepIP)
	if err != nil {
		return "", fmt.Errorf("failed to parse VTEP IP %s: %w", vtepIP, err)
	}
	hashed := fnv.New64a()
	// hash.Hash.Write never returns an error.
	_, _ = hashed.Write(ip.To16())
	linkLocal := make(net.IP, net.IPv6len)
	linkLocal[0], linkLocal[1] = 0xfe, 0x80
	binary.BigEndian.PutUint64(linkLocal[8:], hashed.Sum64())
	return fmt.Sprintf("%s/64", linkLocal), nil
}

type AddressFilter func(netlink.Addr) bool

func ExcludeLinkLocal() AddressFilter {
	return func(addr netlink.Addr) bool {
		return !addr.IP.IsLinkLocalMulticast() && !addr.IP.IsLinkLocalUnicast()
	}
}

// ExcludeAddress matches every address but the given one, so a convergence can
// keep the desired address in place instead of deleting and re-adding it.
func ExcludeAddress(desired netlink.Addr) AddressFilter {
	return func(addr netlink.Addr) bool {
		return !sameAddress(addr, desired)
	}
}

// OnlyAddress matches only the given address, so a convergence can remove the
// address it installed without touching the ones the kernel owns.
func OnlyAddress(desired netlink.Addr) AddressFilter {
	return func(addr netlink.Addr) bool {
		return sameAddress(addr, desired)
	}
}

// OnlyLinkLocal matches the IPv6 link-local addresses the kernel derives from
// the interface MAC.
func OnlyLinkLocal() AddressFilter {
	return func(addr netlink.Addr) bool {
		return addr.IP.IsLinkLocalUnicast()
	}
}

// Autoconfigured matches the addresses the kernel learned from router
// advertisements. They are told apart from explicitly configured ones by their
// finite lifetime.
func Autoconfigured() AddressFilter {
	return func(addr netlink.Addr) bool {
		return addr.Flags&unix.IFA_F_PERMANENT == 0 && !addr.IP.IsLinkLocalUnicast()
	}
}

// Permanent matches the addresses explicitly configured on the interface, as
// opposed to the ones the kernel autoconfigured from router advertisements.
func Permanent() AddressFilter {
	return func(addr netlink.Addr) bool {
		return addr.Flags&unix.IFA_F_PERMANENT != 0
	}
}

func AddressesForInterface(ifaceName string, filters ...AddressFilter) ([]netlink.Addr, error) {
	link, err := netlink.LinkByName(ifaceName)
	if err != nil {
		return nil, fmt.Errorf("failed to find underlay interface %s: %w", ifaceName, err)
	}
	all, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return nil, fmt.Errorf("failed to list addresses on %s: %w", ifaceName, err)
	}

	var addrs []netlink.Addr
	for _, addr := range all {
		if matchesAddressFilters(addr, filters) {
			addrs = append(addrs, addr)
		}
	}

	return addrs, nil
}

// removeAddresses deletes the addresses of link in family that satisfy every
// filter. Without filters it removes every address in the family.
func removeAddresses(link netlink.Link, family int, filters ...AddressFilter) error {
	addresses, err := addrList(link, family)
	if err != nil {
		return fmt.Errorf("listing addresses on %s: %w", link.Attrs().Name, err)
	}
	for _, addr := range addresses {
		if !matchesAddressFilters(addr, filters) {
			continue
		}
		if err := netlink.AddrDel(link, &addr); err != nil {
			return fmt.Errorf("removing address %s from %s: %w", addr.IPNet, link.Attrs().Name, err)
		}
	}
	return nil
}

func matchesAddressFilters(addr netlink.Addr, filters []AddressFilter) bool {
	for _, filter := range filters {
		if !filter(addr) {
			return false
		}
	}
	return true
}

// addrList is a variable so that unit tests can replace it.
var addrList = netlink.AddrList

// interfaceHasIP tells if the given link has the provided ip.
func interfaceHasIP(link netlink.Link, address string) (bool, error) {
	addresses, err := addrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return false, fmt.Errorf("interfaceHasIP: failed to list addresses for interface %s: %w", link.Attrs().Name, err)
	}
	desiredIP, err := netlink.ParseAddr(address)
	if err != nil {
		return false, fmt.Errorf("interfaceHasIP: failed to parse address %s for interface %s: %w", address, link.Attrs().Name, err)
	}
	desiredIPMask, _ := desiredIP.Mask.Size()
	for _, a := range addresses {
		mask, _ := a.Mask.Size()
		if a.IP.Equal(desiredIP.IP) && mask == desiredIPMask {
			return true, nil
		}
	}
	return false, nil
}

// interfaceHasNoIP tells if the given link does not have
// ips of the given family.
func interfaceHasNoIP(link netlink.Link, family int) (bool, error) {
	addresses, err := netlink.AddrList(link, family)
	if err != nil {
		return false, fmt.Errorf("interfaceHasNoIP: failed to list addresses for interface %s: %w", link.Attrs().Name, err)
	}
	if len(addresses) == 0 {
		return true, nil
	}

	return false, nil
}

// setAddrGenModeNone sets addr_gen_mode to none (value "1") on the given link.
func setAddrGenModeNone(l netlink.Link) error {
	return netlink.LinkSetIP6AddrGenMode(l, 1)
}

// SuppressLinkLocal stops the kernel from managing an IPv6 link-local address on
// the named interface: it sets addr_gen_mode to none so no new one is generated
// and removes any that already exists.
func SuppressLinkLocal(ifaceName string) error {
	link, err := netlink.LinkByName(ifaceName)
	if err != nil {
		return fmt.Errorf("failed to find interface %s: %w", ifaceName, err)
	}

	if err := setAddrGenModeNone(link); err != nil {
		return fmt.Errorf("failed to set addr_gen_mode none on %s: %w", ifaceName, err)
	}
	return removeAddresses(link, netlink.FAMILY_V6, OnlyLinkLocal())
}

// SuppressAutoconf stops the kernel from autoconfiguring IPv6 addresses from
// router advertisements on the named interface, and removes the ones it
// already autoconfigured. Autoconfigured addresses are told apart by their
// finite lifetime, as the ones configured explicitly are permanent.
// ifaceName may be an alternative name: procfs only exposes the primary one.
func SuppressAutoconf(ifaceName string) error {
	link, err := netlink.LinkByName(ifaceName)
	if err != nil {
		return fmt.Errorf("failed to find interface %s: %w", ifaceName, err)
	}
	if err := sysctl.Ensure(sysctl.DisableAcceptRA(link.Attrs().Name)); err != nil {
		return fmt.Errorf("failed to disable router advertisements on %s: %w", ifaceName, err)
	}

	return removeAddresses(link, netlink.FAMILY_V6, Autoconfigured())
}

// linkSetUp sets the link up only if it's not already up.
// This avoids unnecessary RTM_NEWLINK events that can cause FRR to flush neighbor entries.
func linkSetUp(l netlink.Link) error {
	currentLink, err := netlink.LinkByIndex(l.Attrs().Index)
	if err != nil {
		return fmt.Errorf("linkSetUp: failed to get link by index: %w", err)
	}

	if currentLink.Attrs().Flags&net.FlagUp != 0 {
		return nil
	}

	return netlink.LinkSetUp(l)
}

// linkSetMTU sets the MTU on the link only if it differs from the desired value.
// This avoids unnecessary RTM_NEWLINK events that can cause FRR to flush neighbor entries.
func linkSetMTU(l netlink.Link, mtu int) error {
	currentLink, err := netlink.LinkByIndex(l.Attrs().Index)
	if err != nil {
		return fmt.Errorf("linkSetMTU: failed to get link by index: %w", err)
	}

	if currentLink.Attrs().MTU == mtu {
		return nil
	}

	return netlink.LinkSetMTU(l, mtu)
}

// linkSetMaster sets the master of a link only if it's not already set to the desired master.
// This avoids unnecessary RTM_NEWLINK events that can cause FRR to flush neighbor entries.
func linkSetMaster(link, master netlink.Link) error {
	currentLink, err := netlink.LinkByIndex(link.Attrs().Index)
	if err != nil {
		return fmt.Errorf("linkSetMaster: failed to get link by index: %w", err)
	}

	if currentLink.Attrs().MasterIndex == master.Attrs().Index {
		return nil
	}

	return netlink.LinkSetMaster(link, master)
}

// moveInterfaceToNamespace takes the given interface and moves it from the given to the given namespace.
func MoveInterfaceToNamespace(ctx context.Context, intf string, fromHandle, toHandle *netlink.Handle,
	toNS netns.NsHandle, groupID uint32) error {
	slog.DebugContext(ctx, "move intf to namespace", "intf", intf, "toNS", toNS.String())
	defer slog.DebugContext(ctx, "move intf to namespace end", "intf", intf, "toNS", toNS.String())

	// Nothing to do for us if the interface is already inside the target namespace.
	if _, err := toHandle.LinkByName(intf); err == nil {
		slog.DebugContext(ctx, "intf is already in namespace", "intf", intf, "namespace", toNS.String())
		return nil
	}

	// Get the link, store its current addresses so that we can later restore them (addresses are lost upon moving),
	// and move the link to the target netns.
	link, err := fromHandle.LinkByName(intf)
	if err != nil {
		return fmt.Errorf("moveInterfaceToNamespace: Failed to find link %s: %w", intf, err)
	}

	addresses, err := fromHandle.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("moveInterfaceToNamespace: Failed to get addresses for intf %s: %w", link.Attrs().Name, err)
	}
	slog.DebugContext(ctx, "addresses before moving", "addresses", addresses)

	err = fromHandle.LinkSetNsFd(link, int(toNS))
	if err != nil {
		return fmt.Errorf("moveInterfaceToNamespace: Failed to move %s to network namespace %s: %w", link.Attrs().Name, toNS.String(), err)
	}

	// After the move, get the link inside the new namespace, set the link up, and add the addresses again.
	nsLink, err := toHandle.LinkByName(intf)
	if err != nil {
		return fmt.Errorf("moveInterfaceToNamespace: Failed to get link by name %s up in network namespace %s: %w", intf, toNS.String(), err)
	}

	slog.DebugContext(ctx, "restoring addresses in namespace", "addresses", addresses)
	var errs []error
	for _, a := range addresses {
		slog.DebugContext(ctx, "restoring address in namespace", "address", a, "flags", a.Flags)
		a.Flags &= ^unix.IFA_F_NOPREFIXROUTE
		slog.DebugContext(ctx, "restoring address in namespace after no prefix", "address", a, "flags", a.Flags)
		err := toHandle.AddrAdd(nsLink, &a)
		if err != nil && !os.IsExist(err) {
			errs = append(errs, fmt.Errorf("moveInterfaceToNamespace: Failed to add address %s to %s: %w", a, nsLink.Attrs().Name, err))
			continue
		}
	}
	if len(errs) != 0 {
		return errors.Join(errs...)
	}

	// Set group ID only if not already set (idempotent)
	if nsLink.Attrs().Group != groupID {
		if err := toHandle.LinkSetGroup(nsLink, int(groupID)); err != nil {
			return fmt.Errorf("moveInterfaceToNamespace: Failed to set group ID %d on interface %s: %w", groupID, intf, err)
		}
	}

	err = toHandle.LinkSetUp(nsLink)
	if err != nil {
		return fmt.Errorf("moveInterfaceToNamespace: Failed to set %s up in network namespace %s: %w", nsLink.Attrs().Name, toNS.String(), err)
	}

	return nil
}

func LinkExists(name string) (bool, error) {
	_, err := netlink.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to find link %s: %w", name, err)
	}
	return true, nil
}

// ensureLinkLocalAddress converges the IPv6 link-local addresses of link to
// address. Addresses left behind by a previous VTEP are removed, so the source
// used for neighbor discovery stays unique across the nodes of an L2 domain.
func ensureLinkLocalAddress(link netlink.Link, address string) error {
	desired, err := netlink.ParseAddr(address)
	if err != nil {
		return fmt.Errorf("failed to parse link-local address %s: %w", address, err)
	}
	if err := removeAddresses(link, netlink.FAMILY_V6, OnlyLinkLocal(), ExcludeAddress(*desired)); err != nil {
		return fmt.Errorf("failed to converge link-local addresses on %s: %w", link.Attrs().Name, err)
	}
	return AssignIPToInterface(link, address)
}

func sameAddress(a, b netlink.Addr) bool {
	aMask, _ := a.Mask.Size()
	bMask, _ := b.Mask.Size()
	return a.IP.Equal(b.IP) && aMask == bMask
}
