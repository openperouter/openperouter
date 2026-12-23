// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/internal/hostnetwork/bridgefdb"
	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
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
	require.Equal(t, []vlanMembership{{VID: 1, PVID: true, Untagged: true}}, newAccessPort())
	require.Equal(t, []vlanMembership{{VID: 100}, {VID: 200}}, newTrunk([]uint16{100, 200}))
	require.Empty(t, newTrunk(nil))
}
func TestExpandVlanMemberships(t *testing.T) {
	entries := []*nl.BridgeVlanInfo{
		{Vid: 100},
		{Vid: 200, Flags: nl.BRIDGE_VLAN_INFO_RANGE_BEGIN},
		{Vid: 202, Flags: nl.BRIDGE_VLAN_INFO_RANGE_END | nl.BRIDGE_VLAN_INFO_PVID | nl.BRIDGE_VLAN_INFO_UNTAGGED},
	}

	require.Equal(t, []vlanMembership{
		{VID: 100},
		{VID: 200, PVID: true, Untagged: true},
		{VID: 201, PVID: true, Untagged: true},
		{VID: 202, PVID: true, Untagged: true},
	}, vlanMembershipsForNetlink(entries))
}

func TestMatchesVLANEndpoint(t *testing.T) {
	endpoint := &netlink.Vlan{
		LinkAttrs: netlink.LinkAttrs{Name: "br-pe-100", ParentIndex: 5},
		VlanId:    1,
	}

	require.True(t, matchesVLANEndpoint(endpoint, 5, 1))
	require.False(t, matchesVLANEndpoint(endpoint, 6, 1), "another parent is a different endpoint")
	require.False(t, matchesVLANEndpoint(endpoint, 5, 2), "another VLAN is a different endpoint")
	require.False(t, matchesVLANEndpoint(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "br-pe-100"}}, 5, 1),
		"a bridge is not a VLAN endpoint")
}

var _ = Describe("VLAN-aware primitives", func() {
	const nsName = "vlantestns"
	var ns netns.NsHandle

	BeforeEach(func() {
		cleanTest(nsName)
		ns = createTestNS(nsName)
		DeferCleanup(func() {
			Expect(ns.Close()).To(Succeed())
		})
	})
	AfterEach(func() {
		cleanTest(nsName)
	})

	// portForVLANs creates the private switching bridge and a veth port
	// enslaved to it, returning both.
	portForVLANs := func() (*netlink.Bridge, netlink.Link) {
		var bridge *netlink.Bridge
		var port netlink.Link
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			b, err := ensureSwitchingBridge(snapshot, "vltestbr")
			if err != nil {
				return err
			}
			bridge = b
			veth := &netlink.Veth{
				LinkAttrs: netlink.LinkAttrs{Name: "vltestA"},
				PeerName:  "vltestB",
			}
			if err := netlink.LinkAdd(veth); err != nil {
				return err
			}
			p, err := netlink.LinkByName("vltestA")
			if err != nil {
				return err
			}
			port = p
			err = linkSetMaster(port, bridge)
			return err
		})).To(Succeed())
		return bridge, port
	}

	memberships := func(link netlink.Link) []vlanMembership {
		var got []vlanMembership
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			got = snapshot.vlansByIndex[link.Attrs().Index]
			return nil
		})).To(Succeed())
		return got
	}

	// ensurePortVlansInTestNS converges link against the test namespace's
	// current state. It must run in the test namespace.
	ensurePortVlansInTestNS := func(link netlink.Link, desired []vlanMembership,
		bridgeInterface bool) error {
		snapshot, err := snapshotInTestNS()
		if err != nil {
			return err
		}
		return snapshot.ensurePortVlans(link, desired, bridgeInterface)
	}

	It("converges a trunk port to the exact tag set", func() {
		_, port := portForVLANs()
		Expect(netnamespace.In(ns, func() error {
			// A bridge created before the default PVID was disabled leaves an
			// implicit vid 1 pvid untagged entry that must not survive.
			if err := netlink.BridgeVlanAdd(port, 1, true, true, false, false); err != nil {
				return err
			}
			return ensurePortVlansInTestNS(port, newTrunk([]uint16{100, 200}), false /* bridgeInterface */)
		})).To(Succeed())

		Expect(memberships(port)).To(ConsistOf(
			vlanMembership{VID: 100},
			vlanMembership{VID: 200},
		))
	})

	It("converges an access port and removes a stray tagged member", func() {
		_, port := portForVLANs()
		Expect(netnamespace.In(ns, func() error {
			if err := netlink.BridgeVlanAdd(port, 50, false, false, false, false); err != nil {
				return err
			}
			return ensurePortVlansInTestNS(port, newAccessPort(), false /* bridgeInterface */)
		})).To(Succeed())

		Expect(memberships(port)).To(ConsistOf(
			vlanMembership{VID: 1, PVID: true, Untagged: true},
		))
	})

	It("removes several stray tagged members in one pass", func() {
		_, port := portForVLANs()
		Expect(netnamespace.In(ns, func() error {
			// Deletions compact the port's VLAN table while it is being
			// iterated; every stray VID must still be removed.
			for _, vid := range []uint16{50, 60, 70} {
				if err := netlink.BridgeVlanAdd(port, vid, false, false, false, false); err != nil {
					return err
				}
			}
			return ensurePortVlansInTestNS(port, newAccessPort(), false /* bridgeInterface */)
		})).To(Succeed())

		Expect(memberships(port)).To(ConsistOf(
			vlanMembership{VID: 1, PVID: true, Untagged: true},
		))
	})

	It("converges the bridge self entry and removes a pre-seeded pvid", func() {
		bridge, _ := portForVLANs()
		Expect(netnamespace.In(ns, func() error {
			if err := netlink.BridgeVlanAdd(bridge, 1, true, true, true, false); err != nil {
				return err
			}
			return ensurePortVlansInTestNS(bridge, newTrunk([]uint16{100}), true /* bridgeInterface */)
		})).To(Succeed())

		Expect(memberships(bridge)).To(ConsistOf(vlanMembership{VID: 100}))
	})

	It("reads each link's VLAN table", func() {
		bridge, port := portForVLANs()
		Expect(netnamespace.In(ns, func() error {
			// vlanMembership{VID: 100}
			if err := netlink.BridgeVlanAdd(port, 100, false, false, false, false); err != nil {
				return err
			}
			// vlanMembership{VID: 200, PVID: true, Untagged: true}
			if err := netlink.BridgeVlanAdd(port, 200, true, true, false, false); err != nil {
				return err
			}
			// vlanMembership{VID: 300} bridge port
			return netlink.BridgeVlanAdd(bridge, 300, false, false, true, false)
		})).To(Succeed())

		wantPort := []vlanMembership{
			{VID: 100},
			{VID: 200, PVID: true, Untagged: true},
		}
		wantBridge := []vlanMembership{{VID: 300}}

		Expect(memberships(port)).To(ConsistOf(wantPort))
		Expect(memberships(bridge)).To(ConsistOf(wantBridge))
	})

	It("refreshes cached VLANs after clearing the default PVID", func() {
		var bridge *netlink.Bridge
		var port netlink.Link
		var snapshot *kernelSnapshot
		Expect(netnamespace.In(ns, func() error {
			toCreate := &netlink.Bridge{
				LinkAttrs:       netlink.LinkAttrs{Name: "vltestbr"},
				VlanFiltering:   new(true),
				VlanDefaultPVID: new(uint16(1)),
			}
			if err := netlink.LinkAdd(toCreate); err != nil {
				return err
			}
			current, err := netlink.LinkByName("vltestbr")
			if err != nil {
				return err
			}
			bridge = current.(*netlink.Bridge)

			veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: "vltestA"}, PeerName: "vltestB"}
			if err := netlink.LinkAdd(veth); err != nil {
				return err
			}
			port, err = netlink.LinkByName("vltestA")
			if err != nil {
				return err
			}
			if err := linkSetMaster(port, bridge); err != nil {
				return err
			}
			if err := netlink.BridgeVlanAdd(port, 100, false, false, false, false); err != nil {
				return err
			}

			snapshot, err = snapshotInTestNS()
			if err != nil {
				return err
			}
			Expect(snapshot.vlansByIndex[bridge.Attrs().Index]).To(ConsistOf(vlanMembership{VID: 1, PVID: true, Untagged: true}))
			Expect(snapshot.vlansByIndex[port.Attrs().Index]).To(ConsistOf(
				vlanMembership{VID: 1, PVID: true, Untagged: true},
				vlanMembership{VID: 100}))

			refreshed, err := ensureSwitchingBridge(snapshot, "vltestbr")
			if err != nil {
				return err
			}
			bridge = refreshed
			return nil
		})).To(Succeed())

		Expect(snapshot.vlansByIndex[bridge.Attrs().Index]).To(BeEmpty(), "the implicit VLAN 1 is gone")
		Expect(snapshot.vlansByIndex[port.Attrs().Index]).To(ConsistOf(vlanMembership{VID: 100}),
			"tagged VLANs survive the refresh")

		Expect(netnamespace.In(ns, func() error {
			return snapshot.ensurePortVlans(port, newAccessPort(), false /* bridgeInterface */)
		})).To(Succeed())
		Expect(memberships(port)).To(ConsistOf(
			vlanMembership{VID: internalVLANID, PVID: true, Untagged: true}))
	})

	It("re-reads a port's VLANs when its master changes", func() {
		var port netlink.Link
		var bridgeB *netlink.Bridge
		var snapshot *kernelSnapshot
		Expect(netnamespace.In(ns, func() error {
			var err error
			veth := &netlink.Veth{
				LinkAttrs: netlink.LinkAttrs{Name: "vltestA"},
				PeerName:  "vltestB",
			}
			if err := netlink.LinkAdd(veth); err != nil {
				return err
			}
			snapshot, err = snapshotInTestNS()
			if err != nil {
				return err
			}
			bridgeA, err := ensureSwitchingBridge(snapshot, "vltestbr")
			if err != nil {
				return err
			}
			bridgeB, err = ensureSwitchingBridge(snapshot, "vltestbr2")
			if err != nil {
				return err
			}
			port, err = netlink.LinkByName("vltestA")
			if err != nil {
				return err
			}
			if err := linkSetMaster(port, bridgeA); err != nil {
				return err
			}
			return netlink.BridgeVlanAdd(port, 100, false, false, false, false)
		})).To(Succeed())

		Expect(netnamespace.In(ns, func() error {
			return enslaveAndRefreshVLANs(snapshot, port, bridgeB)
		})).To(Succeed())

		// The snapshot must reflect what the kernel holds after the move,
		// whatever that is, instead of the pre-change view.
		Expect(snapshot.linksByIndex[port.Attrs().Index].Attrs().MasterIndex).To(Equal(bridgeB.Attrs().Index))
		Expect(snapshot.vlansByIndex[port.Attrs().Index]).To(ConsistOf(memberships(port)))

		Expect(netnamespace.In(ns, func() error {
			return snapshot.ensurePortVlans(port, newAccessPort(), false /* bridgeInterface */)
		})).To(Succeed())
		Expect(memberships(port)).To(ConsistOf(
			vlanMembership{VID: internalVLANID, PVID: true, Untagged: true}))
	})
})

var _ = Describe("VLAN-aware VXLAN and endpoint primitives", func() {
	const nsName = "svdtestns"
	var ns netns.NsHandle

	BeforeEach(func() {
		cleanTest(nsName)
		ns = createTestNS(nsName)
		DeferCleanup(func() {
			Expect(ns.Close()).To(Succeed())
		})
	})
	AfterEach(func() {
		cleanTest(nsName)
	})

	It("maps the internal VLAN to the VNI and removes the mapping", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "svdtestbr")
			if err != nil {
				return err
			}
			vtepDev, err := vtepDeviceInTestNS()
			if err != nil {
				return err
			}
			svd, err := ensureSVD(snapshot, svdParams{
				Name:            "vni100",
				Bridge:          bridge,
				VTEPIP:          testVTEPIP,
				Port:            4789,
				HardwareAddr:    bridge.HardwareAddr,
				VtepDeviceIndex: vtepDev.Attrs().Index,
			})
			if err != nil {
				return err
			}
			Expect(svd.FlowBased).To(BeTrue(), "SVD must be a collect-metadata device")
			Expect(svd.VxlanId).To(BeZero(), "SVD must not have a fixed VNI")

			enabled, err := vniFilterEnabled(svd.Index)
			Expect(err).NotTo(HaveOccurred())
			Expect(enabled).To(BeTrue(), "SVD must enable VNI filtering")

			protinfo, err := netlink.LinkGetProtinfo(svd)
			Expect(err).NotTo(HaveOccurred())
			Expect(protinfo.VlanTunnel).To(BeTrue(), "SVD must enable VLAN tunnel mode")

			Expect(ensureVlanToVNI(snapshot, svd, 100)).To(Succeed())
			mappings, err := vxlanTunnelMappings(svd.Index)
			Expect(err).NotTo(HaveOccurred())
			Expect(mappings).To(ContainElement(nl.TunnelInfo{Vid: internalVLANID, TunId: 100}))
			entries, err := vniFilterEntries(svd.Index)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).To(ContainElement(vniFilterRange{Start: 100, End: 100}))

			Expect(removeVlanToVNI(svd, 100)).To(Succeed())
			mappings, err = vxlanTunnelMappings(svd.Index)
			Expect(err).NotTo(HaveOccurred())
			Expect(mappings).NotTo(ContainElement(nl.TunnelInfo{Vid: internalVLANID, TunId: 100}))
			entries, err = vniFilterEntries(svd.Index)
			Expect(err).NotTo(HaveOccurred())
			Expect(entries).NotTo(ContainElement(vniFilterRange{Start: 100, End: 100}))
			return nil
		})).To(Succeed())
	})

	It("removes a VNI filter entry left behind by an interrupted remap", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "remapbr")
			if err != nil {
				return err
			}
			vtepDev, err := vtepDeviceInTestNS()
			if err != nil {
				return err
			}
			svd, err := ensureSVD(snapshot, svdParams{
				Name:            "vniremap",
				Bridge:          bridge,
				VTEPIP:          testVTEPIP,
				Port:            4789,
				HardwareAddr:    bridge.HardwareAddr,
				VtepDeviceIndex: vtepDev.Attrs().Index,
			})
			if err != nil {
				return err
			}
			// An interrupted remap can leave a VNI filter entry with no VLAN
			// tunnel mapping behind.
			Expect(applyVniFilter(unix.RTM_NEWTUNNEL, svd.Index, 100)).To(Succeed())
			Expect(vniFilterEntries(svd.Index)).To(ConsistOf(vniFilterRange{Start: 100, End: 100}),
				"the stale filter entry must exist without a mapping")

			Expect(ensureVlanToVNI(snapshot, svd, 200)).To(Succeed())

			Expect(vxlanTunnelMappings(svd.Index)).To(ConsistOf(nl.TunnelInfo{Vid: internalVLANID, TunId: 200}))
			Expect(vniFilterEntries(svd.Index)).To(ConsistOf(vniFilterRange{Start: 200, End: 200}),
				"the reconcile must drop the stale entry and install the new one")
			return nil
		})).To(Succeed())
	})

	It("removes the filter entry left by a removal that already deleted the mapping", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "retrybr")
			if err != nil {
				return err
			}
			vtepDev, err := vtepDeviceInTestNS()
			if err != nil {
				return err
			}
			svd, err := ensureSVD(snapshot, svdParams{
				Name:            "vniretry",
				Bridge:          bridge,
				VTEPIP:          testVTEPIP,
				Port:            4789,
				HardwareAddr:    bridge.HardwareAddr,
				VtepDeviceIndex: vtepDev.Attrs().Index,
			})
			if err != nil {
				return err
			}
			// A removal that deleted the mapping and failed before reconciling
			// the filter table leaves the entry behind without a mapping.
			Expect(applyVniFilter(unix.RTM_NEWTUNNEL, svd.Index, 100)).To(Succeed())
			Expect(vniFilterEntries(svd.Index)).To(ConsistOf(vniFilterRange{Start: 100, End: 100}))

			Expect(removeVlanToVNI(svd, 100)).To(Succeed())

			Expect(vniFilterEntries(svd.Index)).To(BeEmpty(),
				"retrying the removal must drop the stale filter entry")
			return nil
		})).To(Succeed())
	})

	It("keeps the filter entry while another mapping uses the VNI", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "sharedbr")
			if err != nil {
				return err
			}
			vtepDev, err := vtepDeviceInTestNS()
			if err != nil {
				return err
			}
			svd, err := ensureSVD(snapshot, svdParams{
				Name:            "vnishared",
				Bridge:          bridge,
				VTEPIP:          testVTEPIP,
				Port:            4789,
				HardwareAddr:    bridge.HardwareAddr,
				VtepDeviceIndex: vtepDev.Attrs().Index,
			})
			if err != nil {
				return err
			}
			Expect(ensureVlanToVNI(snapshot, svd, 100)).To(Succeed())
			Expect(snapshot.ensurePortVlans(svd, []vlanMembership{{VID: 2}}, false /* bridgeInterface */)).To(Succeed())
			Expect(netlink.BridgeVlanAddTunnelInfo(svd, 2, 100, false, false)).To(Succeed())

			Expect(removeVlanToVNI(svd, 100)).To(Succeed())

			Expect(vxlanTunnelMappings(svd.Index)).To(ConsistOf(nl.TunnelInfo{Vid: 2, TunId: 100}))
			Expect(vniFilterEntries(svd.Index)).To(ConsistOf(vniFilterRange{Start: 100, End: 100}),
				"another mapping still uses the VNI, so its filter must stay")
			return nil
		})).To(Succeed())
	})

	It("turns a pre-existing bridge into a VLAN endpoint and removes it", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "endptestbr")
			if err != nil {
				return err
			}
			name := BridgeName(100)
			if err := netlink.LinkAdd(&netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
				return err
			}

			snapshot, err = snapshotInTestNS()
			if err != nil {
				return err
			}
			endpoint, err := ensureVLANEndpoint(snapshot, name, bridge, internalVLANID)
			if err != nil {
				return err
			}
			vlan, ok := endpoint.(*netlink.Vlan)
			Expect(ok).To(BeTrue(), "endpoint must be a VLAN device, got %s", endpoint.Type())
			Expect(vlan.VlanId).To(Equal(int(internalVLANID)))
			Expect(vlan.ParentIndex).To(Equal(bridge.Index))
			Expect(vlan.Attrs().HardwareAddr).To(Equal(bridge.HardwareAddr))
			Expect(vlan.Attrs().Flags & net.FlagUp).To(Equal(net.FlagUp))

			Expect(removeVLANEndpoint(name)).To(Succeed())
			_, err = netlink.LinkByName(name)
			Expect(errors.As(err, &netlink.LinkNotFoundError{})).To(BeTrue())
			Expect(removeVLANEndpoint(name)).To(Succeed(), "removal must tolerate absence")
			return nil
		})).To(Succeed())
	})

	It("installs and removes the local gateway FDB entry", func() {
		Expect(netnamespace.In(ns, func() error {
			snapshot, err := snapshotInTestNS()
			if err != nil {
				return err
			}
			bridge, err := ensureSwitchingBridge(snapshot, "fdbtestbr")
			if err != nil {
				return err
			}
			mac, err := BridgeFixedMAC(100)
			if err != nil {
				return err
			}

			// The kernel rejects an FDB entry whose VLAN is missing from the
			// bridge's self entry; setupVNI configures it before installing.
			Expect(snapshot.ensurePortVlans(bridge, newTrunk([]uint16{internalVLANID}),
				true /* bridgeInterface */)).To(Succeed())

			fdb, err := bridgefdb.New(bridge)
			Expect(err).NotTo(HaveOccurred())
			Expect(fdb.Ensure(internalVLANID, mac)).To(Succeed())
			Expect(hasLocalFDBEntry(bridge, internalVLANID, mac)).To(BeTrue(),
				"the anycast MAC must be installed as a local entry")
			Expect(fdb.Ensure(internalVLANID, mac)).To(Succeed(), "install must be idempotent")

			Expect(fdb.Remove(internalVLANID, mac)).To(Succeed())
			Expect(hasLocalFDBEntry(bridge, internalVLANID, mac)).To(BeFalse())
			return nil
		})).To(Succeed())
	})
})

func hasLocalFDBEntry(bridge *netlink.Bridge, vid uint16, mac []byte) bool {
	entries, err := netlink.NeighList(bridge.Index, unix.AF_BRIDGE)
	Expect(err).NotTo(HaveOccurred())
	for _, entry := range entries {
		if entry.Vlan == int(vid) && bytes.Equal(entry.HardwareAddr, mac) &&
			entry.State&netlink.NUD_PERMANENT != 0 {
			return true
		}
	}
	return false
}

const testVTEPIP = "192.0.2.1/32"

// vtepDeviceInTestNS creates a dummy carrying testVTEPIP so an external VXLAN
// can use it as its VTEP source, mirroring the tunnel loopback of a real node.
func vtepDeviceInTestNS() (netlink.Link, error) {
	const name = "vtepdummy"
	link, err := netlink.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}}); err != nil {
			return nil, err
		}
		link, err = netlink.LinkByName(name)
	}
	if err != nil {
		return nil, err
	}
	if err := AssignIPToInterface(link, testVTEPIP); err != nil {
		return nil, err
	}
	if err := linkSetUp(link); err != nil {
		return nil, err
	}
	return link, nil
}

// The removal helpers below exist only for the specs: production cleanup
// deletes whole devices, and their FDB entries, by type and name pattern.

// removeVLANEndpoint deletes the named VLAN endpoint if it exists.
func removeVLANEndpoint(name string) error {
	link, err := netlink.LinkByName(name)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("looking up VLAN endpoint %s: %w", name, err)
	}
	if err := netlink.LinkDel(link); err != nil {
		return fmt.Errorf("deleting VLAN endpoint %s: %w", name, err)
	}
	return nil
}

// removeVlanToVNI removes the internal VLAN's mapping to vni and reconciles the
// VNI filter table to the VNIs the device still maps. Reconciling against the
// remaining mappings keeps the filter while another mapping still uses the VNI,
// and drops it when retrying a removal whose earlier attempt already deleted the
// mapping. The VLAN membership itself is left to the port-convergence helpers,
// which know the full desired set.
func removeVlanToVNI(vxlan netlink.Link, vni uint32) error {
	index := vxlan.Attrs().Index
	mappings, err := vxlanTunnelMappings(index)
	if err != nil {
		return err
	}
	desiredVnis := make(map[uint32]struct{}, len(mappings))
	for _, mapping := range mappings {
		if mapping.Vid == internalVLANID && mapping.TunId == vni {
			if err := netlink.BridgeVlanDelTunnelInfo(vxlan, internalVLANID, vni, false, false); err != nil {
				return fmt.Errorf("removing VLAN %d tunnel mapping from %s: %w", internalVLANID, vxlan.Attrs().Name, err)
			}
			continue
		}
		desiredVnis[mapping.TunId] = struct{}{}
	}
	return ensureVniFilters(index, desiredVnis)
}
