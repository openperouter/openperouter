// SPDX-License-Identifier:Apache-2.0

package conversion

import (
	"net"
	"testing"

	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAPItoHostConfigRouterMAC(t *testing.T) {
	apiConfig := APIConfigData{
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
	}

	tests := []struct {
		name            string
		routerMACPrefix string
		nodeIndex       int
		want            net.HardwareAddr
		wantErr         string
	}{
		{
			name:      "no prefix keeps the bridge MAC",
			nodeIndex: 42,
		},
		{
			name:            "node index fills the host bits",
			routerMACPrefix: "02:00:00:00:00:00/32",
			nodeIndex:       42,
			want:            net.HardwareAddr{0x02, 0x00, 0x00, 0x00, 0x00, 0x2a},
		},
		{
			name:            "node index does not fit the prefix",
			routerMACPrefix: "02:00:00:00:00:00/47",
			nodeIndex:       42,
			wantErr: "failed to translate L3VNIs to host, err: failed to translate L3VNI red, err: " +
				"failed to determine router MAC: node index 42 does not fit router MAC prefix \"02:00:00:00:00:00/47\"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := APItoHostConfig(tt.nodeIndex, tt.routerMACPrefix, "namespace", nil, apiConfig)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.L3VNIs, 1)
			require.Equal(t, tt.want, got.L3VNIs[0].RouterMAC)
		})
	}
}
