// SPDX-License-Identifier:Apache-2.0

package qemu_e2e

import (
	"flag"
	"os"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/executor"
	"github.com/openperouter/openperouter/e2etests/pkg/frrk8s"
	"github.com/openperouter/openperouter/e2etests/pkg/infra"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
	"github.com/openperouter/openperouter/e2etests/pkg/openperouter"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var (
	inspectPath        string
	nodeLinkConfigPath string
	reportPath         string
)

func handleFlags() {
	flag.StringVar(&executor.Kubectl, "kubectl", "kubectl", "the path for the kubectl binary")
	flag.StringVar(&reportPath, "reporterpath", "/tmp", "the path for the reporter")
	flag.StringVar(&openperouter.Namespace, "openperouter-namespace", openperouter.Namespace, "namespace where OpenPERouter pods run")
	flag.StringVar(&frrk8s.Namespace, "frrk8s-namespace", frrk8s.Namespace, "namespace where FRR-K8s pods run")
	flag.StringVar(&inspectPath, "inspect-path", "", "path to the inspect tool")
	flag.StringVar(&nodeLinkConfigPath, "nodelink-config", "../nodelink-default.json", "path to node links config JSON")
	flag.StringVar(&openperouter.InstrumentedNodesLabel, "instrumented-nodes-label", "",
		"label selector for instrumented nodes (key=value); empty selects all nodes")
	flag.Parse()
}

func TestMain(m *testing.M) {
	handleFlags()
	if testing.Short() {
		return
	}
	os.Exit(m.Run())
}

func TestQEMUE2E(t *testing.T) {
	if testing.Short() {
		return
	}
	RegisterFailHandler(ginkgo.Fail)
	Expect(infra.RegisterLinks(nodeLinkConfigPath)).To(Succeed())
	ginkgo.RunSpecs(t, "HWEmulation E2E Suite")
}

var _ = ginkgo.BeforeSuite(func() {
	Expect(inspectPath).NotTo(BeEmpty(), "--inspect-path must be provided")

	log.SetLogger(zap.New(zap.WriteTo(ginkgo.GinkgoWriter), zap.UseDevMode(true)))
	clientconfig, err := k8sclient.RestConfig()
	Expect(err).NotTo(HaveOccurred(), "failed to load kubeconfig (KUBECONFIG=%s)", os.Getenv("KUBECONFIG"))
	Updater, err = config.UpdaterForCRs(clientconfig, openperouter.Namespace, frrk8s.Namespace)
	Expect(err).NotTo(HaveOccurred())

	inspectReporter = k8s.NewInspectReporter(
		inspectPath,
		reportPath,
		executor.Kubectl,
		openperouter.Namespace,
		k8s.WithAdditionalNamespaces(frrk8s.Namespace),
		k8s.WithRouterPods(frrk8s.Namespace, frrk8s.PodLabelSelector, "frr"),
		k8s.WithRouterContainers(executor.ContainerRuntime, infra.RouterContainerNames...),
		k8s.WithNodePCIInfo(),
	)

	ginkgo.By("Waiting for router pods to be ready")
	cs := k8sclient.New()
	Expect(executor.SetupNodeExec(cs, frrk8s.Namespace, "busybox:1.36")).To(Succeed(), "failed to setup node-exec-helper")

	Eventually(func() error {
		routers, err := openperouter.Get(cs, false)
		if err != nil {
			return err
		}
		return openperouter.AreReady(routers)
	}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
})

var _ = ginkgo.AfterSuite(func() {
	if Updater == nil {
		return
	}
	err := Updater.CleanAll()
	Expect(err).NotTo(HaveOccurred())
})
