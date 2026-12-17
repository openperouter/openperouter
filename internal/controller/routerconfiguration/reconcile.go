// SPDX-License-Identifier:Apache-2.0

package routerconfiguration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/internal/conversion"
	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	"github.com/openperouter/openperouter/internal/frr"
)

// DatapathConfigurator abstracts host-level network configuration so the
// reconciler can work with different datapaths (kernel netlink, grout/DPDK).
type DatapathConfigurator interface {
	conversion.DatapathConfigValidator
	conversion.InterfaceNameTranslator

	Configure(ctx context.Context, config interfacesConfiguration) error
	FilterL2Trunks([]v1alpha1.L2Trunk) ([]v1alpha1.L2Trunk, error)
}

func Reconcile(ctx context.Context, apiConfig conversion.APIConfigData, nodeIndex int, logLevel string,
	frrConfigPath, targetNamespace string, updater frr.ConfigUpdater,
	datapathConfigurator DatapathConfigurator, frrConfigurator frrConfiguratorType) error {
	normalizeConfig(&apiConfig)

	// L2VNIs selected on a node with no matching Underlay are reported on every
	// exit path below, including the early returns, so the failure is never
	// masked by an unrelated fatal error.
	missingUnderlay := missingUnderlayL2VNIErrors(apiConfig.Underlays, apiConfig.L2VNIs)
	withMissingUnderlay := func(err error) error {
		if len(missingUnderlay) == 0 || err == nil {
			return err
		}
		return errors.Join(slices.Concat(missingUnderlay, []error{err})...)
	}

	if err := conversion.ValidateUnderlays(apiConfig.Underlays); err != nil {
		return withMissingUnderlay(fmt.Errorf("failed to validate underlays: %w", err))
	}

	var resourceErrors []error
	var err error

	validationConfig := apiConfig
	validationConfig.L2Trunks = nil
	err = datapathConfigurator.Validate(validationConfig)
	resourceErrors = append(resourceErrors, err)

	if conversion.HasMissingSRv6ForL3VPNs(apiConfig.Underlays, apiConfig.L3VPNs) {
		validL3VPNs, validationErr := conversion.FilterValidL3VPNs(apiConfig.L3VPNs)
		resourceErrors = append(resourceErrors, validationErr,
			conversion.MissingSRv6ForL3VPNErrors(validL3VPNs, nil))
		apiConfig.L3VPNs = nil
	}

	validOverlays, err := conversion.FilterOverlayResources(conversion.OverlayResources{
		L3VNIs:        apiConfig.L3VNIs,
		L3VPNs:        apiConfig.L3VPNs,
		L2VNIs:        apiConfig.L2VNIs,
		L3Passthrough: apiConfig.L3Passthrough,
	})
	if openpeerrors.IsNonResourceError(err) {
		return withMissingUnderlay(err)
	}
	resourceErrors = append(resourceErrors, err)

	validOverlays.L2VNIs, err = filterL2VNIsWithInvalidRoutingDomain(
		validOverlays.L2VNIs, validOverlays.L3VNIs, validOverlays.L3VPNs)
	resourceErrors = append(resourceErrors, err)

	validL2Trunks, err := conversion.FilterValidL2Trunks(apiConfig.L2Trunks)
	resourceErrors = append(resourceErrors, err)

	validL2Trunks, err = datapathConfigurator.FilterL2Trunks(validL2Trunks)
	resourceErrors = append(resourceErrors, err)

	validOverlays.L2VNIs, err = filterL2VNIsWithMissingTrunk(validOverlays.L2VNIs, validL2Trunks)
	resourceErrors = append(resourceErrors, err)

	config := conversion.APIConfigData{
		Underlays:     apiConfig.Underlays,
		L3VNIs:        validOverlays.L3VNIs,
		L3VPNs:        validOverlays.L3VPNs,
		L2VNIs:        validOverlays.L2VNIs,
		L2Trunks:      validL2Trunks,
		L3Passthrough: validOverlays.L3Passthrough,
		RawFRRConfigs: apiConfig.RawFRRConfigs,
		Passwords:     apiConfig.Passwords,
	}

	// The FRR configuration must be applied before the datapath creates the kernel
	// objects it references. bgpd handles ZEBRA_VNI_ADD in bgp_evpn_local_vni_add(),
	// which dereferences the instance returned by bgp_get_evpn() without checking it
	// for NULL, so a VXLAN interface showing up while FRR has no EVPN instance
	// configured crashes bgpd. See https://github.com/FRRouting/frr/issues/22851.
	// Removals keep working in this order because ZEBRA_VNI_DEL does not touch the
	// EVPN instance, and FRR stops referencing the objects before they are deleted.
	if err = frrConfigurator(ctx, frrConfigData{
		configFile:              frrConfigPath,
		updater:                 updater,
		APIConfigData:           config,
		nodeIndex:               nodeIndex,
		logLevel:                logLevel,
		interfaceNameTranslator: datapathConfigurator,
	}); err != nil {
		return withMissingUnderlay(err)
	}

	err = datapathConfigurator.Configure(ctx, interfacesConfiguration{
		targetNamespace: targetNamespace,
		APIConfigData:   config,
		nodeIndex:       nodeIndex,
	})
	if openpeerrors.IsNonResourceError(err) {
		return withMissingUnderlay(err)
	}
	resourceErrors = append(resourceErrors, err)

	return errors.Join(slices.Concat(missingUnderlay, resourceErrors)...)
}

// normalizeConfig sorts resources by namespace/name so validation order is deterministic.
func normalizeConfig(config *conversion.APIConfigData) {
	slices.SortFunc(config.L3VNIs, func(a, b v1alpha1.L3VNI) int {
		return cmp.Compare(objectKey(&a), objectKey(&b))
	})

	slices.SortFunc(config.L3VPNs, func(a, b v1alpha1.L3VPN) int {
		return cmp.Compare(objectKey(&a), objectKey(&b))
	})

	slices.SortFunc(config.L2VNIs, func(a, b v1alpha1.L2VNI) int {
		return cmp.Compare(objectKey(&a), objectKey(&b))
	})

	slices.SortFunc(config.L2Trunks, func(a, b v1alpha1.L2Trunk) int {
		return cmp.Compare(objectKey(&a), objectKey(&b))
	})

	slices.SortFunc(config.L3Passthrough, func(a, b v1alpha1.L3Passthrough) int {
		return cmp.Compare(objectKey(&a), objectKey(&b))
	})
}

func objectKey(o client.Object) string {
	return client.ObjectKeyFromObject(o).String()
}

// filterL2VNIsWithInvalidRoutingDomain must be called after all L3VNI/L3VPN filtering is complete.
func filterL2VNIsWithInvalidRoutingDomain(
	l2Vnis []v1alpha1.L2VNI,
	validL3VNIs []v1alpha1.L3VNI,
	validL3VPNs []v1alpha1.L3VPN,
) ([]v1alpha1.L2VNI, error) {
	if len(l2Vnis) == 0 {
		return l2Vnis, nil
	}

	validL3VNINames := sets.New[string]()
	for _, l3 := range validL3VNIs {
		validL3VNINames.Insert(l3.Name)
	}
	validL3VPNNames := sets.New[string]()
	for _, vpn := range validL3VPNs {
		validL3VPNNames.Insert(vpn.Name)
	}
	valid := make([]v1alpha1.L2VNI, 0, len(l2Vnis))
	var resourceErrors []error
	for _, l2 := range l2Vnis {
		if l2.Spec.RoutingDomain == nil {
			valid = append(valid, l2)
			continue
		}
		switch l2.Spec.RoutingDomain.Type {
		case v1alpha1.RoutingDomainTypeL3VNI:
			if l2.Spec.RoutingDomain.L3VNI != nil && !validL3VNINames.Has(l2.Spec.RoutingDomain.L3VNI.Name) {
				resourceErrors = append(resourceErrors, &openpeerrors.ResourceError{
					Obj: v1alpha1.FailedResource{
						Kind:    openpeerrors.KindL2VNI,
						Name:    l2.Name,
						Reason:  v1alpha1.FailedResourceReasonDependencyFailed,
						Message: fmt.Sprintf("referenced L3VNI %q not found", l2.Spec.RoutingDomain.L3VNI.Name),
					},
				})
				continue
			}
		case v1alpha1.RoutingDomainTypeL3VPN:
			if l2.Spec.RoutingDomain.L3VPN != nil && !validL3VPNNames.Has(l2.Spec.RoutingDomain.L3VPN.Name) {
				resourceErrors = append(resourceErrors, &openpeerrors.ResourceError{
					Obj: v1alpha1.FailedResource{
						Kind:    openpeerrors.KindL2VNI,
						Name:    l2.Name,
						Reason:  v1alpha1.FailedResourceReasonDependencyFailed,
						Message: fmt.Sprintf("referenced L3VPN %q not found", l2.Spec.RoutingDomain.L3VPN.Name),
					},
				})
				continue
			}
		}
		valid = append(valid, l2)
	}
	return valid, errors.Join(resourceErrors...)
}

// filterL2VNIsWithMissingTrunk drops the L2VNIs referencing an L2Trunk that
// does not apply to this node, or that failed validation. They stay in the
// API, but lose their data plane configuration until the trunk is available.
func filterL2VNIsWithMissingTrunk(l2Vnis []v1alpha1.L2VNI, validL2Trunks []v1alpha1.L2Trunk) ([]v1alpha1.L2VNI, error) {
	if len(l2Vnis) == 0 {
		return l2Vnis, nil
	}

	trunkNames := sets.New[string]()
	for _, trunk := range validL2Trunks {
		trunkNames.Insert(trunk.Name)
	}

	valid := make([]v1alpha1.L2VNI, 0, len(l2Vnis))
	var resourceErrors []error
	for _, l2 := range l2Vnis {
		if l2.Spec.Trunk == nil || trunkNames.Has(l2.Spec.Trunk.Name) {
			valid = append(valid, l2)
			continue
		}
		resourceErrors = append(resourceErrors, &openpeerrors.ResourceError{
			Obj: v1alpha1.FailedResource{
				Kind:    openpeerrors.KindL2VNI,
				Name:    l2.Name,
				Reason:  v1alpha1.FailedResourceReasonDependencyFailed,
				Message: fmt.Sprintf("referenced L2Trunk %q not found", l2.Spec.Trunk.Name),
			},
		})
	}
	return valid, errors.Join(resourceErrors...)
}

// missingUnderlayL2VNIErrors reports one DependencyFailed failure per L2VNI
// selected on a node with no matching Underlay. The L2VNIs stay in the desired
// configuration; without an Underlay the FRR conversion yields no configuration
// for them, so reporting is the only effect on the node.
func missingUnderlayL2VNIErrors(underlays []v1alpha1.Underlay, l2VNIs []v1alpha1.L2VNI) []error {
	if len(underlays) != 0 || len(l2VNIs) == 0 {
		return nil
	}
	errs := make([]error, 0, len(l2VNIs))
	for _, l2 := range l2VNIs {
		errs = append(errs, &openpeerrors.ResourceError{
			Obj: v1alpha1.FailedResource{
				Kind:    openpeerrors.KindL2VNI,
				Name:    l2.Name,
				Reason:  v1alpha1.FailedResourceReasonDependencyFailed,
				Message: "no Underlay selected for this node; L2VNI not configured",
			},
		})
	}
	return errs
}
