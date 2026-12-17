// SPDX-License-Identifier:Apache-2.0

package qemu_e2e

import (
	"encoding/json"
	"path/filepath"
	"time"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/executor"
	"github.com/openperouter/openperouter/e2etests/pkg/frrk8s"
	"github.com/openperouter/openperouter/e2etests/pkg/grout"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/ipfamily"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	"github.com/openperouter/openperouter/e2etests/pkg/url"
	"github.com/openperouter/openperouter/e2etests/pkg/validate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientset "k8s.io/client-go/kubernetes"
)

var (
	emptyPrefixes        = []string{}
	leafADefaultPrefixes = []string{"192.168.22.0/24"}
	leafAVRFRedPrefixes  = []string{"192.168.20.0/24", "2001:db8:20::/64"}
)

const underlayAltName = "toswitch1-alt"

// --- EVPN accelerated scenarios ---

const testNamespace = "test-clab-l2vni"

var _ = Describe("HWEmulation", Ordered, GroutSupport, func() {
	var cs clientset.Interface
	var routers openperouter.Routers
	var nodes []corev1.Node

	BeforeAll(func() {
		Expect(Updater.CleanAll()).To(Succeed())
		cs = k8sclient.New()

		var err error
		routers, err = openperouter.Get(cs, false)
		Expect(err).NotTo(HaveOccurred())
		routers.Dump(GinkgoWriter)

		allNodes, err := k8s.GetNodes(cs)
		Expect(err).NotTo(HaveOccurred())
		nodes, err = k8s.NodesWithLabel(allNodes, openperouter.InstrumentedNodesLabel)
		Expect(err).NotTo(HaveOccurred())
		Expect(nodes).NotTo(BeEmpty(), "no nodes match instrumented node label selector %q", openperouter.InstrumentedNodesLabel)

		By("Creating underlay")
		Expect(Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
		})).To(Succeed())

		By("Verifying BGP sessions with leafkind1 and leafkind2")
		validateUnderlaySessions(nodes)
	})

	AfterAll(func() {
		Expect(Updater.CleanAll()).To(Succeed())
		Eventually(func() error {
			routers, err := openperouter.Get(cs, false)
			if err != nil {
				return err
			}
			return openperouter.AreReady(routers)
		}, 2*time.Minute, time.Second).ShouldNot(HaveOccurred())

		By("Verifying the alternative name is present on the restored kernel netdev")
		for _, node := range nodes {
			nodeExec := executor.ForNode(node.Name)
			Eventually(func(g Gomega) {
				out, err := nodeExec.Exec("ip", "-j", "link", "show", "dev", underlayAltName)
				g.Expect(err).To(Succeed(), out)
				var links []struct {
					Name     string   `json:"ifname"`
					AltNames []string `json:"altnames"`
				}
				g.Expect(json.Unmarshal([]byte(out), &links)).To(Succeed(), out)
				g.Expect(links).To(HaveLen(1))
				g.Expect(links[0].Name).To(Equal("toswitch1"))
				g.Expect(links[0].AltNames).To(ContainElement(underlayAltName))
			}, time.Minute, time.Second).Should(Succeed(), "node %s", node.Name)
		}
	})

	AfterEach(func() {
		dumpIfFails(cs, testNamespace)
		Expect(Updater.CleanButUnderlay()).To(Succeed())
		Expect(infra.LeafAConfig.Reset()).To(Succeed())
		Expect(infra.LeafBConfig.Reset()).To(Succeed())
	})

	It("should select an accelerated underlay by alternative name", func() {
		underlay := infra.Underlay(infra.Default)
		underlay.Spec.Interfaces[0].NetworkDevice.InterfaceName = underlayAltName
		portName := "u_" + underlayAltName
		DeferCleanup(func() {
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
			})).To(Succeed())
		})

		By("Selecting the underlay interface by its alternative name")
		Expect(Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{underlay},
		})).To(Succeed())

		By("Verifying the grout port and FRR interface use the alternative name")
		for router := range routers.GetExecutors() {
			Eventually(func(g Gomega) {
				port, err := grout.GroutPortForName(router, portName)
				g.Expect(err).To(Succeed())
				expectBoundToVFIO(g, router, port.Devargs)
				out, err := router.Exec("vtysh", "-c", "show interface "+portName+" json")
				g.Expect(err).To(Succeed(), out)
				var interfaces map[string]json.RawMessage
				g.Expect(json.Unmarshal([]byte(out), &interfaces)).To(Succeed(), out)
				g.Expect(interfaces).To(HaveKey(portName))
			}, time.Minute, time.Second).Should(Succeed(), "router %s", router.Name())
		}

		By("Verifying BGP sessions with leafkind1 and leafkind2")
		validateUnderlaySessions(nodes)
	})

	It("should configure L3Passthrough host session in FRR", func() {
		passthrough := v1alpha1.L3Passthrough{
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

		By("Creating L3Passthrough")
		Expect(Updater.Update(config.Resources{
			L3Passthrough: []v1alpha1.L3Passthrough{passthrough},
		})).To(Succeed())

		By("Configuring leafA to advertise default routes")
		Expect(infra.LeafAConfig.ChangePrefixes(leafADefaultPrefixes, emptyPrefixes, emptyPrefixes)).To(Succeed())

		By("Configuring FRRK8s")
		frrConf, err := frrk8s.ConfigFromHostSessionForIPFamily(passthrough.Spec.HostSession, passthrough.Name, ipfamily.IPv4)
		Expect(err).NotTo(HaveOccurred())
		Expect(Updater.Update(config.Resources{
			FRRConfigurations: []frrk8sv1beta1.FRRConfiguration{*frrConf},
		})).To(Succeed())

		By("Verifying HTTP connectivity from node hosts to hostA_default")
		for _, node := range nodes {
			nodeExec := executor.ForNode(node.Name)
			Eventually(func(g Gomega) {
				urlStr := url.Format("http://%s:8090/hostname", infra.HostADefaultIPv4)
				g.Expect(nodeExec.Exec("curl", "-sS", "--max-time", "5", urlStr)).To(Equal("hostA_default"))
			}, 2*time.Minute, time.Second).Should(Succeed())
		}
	})

	It("should receive Type-5 routes via L3VNI", func() {
		l3vniRed := v1alpha1.L3VNI{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "red",
				Namespace: openperouter.Namespace,
			},
			Spec: v1alpha1.L3VNISpec{
				VRF: "red",
				VNI: 100,
				HostSession: &v1alpha1.HostSession{
					ASN:        64514,
					HostASN:    new(int64(64515)),
					LocalCIDRs: []string{"192.169.10.0/24"},
				},
			},
		}

		By("Creating L3VNI red")
		Expect(Updater.Update(config.Resources{
			L3VNIs: []v1alpha1.L3VNI{l3vniRed},
		})).To(Succeed())

		By("Configuring leafA to advertise routes in VRF red")
		Expect(infra.LeafAConfig.ChangePrefixes(emptyPrefixes, leafAVRFRedPrefixes, emptyPrefixes)).To(Succeed())

		By("Configuring FRRK8s")
		frrConf, err := frrk8s.ConfigFromHostSessionForIPFamily(*l3vniRed.Spec.HostSession, l3vniRed.Name, ipfamily.IPv4)
		Expect(err).NotTo(HaveOccurred())
		Expect(Updater.Update(config.Resources{
			FRRConfigurations: []frrk8sv1beta1.FRRConfiguration{*frrConf},
		})).To(Succeed())

		By("Verifying HTTP connectivity from node hosts to leafA")
		for _, node := range nodes {
			nodeExec := executor.ForNode(node.Name)
			Eventually(func(g Gomega) {
				urlStr := url.Format("http://%s:8090/hostname", infra.HostARedIPv4)
				g.Expect(nodeExec.Exec("curl", "-sS", "--max-time", "5", urlStr)).To(Equal("hostA_red"))
			}, 2*time.Minute, time.Second).Should(Succeed())
		}
	})

	It("should apply the acceleratedConfig port parameters", func() {
		const (
			rxQueues = int32(2)
			qSize    = int32(512)
		)
		underlay := infra.Underlay(infra.Default)
		customized := underlay.Spec.Interfaces[0].NetworkDevice
		portName := "u_" + customized.InterfaceName
		customized.AcceleratedConfig = &v1alpha1.AcceleratedConfig{
			RXQueues: new(rxQueues),
			QSize:    new(qSize),
		}
		DeferCleanup(func() {
			Expect(Updater.Update(config.Resources{
				Underlays: []v1alpha1.Underlay{infra.Underlay(infra.Default)},
			})).To(Succeed())
		})

		By("Updating an underlay interface with custom port parameters")
		Expect(Updater.Update(config.Resources{
			Underlays: []v1alpha1.Underlay{underlay},
		})).To(Succeed())

		By("Verifying the grout port is recreated with the custom parameters")
		for router := range routers.GetExecutors() {
			Eventually(func(g Gomega) {
				port, err := grout.GroutPortForName(router, portName)
				g.Expect(err).To(Succeed())
				g.Expect(port.RXQueues).To(Equal(rxQueues))
				g.Expect(port.QSize).To(Equal(qSize))
				expectBoundToVFIO(g, router, port.Devargs)
			}, time.Minute, time.Second).Should(Succeed(), "router %s, port %s", router.Name(), portName)
		}

		By("Verifying BGP sessions with leafkind1 and leafkind2")
		validateUnderlaySessions(nodes)
	})
})

// validateUnderlaySessions checks the BGP sessions between every node and
// both kind leaves. leafkind1 is reached through toswitch1, an igb NIC, and
// leafkind2 through toswitch2, a virtio NIC, so both kinds of grout PCI port
// are covered.
func validateUnderlaySessions(nodes []corev1.Node) {
	for _, leaf := range []string{infra.KindLeaf, infra.KindLeaf2} {
		leafExec := executor.ForContainer(leaf)
		for _, node := range nodes {
			neighborIP, err := infra.NeighborIP(leaf, node.Name)
			Expect(err).To(Succeed())
			validate.SessionWithNeighbor(leafExec, validate.SessionParameters{
				FromName:    leaf,
				ToName:      node.Name,
				NeighborIP:  neighborIP,
				Established: Established,
			})
		}
	}
}

// expectBoundToVFIO checks that the PCI device is bound to vfio-pci on the
// node hosting the router.
func expectBoundToVFIO(g Gomega, router openperouter.RouterExecutor, pciAddr string) {
	nodeExec := executor.ForNode(router.NodeName())
	g.Expect(nodeExec.Exec("readlink", filepath.Join("/sys/bus/pci/devices", pciAddr, "driver"))).
		To(MatchRegexp(`/vfio-pci\s*$`), "node %s, device %s", router.NodeName(), pciAddr)
}
