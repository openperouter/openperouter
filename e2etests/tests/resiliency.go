// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/executor"
	"github.com/openperouter/openperouter/e2etests/pkg/frr"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	"github.com/openperouter/openperouter/e2etests/pkg/url"
	"github.com/openperouter/openperouter/e2etests/pkg/validate"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const resiliencyNetnsPath = "/var/run/netns/perouter"

var _ = Describe("Alpha: Named netns and kernel objects survive FRR crash", Ordered, func() {
	var cs clientset.Interface
	var routers openperouter.Routers

	vniRed := v1alpha1.L3VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VNISpec{
			VRF: "red",
			VNI: 100,
		},
	}

	l2VniRed := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red110",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			RoutingDomain: l3vniRoutingDomain("red"),
			VNI:           110,
			HostMaster: &v1alpha1.HostMaster{
				Type: "LinuxBridge",
				LinuxBridge: &v1alpha1.LinuxBridgeConfig{
					Lifecycle: v1alpha1.BridgeLifecycleManaged,
				},
			},
		},
	}

	BeforeAll(func() {
		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())

		cs = k8sclient.New()
		Eventually(func() error {
			routers, err = openperouter.Get(cs, HostMode)
			if err != nil {
				return err
			}
			return openperouter.AreReady(routers)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())

		routers.Dump(GinkgoWriter)

		err = Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{
				infra.Underlay(infra.Default),
			},
		})
		Expect(err).NotTo(HaveOccurred())

		Expect(infra.LeafAConfig.RedistributeConnected()).To(Succeed())
		Expect(infra.LeafBConfig.RedistributeConnected()).To(Succeed())

		err = Updater.Update(config.Resources{
			L3VNIs: []v1alpha1.L3VNI{vniRed},
			L2VNIs: []v1alpha1.L2VNI{l2VniRed},
		})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the controller to provision VRF, bridge, and VXLAN interfaces in the named netns")
		nodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		for _, node := range nodes {
			nodeName := node.Name
			for _, ifType := range []string{"vrf", "bridge", "vxlan"} {
				Eventually(func(g Gomega) {
					present, err := openperouter.NamedNetnsHasInterfaceType(nodeName, ifType)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(present).To(BeTrue(), "interface type %s not yet present in named netns on node %s", ifType, nodeName)
				}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
			}
		}
	})

	AfterEach(func() {
		dumpIfFails(cs)
	})

	AfterAll(func() {
		dumpUnderlayVeths(cs, "Alpha AfterAll before cleanup")
		Expect(infra.LeafAConfig.Reset()).To(Succeed())
		Expect(infra.LeafBConfig.Reset()).To(Succeed())
		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())
		By("waiting for all router pods to be ready")
		Eventually(func(g Gomega) {
			pods, err := openperouter.RouterPods(cs)
			g.Expect(err).NotTo(HaveOccurred())
			for _, p := range pods {
				g.Expect(k8s.PodIsReady(p)).To(BeTrue(), "pod %s must be ready", p.Name)
			}
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
	})

	It("should preserve named netns at /var/run/netns/perouter when FRR process crashes", func() {
		nodes := allNodes(cs)
		routerPods, err := openperouter.RouterPodsForNodes(cs, nodes)
		Expect(err).NotTo(HaveOccurred())
		Expect(routerPods).To(HaveLen(len(nodes)), "expected one router pod per selected node")
		routerPod := routerPods[0]
		nodeName := routerPod.Spec.NodeName

		By("verifying named netns exists before crash")
		exists, err := openperouter.NamedNetnsExists(nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue(), "named netns must exist before FRR crash")

		By("verifying kernel objects exist before crash")
		for _, ifType := range []string{"vrf", "bridge", "vxlan"} {
			present, err := openperouter.NamedNetnsHasInterfaceType(nodeName, ifType)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeTrue(), "interface type %s must exist before crash", ifType)
		}

		By("killing the FRR container entrypoint process")
		frrExec := executor.ForPod(openperouter.Namespace, routerPod.Name, "frr")
		killFRREntrypoint(frrExec)

		By("immediately asserting named netns and kernel objects survived the crash")
		exists, err = openperouter.NamedNetnsExists(nodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue(), "named netns must survive FRR crash immediately")

		for _, ifType := range []string{"vrf", "bridge", "vxlan"} {
			present, err := openperouter.NamedNetnsHasInterfaceType(nodeName, ifType)
			Expect(err).NotTo(HaveOccurred())
			Expect(present).To(BeTrue(), "interface type %s must survive FRR crash immediately", ifType)
		}

		By("waiting for the FRR container to restart and become ready")
		Eventually(func(g Gomega) []v1.PodCondition {
			pod, err := cs.CoreV1().Pods(openperouter.Namespace).Get(context.Background(), routerPod.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			return pod.Status.Conditions
		}).
			WithTimeout(2*time.Minute).
			WithPolling(time.Second).
			Should(
				ContainElement(
					SatisfyAll(
						HaveField("Type", Equal(v1.PodReady)),
						HaveField("Status", Equal(v1.ConditionTrue)),
					),
				),
				"router pod should become ready after FRR restart",
			)

		By("waiting for BGP sessions to re-establish")
		neighborIP, err := infra.NeighborIP(infra.KindLeaf, nodeName)
		Expect(err).NotTo(HaveOccurred())
		validate.SessionWithNeighbor(
			executor.ForContainer(infra.KindLeaf),
			validate.SessionParameters{
				FromName:    infra.KindLeaf,
				ToName:      nodeName,
				NeighborIP:  neighborIP,
				Established: Established,
			},
		)
	})
})

// allNodes returns all Kubernetes nodes.
func allNodes(cs clientset.Interface) []v1.Node {
	nodes, err := k8s.GetNodes(cs)
	Expect(err).NotTo(HaveOccurred())
	return nodes
}

// killFRREntrypoint kills the tini/docker-start entrypoint process inside the given FRR container.
// A DeferCleanup is NOT registered; callers are responsible for waiting on pod restart.
func killFRREntrypoint(frrExec executor.Executor) {
	GinkgoHelper()
	// awk: in each line, search for the line starting with 'Name:'' and save the value to 'n'.
	// If the value of n is 'tini' and if one of the lines starts with 'Pid:', print that value.
	searchExpr := `awk '$1=="Name:" {n=$2}; $1=="Pid:" && n=="tini" {print $2}' /proc/*/status`

	var frrPID string
	Eventually(func(g Gomega) {
		psOut, err := frrExec.Exec("/bin/bash", "-c", searchExpr)
		g.Expect(err).NotTo(HaveOccurred(), "failed to find FRR entrypoint PID")

		pids := strings.Split(strings.TrimSpace(psOut), "\n") // Always guaranteed to hold at the very least one empty elem.
		frrPID = strings.TrimSpace(pids[0])
		g.Expect(frrPID).NotTo(BeEmpty(), "FRR entrypoint PID should not be empty")
	}, 10*time.Second, time.Second).Should(Succeed())

	GinkgoWriter.Printf("killing PID %s\n", frrPID)
	output, err := frrExec.Exec("kill", frrPID)
	Expect(err).NotTo(HaveOccurred(), "failed to kill FRR process %q: %v", frrPID, output)
}

var _ = Describe("Beta: Named netns auto-rebuilds after deletion", Ordered, func() {
	var cs clientset.Interface

	vniRed := v1alpha1.L3VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VNISpec{
			VRF: "red",
			VNI: 100,
		},
	}

	l2VniRed := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "red110",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			RoutingDomain: l3vniRoutingDomain("red"),
			VNI:           110,
			HostMaster: &v1alpha1.HostMaster{
				Type: "LinuxBridge",
				LinuxBridge: &v1alpha1.LinuxBridgeConfig{
					Lifecycle: v1alpha1.BridgeLifecycleManaged,
				},
			},
		},
	}

	BeforeAll(func() {
		cs = k8sclient.New()

		err := Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())

		By("waiting for all router pods to be ready after cleanup")
		Eventually(func() error {
			routers, err := openperouter.Get(cs, HostMode)
			if err != nil {
				return err
			}
			return openperouter.AreReady(routers)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())

		underlayWithGR := infra.Underlay(infra.Default)
		underlayWithGR.Spec.GracefulRestart = &v1alpha1.GracefulRestartConfig{}

		err = Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{underlayWithGR},
		})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for all router pods to be ready")
		Eventually(func() error {
			routers, err := openperouter.Get(cs, HostMode)
			if err != nil {
				return err
			}
			return openperouter.AreReady(routers)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())

		Expect(infra.LeafAConfig.RedistributeConnected()).To(Succeed())
		Expect(infra.LeafBConfig.RedistributeConnected()).To(Succeed())
		By("configuring leafkind with BGP graceful-restart and next-hop-self")
		nodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())

		err = infra.LeafKind1Config.UpdateConfig(
			nodes,
			infra.LeafKindConfiguration{
				ASN:              infra.LeafKind1Config.ASN,
				SpinePeerAddress: infra.LeafKind1Config.SpinePeerAddress,
				PERouterASN:      64514,
				NextHopSelf:      true,
			},
		)

		Expect(err).NotTo(HaveOccurred())

		By("waiting for BGP sessions to establish after underlay creation")
		leafExec := executor.ForContainer(infra.KindLeaf)
		for _, node := range nodes {
			neighborIP, err := infra.NeighborIP(infra.KindLeaf, node.Name)
			Expect(err).NotTo(HaveOccurred())
			validate.SessionWithNeighbor(
				leafExec,
				validate.SessionParameters{
					FromName:    infra.KindLeaf,
					ToName:      node.Name,
					NeighborIP:  neighborIP,
					Established: Established,
				},
			)
		}
	})

	AfterAll(func() {
		dumpUnderlayVeths(cs, "Beta AfterAll before cleanup")
		Expect(infra.LeafAConfig.Reset()).To(Succeed())
		Expect(infra.LeafBConfig.Reset()).To(Succeed())

		By("resetting leafkind config to defaults")
		nodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		Expect(infra.LeafKind1Config.UpdateConfig(nodes, infra.LeafKindConfiguration{})).To(Succeed())
		Expect(infra.LeafKind2Config.UpdateConfig(nodes, infra.LeafKindConfiguration{})).To(Succeed())

		err = Updater.CleanAll()
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			return infra.FabricRetainsNoClusterRoute(nodes)
		}, 8*time.Minute, 5*time.Second).Should(Succeed())

		By("waiting for all router pods to be ready after cleanup")
		Eventually(func() error {
			routers, err := openperouter.Get(cs, HostMode)
			if err != nil {
				return err
			}
			return openperouter.AreReady(routers)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())
	})

	const testNamespace = "test-namespace-rebuild"

	AfterEach(func() {
		dumpIfFails(cs, testNamespace)
		dumpUnderlayVeths(cs, "Beta AfterEach before cleanup")
		err := Updater.CleanButUnderlay()
		Expect(err).NotTo(HaveOccurred())
		if err := k8s.DeleteNamespace(cs, testNamespace); err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		By("waiting for all router pods to be ready")
		Eventually(func(g Gomega) {
			pods, err := openperouter.RouterPods(cs)
			g.Expect(err).NotTo(HaveOccurred())
			for _, p := range pods {
				g.Expect(k8s.PodIsReady(p)).To(BeTrue(), "pod %s must be ready", p.Name)
			}
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
	})

	It("should auto-recover when the named netns is deleted via ip netns delete", func() {
		l2VniRedWithGateway := l2VniRed.DeepCopy()
		l2VniRedWithGateway.Spec.GatewayIPs = []string{"192.171.24.1/24"}

		err := Updater.Update(config.Resources{
			L3VNIs: []v1alpha1.L3VNI{vniRed},
			L2VNIs: []v1alpha1.L2VNI{*l2VniRedWithGateway},
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = k8s.CreateNamespace(cs, testNamespace)
		Expect(err).NotTo(HaveOccurred())

		nad, err := k8s.CreateMacvlanNad("110", testNamespace, "br-hs-110", []string{"192.171.24.1/24"})
		Expect(err).NotTo(HaveOccurred())

		nodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(nodes)).To(BeNumerically(">=", 1))

		By("creating the client pod")
		clientPod, err := k8s.CreateAgnhostPod(cs, "pod1", testNamespace,
			k8s.WithNad(nad.Name, testNamespace, []string{"192.171.24.2/24"}),
			k8s.OnNode(nodes[0].Name))
		Expect(err).NotTo(HaveOccurred())

		By("removing the default gateway via the primary interface")
		Expect(removeGatewayFromPod(clientPod)).To(Succeed())

		hostARedExecutor := executor.ForContainer("clab-kind-hostA_red")
		firstPodIP := "192.171.24.2"
		const port = "8090"
		hostPort := net.JoinHostPort(firstPodIP, port)
		urlStr := url.Format("http://%s/clientip", hostPort)

		By("waiting for BGP sessions to establish before traffic check")
		neighborIP, err := infra.NeighborIP(infra.KindLeaf, nodes[0].Name)
		Expect(err).NotTo(HaveOccurred())
		validate.SessionWithNeighbor(
			executor.ForContainer(infra.KindLeaf),
			validate.SessionParameters{
				FromName:    infra.KindLeaf,
				ToName:      nodes[0].Name,
				NeighborIP:  neighborIP,
				Established: Established,
			},
		)

		By("waiting for Type-5 prefix route to appear on the fabric before traffic check")
		waitForType5Route(executor.ForContainer(infra.KindLeaf), "192.171.24.0/24")

		By("verifying traffic works before netns deletion")
		Eventually(func() error {
			cmd := "curl"
			args := []string{"-sS", "--max-time", "3", urlStr}
			if _, err := hostARedExecutor.Exec(cmd, args...); err != nil {
				return fmt.Errorf("command failed: %s %v, err: %w", cmd, args, err)
			}
			return nil
		}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())

		By("identifying the router pod on clientPod's node")
		routerPods, err := openperouter.RouterPodsForNodes(
			cs, []v1.Node{k8s.NodeForPod(clientPod)},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(routerPods).To(HaveLen(1))
		routerPod := routerPods[0]
		nodeName := routerPod.Spec.NodeName
		oldPodUID := routerPod.UID

		By("deleting the named netns bind mount while the router pod is still running")
		Expect(openperouter.DeleteNamedNetns(nodeName)).To(Succeed())

		By("deleting the router pod so FRR exits and the netns is truly destroyed")
		err = cs.CoreV1().Pods(openperouter.Namespace).Delete(context.Background(), routerPod.Name, metav1.DeleteOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the old router pod to be fully terminated")
		Eventually(func() error {
			_, err := cs.CoreV1().Pods(openperouter.Namespace).Get(context.Background(), routerPod.Name, metav1.GetOptions{})
			return err
		}).WithTimeout(2*time.Minute).WithPolling(2*time.Second).Should(
			MatchError(apierrors.IsNotFound, "NOT FOUND"),
			"the router pod must be gone from the API",
		)

		By("waiting for check_veths to recreate the underlay veth destroyed by netns deletion")
		Eventually(func() bool {
			return openperouter.InterfacesExists(nodeName, infra.UnderlayInterfaceNames())
		}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(BeTrue())

		By("waiting for the controller to recreate the named netns")
		Eventually(func() (bool, error) {
			return openperouter.NamedNetnsExists(nodeName)
		}, 2*time.Minute, 2*time.Second).Should(BeTrue(), "controller must recreate named netns")

		By("waiting for all interface types to be recreated in the new netns")
		for _, ifType := range []string{"vrf", "bridge", "vxlan"} {
			Eventually(func() (bool, error) {
				return openperouter.NamedNetnsHasInterfaceType(nodeName, ifType)
			}, 2*time.Minute, 2*time.Second).Should(BeTrue(), "interface type %s must be recreated", ifType)
		}

		By("waiting for a new router pod to come up and become ready")
		Eventually(func(g Gomega) {
			newRouterPods, err := openperouter.RouterPodsForNodes(cs, []v1.Node{k8s.NodeForPod(routerPod)})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(newRouterPods).To(HaveLen(1))
			newPod := newRouterPods[0]
			g.Expect(newPod.UID).NotTo(Equal(oldPodUID), "a new router pod must be created after netns deletion")
			g.Expect(k8s.PodIsReady(newPod)).To(BeTrue(), "new router pod must be ready")
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		By("waiting for BGP sessions to re-establish")
		neighborIP, err = infra.NeighborIP(infra.KindLeaf, nodeName)
		Expect(err).NotTo(HaveOccurred())
		validate.SessionWithNeighbor(
			executor.ForContainer(infra.KindLeaf),
			validate.SessionParameters{
				FromName:    infra.KindLeaf,
				ToName:      nodeName,
				NeighborIP:  neighborIP,
				Established: Established,
			},
		)

		By("waiting for Type-5 prefix route to appear on the fabric")
		waitForType5Route(executor.ForContainer(infra.KindLeaf), "192.171.24.0/24")

		By("capturing pre-traffic diagnostic snapshot (rebuilt PE + leafkind state)")
		dumpPreTrafficState(cs, nodeName)

		By("waiting for bridge FDB entries on rebuilt PE before traffic check")
		rebuiltRouterPods, err := openperouter.RouterPodsForNodes(
			cs, []v1.Node{k8s.NodeForPod(routerPod)},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(rebuiltRouterPods).To(HaveLen(1))
		rebuiltPEExec := executor.ForPodInNamedNetns(rebuiltRouterPods[0].Namespace, rebuiltRouterPods[0].Name, "frr", resiliencyNetnsPath)
		Eventually(func(g Gomega) {
			out, err := rebuiltPEExec.Exec("bash", "-c", "bridge fdb show dev vni110")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(out).NotTo(BeEmpty(), "no FDB entries on vni110 — zebra has not programmed any remote MACs")
			g.Expect(out).To(ContainSubstring("dst"), "FDB entries exist but none have a remote VTEP destination")
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		By("verifying traffic works again after rebuild")
		Eventually(func() error {
			cmd := "curl"
			args := []string{"-sS", "--max-time", "3", urlStr}
			if _, err := hostARedExecutor.Exec(cmd, args...); err != nil {
				return fmt.Errorf("command failed: %s %v, err: %w", cmd, args, err)
			}
			return nil
		}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
	})

	It("should maintain stretched L2 traffic across nodes with minimal disruption when a router pod is deleted", func() {
		l2VniRedWithGateway := l2VniRed.DeepCopy()
		l2VniRedWithGateway.Spec.GatewayIPs = []string{"192.171.24.1/24"}

		err := Updater.Update(config.Resources{
			L3VNIs: []v1alpha1.L3VNI{vniRed},
			L2VNIs: []v1alpha1.L2VNI{*l2VniRedWithGateway},
		})
		Expect(err).NotTo(HaveOccurred())

		_, err = k8s.CreateNamespace(cs, testNamespace)
		Expect(err).NotTo(HaveOccurred())

		nad, err := k8s.CreateMacvlanNad("110", testNamespace, "br-hs-110", nil)
		Expect(err).NotTo(HaveOccurred())

		nodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(nodes)).To(BeNumerically(">=", 2), "stretched L2 test requires at least 2 nodes")

		const (
			serverIP = "192.171.24.2"
			clientIP = "192.171.24.3"
			subnet   = "/24"
			port     = "8090"
		)

		By("creating the server pod on node 0")
		serverPod, err := k8s.CreateAgnhostPod(cs, "server", testNamespace,
			k8s.WithNad(nad.Name, testNamespace, []string{serverIP + subnet}),
			k8s.OnNode(nodes[0].Name))
		Expect(err).NotTo(HaveOccurred())

		By("creating the client pod on node 1")
		clientPod, err := k8s.CreateAgnhostPod(cs, "client", testNamespace,
			k8s.WithNad(nad.Name, testNamespace, []string{clientIP + subnet}),
			k8s.OnNode(nodes[1].Name))
		Expect(err).NotTo(HaveOccurred())

		clientExec := executor.ForPod(clientPod.Namespace, clientPod.Name, "agnhost")
		hostPort := net.JoinHostPort(serverIP, port)
		urlStr := url.Format("http://%s/clientip", hostPort)

		DeferCleanup(func() {
			if !CurrentSpecReport().Failed() {
				return
			}
			leafExec := executor.ForContainer(infra.KindLeaf)
			out, err := leafExec.Exec("vtysh", "-c", "show bgp l2vpn evpn route type macip")
			if err != nil {
				GinkgoWriter.Printf("failed to dump leafkind Type-2 routes: %v\n", err)
			} else {
				GinkgoWriter.Printf("=== leafkind Type-2 EVPN routes ===\n%s\n", out)
			}
			out, err = leafExec.Exec("vtysh", "-c", "show evpn mac vni all")
			if err != nil {
				GinkgoWriter.Printf("failed to dump leafkind EVPN MACs: %v\n", err)
			} else {
				GinkgoWriter.Printf("=== leafkind EVPN MACs ===\n%s\n", out)
			}
		})

		dumpUnderlayVeths(cs, "stretched-L2 before traffic check")

		By("waiting for BGP sessions to establish on both nodes before traffic check")
		leafExec := executor.ForContainer(infra.KindLeaf)
		for _, node := range nodes {
			neighborIP, err := infra.NeighborIP(infra.KindLeaf, node.Name)
			Expect(err).NotTo(HaveOccurred())
			validate.SessionWithNeighbor(
				leafExec,
				validate.SessionParameters{
					FromName:    infra.KindLeaf,
					ToName:      node.Name,
					NeighborIP:  neighborIP,
					Established: Established,
				},
			)
		}

		By("verifying stretched L2 traffic works before router pod deletion")
		Eventually(func() error {
			_, err := clientExec.Exec("curl", "-sS", "--max-time", "2", urlStr)
			return err
		}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

		By("identifying the router pod on the server's node")
		routerPods, err := openperouter.RouterPodsForNodes(
			cs, []v1.Node{k8s.NodeForPod(serverPod)},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(routerPods).To(HaveLen(1))
		routerPod := routerPods[0]
		nodeName := routerPod.Spec.NodeName

		By("starting continuous traffic measurement")
		stopAndCount := measureTrafficLoss(clientExec, urlStr)

		By("deleting the router pod on the server's node")
		err = cs.CoreV1().Pods(openperouter.Namespace).Delete(context.Background(), routerPod.Name, metav1.DeleteOptions{})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for a new router pod to become ready")
		Eventually(func(g Gomega) {
			newRouterPods, err := openperouter.RouterPodsForNodes(cs, []v1.Node{k8s.NodeForPod(routerPod)})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(newRouterPods).To(HaveLen(1))
			newPod := newRouterPods[0]
			g.Expect(newPod.Name).NotTo(Equal(routerPod.Name), "a new router pod must be created")
			g.Expect(k8s.PodIsReady(newPod)).To(BeTrue(), "new router pod must be ready")
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		By("waiting for BGP sessions to re-establish")
		neighborIP, err := infra.NeighborIP(infra.KindLeaf, nodeName)
		Expect(err).NotTo(HaveOccurred())
		validate.SessionWithNeighbor(
			executor.ForContainer(infra.KindLeaf),
			validate.SessionParameters{
				FromName:    infra.KindLeaf,
				ToName:      nodeName,
				NeighborIP:  neighborIP,
				Established: Established,
			},
		)

		By("asserting stretched L2 disruption is within acceptable bounds during router pod deletion and recovery")
		result := stopAndCount()
		By(fmt.Sprintf("==> %s", result.String()))
		Expect(result.eval()).To(
			Succeed(),
			"curl failures exceeded threshold during router pod deletion and recovery (%d/%d failed). Failed timestamps: %+v",
			result.failCount,
			result.totalCount,
			result.failedTimestamps,
		)
	})
})

type trafficTestResult struct {
	failCount        int
	totalCount       int
	failedTimestamps []time.Time
}

func measureTrafficLoss(exec executor.Executor, urlStr string) func() trafficTestResult {
	var mu sync.Mutex
	var trafficTestCount trafficTestResult
	ctx, cancel := context.WithCancel(context.Background())
	DeferCleanup(cancel)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}
			_, err := exec.Exec("curl", "-sS", "--max-time", "2", urlStr)
			mu.Lock()
			if err != nil {
				trafficTestCount.failCount++
				trafficTestCount.failedTimestamps = append(trafficTestCount.failedTimestamps, time.Now())
			}
			trafficTestCount.totalCount++
			mu.Unlock()
			time.Sleep(300 * time.Millisecond)
		}
	}()
	return func() trafficTestResult {
		cancel()
		mu.Lock()
		defer mu.Unlock()
		return trafficTestCount
	}
}

func (tr trafficTestResult) eval() error {
	const maxAllowedFailures = 5
	if tr.totalCount == 0 {
		return fmt.Errorf("no traffic was measured")
	}
	if tr.failCount > maxAllowedFailures {
		return errors.New(tr.String())
	}
	return nil
}

func (tr trafficTestResult) String() string {
	return fmt.Sprintf("failed %d/%d times", tr.failCount, tr.totalCount)
}

func dumpUnderlayVeths(cs clientset.Interface, label string) {
	w := GinkgoWriter
	w.Printf("=== DIAG [%s]: underlay veth state ===\n", label)

	nodes, err := k8s.GetNodes(cs)
	if err != nil {
		w.Printf("DIAG [%s]: failed to list nodes: %v\n", label, err)
		return
	}

	for _, node := range nodes {
		nodeExec := executor.ForNode(node.Name)

		for _, iface := range []string{"toswitch1", "toswitch2"} {
			for _, loc := range []struct {
				desc string
				args []string
			}{
				{"default netns", []string{"ip", "-d", "link", "show", iface}},
				{"perouter netns", []string{"ip", "netns", "exec", "perouter", "ip", "-d", "link", "show", iface}},
			} {
				out, err := nodeExec.Exec(loc.args[0], loc.args[1:]...)
				if err != nil {
					w.Printf("DIAG [%s]: %s %s in %s: not found\n", label, node.Name, iface, loc.desc)
				} else {
					w.Printf("DIAG [%s]: %s %s in %s:\n%s\n", label, node.Name, iface, loc.desc, out)
				}
			}
		}
	}

	for _, port := range []string{"kindctrlpl1", "kindwrk1sw1", "kindwrk2sw1", "kindctrlpl2", "kindwrk1sw2", "kindwrk2sw2"} {
		out, err := executor.Host.Exec("ip", "-d", "link", "show", port)
		if err != nil {
			w.Printf("DIAG [%s]: bridge port %s: not found\n", label, port)
		} else {
			w.Printf("DIAG [%s]: bridge port %s:\n%s\n", label, port, out)
		}
	}
}

func dumpPreTrafficState(cs clientset.Interface, nodeName string) {
	w := GinkgoWriter

	routerPods, err := openperouter.RouterPodsForNodes(cs, []v1.Node{{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}})
	if err != nil || len(routerPods) == 0 {
		w.Printf("DIAG: cannot get rebuilt router pod on %s: %v\n", nodeName, err)
		return
	}
	peExec := executor.ForPodInNamedNetns(routerPods[0].Namespace, routerPods[0].Name, "frr", resiliencyNetnsPath)

	cfg, err := frr.RunningConfig(peExec)
	if err != nil {
		w.Printf("DIAG: rebuilt PE running-config error: %v\n", err)
	} else {
		w.Printf("=== DIAG: rebuilt PE (%s) running-config ===\n%s\n", routerPods[0].Name, cfg)
	}

	for _, cmd := range []struct {
		label string
		exec  executor.Executor
		args  []string
	}{
		{"rebuilt PE Type-5 routes", peExec, []string{"vtysh", "-c", "show bgp l2vpn evpn route type prefix"}},
		{"rebuilt PE Type-2 routes", peExec, []string{"vtysh", "-c", "show bgp l2vpn evpn route type macip"}},
		{"rebuilt PE ip neigh", peExec, []string{"bash", "-c", "ip neigh"}},
		{"leafkind Type-5 routes", executor.ForContainer(infra.KindLeaf), []string{"vtysh", "-c", "show bgp l2vpn evpn route type prefix"}},
		{"leafkind Type-2 routes", executor.ForContainer(infra.KindLeaf), []string{"vtysh", "-c", "show bgp l2vpn evpn route type macip"}},
		{"leafkind BGP neighbors", executor.ForContainer(infra.KindLeaf), []string{"vtysh", "-c", "show bgp neighbors"}},
		{"rebuilt PE bridge fdb (vni110)", peExec, []string{"bash", "-c", "bridge fdb show dev vni110"}},
		{"rebuilt PE bridge fdb (br-pe-110)", peExec, []string{"bash", "-c", "bridge fdb show dev br-pe-110"}},
	} {
		out, err := cmd.exec.Exec(cmd.args[0], cmd.args[1:]...)
		if err != nil {
			w.Printf("DIAG: %s error: %v\n", cmd.label, err)
		} else {
			w.Printf("=== DIAG: %s ===\n%s\n", cmd.label, out)
		}
	}
}

var _ = Describe("Configuration Resiliency", Ordered, func() {
	var cs clientset.Interface
	var nodes []v1.Node

	goodUnderlay := v1alpha1.Underlay{
		ObjectMeta: metav1.ObjectMeta{Name: "underlay", Namespace: openperouter.Namespace},
		Spec: v1alpha1.UnderlaySpec{
			ASN: 64514,
			Interfaces: []v1alpha1.UnderlayInterface{
				{Type: "NetworkDevice", NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "toswitch1"}},
			},
			Neighbors: []v1alpha1.Neighbor{
				{ASN: new(int64(64512)), Address: new("192.168.11.2")},
			},
			TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{CIDRs: []string{"100.65.0.0/24", "2001:db8:1234:5678::/64"}},
			ISIS: &v1alpha1.ISISConfig{
				BaseNet: "49.0001.0002.0003.0004.00", Level: new(int32(1)),
				Interfaces: []v1alpha1.ISISInterface{{Name: "toswitch1", IPFamily: new(v1alpha1.IPFamilyIPv6)}},
			},
			SRV6: &v1alpha1.SRV6Config{Locator: v1alpha1.SRV6Locator{BasePrefix: "fd00:0:32::/48", Format: "usid-f3216"}},
		},
	}

	goodL3VPN := v1alpha1.L3VPN{
		ObjectMeta: metav1.ObjectMeta{Name: "good-vpn", Namespace: openperouter.Namespace},
		Spec:       v1alpha1.L3VPNSpec{VRF: "good-vpn", RDAssignedNumber: 300, ImportRTs: []v1alpha1.RouteTarget{"64514:300"}},
	}

	goodPassthrough := v1alpha1.L3Passthrough{
		ObjectMeta: metav1.ObjectMeta{Name: "good-pt", Namespace: openperouter.Namespace},
		Spec: v1alpha1.L3PassthroughSpec{HostSession: v1alpha1.HostSession{
			ASN: 64514, HostASN: new(int64(64515)), LocalCIDRs: []string{"192.169.10.0/24"},
		}},
	}

	goodRawFRRConfig := v1alpha1.RawFRRConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "good-raw", Namespace: openperouter.Namespace},
		Spec:       v1alpha1.RawFRRConfigSpec{RawConfig: "ip prefix-list selector-test seq 10 permit 10.111.0.0/16"},
	}

	goodL3VNI := v1alpha1.L3VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "good-l3",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VNISpec{
			VRF: "good",
			VNI: 100,
		},
	}

	goodL2VNI := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "good-l2",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			VNI: 200,
		},
	}

	conflictL3VNI := v1alpha1.L3VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "l3-conflict",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L3VNISpec{
			VRF: "conflict",
			VNI: 300,
		},
	}

	conflictL2VNI := v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "l2-conflict",
			Namespace: openperouter.Namespace,
		},
		Spec: v1alpha1.L2VNISpec{
			VNI: 300,
		},
	}

	BeforeAll(func() {
		var err error
		cs = k8sclient.New()
		nodes, err = k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		Expect(len(nodes)).To(BeNumerically(">=", 1), "Expected at least 1 node, but got fewer")

		Expect(Updater.CleanAll()).To(Succeed())

		Expect(openperouter.DisableWebhooksForNamespace(cs, openperouter.Namespace)).To(Succeed())

		Expect(Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
		})).To(Succeed())
	})

	AfterAll(func() {
		Expect(openperouter.RestoreWebhooks(cs, openperouter.Namespace)).To(Succeed())

		Expect(Updater.CleanAll()).To(Succeed())

		Eventually(func() error {
			newRouters, err := openperouter.Get(cs, HostMode)
			if err != nil {
				return err
			}
			return openperouter.AreReady(newRouters)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())
	})

	AfterEach(func() {
		dumpIfFails(cs)
		Expect(Updater.CleanButUnderlay()).To(Succeed())

		Eventually(func(g Gomega) {
			expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionTrue)
			expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionFalse)
		}, time.Minute, time.Second).Should(Succeed())
	})

	Context("when resources have invalid node selectors", func() {
		AfterEach(func() {
			dumpIfFails(cs)
			badUnderlay := &v1alpha1.Underlay{ObjectMeta: metav1.ObjectMeta{
				Name: "bad-underlay", Namespace: openperouter.Namespace,
			}}
			Expect(client.IgnoreNotFound(Updater.Client().Delete(context.Background(), badUnderlay))).To(Succeed())
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
			})).To(Succeed())
		})
		It("should track resources with invalid node selectors in status", func() {
			goodSelector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "kubernetes.io/hostname", Operator: metav1.LabelSelectorOpExists},
			}}
			badSelector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "kubernetes.io/hostname", Operator: "InvalidOp"},
			}}
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{
					withSelector(goodUnderlay, goodUnderlay.Name, goodSelector),
					withSelector(goodUnderlay, "bad-underlay", badSelector),
				},
				L3VNIs: []v1alpha1.L3VNI{
					withSelector(goodL3VNI, goodL3VNI.Name, goodSelector),
					withSelector(goodL3VNI, "bad-l3", badSelector),
				},
				L2VNIs: []v1alpha1.L2VNI{
					withSelector(goodL2VNI, goodL2VNI.Name, goodSelector),
					withSelector(goodL2VNI, "bad-l2", badSelector),
				},
				L3VPNs: []v1alpha1.L3VPN{
					withSelector(goodL3VPN, goodL3VPN.Name, goodSelector),
					withSelector(goodL3VPN, "bad-vpn", badSelector),
				},
				L3Passthrough: []v1alpha1.L3Passthrough{
					withSelector(goodPassthrough, goodPassthrough.Name, goodSelector),
					withSelector(goodPassthrough, "bad-pt", badSelector),
				},
				RawFRRConfigs: []v1alpha1.RawFRRConfig{
					withSelector(goodRawFRRConfig, goodRawFRRConfig.Name, goodSelector),
					withSelector(goodRawFRRConfig, "bad-raw", badSelector),
				},
			})).To(Succeed())

			wantFailures := []v1alpha1.FailedResource{
				invalidSelectorFailure("Underlay", "bad-underlay"),
				invalidSelectorFailure("L3VNI", "bad-l3"),
				invalidSelectorFailure("L2VNI", "bad-l2"),
				invalidSelectorFailure("L3VPN", "bad-vpn"),
				invalidSelectorFailure("L3Passthrough", "bad-pt"),
				invalidSelectorFailure("RawFRRConfig", "bad-raw"),
			}
			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).To(Succeed())
				g.Expect(status.Status.FailedResources).To(ConsistOf(wantFailures))
				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionFalse)
				expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionTrue)
			}, 2*time.Minute, time.Second).Should(Succeed())
		})
	})

	Context("when L3VNI and L2VNI have the same VNI number", func() {
		It("should skip the conflicting L2VNI and configure the good resources", func() {
			Expect(Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{goodL3VNI, conflictL3VNI},
				L2VNIs: []v1alpha1.L2VNI{goodL2VNI, conflictL2VNI},
			})).To(Succeed())

			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status.Status.FailedResources).To(HaveLen(1))
				failed := status.Status.FailedResources[0]
				g.Expect(failed.Kind).To(Equal(v1alpha1.FailedResourceKind("L2VNI")))
				g.Expect(failed.Name).To(Equal("l2-conflict"))
				g.Expect(failed.Reason).To(Equal(v1alpha1.FailedResourceReasonValidationFailed))
				g.Expect(failed.Message).To(ContainSubstring("duplicate vni"))

				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionFalse)
				expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionTrue)
			}, time.Minute, time.Second).Should(Succeed())
		})
	})

	Context("when an L3VNI has an invalid route target", func() {
		It("should skip the L3VNI and cascade DependencyFailed to its L2VNIs", func() {
			badRTL3VNI := v1alpha1.L3VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bad-rt-l3",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L3VNISpec{
					VRF:       "cascade",
					VNI:       400,
					ExportRTs: []v1alpha1.RouteTarget{"invalid-rt"},
				},
			}

			cascadeL2VNI := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cascade-l2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					RoutingDomain: l3vniRoutingDomain("bad-rt-l3"),
					VNI:           401,
				},
			}

			Expect(Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{goodL3VNI, badRTL3VNI},
				L2VNIs: []v1alpha1.L2VNI{goodL2VNI, cascadeL2VNI},
			})).To(Succeed())

			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status.Status.FailedResources).To(HaveLen(2))

				failedByName := map[string]v1alpha1.FailedResource{}
				for _, f := range status.Status.FailedResources {
					failedByName[f.Name] = f
				}

				g.Expect(failedByName).To(HaveKey("bad-rt-l3"))
				g.Expect(failedByName["bad-rt-l3"].Kind).To(Equal(v1alpha1.FailedResourceKind("L3VNI")))
				g.Expect(failedByName["bad-rt-l3"].Reason).To(Equal(v1alpha1.FailedResourceReasonValidationFailed))

				g.Expect(failedByName).To(HaveKey("cascade-l2"))
				g.Expect(failedByName["cascade-l2"].Kind).To(Equal(v1alpha1.FailedResourceKind("L2VNI")))
				g.Expect(failedByName["cascade-l2"].Reason).To(Equal(v1alpha1.FailedResourceReasonDependencyFailed))
				g.Expect(failedByName["cascade-l2"].Message).To(ContainSubstring(`referenced L3VNI "bad-rt-l3" not found`))

				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionFalse)
			}, time.Minute, time.Second).Should(Succeed())
		})
	})

	Context("when an L2VNI references a VRF with no matching L3VNI", func() {
		It("should report DependencyFailed for the orphan L2VNI", func() {
			orphanL2VNI := v1alpha1.L2VNI{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "orphan-l2",
					Namespace: openperouter.Namespace,
				},
				Spec: v1alpha1.L2VNISpec{
					RoutingDomain: l3vniRoutingDomain("nonexistent"),
					VNI:           500,
				},
			}

			Expect(Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{goodL3VNI},
				L2VNIs: []v1alpha1.L2VNI{goodL2VNI, orphanL2VNI},
			})).To(Succeed())

			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status.Status.FailedResources).To(HaveLen(1))
				failed := status.Status.FailedResources[0]
				g.Expect(failed.Kind).To(Equal(v1alpha1.FailedResourceKind("L2VNI")))
				g.Expect(failed.Name).To(Equal("orphan-l2"))
				g.Expect(failed.Reason).To(Equal(v1alpha1.FailedResourceReasonDependencyFailed))
				g.Expect(failed.Message).To(ContainSubstring(`referenced L3VNI "nonexistent" not found`))

				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionFalse)
			}, time.Minute, time.Second).Should(Succeed())
		})
	})

	Context("when an L2VNI selects a node with no matching Underlay", func() {
		AfterEach(func() {
			dumpIfFails(cs)
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
			})).To(Succeed())
		})
		It("should report DependencyFailed and recover once an Underlay matches", func() {
			// The default Underlay selects every node; replace it with one that
			// excludes the target node, leaving the L2VNIs selecting it unmatched.
			exclusionSelector := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "kubernetes.io/hostname", Operator: metav1.LabelSelectorOpNotIn, Values: []string{nodes[0].Name}},
			}}
			l2Selector := &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/hostname": nodes[0].Name}}
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{withSelector(goodUnderlay, goodUnderlay.Name, exclusionSelector)},
				L2VNIs:    []v1alpha1.L2VNI{withSelector(goodL2VNI, "l2-missing-underlay", l2Selector)},
			})).To(Succeed())

			missingUnderlayFailure := func(name string) v1alpha1.FailedResource {
				return v1alpha1.FailedResource{
					Kind:    v1alpha1.FailedResourceKind("L2VNI"),
					Name:    name,
					Reason:  v1alpha1.FailedResourceReasonDependencyFailed,
					Message: "no Underlay selected for this node; L2VNI not configured",
				}
			}
			// red110 is the instance's cluster-wide L2VNI from the suite setup and
			// selects the target node too, so both are reported.
			wantFailures := []v1alpha1.FailedResource{missingUnderlayFailure("red110"), missingUnderlayFailure("l2-missing-underlay")}
			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).To(Succeed())
				g.Expect(status.Status.FailedResources).To(ConsistOf(wantFailures))
				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionFalse)
				expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionTrue)
			}, 2*time.Minute, time.Second).Should(Succeed())

			// A matching Underlay returns: the node recovers on its own.
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
			})).To(Succeed())
			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).To(Succeed())
				g.Expect(status.Status.FailedResources).To(BeEmpty())
				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionTrue)
				expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionFalse)
			}, 2*time.Minute, time.Second).Should(Succeed())
		})
	})

	Context("when a cross-type VNI conflict is resolved", func() {
		It("should recover and clear the status", func() {
			By("creating a cross-type VNI conflict")
			Expect(Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{conflictL3VNI},
				L2VNIs: []v1alpha1.L2VNI{conflictL2VNI},
			})).To(Succeed())

			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status.Status.FailedResources).To(HaveLen(1))
				g.Expect(status.Status.FailedResources[0].Name).To(Equal("l2-conflict"))
			}, time.Minute, time.Second).Should(Succeed())

			By("fixing the L2VNI to use a non-conflicting VNI number")
			fixedL2VNI := conflictL2VNI.DeepCopy()
			fixedL2VNI.Spec.VNI = 301

			Expect(Updater.Update(config.Resources{
				L3VNIs: []v1alpha1.L3VNI{conflictL3VNI},
				L2VNIs: []v1alpha1.L2VNI{*fixedL2VNI},
			})).To(Succeed())

			Eventually(func(g Gomega) {
				status, err := openperouter.GetNodeStatus(Updater.Client(), nodes[0].Name)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(status.Status.FailedResources).To(BeEmpty())

				expectNodeCondition(g, nodes[0].Name, "Ready", metav1.ConditionTrue)
				expectNodeCondition(g, nodes[0].Name, "Degraded", metav1.ConditionFalse)
			}, time.Minute, time.Second).Should(Succeed())
		})
	})
})

func withSelector[T interface {
	v1alpha1.Underlay | v1alpha1.L3VNI | v1alpha1.L2VNI |
		v1alpha1.L3VPN | v1alpha1.L3Passthrough | v1alpha1.RawFRRConfig
}](resource T, name string, selector *metav1.LabelSelector) T {
	switch obj := any(&resource).(type) {
	case *v1alpha1.Underlay:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	case *v1alpha1.L3VNI:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	case *v1alpha1.L2VNI:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	case *v1alpha1.L3VPN:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	case *v1alpha1.L3Passthrough:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	case *v1alpha1.RawFRRConfig:
		obj.Name = name
		obj.Spec.NodeSelector = selector
	}
	return resource
}

func invalidSelectorFailure(kind v1alpha1.FailedResourceKind, name string) v1alpha1.FailedResource {
	return v1alpha1.FailedResource{
		Kind:    kind,
		Name:    name,
		Reason:  v1alpha1.FailedResourceReasonValidationFailed,
		Message: `invalid node selector: "InvalidOp" is not a valid label selector operator`,
	}
}
