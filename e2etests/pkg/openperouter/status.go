// SPDX-License-Identifier:Apache-2.0

package openperouter

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/openperouter/openperouter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func GetNodeStatus(cli client.Client, nodeName string) (*v1alpha1.RouterNodeConfigurationStatus, error) {
	status := &v1alpha1.RouterNodeConfigurationStatus{}
	err := cli.Get(context.Background(), client.ObjectKey{
		Name:      nodeName,
		Namespace: Namespace,
	}, status)
	if err != nil {
		return nil, err
	}
	return status, nil
}

// AssertNodesStatusReady verifies Ready=True and Degraded=False for the node
// statuses in the given node set.
func AssertNodesStatusReady(cli client.Client, nodes []corev1.Node) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		statuses, err := nodesStatuses(cli, nodes)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(statuses).NotTo(BeEmpty(), "should have at least one node status")

		for _, nodeStatus := range statuses {
			g.Expect(nodeStatus.Status).NotTo(BeNil(),
				fmt.Sprintf("node-status %q should have status set", nodeStatus.Name))
			g.Expect(apimeta.IsStatusConditionPresentAndEqual(nodeStatus.Status.Conditions, v1alpha1.ConditionTypeReady, metav1.ConditionTrue)).
				To(BeTrue(), fmt.Sprintf("node-status %q Ready should be True", nodeStatus.Name))
			g.Expect(apimeta.IsStatusConditionPresentAndEqual(nodeStatus.Status.Conditions, v1alpha1.ConditionTypeDegraded, metav1.ConditionFalse)).
				To(BeTrue(), fmt.Sprintf("node-status %q Degraded should be False", nodeStatus.Name))
			g.Expect(nodeStatus.Status.FailedResources).To(BeEmpty(),
				fmt.Sprintf("node-status %q should have no failed resources", nodeStatus.Name))
		}
	}).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
}

func nodesStatuses(cli client.Client, nodes []corev1.Node) ([]v1alpha1.RouterNodeConfigurationStatus, error) {
	statuses := make([]v1alpha1.RouterNodeConfigurationStatus, 0, len(nodes))
	for _, node := range nodes {
		status, err := GetNodeStatus(cli, node.Name)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, *status)
	}
	return statuses, nil
}
