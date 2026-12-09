// SPDX-License-Identifier:Apache-2.0

package hostnetwork

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/openperouter/openperouter/internal/netnamespace"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

const vniFilterProbeDevice = "opvnifprobe"

// vniFilterSupport caches a successful capability probe: the probe creates and
// deletes a device, so it must not run on every reconcile.
var vniFilterSupport atomic.Bool

// probeVniFilterDevice is a test seam.
var probeVniFilterDevice = func() error {
	if link, err := netlink.LinkByName(vniFilterProbeDevice); err == nil {
		if err := netlink.LinkDel(link); err != nil {
			return fmt.Errorf("removing stale probe device %s: %w", vniFilterProbeDevice, err)
		}
	}
	probe := &netlink.Vxlan{
		LinkAttrs: netlink.LinkAttrs{Name: vniFilterProbeDevice},
		FlowBased: true,
		Port:      4789,
	}
	created, err := createVniFilterVxlan(probe)
	if err != nil {
		return err
	}
	checkErr := checkVniFilterEnabled(created)
	if err := netlink.LinkDel(created); err != nil {
		return errors.Join(checkErr, fmt.Errorf("removing probe device %s: %w", vniFilterProbeDevice, err))
	}
	return checkErr
}

// EnsureVniFilterSupport verifies the kernel can create an external vnifilter
// VXLAN device before any legacy device is purged. It fails closed: a node
// without support keeps its current dataplane instead of losing it to a
// migration it cannot complete.
func EnsureVniFilterSupport(targetNS string) error {
	if vniFilterSupport.Load() {
		return nil
	}
	ns, err := netns.GetFromPath(targetNS)
	if err != nil {
		return fmt.Errorf("EnsureVniFilterSupport: failed to get network namespace %s: %w", targetNS, err)
	}
	defer func() {
		if err := ns.Close(); err != nil {
			slog.Error("failed to close namespace", "namespace", targetNS, "error", err)
		}
	}()

	if err := netnamespace.In(ns, probeVniFilterDevice); err != nil {
		slog.Info("VXLAN VNI filtering is not supported, keeping the current dataplane",
			"namespace", targetNS, "error", err)
		return fmt.Errorf("kernel does not support VXLAN VNI filtering (Linux 5.18 or newer is required): %w", err)
	}
	vniFilterSupport.Store(true)
	return nil
}

// PurgeLegacyVXLans deletes the traditional per-VNI VXLAN devices that
// pre-date the VLAN-aware model from ns. A traditional device and an external
// vnifilter device cannot share a UDP port in one network namespace, so every
// legacy device on a configured port must go before any external device is
// brought up. It returns the namespace's links with the deleted devices
// removed, so the caller can reuse the listing.
func PurgeLegacyVXLans(ns netns.NsHandle, ports []int32) ([]netlink.Link, error) {
	configuredPorts := make(map[int32]struct{}, len(ports))
	for _, port := range ports {
		configuredPorts[port] = struct{}{}
	}

	var links []netlink.Link
	var purgeErr error
	err := netnamespace.In(ns, func() error {
		var err error
		links, err = netlink.LinkList()
		if err != nil {
			return fmt.Errorf("listing links: %w", err)
		}
		if len(ports) == 0 {
			return nil
		}
		remaining := links[:0]
		var errs []error
		for _, link := range links {
			deleted, err := purgeLegacyVXLan(link, configuredPorts)
			if err != nil {
				errs = append(errs, err)
			}
			if !deleted {
				remaining = append(remaining, link)
			}
		}
		links = remaining
		purgeErr = errors.Join(errs...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("PurgeLegacyVXLans: %w", err)
	}
	return links, purgeErr
}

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

// purgeLegacyVXLan deletes link when it is a legacy per-VNI VXLAN on a
// configured port, and reports whether it deleted it. Links that are not
// legacy VXLANs, and devices whose names are not canonical VNIs, are ignored.
func purgeLegacyVXLan(link netlink.Link, configuredPorts map[int32]struct{}) (bool, error) {
	vxlan, ok := link.(*netlink.Vxlan)
	if !ok {
		return false, nil
	}
	if _, configured := configuredPorts[int32(vxlan.Port)]; !configured {
		return false, nil
	}
	vni, canonical := canonicalVNIFromVXLanName(vxlan.Name)
	if !canonical {
		return false, nil
	}
	// External devices have no fixed VNI and are already migrated.
	if vxlan.FlowBased && vxlan.VxlanId == 0 {
		return false, nil
	}
	if vxlan.VxlanId != int(vni) {
		return false, nil
	}
	slog.Info("purging legacy VXLAN device", "device", vxlan.Name, "port", vxlan.Port,
		"reason", "device does not use external VNI filtering")
	if err := netlink.LinkDel(link); err != nil && !errors.Is(err, unix.ENODEV) {
		return false, fmt.Errorf("deleting legacy VXLAN %s: %w", vxlan.Name, err)
	}
	return true, nil
}

// checkVniFilterEnabled verifies the kernel actually enabled VNI filtering on a
// freshly created probe device. Creating the device with the attribute is not
// enough: a kernel that drops it must not be reported as supported, or the
// legacy purge would run against a dataplane it cannot replace.
func checkVniFilterEnabled(link netlink.Link) error {
	enabled, err := vniFilterEnabled(link.Attrs().Index)
	if err != nil {
		return fmt.Errorf("reading VNI filter flag of probe device %s: %w", link.Attrs().Name, err)
	}
	if !enabled {
		return fmt.Errorf("probe device %s was created without VNI filtering", link.Attrs().Name)
	}
	return nil
}

// canonicalVNIFromVXLanName returns the VNI encoded in name when name is
// exactly the form vxLanNameFromVNI produces. Other vni-prefixed names, such as
// vni100x or vni007, belong to other tools and must not be parsed or purged.
func canonicalVNIFromVXLanName(name string) (int32, bool) {
	vni, err := vniFromVXLanName(name)
	if err != nil {
		return 0, false
	}
	return vni, vxLanNameFromVNI(vni) == name
}
