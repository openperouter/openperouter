// SPDX-License-Identifier:Apache-2.0

package routerconfiguration

import (
	"testing"

	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/internal/conversion"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestHostConfigForInterfacesRouterMACUsesCurrentNodeIndex(t *testing.T) {
	const prefix = "02:00:00:00:00:00/32"
	config := interfacesConfiguration{
		targetNamespace: "namespace",
		APIConfigData: conversion.APIConfigData{
			Underlays: []v1alpha1.Underlay{{
				Spec: v1alpha1.UnderlaySpec{
					Interfaces: []v1alpha1.UnderlayInterface{{
						Type:          "NetworkDevice",
						NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "eth0"},
					}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{CIDRs: []string{"10.0.0.0/24"}},
				},
			}},
			L3VNIs: []v1alpha1.L3VNI{{
				ObjectMeta: metav1.ObjectMeta{Name: "red"},
				Spec:       v1alpha1.L3VNISpec{VRF: "red", VNI: 100},
			}},
		},
	}

	tests := []struct {
		name      string
		nodeIndex int
		want      string
	}{
		{name: "first node", nodeIndex: 1, want: "02:00:00:00:00:01"},
		{name: "second node", nodeIndex: 2, want: "02:00:00:00:00:02"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Reuse the configuration so each call must derive the MAC from the
			// index it is given instead of caching one.
			config.nodeIndex = tt.nodeIndex
			hostConfig, err := hostConfigForInterfaces(config, prefix, nil)
			require.NoError(t, err)
			require.Len(t, hostConfig.L3VNIs, 1)
			require.Equal(t, tt.want, hostConfig.L3VNIs[0].RouterMAC.String())
		})
	}
}

func TestHostConfigForInterfacesRouterMACOutOfRangeNodeIndex(t *testing.T) {
	config := interfacesConfiguration{
		targetNamespace: "namespace",
		nodeIndex:       2,
		APIConfigData: conversion.APIConfigData{
			Underlays: []v1alpha1.Underlay{{
				Spec: v1alpha1.UnderlaySpec{
					Interfaces: []v1alpha1.UnderlayInterface{{
						Type:          "NetworkDevice",
						NetworkDevice: &v1alpha1.NetworkDevice{InterfaceName: "eth0"},
					}},
					TunnelEndpoint: &v1alpha1.TunnelEndpointConfig{CIDRs: []string{"10.0.0.0/24"}},
				},
			}},
			L3VNIs: []v1alpha1.L3VNI{{
				ObjectMeta: metav1.ObjectMeta{Name: "red"},
				Spec:       v1alpha1.L3VNISpec{VRF: "red", VNI: 100},
			}},
		},
	}

	_, err := hostConfigForInterfaces(config, "02:00:00:00:00:00/47", nil)
	require.EqualError(t, err, "failed to convert config to host configuration: "+
		"failed to translate L3VNIs to host, err: failed to translate L3VNI red, err: "+
		"failed to determine router MAC: node index 2 does not fit router MAC prefix \"02:00:00:00:00:00/47\"")
}
