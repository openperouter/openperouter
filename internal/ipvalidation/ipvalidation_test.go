// SPDX-License-Identifier:Apache-2.0

package ipvalidation

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateL2GatewayIPs(t *testing.T) {
	tests := []struct {
		name       string
		gatewayIPs []string
		wantErr    string
	}{
		{name: "no gateway", gatewayIPs: nil},
		{name: "IPv4 gateway", gatewayIPs: []string{"192.168.1.1/24"}},
		{name: "IPv6 gateway", gatewayIPs: []string{"2001:db8::1/64"}},
		{name: "IPv6 link-local gateway", gatewayIPs: []string{"fe80::1/64"}, wantErr: "must not be link-local"},
		{name: "IPv4 link-local gateway", gatewayIPs: []string{"169.254.1.1/16"}, wantErr: "must not be link-local"},
		{name: "invalid gateway", gatewayIPs: []string{"not-a-cidr"}, wantErr: "invalid L2 gateway IP"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateL2GatewayIPs(tt.gatewayIPs)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
