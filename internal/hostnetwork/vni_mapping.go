// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"fmt"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// vniMappingState is one VXLAN device's tunnel-mapping and VNI-filter view for
// a reconcile pass. It is read once and then updated in place, so converging a
// shared trunk with many tags does not re-read or rebuild the whole table for
// every tag.
type vniMappingState struct {
	index         int
	mappings      map[uint16]uint32
	refCounts     map[uint32]int
	filterEntries map[uint32]struct{}
}

// newVNIMappingState reads index's tunnel mappings and VNI filter table and
// converges the filter table to the mappings, dropping leftovers from an
// interrupted remap and restoring entries a mapping lost.
func newVNIMappingState(index int) (*vniMappingState, error) {
	mappings, err := vxlanTunnelMappings(index)
	if err != nil {
		return nil, err
	}
	state := &vniMappingState{
		index:         index,
		mappings:      make(map[uint16]uint32, len(mappings)),
		refCounts:     map[uint32]int{},
		filterEntries: map[uint32]struct{}{},
	}
	for _, mapping := range mappings {
		state.mappings[mapping.Vid] = mapping.TunId
		state.refCounts[mapping.TunId]++
	}

	entries, err := vniFilterEntries(index)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		for vni := entry.Start; vni <= entry.End; vni++ {
			state.filterEntries[vni] = struct{}{}
		}
	}

	desiredVNIs := make(map[uint32]struct{}, len(state.refCounts))
	for vni := range state.refCounts {
		desiredVNIs[vni] = struct{}{}
	}
	if err := state.convergeFilters(desiredVNIs); err != nil {
		return nil, err
	}
	return state, nil
}

// converge makes vid map to vni, updating the tunnel mappings and VNI filter
// table incrementally.
func (s *vniMappingState) converge(vxlan netlink.Link, vid uint16, vni uint32) error {
	current, mapped := s.mappings[vid]
	if mapped && current == vni {
		return nil
	}
	if mapped {
		if err := s.remove(vxlan, vid); err != nil {
			return err
		}
	}
	if err := netlink.BridgeVlanAddTunnelInfo(vxlan, vid, vni, false, false); err != nil {
		return fmt.Errorf("mapping VLAN %d to VNI %d on %s: %w", vid, vni, vxlan.Attrs().Name, err)
	}
	s.mappings[vid] = vni
	return s.acquire(vni)
}

// remove drops vid's tunnel mapping and releases its VNI from the filter table
// when no other mapping uses it.
func (s *vniMappingState) remove(vxlan netlink.Link, vid uint16) error {
	vni, mapped := s.mappings[vid]
	if !mapped {
		return nil
	}
	if err := netlink.BridgeVlanDelTunnelInfo(vxlan, vid, vni, false, false); err != nil {
		return fmt.Errorf("removing stale VLAN %d tunnel mapping from %s: %w", vid, vxlan.Attrs().Name, err)
	}
	delete(s.mappings, vid)
	return s.release(vni)
}

// convergeFilters makes the VNI filter table match desired without touching
// the tunnel mappings.
func (s *vniMappingState) convergeFilters(desired map[uint32]struct{}) error {
	for vni := range s.filterEntries {
		if _, keep := desired[vni]; keep {
			continue
		}
		if err := applyVniFilter(unix.RTM_DELTUNNEL, s.index, vni); err != nil {
			return fmt.Errorf("removing stale VNI %d from VXLAN %d VNI filters: %w", vni, s.index, err)
		}
		delete(s.filterEntries, vni)
	}
	for vni := range desired {
		if _, present := s.filterEntries[vni]; present {
			continue
		}
		if err := applyVniFilter(unix.RTM_NEWTUNNEL, s.index, vni); err != nil {
			return fmt.Errorf("adding VNI %d to VXLAN %d VNI filters: %w", vni, s.index, err)
		}
		s.filterEntries[vni] = struct{}{}
	}
	return nil
}

func (s *vniMappingState) acquire(vni uint32) error {
	s.refCounts[vni]++
	if s.refCounts[vni] != 1 {
		return nil
	}
	if _, present := s.filterEntries[vni]; present {
		return nil
	}
	if err := applyVniFilter(unix.RTM_NEWTUNNEL, s.index, vni); err != nil {
		return fmt.Errorf("adding VNI %d to VXLAN %d VNI filters: %w", vni, s.index, err)
	}
	s.filterEntries[vni] = struct{}{}
	return nil
}

func (s *vniMappingState) release(vni uint32) error {
	s.refCounts[vni]--
	if s.refCounts[vni] > 0 {
		return nil
	}
	delete(s.refCounts, vni)
	if _, present := s.filterEntries[vni]; !present {
		return nil
	}
	if err := applyVniFilter(unix.RTM_DELTUNNEL, s.index, vni); err != nil {
		return fmt.Errorf("removing stale VNI %d from VXLAN %d VNI filters: %w", vni, s.index, err)
	}
	delete(s.filterEntries, vni)
	return nil
}
