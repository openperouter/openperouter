// SPDX-License-Identifier:Apache-2.0

package hostnetwork

// This file describes the VLAN-aware device model shared by every VNI.
//
// Each L2VNI and L3VNI is backed by four devices:
//
//   - br-vl-<vni>, a private VLAN-filtering bridge with no default PVID. It
//     switches the VNI's ports and carries no addresses or VRF membership.
//   - vni<vni>, an external (collect-metadata) VXLAN device enslaved to that
//     bridge, with VNI filtering enabled and the internal VLAN mapped to the
//     VNI, so several VNIs can share one UDP port.
//   - br-pe-<vni>, a VLAN subinterface parented on the bridge. It keeps the
//     name downstream code knows and is the SVI zebra discovers; it carries the
//     gateway addresses, anycast MAC and VRF membership.
//   - the router-side veth, an untagged access port on the internal VLAN.
//
// VLAN memberships are converged by value: a vlanMembership carries the VID
// and its pvid/untagged flags, so a port can be compared against the desired
// membership without re-reading the kernel.

import (
	"net"

	"github.com/vishvananda/netlink"
)

const (
	// internalVLANID is the private VLAN that carries an L2VNI or L3VNI on its
	// dedicated switching bridge. It never leaves the node.
	internalVLANID uint16 = 1

	switchingBridgePrefix = "br-vl-"
)

// vlanMembership is the VLAN state of one bridge port, either as desired or as
// observed in the kernel. Trunk ports only ever desire tagged memberships;
// access ports set PVID and Untagged.
type vlanMembership struct {
	VID      uint16
	PVID     bool
	Untagged bool
}

// svdParams describes an external vnifilter VXLAN device servicing one bridge.
type svdParams struct {
	Name            string
	Bridge          *netlink.Bridge
	VTEPIP          string
	Port            int32
	VtepDeviceIndex int
	HardwareAddr    net.HardwareAddr
}
