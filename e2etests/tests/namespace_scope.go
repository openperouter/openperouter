// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/frr"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	operatorapi "github.com/openperouter/openperouter/operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientset "k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("OpenPERouter operator ignores resources in tenant namespaces", OperatorOnly, Ordered, func() {
	var (
		cs                 clientset.Interface
		operatorDaemonsets = []string{"controller", "router"}
	)

	const (
		testNamespace            = "test-namespace-operator"
		openPERouterCRName       = "openperouter"
		operatorPodLabelSelector = "app=operator"
		operatorContainerName    = "operator"
		consistentlySeconds      = 30
	)

	BeforeAll(func() {
		cs = k8sclient.New()
	})

	BeforeEach(func() {
		By(fmt.Sprintf("Creating namespace %s", testNamespace))
		_, err := k8s.CreateNamespace(cs, testNamespace)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		dumpIfFails(cs, testNamespace)

		By(fmt.Sprintf("Deleting namespace %s", testNamespace))
		Expect(k8s.DeleteNamespace(cs, testNamespace)).To(Succeed())
	})

	It("Ignores OpenPERouter CR in tenant namespace", func() {
		By("Taking a snapshot of the operator logs")
		logsBefore, err := getPodLogs(cs, openperouter.Namespace, operatorPodLabelSelector, operatorContainerName)
		Expect(err).NotTo(HaveOccurred())

		By(fmt.Sprintf("Creating OpenPERouter CR in namespace %s", testNamespace))
		Expect(createOpenPERouterCR(testNamespace, openPERouterCRName)).To(Succeed())

		By(fmt.Sprintf("Checking that neither ds controller nor ds router are created in namespace %s", testNamespace))
		Consistently(func() error {
			return checkNoOperatorDaemonsets(cs, testNamespace, operatorDaemonsets)
		}).WithPolling(3 * time.Second).WithTimeout(consistentlySeconds * time.Second).Should(Succeed())

		By("Checking logs of the operator pod")
		logsAfter, err := getPodLogs(cs, openperouter.Namespace, operatorPodLabelSelector, operatorContainerName)
		Expect(err).NotTo(HaveOccurred())
		// The operator must not reconcile the tenant CR, so its namespaced
		// name must not figure in the logs produced since the snapshot.
		newLogs := strings.TrimPrefix(logsAfter, logsBefore)
		Expect(strings.Contains(strings.ToLower(newLogs),
			strings.ToLower(fmt.Sprintf("%s/%s", testNamespace, openPERouterCRName)))).To(BeFalse(),
			"operator logs must not mention %s/%s:\n%s", testNamespace, openPERouterCRName, newLogs)
	})

})

var _ = Describe("OpenPERouter ignores resources in tenant namespaces", Ordered, func() {
	var (
		cs                  clientset.Interface
		router              openperouter.RouterExecutor // Focusing on a single router is enough for these tests.
		runningConfigBefore string
	)

	const (
		testNamespace     = "test-namespace"
		minStableSeconds  = 15
		eventuallySeconds = 120
	)

	BeforeAll(func() {
		By("Deleting all resources inside openperouter namespace")
		Expect(Updater.CleanAll()).To(Succeed())

		By("Waiting for all underlays to be deleted")
		Eventually(Updater.IsUnderlayClean).ProbeEvery(5 * time.Second).WithTimeout(120 * time.Second).Should(Succeed())

		cs = k8sclient.New()
		routers, err := openperouter.Get(cs, HostMode)
		Expect(err).NotTo(HaveOccurred())
		router, err = openperouter.FirstRouter(routers)
		Expect(err).NotTo(HaveOccurred())
	})

	BeforeEach(func() {
		By(fmt.Sprintf("Creating namespace %s", testNamespace))
		_, err := k8s.CreateNamespace(cs, testNamespace)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		dumpIfFails(cs, testNamespace)

		By(fmt.Sprintf("Deleting namespace %s", testNamespace))
		Expect(k8s.DeleteNamespace(cs, testNamespace)).To(Succeed())
	})

	Context("Without preexisting underlay", func() {
		BeforeEach(func() {
			By("Waiting for the running configs to stabilize at start of test and capturing baseline")
			runningConfigBefore = getStableRunningConfig(router, minStableSeconds*time.Second, eventuallySeconds*time.Second)
		})

		It("Ignores Underlay in tenant namespace", func() {
			By(fmt.Sprintf("Creating Underlay in namespace %s", testNamespace))
			underlay := infra.Underlay(infra.Default)
			underlay.Namespace = testNamespace
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{
					underlay,
				},
			})).To(Succeed())

			expectRunningConfigToBeStable(router, runningConfigBefore, minStableSeconds*time.Second,
				eventuallySeconds*time.Second)
		})
	})

	Context("With Underlay in openperouter-namespace", func() {
		BeforeEach(func() {
			By("Creating Underlay in openperouter namespace")
			underlay := infra.Underlay(infra.SRv6)
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{
					underlay,
				},
			})).To(Succeed())

			By("Waiting for the running configs to stabilize at start of test and capturing baseline")
			runningConfigBefore = getStableRunningConfig(router, minStableSeconds*time.Second, eventuallySeconds*time.Second)
		})

		AfterEach(func() {
			By("Deleting all resources inside openperouter namespace")
			Expect(Updater.CleanAll()).To(Succeed())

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
			Expect(Updater.Update(resources)).To(Succeed())

			if testNamespace == "" {
				expectRunningConfigToChange(router, runningConfigBefore, eventuallySeconds*time.Second)
				return
			}
			expectRunningConfigToBeStable(router, runningConfigBefore, minStableSeconds*time.Second,
				eventuallySeconds*time.Second)
		},
			Entry("l3vnis with l2vnis, passthroughs and rawfrrconfigs in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vnis-with-l2vnis-passthroughs-rawfrrconfigs"), ""),
			Entry("l3vnis with l2vnis, passthroughs and rawfrrconfigs in tenant namespace are ignored",
				generatePERouterConfig("l3vnis-with-l2vnis-passthroughs-rawfrrconfigs"), testNamespace),
			Entry("l3vpns with l2vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l3vpns-with-l2vnis"), ""),
			Entry("l3vpns with l2vnis in tenant namespace are ignored",
				generatePERouterConfig("l3vpns-with-l2vnis"), testNamespace),
			// L2Trunks are currently only supported with the grout datapath.
			// Disabled until https://github.com/openperouter/openperouter/issues/1048 is fixed.
			Entry("l2trunks with l2vnis in openperouter namespace trigger a configuration change",
				generatePERouterConfig("l2trunks-with-l2vnis"), "", GroutOnly, NonOperatorOnly),
			Entry("l2trunks with l2vnis in tenant namespace are ignored",
				generatePERouterConfig("l2trunks-with-l2vnis"), testNamespace, GroutOnly, NonOperatorOnly),
		)
	})
})

// getStableRunningConfig returns the running config of the router once it
// stayed identical for minStable. Every observed change restarts the
// stability timer, so a router that is still converging keeps the baseline
// unstable instead of letting a test compare against a transient
// configuration.
func getStableRunningConfig(router openperouter.RouterExecutor, minStable,
	timeout time.Duration) string {
	var (
		last        string
		stableSince *time.Time
	)
	Eventually(func() error {
		fresh, err := frr.RunningConfig(router)
		if err != nil {
			return fmt.Errorf("router %q, err: %w", router.Name(), err)
		}
		if stableSince == nil || last != fresh {
			last = fresh
			stableSince = new(time.Now())
			return fmt.Errorf("running config not stable for %s yet", minStable)
		}
		if stable := time.Since(*stableSince); stable < minStable {
			return fmt.Errorf("running config stable for only %s of the required %s", stable, minStable)
		}
		return nil
	}).ProbeEvery(3 * time.Second).WithTimeout(timeout).Should(Succeed())
	return last
}

// expectRunningConfigToBeStable takes a second sample of the running configuration via getStableRunningConfig.
// It then compares the baseline to the new running configuration and expects them to be the same. We cannot use
// Consistently, because the sample collection may fail intermittently due to unrelated FRR bugs
// (often null pointer exceptions leading to crashes + restarts + container not ready states).
func expectRunningConfigToBeStable(router openperouter.RouterExecutor, baseline string,
	minStable time.Duration, timeout time.Duration) {
	By("Collecting stable running config after")
	runningConfigAfter := getStableRunningConfig(router, minStable, timeout)

	By("Comparing running config after to baseline and expecting them to match")
	Expect(baseline).To(Equal(runningConfigAfter))
}

// expectRunningConfigToChange tries to get a new sample of the running configuration, and once it succeeds it compares
// the baseline to the new sample. It expects the running configuration to be different from the baseline, otherwise
// it will try again for eventuallyTimeout.
func expectRunningConfigToChange(router openperouter.RouterExecutor, baseline string,
	eventuallyTimeout time.Duration) {
	By("Comparing new running sample to baseline and expecting them to eventually be different")
	Eventually(func() error {
		runningConfigAfter, err := frr.RunningConfig(router)
		if err != nil {
			return fmt.Errorf("router %q, err: %w", router.Name(), err)
		}
		if baseline == runningConfigAfter {
			return fmt.Errorf("expected change of running config, but got none\nbefore:\n%s\nafter:\n%s",
				baseline, runningConfigAfter)
		}
		return nil
	}).WithPolling(3 * time.Second).WithTimeout(eventuallyTimeout).Should(Succeed())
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
		"l3vnis-with-l2vnis-passthroughs-rawfrrconfigs": {
			L3VNIs:        []v1alpha1.L3VNI{l3vniRed},
			L2VNIs:        []v1alpha1.L2VNI{l2vniOnL3VNI},
			L3Passthrough: []v1alpha1.L3Passthrough{l3passthroughRed},
			RawFRRConfigs: []v1alpha1.RawFRRConfig{rawFRRConfig},
		},
		"l3vpns-with-l2vnis": {
			L3VPNs: []v1alpha1.L3VPN{l3vpnRed},
			L2VNIs: []v1alpha1.L2VNI{l2vniOnL3VPN},
		},
		"l2trunks-with-l2vnis": {
			L3VNIs:   []v1alpha1.L3VNI{l3vniRed},
			L2Trunks: []v1alpha1.L2Trunk{l2trunkSRIOV},
			L2VNIs:   []v1alpha1.L2VNI{l2vniOnTrunk},
		},
	}

	resources, ok := configurations[configurationName]
	if !ok {
		panic(fmt.Sprintf("unknown configuration name %q, want one of %v",
			configurationName, slices.Sorted(maps.Keys(configurations))))
	}
	return resources
}

// createOpenPERouterCR creates the OpenPERouter CR in the given namespace.
func createOpenPERouterCR(namespace, name string) error {
	scheme := runtime.NewScheme()
	if err := operatorapi.AddToScheme(scheme); err != nil {
		return fmt.Errorf("failed to register the OpenPERouter API scheme: %w", err)
	}

	restConfig, err := k8sclient.RestConfig()
	if err != nil {
		return fmt.Errorf("failed to get the rest config: %w", err)
	}
	cli, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("failed to create the client: %w", err)
	}

	instance := &operatorapi.OpenPERouter{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: operatorapi.OpenPERouterSpec{
			LogLevel: new(operatorapi.LogLevelDebug),
		},
	}
	if err := cli.Create(context.Background(), instance); err != nil {
		return fmt.Errorf("failed to create the OpenPERouter CR in namespace %s: %w", namespace, err)
	}
	return nil
}

// checkNoOperatorDaemonsets returns an error when any of the given daemonsets
// exists in the given namespace.
func checkNoOperatorDaemonsets(cs clientset.Interface, namespace string, daemonsets []string) error {
	for _, name := range daemonsets {
		_, err := cs.AppsV1().DaemonSets(namespace).Get(context.Background(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to get daemonset %s/%s: %w", namespace, name, err)
		}
		return fmt.Errorf("daemonset %s/%s must not exist", namespace, name)
	}
	return nil
}

// getPodLogs returns the logs of the single pod matching the label
// selector in the given namespace.
func getPodLogs(cs clientset.Interface, namespace, podLabelSelector, containerName string) (string, error) {
	pods, err := k8s.PodsForLabel(cs, namespace, podLabelSelector)
	if err != nil {
		return "", fmt.Errorf("failed to find pods with label %s in namespace %s: %w", podLabelSelector, namespace, err)
	}
	if len(pods) > 1 {
		names := make([]string, 0, len(pods))
		for _, pod := range pods {
			names = append(names, pod.Name)
		}
		return "", fmt.Errorf("expected one pod with label %s in namespace %s, got %d: %v", podLabelSelector, namespace, len(pods), names)
	}

	logs, err := k8s.PodLogs(cs, pods[0], corev1.PodLogOptions{Container: containerName})
	if err != nil {
		return "", fmt.Errorf("failed to get the logs of pod %s: %w", pods[0].Name, err)
	}
	return logs, nil
}
