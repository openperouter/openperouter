// SPDX-License-Identifier:Apache-2.0

//go:build runasroot

package hostnetwork

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

var _ = Describe("kernelSnapshot", func() {
	const nsName = "kernelsnapshottest"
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

	It("indexes links by name and index and expands VLAN memberships", func() {
		var snapshot *kernelSnapshot
		Expect(netnamespace.In(ns, func() error {
			bridge := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: "br-lookups"}}
			if err := netlink.LinkAdd(bridge); err != nil {
				return err
			}
			for _, vid := range []uint16{10, 11} {
				if err := netlink.BridgeVlanAdd(bridge, vid, false, false, true, false); err != nil {
					return err
				}
			}
			dummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "vni100"}}
			if err := netlink.LinkAdd(dummy); err != nil {
				return err
			}
			links, err := LinksInNamespace(ns)
			if err != nil {
				return err
			}
			var snapErr error
			snapshot, snapErr = newKernelSnapshot(ns, links)
			return snapErr
		})).To(Succeed())

		byName, found := snapshot.linksByName["vni100"]
		Expect(found).To(BeTrue())
		bridge, found := snapshot.linksByName["br-lookups"]
		Expect(found).To(BeTrue())

		byIndex, found := snapshot.linksByIndex[bridge.Attrs().Index]
		Expect(found).To(BeTrue())
		Expect(byIndex.Attrs().Name).To(Equal("br-lookups"))

		_, found = snapshot.linksByName["missing"]
		Expect(found).To(BeFalse())
		_, found = snapshot.linksByIndex[1<<20]
		Expect(found).To(BeFalse())

		Expect(snapshot.vlansByIndex[bridge.Attrs().Index]).To(ConsistOf(
			vlanMembership{VID: 1, PVID: true, Untagged: true},
			vlanMembership{VID: 10},
			vlanMembership{VID: 11},
		))
		Expect(snapshot.vlansByIndex[byName.Attrs().Index]).To(BeEmpty(),
			"a link without memberships has an empty view")
	})

	It("records links added, replaced and removed during the pass", func() {
		var snapshot *kernelSnapshot
		Expect(netnamespace.In(ns, func() error {
			var err error
			snapshot, err = newKernelSnapshot(ns, nil)
			return err
		})).To(Succeed())
		link := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "br-vl-200", Index: 11}}

		snapshot.add(link)
		added, found := snapshot.linksByName["br-vl-200"]
		Expect(found).To(BeTrue())
		Expect(added).To(BeIdenticalTo(link))
		Expect(snapshot.links).To(Equal([]netlink.Link{link}))

		memberships := []vlanMembership{{VID: 1, PVID: true, Untagged: true}}
		snapshot.vlansByIndex[link.Attrs().Index] = memberships
		Expect(snapshot.vlansByIndex[link.Attrs().Index]).To(Equal(memberships))

		delete(snapshot.vlansByIndex, link.Attrs().Index)
		Expect(snapshot.vlansByIndex[link.Attrs().Index]).To(BeEmpty(),
			"forgetting a link's memberships clears them")

		snapshot.remove(link)
		_, found = snapshot.linksByName["br-vl-200"]
		Expect(found).To(BeFalse(), "a removed link is gone by name")
		_, found = snapshot.linksByIndex[11]
		Expect(found).To(BeFalse(), "a removed link is gone by index")
		Expect(snapshot.vlansByIndex[link.Attrs().Index]).To(BeEmpty(),
			"a removed link loses its memberships")
		Expect(snapshot.links).To(BeEmpty())
	})
})
