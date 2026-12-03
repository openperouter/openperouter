// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSwitchingBridgeName(t *testing.T) {
	require.Equal(t, "br-vl-100", switchingBridgeName(100))
}

func TestVniFromSwitchingBridgeName(t *testing.T) {
	vni, err := vniFromSwitchingBridgeName("br-vl-100")
	require.NoError(t, err)
	require.Equal(t, int32(100), vni)

	_, err = vniFromSwitchingBridgeName("br-pe-100")
	require.True(t, errors.As(err, &NotRouterInterfaceError{}))

	_, err = vniFromSwitchingBridgeName("br-vl-notanumber")
	require.ErrorContains(t, err, "failed to get vni")
}

func TestPortMemberships(t *testing.T) {
	require.Equal(t, []vlanMembership{{VID: 1, PVID: true, Untagged: true}}, newAccessPort(1))
	require.Equal(t, []vlanMembership{{VID: 100}, {VID: 200}}, newTrunk([]uint16{100, 200}))
	require.Empty(t, newTrunk(nil))
}

func TestResolveVlanMembershipOptions(t *testing.T) {
	require.False(t, resolveVlanMembershipOptions().bridgeInterface)
	require.True(t, resolveVlanMembershipOptions(withBridgeInterface()).bridgeInterface)
}
