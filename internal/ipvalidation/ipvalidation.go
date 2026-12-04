// SPDX-License-Identifier:Apache-2.0

package ipvalidation

import (
	"fmt"
	"net"
)

// ValidateL2GatewayIPs rejects link-local gateway addresses. The gateway SVI's
// link-local address is derived from the VTEP, so a configured link-local
// gateway would be replaced during convergence.
func ValidateL2GatewayIPs(gatewayIPs []string) error {
	for _, raw := range gatewayIPs {
		ip, _, err := net.ParseCIDR(raw)
		if err != nil {
			return fmt.Errorf("invalid L2 gateway IP %s: %w", raw, err)
		}
		if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("L2 gateway IP %s must not be link-local", raw)
		}
	}
	return nil
}
