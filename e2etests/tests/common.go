// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	corev1 "k8s.io/api/core/v1"
	clientset "k8s.io/client-go/kubernetes"
)

var (
	Updater                 *config.Updater
	InspectReporter         *k8s.InspectReporter
	HostMode                bool
	GroutMode               bool
	SkipUnderlayPassthrough bool
)

var GroutSupport = ginkgo.Label("grout-support")

// GroutOnly marks specs that must run exclusively on the grout lanes. The grout
// lanes select them via the label filter and the non-grout lanes exclude them.
var GroutOnly = ginkgo.Label("grout-only")

// PodModeOnly is the opposite of the "systemdmode" label: that one marks specs
// that run only under systemd and is excluded by the pod lanes, this one marks
// specs that run only when openperouter runs in a pod, such as those reaching
// into the router pod's containers, and is excluded by the systemd lane.
var PodModeOnly = ginkgo.Label("podmode-only")

// OperatorOnly are tests that only run when the OpenPERouter is deployed via
// its operator.
var OperatorOnly = ginkgo.Label("operator-only")

// NonOperatorOnly are tests that only run when the OpenPERouter is not deployed via
// its operator.
var NonOperatorOnly = ginkgo.Label("non-operator-only")

func dumpIfFails(cs clientset.Interface, additionalNamespaces ...string) {
	report := ginkgo.CurrentSpecReport()
	if !report.Failed() {
		return
	}

	InspectReporter.Dump(report.FullText(), additionalNamespaces...)
}

func DumpPods(name string, pods []*corev1.Pod) {
	ginkgo.GinkgoWriter.Printf("%s pods are:", name)
	for _, pod := range pods {
		ginkgo.GinkgoWriter.Printf("Pod %s/%s: %s", pod.Namespace, pod.Name, pod.Status.Phase)
		ginkgo.GinkgoWriter.Printf("  Node: %s", pod.Spec.NodeName)
		ginkgo.GinkgoWriter.Printf("  IPs: %v", pod.Status.PodIPs)
		ginkgo.GinkgoWriter.Printf("  Containers:")
		for _, c := range pod.Spec.Containers {
			ginkgo.GinkgoWriter.Printf("    - %s: %s", c.Name, c.Image)
		}
		ginkgo.GinkgoWriter.Print("\n")
	}
}
