// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
)

func TestKernelSnapshotLookups(t *testing.T) {
	links := []netlink.Link{
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "br-vl-100", Index: 7}},
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "vni100", Index: 9}},
	}
	vlans := map[int32][]*nl.BridgeVlanInfo{
		7: {
			{Vid: 1, Flags: nl.BRIDGE_VLAN_INFO_PVID | nl.BRIDGE_VLAN_INFO_UNTAGGED},
			{Vid: 10, Flags: nl.BRIDGE_VLAN_INFO_RANGE_BEGIN},
			{Vid: 11, Flags: nl.BRIDGE_VLAN_INFO_RANGE_END},
		},
	}

	snapshot := newkernelSnapshot(links, vlans)

	byName, found := snapshot.LinkByName("vni100")
	require.True(t, found)
	require.Equal(t, 9, byName.Attrs().Index)

	byIndex, found := snapshot.LinkByIndex(7)
	require.True(t, found)
	require.Equal(t, "br-vl-100", byIndex.Attrs().Name)

	_, found = snapshot.LinkByName("missing")
	require.False(t, found)
	_, found = snapshot.LinkByIndex(404)
	require.False(t, found)

	require.Equal(t, []vlanMembership{
		{VID: 1, PVID: true, Untagged: true},
		{VID: 10},
		{VID: 11},
	}, snapshot.VLANs(byIndex))
	require.Empty(t, snapshot.VLANs(byName), "a link without memberships has an empty view")
}

func TestKernelSnapshotMutations(t *testing.T) {
	snapshot := newkernelSnapshot(nil, nil)
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "br-vl-200", Index: 11}}

	snapshot.Add(link)
	added, found := snapshot.LinkByName("br-vl-200")
	require.True(t, found)
	require.Same(t, link, added)

	memberships := []vlanMembership{{VID: 1, PVID: true, Untagged: true}}
	snapshot.SetVLANs(link, memberships)
	require.Equal(t, memberships, snapshot.VLANs(link))

	snapshot.ForgetVLANs(link)
	require.Empty(t, snapshot.VLANs(link), "forgetting a link's memberships clears them")

	snapshot.Remove(link)
	_, found = snapshot.LinkByName("br-vl-200")
	require.False(t, found, "a removed link is gone by name")
	_, found = snapshot.LinkByIndex(11)
	require.False(t, found, "a removed link is gone by index")
	require.Empty(t, snapshot.VLANs(link), "a removed link loses its memberships")
	require.Empty(t, snapshot.Links())
}

// snapshotInTestNS returns a snapshot of the network namespace the caller is
// currently in.
func snapshotInTestNS() (*kernelSnapshot, error) {
	ns, err := netns.Get()
	if err != nil {
		return nil, err
	}
	defer func() { _ = ns.Close() }()
	links, err := LinksInNamespace(ns)
	if err != nil {
		return nil, err
	}
	return snapshotWithLinks(ns, links)
}
