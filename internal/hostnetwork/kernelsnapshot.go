// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"fmt"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
)

// kernelSnapshot is one reconcile's view of the links and bridge VLAN
// memberships of a network namespace. Building it costs one enumeration of each
// table, and every later lookup is a map access, so converging the VNIs and the
// cleanup passes stop paying a netlink round trip per device they check.
type kernelSnapshot struct {
	linksByName  map[string]netlink.Link
	linksByIndex map[int]netlink.Link
	vlansByIndex map[int][]vlanMembership
}

// newkernelSnapshot indexes links by name and index and expands the bridge VLAN
// memberships by link index.
func newkernelSnapshot(links []netlink.Link, vlans map[int32][]*nl.BridgeVlanInfo) *kernelSnapshot {
	snapshot := &kernelSnapshot{
		linksByName:  make(map[string]netlink.Link, len(links)),
		linksByIndex: make(map[int]netlink.Link, len(links)),
		vlansByIndex: make(map[int][]vlanMembership, len(vlans)),
	}
	for _, link := range links {
		snapshot.Add(link)
	}
	for index, entries := range vlans {
		snapshot.vlansByIndex[int(index)] = expandVlanMemberships(entries)
	}
	return snapshot
}

// snapshotWithLinks returns the snapshot of ns, using links as the listing the
// caller already took so a reconcile does not list them twice. It still reads
// the bridge VLAN memberships, which no other pass produces. The returned
// snapshot is not refreshed automatically.
func snapshotWithLinks(ns netns.NsHandle, links []netlink.Link) (*kernelSnapshot, error) {
	handle, err := netlink.NewHandleAt(ns)
	if err != nil {
		return nil, fmt.Errorf("opening netlink handle for namespace: %w", err)
	}
	defer handle.Close()
	vlans, err := handle.BridgeVlanList()
	if err != nil {
		return nil, fmt.Errorf("listing bridge VLANs: %w", err)
	}
	return newkernelSnapshot(links, vlans), nil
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

// LinkByName returns the link with name as observed when the snapshot was
// built.
func (s *kernelSnapshot) LinkByName(name string) (netlink.Link, bool) {
	link, ok := s.linksByName[name]
	return link, ok
}

// LinkByIndex returns the link with index as observed when the snapshot was
// built.
func (s *kernelSnapshot) LinkByIndex(index int) (netlink.Link, bool) {
	link, ok := s.linksByIndex[index]
	return link, ok
}

// Links returns every link in the snapshot.
func (s *kernelSnapshot) Links() []netlink.Link {
	links := make([]netlink.Link, 0, len(s.linksByIndex))
	for _, link := range s.linksByIndex {
		links = append(links, link)
	}
	return links
}

// VLANs returns the bridge VLAN memberships of link.
func (s *kernelSnapshot) VLANs(link netlink.Link) []vlanMembership {
	return s.vlansByIndex[link.Attrs().Index]
}

// SetVLANs records the memberships a convergence step wrote for link, so later
// steps in the same pass observe the update instead of the pre-write state.
func (s *kernelSnapshot) SetVLANs(link netlink.Link, memberships []vlanMembership) {
	s.vlansByIndex[link.Attrs().Index] = memberships
}

// ForgetVLANs drops the memberships cached for link. A bridge port's
// memberships belong to its current master, so a master change invalidates them
// and the next convergence must re-apply the desired set.
func (s *kernelSnapshot) ForgetVLANs(link netlink.Link) {
	delete(s.vlansByIndex, link.Attrs().Index)
}

// refreshVLANs re-reads the VLAN memberships of bridge and its ports from the
// kernel and records them. Clearing the default PVID removes the implicit
// untagged VLAN 1 from the bridge and every port while keeping explicitly
// configured memberships, so the cached view taken before the write is stale.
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
	s.vlansByIndex[link.Attrs().Index] = expandVlanMemberships(vlans[int32(link.Attrs().Index)])
}

// Add records a link created during the pass.
func (s *kernelSnapshot) Add(link netlink.Link) {
	s.linksByName[link.Attrs().Name] = link
	s.linksByIndex[link.Attrs().Index] = link
}

// Remove drops a link deleted during the pass.
func (s *kernelSnapshot) Remove(link netlink.Link) {
	delete(s.linksByName, link.Attrs().Name)
	delete(s.linksByIndex, link.Attrs().Index)
	delete(s.vlansByIndex, link.Attrs().Index)
}
