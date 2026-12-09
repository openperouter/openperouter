// SPDX-License-Identifier:Apache-2.0

package infra

import (
	"fmt"

	"github.com/openperouter/openperouter/e2etests/pkg/executor"
	"github.com/openperouter/openperouter/e2etests/pkg/frr"
	corev1 "k8s.io/api/core/v1"
)

// FabricRetainsNoClusterRoute fails while leafkind1 or leafkind2, the only
// fabric routers peering with the nodes, still hold a route learned from one.
//
// Deleting an underlay kills its GR-negotiated BGP sessions without a
// NOTIFICATION, so the leafkinds retain the nodes' routes as stale for the
// restart time and keep advertising them to the spine, where they attract
// the next spec's traffic and blackhole it (issue #802). FRR counts stale
// paths in the neighbor's accepted prefixes until it removes them, and
// prints the counter whatever the session state, so a zero counter for
// every address family means the leafkinds withdrew all the cluster routes.
func FabricRetainsNoClusterRoute(nodes []corev1.Node) error {
	for _, leaf := range []string{KindLeaf, KindLeaf2} {
		exec := executor.ForContainer(leaf)
		for _, node := range nodes {
			if err := noRouteFromNode(exec, leaf, node.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func noRouteFromNode(exec executor.Executor, leaf, nodeName string) error {
	neighborIP, err := NeighborIP(leaf, nodeName)
	if err != nil {
		return fmt.Errorf("finding the address of %s on %s: %w", nodeName, leaf, err)
	}
	neighbor, err := frr.NeighborInfo(neighborIP, exec)
	if err != nil {
		return fmt.Errorf("reading neighbor %s of %s: %w", neighborIP, leaf, err)
	}
	for family, info := range neighbor.AddressFamilyInfo {
		if info.AcceptedPrefixCounter > 0 {
			return fmt.Errorf("%s still holds %d %s routes from %s (%s)",
				leaf, info.AcceptedPrefixCounter, family, nodeName, neighborIP)
		}
	}
	return nil
}
