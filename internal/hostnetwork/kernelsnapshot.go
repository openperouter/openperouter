// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"fmt"
	"slices"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
)

// kernelSnapshot is one reconcile's view of the links and bridge VLAN
// memberships of a network namespace. Building it costs one enumeration of each
// table, and every later lookup is a map access, so converging the VNIs and the
// cleanup passes stop paying a netlink round trip per device they check. A link
// recorded or dropped during the pass is reflected in the maps; reads observe
// the pre-write state otherwise.
type kernelSnapshot struct {
	linksByName  map[string]netlink.Link
	linksByIndex map[int]netlink.Link
	vlansByIndex map[int][]vlanMembership
	links        []netlink.Link
}

// newKernelSnapshot returns a snapshot of ns, using links as the listing the
// caller already took so a reconcile does not list them twice. It reads the
// bridge VLAN memberships itself, which no other pass produces. The returned
// snapshot is not refreshed automatically.
func newKernelSnapshot(ns netns.NsHandle, links []netlink.Link) (*kernelSnapshot, error) {
	handle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, fmt.Errorf("opening netlink handle for namespace: %w", err)
	}
	defer handle.Close()
	vlans, err := handle.BridgeVlanList()
	if err != nil {
		return nil, fmt.Errorf("listing bridge VLANs: %w", err)
	}
	snapshot := &kernelSnapshot{
		linksByName:  make(map[string]netlink.Link, len(links)),
		linksByIndex: make(map[int]netlink.Link, len(links)),
		vlansByIndex: make(map[int][]vlanMembership, len(vlans)),
	}
	for _, link := range links {
		snapshot.add(link)
	}
	for index, entries := range vlans {
		snapshot.vlansByIndex[int(index)] = vlanMembershipsForNetlink(entries)
	}
	return snapshot, nil
}

// LinksInNamespace returns the links of ns through one netlink handle, for
// callers that need a listing but not the indexed snapshot.
func LinksInNamespace(ns netns.NsHandle) ([]netlink.Link, error) {
	handle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, fmt.Errorf("opening netlink handle for namespace: %w", err)
	}
	defer handle.Close()
	links, err := handle.LinkList()
	if err != nil {
		return nil, fmt.Errorf("listing links: %w", err)
	}
	return links, nil
}

// VLANs returns the cached bridge VLAN memberships of link.
func (s *kernelSnapshot) VLANs(link netlink.Link) []vlanMembership {
	return s.vlansByIndex[link.Attrs().Index]
}

// refreshVLANs re-reads the VLAN memberships of bridge and its ports from the
// kernel and records them. Clearing the default PVID removes the implicit
// untagged VLAN 1 from the bridge and every port, and a port's memberships
// belong to its master, so a master change drops them too; in both cases the
// cached view taken before the write is stale.
func (s *kernelSnapshot) refreshVLANs(bridge netlink.Link) error {
	vlans, err := netlink.BridgeVlanList()
	if err != nil {
		return fmt.Errorf("listing bridge VLANs: %w", err)
	}
	s.recordVLANs(bridge, vlans)
	for _, link := range s.linksByIndex {
		if link.Attrs().MasterIndex != bridge.Attrs().Index {
			continue
		}
		s.recordVLANs(link, vlans)
	}
	return nil
}

// recordVLANs replaces the cached memberships of link with the ones in vlans.
func (s *kernelSnapshot) recordVLANs(link netlink.Link, vlans map[int32][]*nl.BridgeVlanInfo) {
	s.vlansByIndex[link.Attrs().Index] = vlanMembershipsForNetlink(vlans[int32(link.Attrs().Index)])
}

// add records a link created during the pass.
func (s *kernelSnapshot) add(link netlink.Link) {
	s.linksByName[link.Attrs().Name] = link
	s.linksByIndex[link.Attrs().Index] = link
	s.links = append(s.links, link)
}

// replace records the current state of a link already in the snapshot, for
// when the kernel rewrote it during the pass (a master change drops a port's
// VLAN memberships along with its old master's context).
func (s *kernelSnapshot) replace(link netlink.Link) {
	index := link.Attrs().Index
	if old, found := s.linksByIndex[index]; found && old.Attrs().Name != link.Attrs().Name {
		delete(s.linksByName, old.Attrs().Name)
	}
	s.linksByIndex[index] = link
	s.linksByName[link.Attrs().Name] = link
	for i, existing := range s.links {
		if existing.Attrs().Index == index {
			s.links[i] = link
			return
		}
	}
	s.links = append(s.links, link)
}

// remove drops a link deleted during the pass.
func (s *kernelSnapshot) remove(link netlink.Link) {
	delete(s.linksByName, link.Attrs().Name)
	delete(s.linksByIndex, link.Attrs().Index)
	s.links = slices.DeleteFunc(s.links, func(l netlink.Link) bool {
		return l.Attrs().Index == link.Attrs().Index
	})
	delete(s.vlansByIndex, link.Attrs().Index)
}
