// SPDX-License-Identifier:Apache-2.0

package conversion

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openperouter/openperouter/api/v1alpha1"
	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	operatorapi "github.com/openperouter/openperouter/operator/api/v1alpha1"
)

func TestFromOperatorDatapathConfigValidator(t *testing.T) {
	const namespace = "openperouter-system"
	scheme := runtime.NewScheme()
	require.NoError(t, operatorapi.AddToScheme(scheme))

	trunkConfig := APIConfigData{L2Trunks: []v1alpha1.L2Trunk{sriovTrunk("vf", "enp1s0", 1)}}
	hostTrunkConfig := APIConfigData{L2Trunks: []v1alpha1.L2Trunk{hostTrunk()}}
	overlayConfig := APIConfigData{L2VNIs: []v1alpha1.L2VNI{{}}}

	tests := []struct {
		name       string
		operatorCR *operatorapi.OpenPERouter
		config     APIConfigData
		getErr     error
		wantErr    string
	}{
		{
			name:    "missing operator CR rejects a datapath-independent resource",
			config:  overlayConfig,
			wantErr: "OpenPERouter resource openperouter-system/openperouter must exist before configuring the router",
		},
		{
			name:       "operator CR in another namespace is ignored",
			operatorCR: operatorDatapathConfig("other-namespace", new("grout")),
			config:     overlayConfig,
			wantErr:    "OpenPERouter resource openperouter-system/openperouter must exist before configuring the router",
		},
		{
			name:       "kernel rejects SR-IOV trunks",
			operatorCR: operatorDatapathConfig(namespace, new("kernel")),
			config:     trunkConfig,
			wantErr:    "l2trunk vf: L2Trunks are only supported with the grout datapath",
		},
		{
			name:       "unset datapath defaults to kernel",
			operatorCR: operatorDatapathConfig(namespace, nil),
			config:     trunkConfig,
			wantErr:    "l2trunk vf: L2Trunks are only supported with the grout datapath",
		},
		{
			name:       "grout accepts SR-IOV trunks",
			operatorCR: operatorDatapathConfig(namespace, new("grout")),
			config:     trunkConfig,
		},
		{
			name:       "grout rejects host trunks",
			operatorCR: operatorDatapathConfig(namespace, new("grout")),
			config:     hostTrunkConfig,
			wantErr:    "l2trunk host: type Host is not supported with the grout datapath",
		},
		{
			name:       "unsupported datapath is rejected",
			operatorCR: operatorDatapathConfig(namespace, new("other")),
			config:     overlayConfig,
			wantErr:    `unsupported datapath "other" in OpenPERouter resource openperouter-system/openperouter`,
		},
		{
			name:    "lookup errors reject the request",
			config:  overlayConfig,
			getErr:  context.DeadlineExceeded,
			wantErr: "reading OpenPERouter resource openperouter-system/openperouter: context deadline exceeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.operatorCR != nil {
				builder.WithObjects(tt.operatorCR)
			}
			if tt.getErr != nil {
				builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tt.getErr
					},
				})
			}
			validator := &FromOperatorDatapathConfigValidator{
				Reader:            builder.Build(),
				OperatorNamespace: namespace,
			}
			err := validator.Validate(tt.config)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestKernelDatapathRejectsAcceleratedConfig(t *testing.T) {
	validator := &KernelDatapathConfigValidator{}
	err := validator.Validate(APIConfigData{
		Underlays: []v1alpha1.Underlay{
			{
				Spec: v1alpha1.UnderlaySpec{
					Interfaces: []v1alpha1.UnderlayInterface{
						{
							Type: v1alpha1.UnderlayInterfaceTypeNetworkDevice,
							NetworkDevice: &v1alpha1.NetworkDevice{
								InterfaceName:     "enp3s0f0v0",
								AcceleratedConfig: &v1alpha1.AcceleratedConfig{},
							},
						},
					},
				},
			},
		},
	})
	require.ErrorContains(t, err, "acceleratedConfig requires grout")
}

func TestKernelDatapathAllowsNetworkDeviceWithoutAcceleratedConfig(t *testing.T) {
	validator := &KernelDatapathConfigValidator{}
	err := validator.Validate(APIConfigData{
		Underlays: []v1alpha1.Underlay{
			{
				Spec: v1alpha1.UnderlaySpec{
					Interfaces: []v1alpha1.UnderlayInterface{
						{
							Type: v1alpha1.UnderlayInterfaceTypeNetworkDevice,
							NetworkDevice: &v1alpha1.NetworkDevice{
								InterfaceName: "eth0",
							},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
}

func TestGroutDatapathAllowsAcceleratedConfig(t *testing.T) {
	validator := &GroutDatapathConfigValidator{}
	err := validator.Validate(APIConfigData{
		Underlays: []v1alpha1.Underlay{
			{
				Spec: v1alpha1.UnderlaySpec{
					Interfaces: []v1alpha1.UnderlayInterface{
						{
							Type: v1alpha1.UnderlayInterfaceTypeNetworkDevice,
							NetworkDevice: &v1alpha1.NetworkDevice{
								InterfaceName:     "enp3s0f0v0",
								AcceleratedConfig: &v1alpha1.AcceleratedConfig{},
							},
						},
					},
				},
			},
		},
	})
	require.NoError(t, err)
}

func TestFilterL2TrunksForDatapath(t *testing.T) {
	first := sriovTrunk("first", "eth0", 1)
	second := sriovTrunk("second", "eth1", 256)
	tests := []struct {
		name        string
		filter      func([]v1alpha1.L2Trunk) ([]v1alpha1.L2Trunk, error)
		want        []v1alpha1.L2Trunk
		failedNames []string
	}{
		{name: "kernel rejects each trunk", filter: (&KernelDatapathConfigValidator{}).FilterL2Trunks,
			want: []v1alpha1.L2Trunk{}, failedNames: []string{"first", "second"}},
		{name: "grout keeps supported trunks", filter: (&GroutDatapathConfigValidator{}).FilterL2Trunks,
			want: []v1alpha1.L2Trunk{first}, failedNames: []string{"second"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.filter([]v1alpha1.L2Trunk{first, second})
			require.Equal(t, tt.want, got)
			failures := openpeerrors.CollectFailures(err)
			var names []string
			for _, failure := range failures {
				require.Equal(t, openpeerrors.KindL2Trunk, failure.Kind)
				require.Equal(t, v1alpha1.FailedResourceReasonValidationFailed, failure.Reason)
				names = append(names, failure.Name)
			}
			require.Equal(t, tt.failedNames, names)
		})
	}
}

func operatorDatapathConfig(namespace string, datapath *string) *operatorapi.OpenPERouter {
	return &operatorapi.OpenPERouter{
		ObjectMeta: metav1.ObjectMeta{Name: operatorapi.OpenPERouterName, Namespace: namespace},
		Spec:       operatorapi.OpenPERouterSpec{Datapath: datapath},
	}
}
