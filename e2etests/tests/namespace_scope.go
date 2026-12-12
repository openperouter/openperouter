// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/frr"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
)

var _ = Describe("OpenPERouter ignores resources in tenant namespaces", GroutSupport, Ordered, func() {
	var (
		cs                   clientset.Interface
		routers              openperouter.Routers
		runningConfigsBefore map[string]string
	)

	const (
		testNamespace       = "test-namespace"
		consistentlySeconds = 15 // Consistently takes up the full time, always. Be more aggressive here to speed up tests.
		eventuallySeconds   = 60 // Eventually will return as soon as its successful, so we can be more generous.
	)

	BeforeAll(func() {
		By("Deleting all resources inside openperouter namespace")
		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())

		By("Waiting for all underlays to be deleted")
		Eventually(Updater.IsUnderlayClean).ProbeEvery(5 * time.Second).WithTimeout(120 * time.Second).Should(Succeed())

		cs = k8sclient.New()
		routers, err = openperouter.Get(cs, HostMode)
		Expect(err).NotTo(HaveOccurred())

		routers.Dump(ginkgo.GinkgoWriter)
	})

	AfterEach(func() {
		dumpIfFails(cs, testNamespace)

		By(fmt.Sprintf("Deleting namespace %s", testNamespace))
		err := k8s.DeleteNamespace(cs, testNamespace)
		Expect(err).NotTo(HaveOccurred())
	})

	Context("Without preexisting underlay", func() {
		BeforeEach(func() {
			By(fmt.Sprintf("Creating namespace %s", testNamespace))
			_, err := k8s.CreateNamespace(cs, testNamespace)
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for the running configs to stabilize at start of test")
			runningConfigsBefore = getStableRunningConfigs(cs, consistentlySeconds*time.Second, eventuallySeconds*time.Second)
		})

		It("Ignores Underlay in tenant namespace", func() {
			By(fmt.Sprintf("Creating Underlay in namespace %s", testNamespace))
			underlay := infra.Underlay(infra.Default)
			underlay.Namespace = testNamespace
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{
					underlay,
				},
			}, true)).To(Succeed())

			Consistently(func() error {
				runningConfigsAfter, err := getRunningConfigs(cs)
				if err != nil {
					return err
				}
				if !maps.Equal(runningConfigsBefore, runningConfigsAfter) {
					return fmt.Errorf("running configs before != after\nbefore:\n%+v\nafter:\n%+v",
						runningConfigsBefore,
						runningConfigsAfter)
				}
				return nil
			}).WithPolling(3 * time.Second).WithTimeout(consistentlySeconds * time.Second).Should(Succeed())
		})
	})

	Context("With Underlay in openperouter-namespace", func() {
		BeforeEach(func() {
			By(fmt.Sprintf("Creating namespace %s", testNamespace))
			_, err := k8s.CreateNamespace(cs, testNamespace)
			Expect(err).NotTo(HaveOccurred())

			By("Creating Underlay in openperouter namespace")
			underlay := infra.Underlay(infra.SRv6)
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{
					underlay,
				},
			})).To(Succeed())

			By("Waiting for the running configs to stabilize after the Underlay was deployed")
			runningConfigsBefore = getStableRunningConfigs(cs, consistentlySeconds*time.Second, eventuallySeconds*time.Second)
		})

		AfterEach(func() {
			By("Deleting all resources inside openperouter namespace")
			err := Updater.CleanAll()
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for all underlays to be deleted")
			Eventually(Updater.IsUnderlayClean).ProbeEvery(5 * time.Second).WithTimeout(120 * time.Second).Should(Succeed())

		})

		DescribeTable("Check namespace scope", func(resources config.Resources, testNamespace string) {
			By("Creating test resources")
			for i := range resources.FRRConfigurations {
				resources.FRRConfigurations[i].Namespace = testNamespace
			}
			for i := range resources.L2Trunks {
				resources.L2Trunks[i].Namespace = testNamespace
			}
			for i := range resources.L2VNIs {
				resources.L2VNIs[i].Namespace = testNamespace
			}
			for i := range resources.L3Passthrough {
				resources.L3Passthrough[i].Namespace = testNamespace
			}
			for i := range resources.L3VPNs {
				resources.L3VPNs[i].Namespace = testNamespace
			}
			for i := range resources.L3VNIs {
				resources.L3VNIs[i].Namespace = testNamespace
			}
			for i := range resources.RawFRRConfigs {
				resources.RawFRRConfigs[i].Namespace = testNamespace
			}
			Expect(Updater.Update(resources, testNamespace != "")).To(Succeed())

			By("Comparing running configs after Underlay was deployed")
			if testNamespace == "" {
				Eventually(func() error {
					runningConfigsAfter, err := getRunningConfigs(cs)
					if err != nil {
						return err
					}
					nodesBefore := slices.Collect(maps.Keys(runningConfigsBefore))
					slices.Sort(nodesBefore)
					nodesAfter := slices.Collect(maps.Keys(runningConfigsAfter))
					slices.Sort(nodesAfter)

					if !slices.Equal(nodesBefore, nodesAfter) {
						return fmt.Errorf("unexpected error - node names do not match. Before: %+v; after: %+v",
							nodesBefore, nodesAfter)
					}

					for node := range runningConfigsBefore {
						if runningConfigsBefore[node] == runningConfigsAfter[node] {
							return fmt.Errorf("expected change of running config for node %q, but got none\nbefore:\n%+v\nafter:\n%+v",
								node,
								runningConfigsBefore[node],
								runningConfigsAfter[node])
						}
					}
					return nil
				}).WithPolling(3 * time.Second).WithTimeout(eventuallySeconds * time.Second).Should(Succeed())
				return
			}
			Consistently(func() error {
				runningConfigsAfter, err := getRunningConfigs(cs)
				if err != nil {
					return err
				}
				if !maps.Equal(runningConfigsBefore, runningConfigsAfter) {
					return fmt.Errorf("running configs before != after\nbefore:\n%+v\nafter:\n%+v",
						runningConfigsBefore,
						runningConfigsAfter)
				}
				return nil
			}).WithPolling(3 * time.Second).WithTimeout(consistentlySeconds * time.Second).Should(Succeed())
		},
			Entry("l3vpns in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vpns"), ""),
			Entry("l3vpns in tenant namespace are ignored",
				generatePERouterConfig("l3vpns"), testNamespace),
			Entry("l3vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vnis"), ""),
			Entry("l3vnis in tenant namespace are ignored",
				generatePERouterConfig("l3vnis"), testNamespace),
			Entry("l3vnis with l2vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vnis-with-l2vnis"), ""),
			Entry("l3vnis with l2vnis in tenant namespace are ignored",
				generatePERouterConfig("l3vnis-with-l2vnis"), testNamespace),
			Entry("l3vpns with l2vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vpns-with-l2vnis"), ""),
			Entry("l3vpns with l2vnis in tenant namespace are ignored",
				generatePERouterConfig("l3vpns-with-l2vnis"), testNamespace),
			Entry("l3passthroughs in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3passthroughs"), ""),
			Entry("l3passthroughs in tenant namespace are ignored",
				generatePERouterConfig("l3passthroughs"), testNamespace),
			/*Entry("l2trunks with l2vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l2trunks-with-l2vnis"), ""),
			Entry("l2trunks with l2vnis in tenant namespace are ignored",
				generatePERouterConfig("l2trunks-with-l2vnis"), testNamespace),*/
			Entry("rawfrrconfigs in openperouter namespace trigger a configuration change",
				generatePERouterConfig("rawfrrconfigs"), ""),
			Entry("rawfrrconfigs in tenant namespace are ignored",
				generatePERouterConfig("rawfrrconfigs"), testNamespace),
		)
	})
})

func getRunningConfigs(cs clientset.Interface) (map[string]string, error) {
	freshRouters, err := openperouter.Get(cs, HostMode)
	if err != nil {
		return nil, err
	}
	if err := openperouter.AreReady(freshRouters); err != nil {
		return nil, err
	}
	runningConfigs := make(map[string]string)
	for router := range freshRouters.GetExecutors() {
		runningConfig, err := frr.RunningConfig(router)
		if err != nil {
			return nil, err
		}
		runningConfigs[router.NodeName()] = runningConfig
	}
	return runningConfigs, nil
}

// getStableRunningConfigs returns the running configs of all routers once
// they stayed identical for minStable. Every observed change restarts the
// stability timer, so nodes that are still converging keep the baseline
// unstable instead of letting a test compare against a transient
// configuration.
func getStableRunningConfigs(cs clientset.Interface, minStable, timeout time.Duration) map[string]string {
	var (
		last        map[string]string
		stableSince time.Time
	)
	Eventually(func() error {
		fresh, err := getRunningConfigs(cs)
		if err != nil {
			return err
		}
		if last == nil || !maps.Equal(last, fresh) {
			last = fresh
			stableSince = time.Now()
			return fmt.Errorf("running configs not stable for %s yet", minStable)
		}
		if stable := time.Since(stableSince); stable < minStable {
			return fmt.Errorf("running configs stable for only %s of the required %s", stable, minStable)
		}
		return nil
	}).ProbeEvery(3 * time.Second).WithTimeout(timeout).Should(Succeed())
	return last
}

// generatePERouterConfig returns the minimum valid set of resources
// for the given configuration name, borrowed from the e2e test that exercises
// it, to trigger a configuration change of the perouter when created in the
// openperouter namespace.
func generatePERouterConfig(configurationName string) config.Resources {
	// l3vpnRoutes: an L3VPN without explicit export route targets.
	l3vpnRed := v1alpha1.L3VPN{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VPNSpec{
			VRF: "red",
			HostSession: &v1alpha1.HostSession{
				ASN:        64514,
				HostASN:    new(int64(64515)),
				LocalCIDRs: []string{"192.169.10.0/24"},
			},
			RDAssignedNumber: 100,
			ImportRTs:        []v1alpha1.RouteTarget{"64520:100"},
		},
	}

	// evpnL2: an L3VNI with no host session.
	l3vniRed := v1alpha1.L3VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VNISpec{
			VRF: "red",
			VNI: 100,
		},
	}

	linuxBridgeHostMaster := &v1alpha1.HostMaster{
		Type: v1alpha1.LinuxBridge,
		LinuxBridge: &v1alpha1.LinuxBridgeConfig{
			Lifecycle: v1alpha1.BridgeLifecycleManaged,
		},
	}

	// evpnL2: an L2VNI attached to an L3VNI via a managed linux bridge.
	l2vniOnL3VNI := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red110",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			RoutingDomain: l3vniRoutingDomain("red"),
			VNI:           110,
			HostMaster:    linuxBridgeHostMaster,
		},
	}

	// mixedL3VPNL3VNI: an L2VNI attached to an L3VPN via a managed linux
	// bridge, with a distributed anycast gateway.
	l2vniOnL3VPN := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red110",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			RoutingDomain: l3vpnRoutingDomain("red"),
			VNI:           110,
			HostMaster:    linuxBridgeHostMaster,
			GatewayIPs:    []string{"192.171.24.1/24"},
		},
	}

	// passthroughRoutes: an L3Passthrough with its host session.
	l3passthroughRed := v1alpha1.L3Passthrough{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "passthrough",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3PassthroughSpec{
			HostSession: v1alpha1.HostSession{
				ASN:        64514,
				HostASN:    new(int64(64515)),
				LocalCIDRs: []string{"192.169.10.0/24"},
			},
		},
	}

	// l2trunk: an SR-IOV trunk carrying a tagged L2VNI. The L2VNI rides
	// the trunk of the L3VNI's routing domain.
	l2trunkSRIOV := v1alpha1.L2Trunk{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sriov-trunk",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2TrunkSpec{
			Type: v1alpha1.L2TrunkTypeSRIOV,
			SRIOV: &v1alpha1.SRIOVTrunkConfig{
				PFName:  "toleafkind1",
				VFIndex: new(int32(1)),
			},
		},
	}

	l2vniOnTrunk := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "tenant-a",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			VNI:           110,
			RoutingDomain: l3vniRoutingDomain("red"),
			GatewayIPs:    []string{"10.110.0.1/24"},
			Trunk: &v1alpha1.L2TrunkReference{
				Name: "sriov-trunk",
				VLAN: v1alpha1.VLANConfig{Tag: 33},
			},
		},
	}

	// rawConfig: a raw FRR config snippet.
	rawFRRConfig := v1alpha1.RawFRRConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-raw-config",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.RawFRRConfigSpec{
			RawConfig: "ip prefix-list raw-test-list seq 10 permit 10.111.0.0/16",
		},
	}

	configurations := map[string]config.Resources{
		"l3vpns": {
			L3VPNs: []v1alpha1.L3VPN{l3vpnRed},
		},
		"l3vnis": {
			L3VNIs: []v1alpha1.L3VNI{l3vniRed},
		},
		"l3vnis-with-l2vnis": {
			L3VNIs: []v1alpha1.L3VNI{l3vniRed},
			L2VNIs: []v1alpha1.L2VNI{l2vniOnL3VNI},
		},
		"l3vpns-with-l2vnis": {
			L3VPNs: []v1alpha1.L3VPN{l3vpnRed},
			L2VNIs: []v1alpha1.L2VNI{l2vniOnL3VPN},
		},
		"l3passthroughs": {
			L3Passthrough: []v1alpha1.L3Passthrough{l3passthroughRed},
		},
		"l2trunks-with-l2vnis": {
			L3VNIs:   []v1alpha1.L3VNI{l3vniRed},
			L2Trunks: []v1alpha1.L2Trunk{l2trunkSRIOV},
			L2VNIs:   []v1alpha1.L2VNI{l2vniOnTrunk},
		},
		"rawfrrconfigs": {
			RawFRRConfigs: []v1alpha1.RawFRRConfig{rawFRRConfig},
		},
	}

	resources, ok := configurations[configurationName]
	if !ok {
		panic(fmt.Sprintf("unknown configuration name %q, want one of %v",
			configurationName, slices.Sorted(maps.Keys(configurations))))
	}
	return resources
}
