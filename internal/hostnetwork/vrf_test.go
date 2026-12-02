// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestFindFreeRoutingTableID(t *testing.T) {
	tests := []struct {
		name  string
		taken map[uint32]struct{}
		want  uint32
	}{
		{
			name:  "empty set",
			taken: map[uint32]struct{}{},
			want:  1,
		},
		{
			name:  "first table taken",
			taken: map[uint32]struct{}{1: {}},
			want:  2,
		},
		{
			name:  "first two tables taken",
			taken: map[uint32]struct{}{1: {}, 2: {}},
			want:  3,
		},
		{
			name:  "sparse set",
			taken: map[uint32]struct{}{1: {}, 4: {}},
			want:  2,
		},
		{
			name:  "does not return a taken table",
			taken: map[uint32]struct{}{5: {}},
			want:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := maps.Clone(tt.taken)
			got, err := findFreeRoutingTableID(tt.taken)
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, before, tt.taken, "finding a table ID must not claim it")
		})
	}
}

func TestClaimFreeRoutingTableID(t *testing.T) {
	taken := map[uint32]struct{}{1: {}}

	first, err := claimFreeRoutingTableID(taken)
	require.NoError(t, err)
	require.Equal(t, uint32(2), first)

	second, err := claimFreeRoutingTableID(taken)
	require.NoError(t, err)
	require.Equal(t, uint32(3), second)

	require.Equal(t, map[uint32]struct{}{1: {}, 2: {}, 3: {}}, taken)
}

func TestTakenRoutingTables(t *testing.T) {
	links := []netlink.Link{
		&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "bench-underlay"}},
		&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "red"}, Table: 5},
		&netlink.Vrf{LinkAttrs: netlink.LinkAttrs{Name: "blue"}, Table: 9},
	}

	require.Equal(t, map[uint32]struct{}{5: {}, 9: {}}, takenRoutingTables(links))
}
