// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/vishvananda/netlink"
)

// checkVXLanConfigured reports why an existing VXLAN must be replaced. An
// external vnifilter device has VxlanId 0: the VNI set lives in the VNI filter
// entries, so comparing VxlanId alone would recreate the device on every
// reconcile. The entries themselves are converged in place by ensureVlanToVNI.
func checkVXLanConfigured(observed, desired *netlink.Vxlan, vniFilterEnabled bool) error {
	if !observed.FlowBased || observed.VxlanId != 0 {
		return errors.New("VXLAN is not an external metadata device")
	}
	if !vniFilterEnabled {
		return errors.New("VXLAN VNI filtering is not enabled")
	}
	if observed.Port != desired.Port {
		return fmt.Errorf("port is not one coming from params: %d, %d", observed.Port, desired.Port)
	}
	if observed.Learning {
		return errors.New("VTEP learning is enabled")
	}
	if !observed.SrcAddr.Equal(desired.SrcAddr) {
		return fmt.Errorf("src addr does not match vtep ip: %v, expected %v", observed.SrcAddr, desired.SrcAddr)
	}
	if observed.VtepDevIndex != desired.VtepDevIndex {
		return fmt.Errorf("vtep dev index is not tunnel endpoint index: %d %d", observed.VtepDevIndex, desired.VtepDevIndex)
	}
	return nil
}

const vniPrefix = "vni"

func vxLanNameFromVNI(vni int32) string {
	return fmt.Sprintf("%s%d", vniPrefix, vni)
}

func vniFromVXLanName(name string) (int32, error) {
	if !strings.HasPrefix(name, vniPrefix) {
		return 0, NotRouterInterfaceError{Name: name}
	}
	vni := strings.TrimPrefix(name, vniPrefix)
	res, err := strconv.ParseInt(vni, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("failed to get vni for vxlan %s", name)
	}
	return int32(res), nil
}
