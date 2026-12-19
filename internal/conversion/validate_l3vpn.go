// SPDX-License-Identifier:Apache-2.0

package conversion

import (
	"errors"
	"fmt"
	"log/slog"
	"net"

	"github.com/openperouter/openperouter/api/v1alpha1"
	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	"github.com/openperouter/openperouter/internal/filter"
	"github.com/openperouter/openperouter/internal/ipfamily"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// FilterValidL3VPNs validates L3VPNs per-field and returns the valid resources
// alongside per-resource errors.
func FilterValidL3VPNs(l3vpns []v1alpha1.L3VPN) ([]v1alpha1.L3VPN, error) {
	var valid []v1alpha1.L3VPN
	var allErrors []error
	for _, l3vpn := range l3vpns {
		if err := validateL3VPN(l3vpn); err != nil {
			allErrors = append(allErrors, &openpeerrors.ResourceError{
				Obj: v1alpha1.FailedResource{
					Kind: "L3VPN", Name: l3vpn.Name,
					Reason: v1alpha1.FailedResourceReasonValidationFailed, Message: err.Error(),
				},
			})
			continue
		}
		valid = append(valid, l3vpn)
	}
	return valid, errors.Join(allErrors...)
}

// FilterUniqueL3VPNRDNumbers removes L3VPNs with duplicate RD assigned numbers.
func FilterUniqueL3VPNRDNumbers(l3Vpns []v1alpha1.L3VPN) ([]v1alpha1.L3VPN, error) {
	allocatedRDAssignedNumberToVPN := map[int32]types.NamespacedName{}
	reason := v1alpha1.FailedResourceReasonValidationFailed
	var allErrors []error

	var validL3VPN []v1alpha1.L3VPN
	for _, l3 := range l3Vpns {
		owner := types.NamespacedName{Namespace: l3.Namespace, Name: l3.Name}
		if existing, duplicateFound := allocatedRDAssignedNumberToVPN[l3.Spec.RDAssignedNumber]; duplicateFound {
			slog.Debug("l3vpn rejected: duplicate rdAssignedNumber", "rdAssignedNumber", l3.Spec.RDAssignedNumber,
				"l3vpn", owner.String(), "existingOwner", existing.String())
			allErrors = append(allErrors, &openpeerrors.ResourceError{
				Obj: v1alpha1.FailedResource{
					Kind: "L3VPN", Name: l3.Name, Reason: reason,
					Message: fmt.Sprintf("duplicate configured rdAssignedNumber %d", l3.Spec.RDAssignedNumber),
				},
			})
			continue
		}
		allocatedRDAssignedNumberToVPN[l3.Spec.RDAssignedNumber] = owner
		validL3VPN = append(validL3VPN, l3)
	}

	return validL3VPN, errors.Join(allErrors...)
}

// FilterUniqueVRFsForL3VPNs checks VRF uniqueness among L3VPNs and returns the valid
// L3VPNs alongside per-resource errors for duplicates. It also receives a list of
// VRF to L3VNI mappings to flag conflicts with those resources.
func FilterUniqueVRFsForL3VPNs(l3vpns []v1alpha1.L3VPN, vrfToVNI map[string]types.NamespacedName) ([]v1alpha1.L3VPN, error) {
	reason := v1alpha1.FailedResourceReasonValidationFailed
	var allErrors []error

	vrfToVPN := map[string]types.NamespacedName{}
	var validL3VPNs []v1alpha1.L3VPN
	for _, l3vpn := range l3vpns {
		namespaceName := types.NamespacedName{Namespace: l3vpn.Namespace, Name: l3vpn.Name}
		if existing, duplicateFound := vrfToVPN[l3vpn.Spec.VRF]; duplicateFound {
			slog.Debug("l3vpn rejected: duplicate vrf", "vrf", l3vpn.Spec.VRF,
				"l3vpn", namespaceName.String(), "existingOwner", existing.String())
			allErrors = append(allErrors, &openpeerrors.ResourceError{
				Obj: v1alpha1.FailedResource{
					Kind: "L3VPN", Name: l3vpn.Name, Reason: reason,
					Message: fmt.Sprintf("more than one L3VPN detected in VRF %q", l3vpn.Spec.VRF),
				},
			})
			continue
		}
		if existing, duplicateFound := vrfToVNI[l3vpn.Spec.VRF]; duplicateFound {
			slog.Debug("l3vpn rejected: vrf claimed by l3vni", "vrf", l3vpn.Spec.VRF,
				"l3vpn", namespaceName.String(), "existingOwner", existing.String())
			allErrors = append(allErrors, &openpeerrors.ResourceError{
				Obj: v1alpha1.FailedResource{
					Kind: "L3VPN", Name: l3vpn.Name, Reason: reason,
					Message: fmt.Sprintf("conflict with L3VNI detected in VRF %q", l3vpn.Spec.VRF),
				},
			})
			continue
		}
		vrfToVPN[l3vpn.Spec.VRF] = namespaceName
		validL3VPNs = append(validL3VPNs, l3vpn)
	}

	return validL3VPNs, errors.Join(allErrors...)
}

// ValidateSRv6ForNodes returns an error if, for any node, the L3VPN resources are present without
// a valid SRV6 spec on the underlay resource for that node.
func ValidateSRv6ForNodes(nodes []corev1.Node, underlays []v1alpha1.Underlay, l3vpns []v1alpha1.L3VPN) error {
	for _, node := range nodes {
		filteredUnderlays, err := filter.UnderlaysForNode(&node, underlays)
		if err != nil {
			return fmt.Errorf("failed to filter underlays for node %q: %w", node.Name, err)
		}

		filteredL3VPNs, err := filter.L3VPNsForNode(&node, l3vpns)
		if err != nil {
			return fmt.Errorf("failed to filter l3vpns for node %q: %w", node.Name, err)
		}

		if HasMissingSRv6ForL3VPNs(filteredUnderlays, filteredL3VPNs) {
			return MissingSRv6ForL3VPNErrors(filteredL3VPNs, &node)
		}
	}
	return nil
}

// HasMissingSRv6ForL3VPNs returns true if any L3VPNs are configured with missing underlay SRv6 configuration.
func HasMissingSRv6ForL3VPNs(underlays []v1alpha1.Underlay, l3vpns []v1alpha1.L3VPN) bool {
	if len(l3vpns) == 0 {
		return false
	}
	if len(underlays) == 0 {
		return true
	}
	if underlays[0].Spec.SRV6 == nil {
		return true
	}
	return false
}

// MissingSRv6ForL3VPNErrors adds errors to all l3vpns about missing underlay SRv6 configuration.
func MissingSRv6ForL3VPNErrors(l3vpns []v1alpha1.L3VPN, node *corev1.Node) error {
	errs := make([]error, 0, len(l3vpns))

	nodeStr := ""
	if node != nil {
		nodeStr = fmt.Sprintf(" on node %q", node.Name)
	}

	for _, l3vpn := range l3vpns {
		errs = append(errs, &openpeerrors.ResourceError{
			Obj: v1alpha1.FailedResource{
				Kind:   v1alpha1.FailedResourceKind("L3VPN"),
				Name:   l3vpn.Name,
				Reason: v1alpha1.FailedResourceReasonValidationFailed,
				Message: "cannot specify L3VPN configuration without an underlay with SRV6 configuration" +
					nodeStr,
			},
		})
	}

	return errors.Join(errs...)
}

// validateL3VPN validates a single L3VPN's fields (VRF name, route targets).
func validateL3VPN(l3Vni v1alpha1.L3VPN) error {
	if err := isValidInterfaceName(l3Vni.Spec.VRF); err != nil {
		return fmt.Errorf("invalid vrf name for vpn %q, vrf %q: %w", l3Vni.Name, l3Vni.Spec.VRF, err)
	}
	if len(l3Vni.Spec.ImportRTs) == 0 {
		return fmt.Errorf("invalid import route targets for vpn %q: import route targets cannot be empty",
			l3Vni.Name)
	}
	if err := ValidateRouteTargets(
		convertRTsToSliceOfStrings(l3Vni.Spec.ExportRTs),
		convertRTsToSliceOfStrings(l3Vni.Spec.ImportRTs),
	); err != nil {
		return fmt.Errorf("invalid route targets for vpn %q: %w", l3Vni.Name, err)
	}
	return nil
}

// v4SubnetForL3VPN extracts the valid IPv4 subnet from the l3vni, or returns nil.
func v4SubnetForL3VPN(l3vni v1alpha1.L3VPN) *net.IPNet {
	if l3vni.Spec.HostSession == nil {
		return nil
	}
	ipv4 := ipfamily.CIDRForFamily(l3vni.Spec.HostSession.LocalCIDRs, ipfamily.IPv4)
	if ipv4 == "" {
		return nil
	}
	_, ipnet, err := net.ParseCIDR(ipv4)
	if err != nil {
		return nil
	}
	return ipnet
}

// v6SubnetForL3VPN extracts the valid IPv6 subnet from the l3vni, or returns nil.
func v6SubnetForL3VPN(l3vni v1alpha1.L3VPN) *net.IPNet {
	if l3vni.Spec.HostSession == nil {
		return nil
	}
	ipv6 := ipfamily.CIDRForFamily(l3vni.Spec.HostSession.LocalCIDRs, ipfamily.IPv6)
	if ipv6 == "" {
		return nil
	}
	_, ipnet, err := net.ParseCIDR(ipv6)
	if err != nil {
		return nil
	}
	return ipnet
}
