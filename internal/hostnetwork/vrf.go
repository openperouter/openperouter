// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/openperouter/openperouter/internal/sysctl"
	"github.com/vishvananda/netlink"
)

const (
	srv6VRF = "srv6VRF"
)

// lookupVRF finds an existing VRF by name and returns an error if it
// does not exist or is not a VRF.
func lookupVRF(name string) (*netlink.Vrf, error) {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return nil, fmt.Errorf("could not find vrf %s: %w", name, err)
	}
	vrf, ok := link.(*netlink.Vrf)
	if !ok {
		return nil, fmt.Errorf("link %s exists but is not a VRF", name)
	}
	return vrf, nil
}

// setupVRF creates a new VRF and sets it up. takenTables holds the routing
// tables already in use and is updated when a VRF is created.
func setupVRF(name string, takenTables map[uint32]struct{}, opts ...string) error {
	vrf, err := createVRF(name, takenTables)
	if err != nil {
		return err
	}

	if slices.Contains(opts, srv6VRF) {
		// VRF strict mode is needed when using SRV6 and we need to do this as close
		// to VRF creation as possible to minimize the risk of rejected "B>r"
		// routes in BGP. Likewise, we must disable the RPFilter for SRv6 setups.
		if err := sysctl.Ensure(sysctl.EnableVRFStrictMode()); err != nil {
			return fmt.Errorf("failed to ensure VRF strict mode after adding VRF %s: %w", name, err)
		}
		if err := sysctl.Ensure(sysctl.DisableRPFilter(vrf.Name)); err != nil {
			return fmt.Errorf("failed to disable rp_filter after adding VRF %s: %w", name, err)
		}
	}

	err = linkSetUp(vrf)
	if err != nil {
		return fmt.Errorf("could not set link up for VRF %s: %v", name, err)
	}

	return nil
}

func createVRF(name string, takenTables map[uint32]struct{}) (*netlink.Vrf, error) {
	link, err := netlink.LinkByName(name)

	// does not exist. Let's create.
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return addVRF(name, takenTables)
	}
	if err != nil {
		return nil, fmt.Errorf("could not get link by name %s: %v", name, err)
	}

	// exists
	vrf, ok := link.(*netlink.Vrf)
	if ok {
		return vrf, nil
	}

	// exists but not of the right type, let's remove and recreate.
	err = netlink.LinkDel(link)
	if err != nil {
		return nil, fmt.Errorf("failed to delete link %v: %w", link, err)
	}
	return addVRF(name, takenTables)
}

// addVRF creates a VRF with the first free routing table ID.
func addVRF(name string, takenTables map[uint32]struct{}) (*netlink.Vrf, error) {
	tableID, err := claimFreeRoutingTableID(takenTables)
	if err != nil {
		return nil, err
	}

	toCreate := &netlink.Vrf{
		LinkAttrs: netlink.LinkAttrs{Name: name},
		Table:     tableID,
	}
	if err := netlink.LinkAdd(toCreate); err != nil {
		return nil, fmt.Errorf("could not add VRF %s: %v", name, err)
	}
	return toCreate, nil
}

// findFreeRoutingTableID returns the first routing table ID not present in
// takenTables. It does not claim the ID.
func findFreeRoutingTableID(takenTables map[uint32]struct{}) (uint32, error) {
	for res := uint32(1); res < math.MaxUint32; res++ {
		if _, ok := takenTables[res]; !ok {
			return res, nil
		}
	}
	return 0, fmt.Errorf("findFreeRoutingTableID: Failed to find an available routing id")
}

// claimFreeRoutingTableID returns the first free routing table ID and records
// it in takenTables, so a later VRF in the same reconcile cannot reuse it.
func claimFreeRoutingTableID(takenTables map[uint32]struct{}) (uint32, error) {
	tableID, err := findFreeRoutingTableID(takenTables)
	if err != nil {
		return 0, err
	}
	takenTables[tableID] = struct{}{}
	return tableID, nil
}

// takenRoutingTables returns the routing table IDs of the VRFs in links.
func takenRoutingTables(links []netlink.Link) map[uint32]struct{} {
	taken := make(map[uint32]struct{})
	for _, link := range links {
		if vrf, ok := link.(*netlink.Vrf); ok {
			taken[vrf.Table] = struct{}{}
		}
	}
	return taken
}
