// SPDX-License-Identifier:Apache-2.0

package config

import (
	"context"
	"fmt"

	frrk8sv1beta1 "github.com/metallb/frr-k8s/api/v1beta1"
	"github.com/openperouter/openperouter/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Resources struct {
	Underlays         []v1alpha1.Underlay      `json:"underlays"`
	L3VNIs            []v1alpha1.L3VNI         `json:"l3vnis"`
	L2VNIs            []v1alpha1.L2VNI         `json:"l2vnis"`
	L2Trunks          []v1alpha1.L2Trunk       `json:"l2trunks"`
	L3VPNs            []v1alpha1.L3VPN         `json:"l3vpns"`
	L3Passthrough     []v1alpha1.L3Passthrough `json:"l3passthrough"`
	RawFRRConfigs     []v1alpha1.RawFRRConfig  `json:"rawfrrconfigs"`
	FRRConfigurations []frrk8sv1beta1.FRRConfiguration
}

type Updater struct {
	cli             client.Client
	openpeNamespace string
	frrk8sNamespace string
}

func UpdaterForCRs(r *rest.Config, openpeNs, frrk8sNs string) (*Updater, error) {
	myScheme := runtime.NewScheme()

	if err := v1alpha1.AddToScheme(myScheme); err != nil {
		return nil, err
	}

	if err := corev1.AddToScheme(myScheme); err != nil {
		return nil, err
	}

	if err := frrk8sv1beta1.AddToScheme(myScheme); err != nil {
		return nil, err
	}

	cl, err := client.New(r, client.Options{
		Scheme: myScheme,
	})

	if err != nil {
		return nil, err
	}

	return &Updater{
		cli:             cl,
		openpeNamespace: openpeNs,
		frrk8sNamespace: frrk8sNs,
	}, nil
}

func (u Updater) Update(r Resources) error {
	// we fill a map of objects to keep the order we add the resources random, as
	// it would happen by throwing a set of manifests against a cluster, hoping to
	// find corner cases that we would not find by adding them always in the same
	// order.
	objects := map[int]client.Object{}
	oldValues := map[int]client.Object{}
	key := 0
	for _, underlay := range r.Underlays {
		objects[key] = underlay.DeepCopy()
		oldValues[key] = underlay.DeepCopy()
		key++
	}
	for _, vni := range r.L3VNIs {
		objects[key] = vni.DeepCopy()
		oldValues[key] = vni.DeepCopy()
		key++
	}
	for _, vni := range r.L2VNIs {
		objects[key] = vni.DeepCopy()
		oldValues[key] = vni.DeepCopy()
		key++
	}
	for _, trunk := range r.L2Trunks {
		objects[key] = trunk.DeepCopy()
		oldValues[key] = trunk.DeepCopy()
		key++
	}
	for _, vpn := range r.L3VPNs {
		objects[key] = vpn.DeepCopy()
		oldValues[key] = vpn.DeepCopy()
		key++
	}
	for _, l3Passthrough := range r.L3Passthrough {
		objects[key] = l3Passthrough.DeepCopy()
		oldValues[key] = l3Passthrough.DeepCopy()
		key++
	}
	for _, rawFRRConfig := range r.RawFRRConfigs {
		objects[key] = rawFRRConfig.DeepCopy()
		oldValues[key] = rawFRRConfig.DeepCopy()
		key++
	}
	for _, frrConfig := range r.FRRConfigurations {
		objects[key] = frrConfig.DeepCopy()
		oldValues[key] = frrConfig.DeepCopy()
		key++
	}

	// Iterating over the map will return the items in a random order.
	for i, obj := range objects {
		switch obj.(type) {
		case *frrk8sv1beta1.FRRConfiguration:
			if obj.GetNamespace() == "" {
				obj.SetNamespace(u.frrk8sNamespace)
			}
		default:
			if obj.GetNamespace() == "" {
				obj.SetNamespace(u.openpeNamespace)
			}
		}

		_, err := controllerutil.CreateOrUpdate(context.Background(), u.cli, obj, func() error {
			// the mutate function is expected to change the object when updating.
			// we always override with the old version, and we change only the spec part.
			switch toChange := obj.(type) {
			case *v1alpha1.Underlay:
				old := oldValues[i].(*v1alpha1.Underlay)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.L3VNI:
				old := oldValues[i].(*v1alpha1.L3VNI)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.L2VNI:
				old := oldValues[i].(*v1alpha1.L2VNI)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.L2Trunk:
				old := oldValues[i].(*v1alpha1.L2Trunk)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.L3VPN:
				old := oldValues[i].(*v1alpha1.L3VPN)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.L3Passthrough:
				old := oldValues[i].(*v1alpha1.L3Passthrough)
				toChange.Spec = *old.Spec.DeepCopy()
			case *v1alpha1.RawFRRConfig:
				old := oldValues[i].(*v1alpha1.RawFRRConfig)
				toChange.Spec = *old.Spec.DeepCopy()
			case *frrk8sv1beta1.FRRConfiguration:
				old := oldValues[i].(*frrk8sv1beta1.FRRConfiguration)
				toChange.Spec = *old.Spec.DeepCopy()
			default:
				return fmt.Errorf("unsupported object, namespace: %s, name: %s, type: %T",
					obj.GetNamespace(), obj.GetName(), obj)
			}

			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// DeleteL2VNI deletes a named L2VNI. Update only creates or updates the
// resources it is given, so removing an entry from Resources does not remove
// it from the cluster.
func (o Updater) DeleteL2VNI(name string) error {
	return client.IgnoreNotFound(o.cli.Delete(context.Background(), &v1alpha1.L2VNI{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: o.openpeNamespace},
	}))
}

// CleanAll deletes all relevant resources in the namespace.
func (u Updater) CleanAll() error {
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.Underlay{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	return u.CleanButUnderlay()
}

// CleanButUnderlay deletes all resources but the underlays.
// This is needed as deleting underlays is a time consuming operation that
// will cause the router pods to be recreated.
func (u Updater) CleanButUnderlay() error {
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.L3VNI{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.L2VNI{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.L2Trunk{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.L3VPN{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.L3Passthrough{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &v1alpha1.RawFRRConfig{},
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if err := u.cli.DeleteAllOf(context.Background(), &frrk8sv1beta1.FRRConfiguration{},
		client.InNamespace(u.frrk8sNamespace)); err != nil {
		return err
	}
	return nil
}

// IsUnderlayClean returns an error if listing of underlays fails or if any underlay CR exists.
func (u Updater) IsUnderlayClean() error {
	underlayList := v1alpha1.UnderlayList{}
	if err := u.cli.List(context.Background(), &underlayList,
		client.InNamespace(u.openpeNamespace)); err != nil {
		return err
	}
	if len(underlayList.Items) > 0 {
		return fmt.Errorf("underlay list is not empty, existing: %+v", underlayList.Items)
	}
	return nil
}

func (u Updater) Client() client.Client {
	return u.cli
}

func (u Updater) Namespace() string {
	return u.openpeNamespace
}
