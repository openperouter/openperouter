// SPDX-License-Identifier:Apache-2.0

package routerconfiguration

import (
	"context"
	"fmt"

	"github.com/openperouter/openperouter/api/static"
	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/internal/conversion"
	"github.com/openperouter/openperouter/internal/crdschema"
	"github.com/openperouter/openperouter/internal/staticconfiguration"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sjson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

var (
	underlayGVK      = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "Underlay"}
	l3vniGVK         = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "L3VNI"}
	l2vniGVK         = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "L2VNI"}
	l2trunkGVK       = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "L2Trunk"}
	l3vpnGVK         = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "L3VPN"}
	l3passthroughGVK = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "L3Passthrough"}
	rawFRRConfigGVK  = schema.GroupVersionKind{Group: "network.openperouter.io", Version: "v1alpha1", Kind: "RawFRRConfig"}
)

const (
	// StaticSourceLabel is the label key used to identify resources mirrored from static config.
	StaticSourceLabel = "openperouter.github.io/source"
	// StaticSourceValue is the label value for resources mirrored from static config.
	StaticSourceValue = "static"
	// StaticNodeLabel is the label key for the node name that owns static resources.
	StaticNodeLabel = "openperouter.github.io/static-node"
)

func readStaticConfigs(configDir, nodeName, namespace string) (conversion.APIConfigData, error) {
	routerConfigs, err := staticconfiguration.ReadRouterConfigs(configDir)
	if err != nil {
		return conversion.APIConfigData{}, fmt.Errorf("failed to read router configs: %w", err)
	}

	apiConfigs := make([]conversion.APIConfigData, len(routerConfigs))
	for i, rc := range routerConfigs {
		cfg, err := staticConfigToAPIConfig(rc, nodeName, namespace)
		if err != nil {
			return conversion.APIConfigData{}, fmt.Errorf("failed to convert static config to API config: %w", err)
		}
		apiConfigs[i] = cfg
	}

	merged, err := conversion.MergeAPIConfigs(apiConfigs...)
	if err != nil {
		return conversion.APIConfigData{}, fmt.Errorf("failed to merge static configs: %w", err)
	}

	return merged, nil
}

func staticConfigToAPIConfig(staticConfig *static.PERouterConfig, nodeName, namespace string) (conversion.APIConfigData, error) {
	var allErrors field.ErrorList

	nodeSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			"kubernetes.io/hostname": nodeName,
		},
	}

	underlays, passwords, underlayErrs := staticUnderlaysToAPI(staticConfig.Underlays, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, underlayErrs...)

	l3vnis, l3vniErrs := staticL3VNIsToAPI(staticConfig.L3VNIs, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, l3vniErrs...)

	l2vnis, l2vniErrs := staticL2VNIsToAPI(staticConfig.L2VNIs, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, l2vniErrs...)

	l2trunks, l2trunkErrs := staticL2TrunksToAPI(staticConfig.L2Trunks, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, l2trunkErrs...)

	l3vpns, l3vpnErrs := staticL3VPNsToAPI(staticConfig.L3VPNs, nodeName, namespace)
	allErrors = append(allErrors, l3vpnErrs...)

	l3passthrough, passthroughErrs := staticL3PassthroughToAPI(
		staticConfig.BGPPassthrough, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, passthroughErrs...)

	rawFRRConfigs, rawFRRErrs := staticRawFRRConfigsToAPI(
		staticConfig.RawFRRConfigs, nodeName, namespace, nodeSelector)
	allErrors = append(allErrors, rawFRRErrs...)

	if len(allErrors) > 0 {
		return conversion.APIConfigData{}, fmt.Errorf("validation errors in static config: %v", allErrors.ToAggregate())
	}

	return conversion.APIConfigData{
		Underlays:     underlays,
		L3VNIs:        l3vnis,
		L2VNIs:        l2vnis,
		L2Trunks:      l2trunks,
		L3VPNs:        l3vpns,
		L3Passthrough: l3passthrough,
		RawFRRConfigs: rawFRRConfigs,
		Passwords:     passwords,
	}, nil
}

func staticL3VNIsToAPI(staticL3VNIs []static.StaticL3VNI, nodeName, namespace string,
	nodeSelector *metav1.LabelSelector) ([]v1alpha1.L3VNI, field.ErrorList) {
	l3vnis := make([]v1alpha1.L3VNI, len(staticL3VNIs))
	var errs field.ErrorList
	for i, staticL3 := range staticL3VNIs {
		spec := staticL3.L3VNISpec
		spec.NodeSelector = nodeSelector
		l3vnis[i] = v1alpha1.L3VNI{
			TypeMeta:   staticTypeMeta("L3VNI"),
			ObjectMeta: staticObjectMeta(staticL3.Name, nodeName, namespace),
			Spec:       spec,
		}
		result, validationErrs := applyDefaultsAndValidate(&l3vnis[i], l3vniGVK)
		if len(validationErrs) > 0 {
			errs = append(errs, validationErrs...)
			continue
		}
		l3vnis[i] = *result
	}
	return l3vnis, errs
}

func staticL2VNIsToAPI(staticL2VNIs []static.StaticL2VNI, nodeName, namespace string,
	nodeSelector *metav1.LabelSelector) ([]v1alpha1.L2VNI, field.ErrorList) {
	l2vnis := make([]v1alpha1.L2VNI, len(staticL2VNIs))
	var errs field.ErrorList
	for i, staticL2 := range staticL2VNIs {
		spec := staticL2.L2VNISpec
		spec.NodeSelector = nodeSelector
		rewriteL2VNIDependencies(&spec, nodeName)
		l2vnis[i] = v1alpha1.L2VNI{
			TypeMeta:   staticTypeMeta("L2VNI"),
			ObjectMeta: staticObjectMeta(staticL2.Name, nodeName, namespace),
			Spec:       spec,
		}
		result, validationErrs := applyDefaultsAndValidate(&l2vnis[i], l2vniGVK)
		if len(validationErrs) > 0 {
			errs = append(errs, validationErrs...)
			continue
		}
		l2vnis[i] = *result
	}
	return l2vnis, errs
}

func staticL2TrunksToAPI(staticL2Trunks []static.StaticL2Trunk, nodeName, namespace string,
	nodeSelector *metav1.LabelSelector) ([]v1alpha1.L2Trunk, field.ErrorList) {
	l2trunks := make([]v1alpha1.L2Trunk, len(staticL2Trunks))
	var errs field.ErrorList
	for i, staticTrunk := range staticL2Trunks {
		spec := staticTrunk.L2TrunkSpec
		spec.NodeSelector = nodeSelector
		l2trunks[i] = v1alpha1.L2Trunk{
			TypeMeta:   staticTypeMeta("L2Trunk"),
			ObjectMeta: staticObjectMeta(staticTrunk.Name, nodeName, namespace),
			Spec:       spec,
		}
		result, validationErrs := applyDefaultsAndValidate(&l2trunks[i], l2trunkGVK)
		if len(validationErrs) > 0 {
			errs = append(errs, validationErrs...)
			continue
		}
		// The webhook runs the same validation on dynamic trunks; static trunks
		// must not bypass the rules the CRD schema does not express.
		if _, err := conversion.FilterValidL2Trunks([]v1alpha1.L2Trunk{*result}); err != nil {
			errs = append(errs, field.Invalid(
				field.NewPath("l2trunks").Index(i), staticTrunk.Name, err.Error()))
			continue
		}
		l2trunks[i] = *result
	}
	return l2trunks, errs
}

func staticL3VPNsToAPI(
	staticL3VPNs []static.StaticL3VPN,
	nodeName, namespace string,
) ([]v1alpha1.L3VPN, field.ErrorList) {
	l3vpns := make([]v1alpha1.L3VPN, len(staticL3VPNs))
	var errs field.ErrorList
	for i, staticVPN := range staticL3VPNs {
		l3vpns[i] = v1alpha1.L3VPN{
			TypeMeta:   staticTypeMeta("L3VPN"),
			ObjectMeta: staticObjectMeta(staticVPN.Name, nodeName, namespace),
			Spec:       staticVPN.L3VPNSpec,
		}
		result, validationErrs := applyDefaultsAndValidate(&l3vpns[i], l3vpnGVK)
		if len(validationErrs) > 0 {
			errs = append(errs, validationErrs...)
			continue
		}
		l3vpns[i] = *result
	}
	return l3vpns, errs
}

func staticL3PassthroughToAPI(spec v1alpha1.L3PassthroughSpec, nodeName, namespace string,
	nodeSelector *metav1.LabelSelector) ([]v1alpha1.L3Passthrough, field.ErrorList) {
	if spec.HostSession.ASN == 0 {
		return nil, nil
	}
	spec.NodeSelector = nodeSelector
	passthrough := v1alpha1.L3Passthrough{
		TypeMeta:   staticTypeMeta("L3Passthrough"),
		ObjectMeta: staticObjectMeta("l3passthrough", nodeName, namespace),
		Spec:       spec,
	}
	result, errs := applyDefaultsAndValidate(&passthrough, l3passthroughGVK)
	if len(errs) > 0 {
		return nil, errs
	}
	return []v1alpha1.L3Passthrough{*result}, nil
}

func staticRawFRRConfigsToAPI(specs []v1alpha1.RawFRRConfigSpec, nodeName, namespace string,
	nodeSelector *metav1.LabelSelector) ([]v1alpha1.RawFRRConfig, field.ErrorList) {
	configs := make([]v1alpha1.RawFRRConfig, len(specs))
	var errs field.ErrorList
	for i, spec := range specs {
		spec.NodeSelector = nodeSelector
		configs[i] = v1alpha1.RawFRRConfig{
			TypeMeta:   staticTypeMeta("RawFRRConfig"),
			ObjectMeta: staticObjectMeta(fmt.Sprintf("rawfrrconfig-%d", i), nodeName, namespace),
			Spec:       spec,
		}
		result, validationErrs := applyDefaultsAndValidate(&configs[i], rawFRRConfigGVK)
		if len(validationErrs) > 0 {
			errs = append(errs, validationErrs...)
			continue
		}
		configs[i] = *result
	}
	return configs, errs
}

func rewriteL2VNIDependencies(spec *v1alpha1.L2VNISpec, nodeName string) {
	if spec.RoutingDomain != nil {
		if spec.RoutingDomain.L3VNI != nil {
			spec.RoutingDomain.L3VNI.Name = staticResourceName(nodeName, spec.RoutingDomain.L3VNI.Name)
		}
		if spec.RoutingDomain.L3VPN != nil {
			spec.RoutingDomain.L3VPN.Name = staticResourceName(nodeName, spec.RoutingDomain.L3VPN.Name)
		}
	}
	if spec.Trunk != nil {
		spec.Trunk.Name = staticResourceName(nodeName, spec.Trunk.Name)
	}
}

func staticTypeMeta(kind string) metav1.TypeMeta {
	return metav1.TypeMeta{
		Kind:       kind,
		APIVersion: "network.openperouter.io/v1alpha1",
	}
}

func staticObjectMeta(name, nodeName, namespace string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:      staticResourceName(nodeName, name),
		Namespace: namespace,
		Labels: map[string]string{
			StaticSourceLabel: StaticSourceValue,
			StaticNodeLabel:   nodeName,
		},
	}
}

func staticResourceName(nodeName, name string) string {
	return fmt.Sprintf("static-%s-%s", nodeName, name)
}

// applyDefaultsAndValidate converts a typed CRD object to unstructured, applies
// CRD-schema defaults, validates using CEL rules, and converts back.
func applyDefaultsAndValidate[T any](obj *T, gvk schema.GroupVersionKind) (*T, field.ErrorList) {
	rawMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, field.ErrorList{
			field.InternalError(
				field.NewPath(""),
				fmt.Errorf("converting to unstructured: %T: %w", *obj, err),
			),
		}
	}

	normalizedMap, err := normalizeGoTypes(rawMap)
	if err != nil {
		return nil, field.ErrorList{
			field.InternalError(
				field.NewPath(""),
				fmt.Errorf("normalizing Go types: %T: %w", *obj, err),
			),
		}
	}

	unstrObj := &unstructured.Unstructured{Object: normalizedMap}

	if err := crdschema.ApplyDefaults(unstrObj, gvk); err != nil {
		return nil, field.ErrorList{
			field.InternalError(
				field.NewPath(""),
				fmt.Errorf("applying defaults: %T: %w", *obj, err),
			),
		}
	}

	if valErrs := crdschema.Validate(context.Background(), unstrObj, gvk); len(valErrs) > 0 {
		for i := range valErrs {
			valErrs[i].Field = fmt.Sprintf("%T: %s", *obj, valErrs[i].Field)
		}
		return nil, valErrs
	}

	var result T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstrObj.Object, &result); err != nil {
		return nil, field.ErrorList{
			field.InternalError(
				field.NewPath(""),
				fmt.Errorf("converting from unstructured: %T: %w", *obj, err),
			),
		}
	}

	return &result, nil
}

// normalizeGoTypes performs a JSON round-trip to normalize Go types (uint32 -> int64)
// so CEL validation works correctly. Without this, uint32 fields become uint64
// in the map, which CEL rejects. We use k8s.io/apimachinery/pkg/util/json
// which preserves integer types (unlike encoding/json which uses float64).
func normalizeGoTypes(m map[string]any) (map[string]any, error) {
	jsonData, err := k8sjson.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshalling to JSON: %w", err)
	}
	var normalized map[string]any
	if err := k8sjson.Unmarshal(jsonData, &normalized); err != nil {
		return nil, fmt.Errorf("unmarshalling from JSON: %w", err)
	}
	return normalized, nil
}

func staticUnderlaysToAPI(
	staticUnderlays []static.StaticUnderlaySpec,
	nodeName, namespace string,
	nodeSelector *metav1.LabelSelector,
) ([]v1alpha1.Underlay, map[string]string, field.ErrorList) {
	var allErrors field.ErrorList
	var underlays []v1alpha1.Underlay
	passwords := make(map[string]string)
	for i, staticUnderlay := range staticUnderlays {
		if errs := validateStaticNeighbors(staticUnderlay.Neighbors); len(errs) > 0 {
			allErrors = append(allErrors, errs...)
			continue
		}
		for _, sn := range staticUnderlay.Neighbors {
			if sn.Password != nil {
				passwords[conversion.NeighborID(sn.Neighbor)] = *sn.Password
			}
		}
		spec := staticUnderlay.UnderlaySpec
		spec.NodeSelector = nodeSelector
		spec.Neighbors = make([]v1alpha1.Neighbor, len(staticUnderlay.Neighbors))
		for j, sn := range staticUnderlay.Neighbors {
			neighbor := sn.Neighbor
			if sn.Password != nil {
				// The static plaintext value supplies authentication, so retaining a
				// Secret reference would make the mirrored CR misleading.
				neighbor.PasswordSecret = nil
			}
			spec.Neighbors[j] = neighbor
		}
		underlay := v1alpha1.Underlay{
			TypeMeta: metav1.TypeMeta{
				Kind:       "Underlay",
				APIVersion: "network.openperouter.io/v1alpha1",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("static-%s-underlay-%d", nodeName, i),
				Namespace: namespace,
				Labels: map[string]string{
					StaticSourceLabel: StaticSourceValue,
					StaticNodeLabel:   nodeName,
				},
			},
			Spec: spec,
		}
		result, errs := applyDefaultsAndValidate(&underlay, underlayGVK)
		if len(errs) > 0 {
			allErrors = append(allErrors, errs...)
			continue
		}
		underlays = append(underlays, *result)
	}
	return underlays, passwords, allErrors
}

// validateStaticNeighbors validates plaintext passwords carried by static
// (systemd) neighbors. Other neighbor constraints are enforced by the CRD
// schema and conversion.ValidateUnderlays during reconciliation.
func validateStaticNeighbors(neighbors []static.StaticNeighbor) field.ErrorList {
	var errs field.ErrorList
	for _, neighbor := range neighbors {
		if neighbor.Password == nil {
			continue
		}
		if err := validatePassword(*neighbor.Password); err != nil {
			errs = append(errs, field.Invalid(
				field.NewPath("neighbors").Key(conversion.NeighborID(neighbor.Neighbor)).Child("password"),
				nil,
				fmt.Sprintf("static config password: %s", err),
			))
		}
	}
	return errs
}
