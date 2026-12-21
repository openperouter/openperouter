// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Webhooks", GroutSupport, func() {
	var cs clientset.Interface

	BeforeEach(func() {
		cs = k8sclient.New()
		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		dumpIfFails(cs)
		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())
	})

	Context("when VNIs webhooks are enabled", func() {
		BeforeEach(func() {
			vni1 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF: "test-vrf-1",
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						LocalCIDRs: []string{"10.0.0.0/24"},
						HostASN:    new(int64(65002)),
					},
					VNI:       100,
					VXLanPort: new(int32(4789)),
				},
			}
			By("creating the first VNI")
			err := Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{vni1},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("the webhook should block",
			func(vni v1alpha1.L3VNI, expectedError string) {
				err := Updater.Update(config.Resources{
					L3VNIs: []v1alpha1.L3VNI{vni},
				})
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("when trying to create a VNI without VRF field", v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-no-vrf",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VNI:       103,
					VXLanPort: new(int32(4789)),
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						HostASN:    new(int64(65002)),
						LocalCIDRs: []string{"10.0.3.0/24"},
					},
				},
			}, "spec.vrf: Required value"),
			Entry("when trying to create a VNI with the same VNI as an existing one", v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF:       "test-vrf-2",
					VNI:       100,
					VXLanPort: new(int32(4789)),
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						HostASN:    new(int64(65002)),
						LocalCIDRs: []string{"10.0.1.0/24"},
					},
				},
			}, "duplicate vni"),
			Entry("when trying to create a VNI with an invalid CIDR", v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-3",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF:       "test-vrf-3",
					VNI:       101,
					VXLanPort: new(int32(4789)),
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						HostASN:    new(int64(65002)),
						LocalCIDRs: []string{"invalid-cidr"},
					},
				},
			}, "all entries must be valid CIDRs"),
		)
	})

	Context("when L2VNI is created before L3VNI with overlap", func() {
		It("should fail", func() {
			l2vni1 := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-l2vni-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					RoutingDomain: l3vniRoutingDomain("test-vni-1"),
					VNI:           200,
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"10.0.0.1/25"},
				},
			}
			By("creating the L2VNI")
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni1},
			})
			Expect(err).NotTo(HaveOccurred())

			l3vni1 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF: "test-vrf-1",
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						LocalCIDRs: []string{"10.0.0.0/24", "2000::1/64"},
						HostASN:    new(int64(65002)),
					},
					VNI:       100,
					VXLanPort: new(int32(4789)),
				},
			}
			By("creating the L3VNI")
			err = Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{l3vni1},
			})
			Expect(err).To(MatchError(ContainSubstring(
				`subnet overlap in VRF "test-vrf-1": IPNet 10.0.0.0/24 `+
					`(L3VNI %[1]s/test-vni-1) overlaps with IPNet 10.0.0.0/25 `+
					`(L2VNI %[1]s/test-l2vni-1)`,
				openperouter.Namespace)))
		})
	})

	Context("when L2VNIs webhooks are enabled", func() {
		BeforeEach(func() {
			l2vni1 := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-l2vni-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:       200,
					VXLanPort: new(int32(4789)),
				},
			}
			By("creating the first L2VNI")
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni1},
			})
			Expect(err).NotTo(HaveOccurred())

			l3vni1 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF: "test-vrf-1",
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						LocalCIDRs: []string{"10.0.0.0/24", "2000::1/64"},
						HostASN:    new(int64(65002)),
					},
					VNI:       100,
					VXLanPort: new(int32(4789)),
				},
			}
			l3vni2 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-vni-2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF: "test-vrf-2",
					HostSession: &v1alpha1.HostSession{
						ASN:        65001,
						LocalCIDRs: []string{"10.0.2.0/24"},
						HostASN:    new(int64(65002)),
					},
					VNI:       102,
					VXLanPort: new(int32(4789)),
				},
			}
			By("creating the L3VNIs")
			err = Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{l3vni1, l3vni2},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("the webhook should block",
			func(l2vnis []v1alpha1.L2VNI, expectedError string) {
				err := Updater.Update(config.Resources{
					L2VNIs: l2vnis,
				})
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("when trying to create an L2VNI with the same VNI as an existing one", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-l2vni-2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:       200, // Same VNI as l2vni1
					VXLanPort: new(int32(4789)),
				},
			}}, "duplicate vni"),
			Entry("when trying to create an L2VNI with gatewayIPs but no routingDomain", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2vni-no-vrf-gw",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:        213,
					VXLanPort:  new(int32(4789)),
					GatewayIPs: []string{"10.100.0.1/24"},
				},
			}}, "gatewayIPs cannot be set without routingDomain"),
			Entry("when trying to create an L2VNI with an invalid IPv4 address", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-invalid-ip4",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           201,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"not-an-ip-address"},
				},
			}}, `invalid gatewayIPs for vni "l2-invalid-ip4" = [not-an-ip-address]: invalid cidr: invalid CIDR address: not-an-ip-address`),
			Entry("when trying to create an L2VNI with an invalid format in GatewayIP", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-bad-format",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           202,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"256.256.256.256/24"},
				},
			}}, `invalid gatewayIPs for vni "l2-bad-format" = [256.256.256.256/24]: invalid cidr: invalid CIDR address: 256.256.256.256/24`),
			Entry("when trying to create an L2VNI with mixed valid and invalid IPs", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-mixed-ips",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           203,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.1.1/24", "invalid-ip"},
				},
			}}, `invalid gatewayIPs for vni "l2-mixed-ips" = [192.168.1.1/24 invalid-ip]: invalid cidr: invalid CIDR address: invalid-ip`),
			Entry("when trying to create an L2VNI with more than 2 IPs", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-too-many",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           204,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.1.1/24", "2001:db8::1/64", "10.0.0.1/24"},
				},
			}}, "Too many"),
			Entry("when trying to create an L2VNI with 2 IPv4 addresses", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-two-ipv4",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           205,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.1.1/24", "10.0.0.1/24"},
				},
			}}, `invalid gatewayIPs for vni "l2-two-ipv4" = [192.168.1.1/24 10.0.0.1/24]: IPFamilyForAddresses: same address family ["192.168.1.1" "10.0.0.1"]`),
			Entry("when trying to create an L2VNI with 2 IPv6 addresses", []v1alpha1.L2VNI{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-two-ipv6",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           206,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"2001:db8::1/64", "2001:db9::1/64"},
				},
			}}, `invalid gatewayIPs for vni "l2-two-ipv6" = [2001:db8::1/64 2001:db9::1/64]: IPFamilyForAddresses: same address family ["2001:db8::1" "2001:db9::1"]`),
			Entry("when trying to create an L2VNI with overlapping IPv4 address", []v1alpha1.L2VNI{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           207,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"192.168.123.1/24", "2000:0:0:123::1/64"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "second",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           208,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"192.168.123.1/24"},
					},
				},
			}, fmt.Sprintf(`subnet overlap in VRF "test-vrf-1": IPNet 192.168.123.0/24 (L2VNI %[1]s/second) `+
				`overlaps with IPNet 192.168.123.0/24 (L2VNI %[1]s/first)`, openperouter.Namespace)),
			Entry("when trying to create an L2VNI with overlapping IPv6 address", []v1alpha1.L2VNI{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           209,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"192.168.123.1/24", "2000:0:0:123::1/64"},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "second",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           210,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"2000:0:0:123::1:1/112"},
					},
				},
			}, fmt.Sprintf(`subnet overlap in VRF "test-vrf-1": IPNet 2000::123:0:0:1:0/112 (L2VNI %[1]s/second) `+
				`overlaps with IPNet 2000:0:0:123::/64 (L2VNI %[1]s/first)`, openperouter.Namespace)),
			Entry("when trying to create an L2VNI with IPv4 address that overlaps with L3VNI", []v1alpha1.L2VNI{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           207,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"10.0.0.1/24"},
					},
				},
			}, fmt.Sprintf(`subnet overlap in VRF "test-vrf-1": IPNet 10.0.0.0/24 (L3VNI %[1]s/test-vni-1) `+
				`overlaps with IPNet 10.0.0.0/24 (L2VNI %[1]s/first)`, openperouter.Namespace)),
			Entry("when trying to create an L2VNI with IPv6 address that overlaps with L3VNI", []v1alpha1.L2VNI{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "first",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:           207,
						RoutingDomain: l3vniRoutingDomain("test-vni-1"),
						VXLanPort:     new(int32(4789)),
						GatewayIPs:    []string{"2000::2/64"},
					},
				},
			}, fmt.Sprintf(`subnet overlap in VRF "test-vrf-1": IPNet 2000::/64 (L3VNI %[1]s/test-vni-1) `+
				`overlaps with IPNet 2000::/64 (L2VNI %[1]s/first)`, openperouter.Namespace)),
		)

		It("should allow creating an L2VNI with valid IPv4 address", func() {
			l2vni := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-valid-ipv4",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           210,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.1.1/24"},
				},
			}
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow creating an L2VNI with valid IPv6 address", func() {
			l2vni := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-valid-ipv6",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           211,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"2001:db8::1/64"},
				},
			}
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should allow creating an L2VNI with dual-stack (IPv4 and IPv6) addresses", func() {
			l2vni := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-dualstack",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           212,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.1.1/24", "2001:db8::1/64"},
				},
			}
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni},
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("when L2VNI references a non-existent routing domain", func() {
		It("should allow creating the L2VNI", func() {
			l2vni := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2-orphan-rd",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           215,
					RoutingDomain: l3vniRoutingDomain("does-not-exist"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"10.200.0.1/24"},
				},
			}
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni},
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("when L2VNI immutability is tested", func() {
		BeforeEach(func() {
			l2vni1 := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:           300,
					RoutingDomain: l3vniRoutingDomain("test-vni-2"),
					VXLanPort:     new(int32(4789)),
					GatewayIPs:    []string{"192.168.10.1/24"},
				},
			}
			By("creating an L2VNI with gateway IP")
			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vni1},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should block updates to GatewayIPs when changing IP", func() {
			l2vniUpdated := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:        300,
					VXLanPort:  new(int32(4789)),
					GatewayIPs: []string{"192.168.20.1/24"},
				},
			}

			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vniUpdated},
			})
			Expect(err).To(MatchError(ContainSubstring("GatewayIPs cannot be changed")))
		})

		It("should block updates to GatewayIPs when adding an IP", func() {
			l2vniUpdated := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:        300,
					VXLanPort:  new(int32(4789)),
					GatewayIPs: []string{"192.168.10.1/24", "2001:db8::1/64"},
				},
			}

			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vniUpdated},
			})
			Expect(err).To(MatchError(ContainSubstring("GatewayIPs cannot be changed")))
		})

		It("should block updates to GatewayIPs when removing an IP", func() {
			l2vniUpdated := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l2vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					VNI:        300,
					VXLanPort:  new(int32(4789)),
					GatewayIPs: []string{},
				},
			}

			err := Updater.Update(config.Resources{
				L2VNIs: []v1alpha1.L2VNI{l2vniUpdated},
			})
			Expect(err).To(MatchError(ContainSubstring("GatewayIPs cannot be changed")))
		})

		DescribeTable("should block updates to HostMaster",
			func(hostMaster *v1alpha1.HostMaster, mutate func(spec *v1alpha1.L2VNISpec), expectedErr string) {
				l2vni := v1alpha1.L2VNI{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "l2vni-linux",
						Namespace: openperouter.Namespace,
					},
					Spec: v1alpha1.L2VNISpec{
						VNI:        310,
						VXLanPort:  new(int32(4789)),
						HostMaster: hostMaster,
					},
				}
				cfg := config.Resources{
					L2VNIs: []v1alpha1.L2VNI{l2vni},
				}
				Expect(Updater.Update(cfg)).NotTo(HaveOccurred())

				updated := l2vni.DeepCopy()

				mutate(&updated.Spec)

				cfgUpdated := config.Resources{
					L2VNIs: []v1alpha1.L2VNI{*updated},
				}
				Expect(Updater.Update(cfgUpdated)).To(MatchError(ContainSubstring(expectedErr)))
			},
			Entry("linuxBridgeConfig name",
				&v1alpha1.HostMaster{
					Type: v1alpha1.LinuxBridge,
					LinuxBridge: &v1alpha1.LinuxBridgeConfig{
						Lifecycle: v1alpha1.BridgeLifecycleExternal,
						Name:      new("br0"),
					},
				},
				func(spec *v1alpha1.L2VNISpec) {
					spec.HostMaster.LinuxBridge.Name = new("test")
				},
				"name is immutable",
			),
			Entry("ovsBridgeConfig name",
				&v1alpha1.HostMaster{
					Type: v1alpha1.OVSBridge,
					OVSBridge: &v1alpha1.OVSBridgeConfig{
						Lifecycle: v1alpha1.BridgeLifecycleExternal,
						Name:      new("br0"),
					},
				},
				func(spec *v1alpha1.L2VNISpec) {
					spec.HostMaster.OVSBridge.Name = new("test")
				},
				"name is immutable",
			),
			Entry("type",
				&v1alpha1.HostMaster{
					Type: v1alpha1.LinuxBridge,
					LinuxBridge: &v1alpha1.LinuxBridgeConfig{
						Lifecycle: v1alpha1.BridgeLifecycleExternal,
						Name:      new("br0"),
					},
				},
				func(spec *v1alpha1.L2VNISpec) {
					spec.HostMaster.Type = v1alpha1.OVSBridge
				},
				"type is immutable",
			),
			Entry("remove hostMaster altogether",
				&v1alpha1.HostMaster{
					Type: v1alpha1.LinuxBridge,
					LinuxBridge: &v1alpha1.LinuxBridgeConfig{
						Lifecycle: v1alpha1.BridgeLifecycleManaged,
					},
				},
				func(spec *v1alpha1.L2VNISpec) {
					spec.HostMaster = nil
				},
				"hostMaster cannot be unset once set; delete and recreate the object to remove it",
			),
		)
	})

	Context("when L3VNI immutability is tested", func() {
		BeforeEach(func() {
			l3vni1 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l3vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF:       "vrf-immutable",
					VNI:       400,
					VXLanPort: new(int32(4789)),
					HostSession: &v1alpha1.HostSession{
						ASN:        65000,
						HostASN:    new(int64(65001)),
						LocalCIDRs: []string{"10.0.0.0/24"},
					},
				},
			}
			By("creating an L3VNI with localCIDRs")
			err := Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{l3vni1},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should block updates to localCIDRs", func() {
			l3vniUpdated := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l3vni-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF:       "vrf-immutable",
					VNI:       400,
					VXLanPort: new(int32(4789)),
					HostSession: &v1alpha1.HostSession{
						ASN:        65000,
						HostASN:    new(int64(65001)),
						LocalCIDRs: []string{"10.0.1.0/24"},
					},
				},
			}

			err := Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{l3vniUpdated},
			})
			Expect(err).To(MatchError(ContainSubstring("localCIDRs can't be changed")))
		})

		It("should block updates to VRF", func() {
			key := crclient.ObjectKey{Namespace: openperouter.Namespace, Name: "l3vni-immutable"}
			l3vni := &v1alpha1.L3VNI{}
			Expect(Updater.Client().Get(context.Background(), key, l3vni)).To(Succeed())

			l3vni.Spec.VRF = "vrf-renamed"

			Expect(Updater.Client().Update(context.Background(), l3vni)).To(MatchError(ContainSubstring("vrf is immutable")))
		})
	})

	Context("when L3VPN immutability is tested", func() {
		It("should block updates to VRF", func() {
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.SRv6)},
			})).To(Succeed())

			l3vpn := v1alpha1.L3VPN{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "l3vpn-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VPNSpec{
					VRF:              "vrf-immutable",
					RDAssignedNumber: 400,
					ImportRTs:        []v1alpha1.RouteTarget{"65000:400"},
				},
			}
			By("creating an L3VPN")
			Expect(Updater.Update(config.Resources{
				L3VPNs: []v1alpha1.L3VPN{l3vpn},
			})).To(Succeed())

			By("rename vrf")
			l3vpn.Spec.VRF = "vrf-renamed"

			Expect(Updater.Update(config.Resources{
				L3VPNs: []v1alpha1.L3VPN{l3vpn},
			})).To(MatchError(ContainSubstring("vrf is immutable")))
		})
	})

	Context("when Underlay webhooks are enabled", func() {
		DescribeTable("the webhook should block",
			func(underlay v1alpha1.Underlay, expectedError string) {
				err := Updater.Update(config.Resources{
					Underlays: []v1alpha1.Underlay{underlay},
				})
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("when trying to create an underlay with invalid vtep cidr", v1alpha1.Underlay{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "underlay",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.UnderlaySpec{
					ASN:        65000,
					Interfaces: []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
						CIDRs: []string{"notacidr"},
					},
					Neighbors: []v1alpha1.Neighbor{
						{ASN: new(int64(65001)), Address: new("192.168.1.1")},
					},
				},
			}, "all entries must be valid CIDRs"),
			Entry("when trying to create an underlay with an invalid routerIDCIDR", v1alpha1.Underlay{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "underlay-bad-routerid",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.UnderlaySpec{
					ASN:          65000,
					RouterIDCIDR: new("notacidr"),
					Interfaces:   []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
						CIDRs: []string{"192.168.1.0/24"},
					},
					Neighbors: []v1alpha1.Neighbor{
						{ASN: new(int64(65001)), Address: new("192.168.1.1")},
					},
				},
			}, `Underlay/underlay-bad-routerid: underlay underlay-bad-routerid has invalid routerIDCIDR: netip.ParsePrefix("notacidr"): no '/'`),
			Entry("when trying to create an underlay with an IPv6 routerIDCIDR", v1alpha1.Underlay{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "underlay-ipv6-routerid",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.UnderlaySpec{
					ASN:          65000,
					RouterIDCIDR: new("fd00::/64"),
					Interfaces:   []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
						CIDRs: []string{"192.168.1.0/24"},
					},
					Neighbors: []v1alpha1.Neighbor{
						{ASN: new(int64(65001)), Address: new("192.168.1.1")},
					},
				},
			}, `Underlay/underlay-ipv6-routerid: underlay underlay-ipv6-routerid has invalid routerIDCIDR: must be an IPv4 CIDR`),
		)

		It("should allow creating an underlay with multiple NICs and neighbors", func() {
			underlay := v1alpha1.Underlay{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "underlay-multi",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.UnderlaySpec{
					ASN:        65000,
					Interfaces: []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}, {Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic2"}}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
						CIDRs: []string{"192.168.1.0/24"},
					},
					Neighbors: []v1alpha1.Neighbor{
						{
							ASN:     new(int64(65001)),
							Address: new("192.168.1.1"),
						},
						{
							ASN:     new(int64(65002)),
							Address: new("192.168.1.2"),
						},
						{
							ASN:     new(int64(65003)),
							Address: new("192.168.2.1"),
						},
						{
							ASN:     new(int64(65004)),
							Address: new("192.168.2.2"),
						},
					},
				},
			}
			err := Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{underlay},
			})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("when multiple underlay scenarios are tested", func() {
		BeforeEach(func() {
			underlay := v1alpha1.Underlay{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "underlay1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.UnderlaySpec{
					ASN:        65000,
					Interfaces: []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
						CIDRs: []string{"192.168.1.0/24"},
					},
					Neighbors: []v1alpha1.Neighbor{
						{ASN: new(int64(65001)), Address: new("192.168.1.1")},
					},
				},
			}
			By("creating the first underlay")
			err := Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{underlay},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		DescribeTable("the webhook should block (multi-underlay and invalid update cases)",
			func(underlays []v1alpha1.Underlay, expectedError string) {
				err := Updater.Update(config.Resources{
					Underlays: underlays,
				})
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("when trying to create a second different underlay (should fail)",
				[]v1alpha1.Underlay{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "underlay2",
							Namespace: openperouter.Namespace,
						},
						Spec: v1alpha1.UnderlaySpec{
							ASN:        65001,
							Interfaces: []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic2"}}},
							TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
								CIDRs: []string{"192.168.2.0/24"},
							},
							Neighbors: []v1alpha1.Neighbor{
								{ASN: new(int64(65002)), Address: new("192.168.2.1")},
							},
						},
					},
				},
				"can't have more than one underlay",
			),
			Entry("when updating the existing underlay with an invalid CIDR (should fail)",
				[]v1alpha1.Underlay{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "underlay1",
							Namespace: openperouter.Namespace,
						},
						Spec: v1alpha1.UnderlaySpec{
							ASN:        65000,
							Interfaces: []v1alpha1.UnderlayInterface{{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "nic1"}}},
							TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{
								CIDRs: []string{"notacidr"},
							},
							Neighbors: []v1alpha1.Neighbor{
								{ASN: new(int64(65001)), Address: new("192.168.1.1")},
							},
						},
					},
				},
				"all entries must be valid CIDRs",
			),
		)
	})

	Context("when L3Passthrough webhooks are enabled", func() {
		It("should block creating more than one passthrough", func() {
			passthrough1 := v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-passthrough-1",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65010,
						LocalCIDRs: []string{"10.10.0.0/24"},
						HostASN:    new(int64(65011)),
					},
				},
			}
			By("creating the first L3Passthrough")
			err := Updater.Update(config.Resources{
				L3Passthrough: []v1alpha1.L3Passthrough{passthrough1},
			})
			Expect(err).NotTo(HaveOccurred())

			By("creating the second L3Passthrough")
			passthrough2 := v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-passthrough-2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65020,
						LocalCIDRs: []string{"10.20.0.0/24"},
						HostASN:    new(int64(65021)),
					},
				},
			}
			err = Updater.Update(config.Resources{
				L3Passthrough: []v1alpha1.L3Passthrough{passthrough2},
			})
			Expect(err).To(MatchError(ContainSubstring("more than one")))
		})

		DescribeTable("the webhook should block",
			func(passthrough v1alpha1.L3Passthrough, expectedError string) {
				err := Updater.Update(config.Resources{
					L3Passthrough: []v1alpha1.L3Passthrough{passthrough},
				})
				Expect(err).To(MatchError(ContainSubstring(expectedError)))
			},
			Entry("when trying to create an L3Passthrough with invalid CIDR", v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-passthrough-3",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65030,
						LocalCIDRs: []string{"invalid-cidr"},
						HostASN:    new(int64(65031)),
					},
				},
			}, "all entries must be valid CIDRs"),
		)
	})

	Context("when L3Passthrough immutability is tested", func() {
		BeforeEach(func() {
			passthrough1 := v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "passthrough-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65050,
						LocalCIDRs: []string{"10.50.0.0/24"},
						HostASN:    new(int64(65051)),
					},
				},
			}
			By("creating an L3Passthrough with localCIDRs")
			err := Updater.Update(config.Resources{
				L3Passthrough: []v1alpha1.L3Passthrough{passthrough1},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should block updates to localCIDRs", func() {
			passthroughUpdated := v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "passthrough-immutable",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65050,
						LocalCIDRs: []string{"10.60.0.0/24"},
						HostASN:    new(int64(65051)),
					},
				},
			}

			err := Updater.Update(config.Resources{
				L3Passthrough: []v1alpha1.L3Passthrough{passthroughUpdated},
			})
			Expect(err).To(MatchError(ContainSubstring("localCIDRs can't be changed")))
		})
	})

	Context("when L3Passthrough overlaps are tested", func() {
		BeforeEach(func() {
			l3vni1 := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "overlap-vni",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF: "vrf-overlap",
					HostSession: &v1alpha1.HostSession{
						ASN:        65070,
						LocalCIDRs: []string{"10.70.0.0/24"},
						HostASN:    new(int64(65071)),
					},
					VNI:       500,
					VXLanPort: new(int32(4789)),
				},
			}
			By("creating an L3VNI with localCIDRs")
			err := Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{l3vni1},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("should block L3Passthrough creation with overlapping localCIDRs", func() {
			passthroughOverlap := v1alpha1.L3Passthrough{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "passthrough-overlap",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3PassthroughSpec{
					HostSession: v1alpha1.HostSession{
						ASN:        65080,
						LocalCIDRs: []string{"10.70.0.0/24"},
						HostASN:    new(int64(65081)),
					},
				},
			}

			err := Updater.Update(config.Resources{
				L3Passthrough: []v1alpha1.L3Passthrough{passthroughOverlap},
			})
			Expect(err).To(MatchError(ContainSubstring("overlapping")))
		})
	})
})
