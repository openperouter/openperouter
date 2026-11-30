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

	byName, found := snapshot.linksByName["vni100"]
	require.True(t, found)
	require.Equal(t, 9, byName.Attrs().Index)

	byIndex, found := snapshot.linksByIndex[7]
	require.True(t, found)
	require.Equal(t, "br-vl-100", byIndex.Attrs().Name)

	_, found = snapshot.linksByName["missing"]
	require.False(t, found)
	_, found = snapshot.linksByIndex[404]
	require.False(t, found)

	require.Equal(t, []vlanMembership{
		{VID: 1, PVID: true, Untagged: true},
		{VID: 10},
		{VID: 11},
	}, snapshot.vlansByIndex[byIndex.Attrs().Index])
	require.Empty(t, snapshot.vlansByIndex[byName.Attrs().Index],
		"a link without memberships has an empty view")
}

func TestKernelSnapshotMutations(t *testing.T) {
	snapshot := newkernelSnapshot(nil, nil)
	link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "br-vl-200", Index: 11}}

	snapshot.add(link)
	added, found := snapshot.linksByName["br-vl-200"]
	require.True(t, found)
	require.Same(t, link, added)
	require.Equal(t, []netlink.Link{link}, snapshot.links)

	memberships := []vlanMembership{{VID: 1, PVID: true, Untagged: true}}
	snapshot.vlansByIndex[link.Attrs().Index] = memberships
	require.Equal(t, memberships, snapshot.vlansByIndex[link.Attrs().Index])

	delete(snapshot.vlansByIndex, link.Attrs().Index)
	require.Empty(t, snapshot.vlansByIndex[link.Attrs().Index], "forgetting a link's memberships clears them")

	snapshot.remove(link)
	_, found = snapshot.linksByName["br-vl-200"]
	require.False(t, found, "a removed link is gone by name")
	_, found = snapshot.linksByIndex[11]
	require.False(t, found, "a removed link is gone by index")
	require.Empty(t, snapshot.vlansByIndex[link.Attrs().Index], "a removed link loses its memberships")
	require.Empty(t, snapshot.links)
}

// snapshotInTestNS returns a snapshot of the network namespace the caller is
// currently in.
func snapshotInTestNS() (*kernelSnapshot, error) {
	ns, err := netns.Get()
	if err != nil {
		return nil, err
	}
	defer func() { _ = ns.Close() }()
	return snapshotNamespace(ns)
}
