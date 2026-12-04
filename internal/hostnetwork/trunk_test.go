// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
)

func TestTrunkID(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		trunkName string
	}{
		{name: "simple", namespace: "default", trunkName: "workloads"},
		{name: "namespaced", namespace: "tenant-a", trunkName: "workloads"},
		{name: "maximum length name", namespace: "default", trunkName: strings.Repeat("a", 253)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id := TrunkID(tt.namespace, tt.trunkName)
			require.Len(t, id, trunkIDLength)
			require.Equal(t, id, TrunkID(tt.namespace, tt.trunkName), "the identifier must be stable")

			names := TrunkDeviceNamesFor(tt.namespace, tt.trunkName)
			for _, deviceName := range []string{names.HostSide, names.NamespaceSide, names.Bridge, names.VXLan} {
				require.LessOrEqual(t, len(deviceName), 15, "device name %q exceeds IFNAMSIZ", deviceName)
			}
		})
	}
}

func TestTrunkIDIsNamespaced(t *testing.T) {
	first := TrunkID("tenant-a", "workloads")
	second := TrunkID("tenant-b", "workloads")
	require.NotEqual(t, first, second,
		"two trunks named workloads in different namespaces must not share devices")

	require.NotEqual(t, TrunkID("default", "one"), TrunkID("default", "two"))
}

func TestTrunkNameParsers(t *testing.T) {
	names := TrunkDeviceNamesFor("tenant-a", "workloads")
	id := TrunkID("tenant-a", "workloads")

	tests := []struct {
		name   string
		prefix string
		device string
	}{
		{name: "host side", prefix: trunkHostPrefix, device: names.HostSide},
		{name: "router side", prefix: trunkPEPrefix, device: names.NamespaceSide},
		{name: "bridge", prefix: trunkBridgePrefix, device: names.Bridge},
		{name: "vxlan", prefix: trunkVXLanPrefix, device: names.VXLan},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parse := func(name string) (string, error) { return trunkIDFromName(name, tt.prefix) }

			got, err := parse(tt.device)
			require.NoError(t, err)
			require.Equal(t, id, got)

			_, err = parse("vni100")
			var notRouter NotRouterInterfaceError
			require.True(t, errors.As(err, &notRouter), "expected NotRouterInterfaceError, got %v", err)

			_, err = parse(strings.TrimSuffix(tt.device, "b") + "bb")
			require.Error(t, err)
		})
	}
}

func TestVniParsersIgnoreTrunkDevices(t *testing.T) {
	names := TrunkDeviceNamesFor("tenant-a", "workloads")

	tests := []struct {
		name  string
		parse func(string) (int32, error)
	}{
		{name: "bridge", parse: vniFromBridgeName},
		{name: "vxlan", parse: vniFromVXLanName},
		{name: "switching bridge", parse: vniFromSwitchingBridgeName},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, device := range []string{names.Bridge, names.VXLan} {
				_, err := tt.parse(device)
				var notRouter NotRouterInterfaceError
				require.True(t, errors.As(err, &notRouter),
					"vni parsers must ignore trunk device %q, got %v", device, err)
			}
		})
	}
}

func TestVnisToReclaim(t *testing.T) {
	const (
		standalone = "vni10200"
		trunked    = "vxt-abcd1234"
	)

	tests := []struct {
		name    string
		entries []vniFilterRange
		device  string
		owner   map[uint32]string
		want    []uint32
	}{
		{
			name:    "a merged range reclaims only the VNIs another device owns",
			entries: []vniFilterRange{{Start: 100, End: 102}},
			device:  standalone,
			owner: map[uint32]string{
				100: standalone, // owned by this device
				101: trunked,
				102: trunked,
			},
			want: []uint32{101, 102},
		},
		{
			name:    "a whole merged range reclaims value by value",
			entries: []vniFilterRange{{Start: 100, End: 102}},
			device:  standalone,
			owner: map[uint32]string{
				100: trunked,
				101: trunked,
				102: trunked,
			},
			want: []uint32{100, 101, 102},
		},
		{
			name:    "the rightful owner reclaims nothing",
			entries: []vniFilterRange{{Start: 100, End: 102}},
			device:  trunked,
			owner: map[uint32]string{
				100: trunked,
				101: trunked,
				102: trunked,
			},
			want: nil,
		},
		{
			name:    "unconfigured VNIs are left alone",
			entries: []vniFilterRange{{Start: 100, End: 102}},
			device:  standalone,
			owner: map[uint32]string{
				101: trunked,
			},
			want: []uint32{101},
		},
		{
			name:    "the range ends are honored, not just the start",
			entries: []vniFilterRange{{Start: 100, End: 100}, {Start: 200, End: 202}},
			device:  standalone,
			owner: map[uint32]string{
				100: standalone,
				200: trunked,
				201: standalone,
				202: trunked,
			},
			want: []uint32{200, 202},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := vnisToReclaim(tt.entries, tt.device, tt.owner)
			require.Equal(t, tt.want, got)
		})
	}
}
func TestTrunkBridgeIndices(t *testing.T) {
	id := TrunkID("tenant-a", "workloads")
	trunkBridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Index: 300, Name: "br-t-" + id}}
	switchingBridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Index: 301, Name: "br-vl-100"}}
	shortID := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Index: 302, Name: "br-t-abc"}}

	// The pre-setup listing taken before trunk setup does not contain the
	// trunk bridge, so trunk-parented endpoints cannot be recognized as such;
	// the namespace-side cleanup must therefore re-list instead of trusting
	// this snapshot.
	stale := []netlink.Link{switchingBridge}
	require.Nil(t, trunkBridgeIndices(stale))

	// The post-setup listing contains the trunk bridge.
	fresh := []netlink.Link{switchingBridge, trunkBridge, shortID}
	indices := trunkBridgeIndices(fresh)
	require.Contains(t, indices, 300)
	require.Len(t, indices, 1)
}

func TestOvsEnslavedTrunkLegs(t *testing.T) {
	names := TrunkDeviceNamesFor("tenant-a", "workloads")
	id := TrunkID("tenant-a", "workloads")

	leg := func(index, masterIndex int) *netlink.Veth {
		return &netlink.Veth{LinkAttrs: netlink.LinkAttrs{
			Index:       index,
			Name:        names.HostSide,
			MasterIndex: masterIndex,
		}}
	}
	ovsSystem := &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Index: 200, Name: "ovs-system"}, LinkType: "openvswitch"}
	linuxBridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Index: 201, Name: "br-trunk"}}

	tests := []struct {
		name       string
		hostLinks  []netlink.Link
		candidates map[string]struct{}
		wantOvs    []string
	}{
		{
			name:       "leg attached to ovs-system needs an OVS detach",
			hostLinks:  []netlink.Link{leg(100, 200), ovsSystem},
			candidates: map[string]struct{}{id: {}},
			wantOvs:    []string{id},
		},
		{
			name:       "leg attached to a Linux bridge does not need OVS",
			hostLinks:  []netlink.Link{leg(100, 201), linuxBridge},
			candidates: map[string]struct{}{id: {}},
			wantOvs:    nil,
		},
		{
			name:       "leg attached to nothing does not need OVS",
			hostLinks:  []netlink.Link{leg(100, 0)},
			candidates: map[string]struct{}{id: {}},
			wantOvs:    nil,
		},
		{
			name:       "leg whose master is missing is kept for the OVS retry",
			hostLinks:  []netlink.Link{leg(100, 299)},
			candidates: map[string]struct{}{id: {}},
			wantOvs:    []string{id},
		},
		{
			name:       "legs that are not in the candidate set are ignored",
			hostLinks:  []netlink.Link{leg(100, 200), ovsSystem},
			candidates: map[string]struct{}{},
			wantOvs:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ovsEnslavedTrunkLegs(tt.hostLinks, tt.candidates)
			require.Equal(t, len(tt.wantOvs), len(got))
			for _, id := range tt.wantOvs {
				require.Contains(t, got, id)
			}
		})
	}
}

func TestMasterlessTrunkLegs(t *testing.T) {
	names := TrunkDeviceNamesFor("tenant-a", "workloads")
	id := TrunkID("tenant-a", "workloads")

	leg := func(index, masterIndex int) *netlink.Veth {
		return &netlink.Veth{LinkAttrs: netlink.LinkAttrs{
			Index:       index,
			Name:        names.HostSide,
			MasterIndex: masterIndex,
		}}
	}
	ovsSystem := &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Index: 200, Name: "ovs-system"}, LinkType: "openvswitch"}

	tests := []struct {
		name       string
		hostLinks  []netlink.Link
		candidates map[string]struct{}
		want       []string
	}{
		{
			name:       "unmastered leg is swept best-effort",
			hostLinks:  []netlink.Link{leg(100, 0)},
			candidates: map[string]struct{}{id: {}},
			want:       []string{id},
		},
		{
			name:       "OVS-enslaved leg is handled by the strict detach path",
			hostLinks:  []netlink.Link{leg(100, 200), ovsSystem},
			candidates: map[string]struct{}{id: {}},
			want:       nil,
		},
		{
			name:       "legs that are not in the candidate set are ignored",
			hostLinks:  []netlink.Link{leg(100, 0)},
			candidates: map[string]struct{}{},
			want:       nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := masterlessTrunkLegs(tt.hostLinks, tt.candidates)
			require.Equal(t, len(tt.want), len(got))
			for _, id := range tt.want {
				require.Contains(t, got, id)
			}
		})
	}
}
