// SPDX-License-Identifier:Apache-2.0

package routerconfiguration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"sync"

	"github.com/openperouter/openperouter/api/v1alpha1"
	"github.com/openperouter/openperouter/internal/conversion"
	openpeerrors "github.com/openperouter/openperouter/internal/errors"
	"github.com/openperouter/openperouter/internal/hostnetwork"
	"github.com/openperouter/openperouter/internal/hostnetwork/bridgerefresh"
	"github.com/openperouter/openperouter/internal/sysctl"
	"github.com/vishvananda/netns"
)

type interfacesConfiguration struct {
	targetNamespace string
	nodeIndex       int
	conversion.APIConfigData
}

// vnis holds the VNIs whose devices must stay on the node after a
// datapath reconcile cycle, either because they were configured or because
// their setup failed transiently.
type vnis struct {
	l3VNIs []hostnetwork.L3VNIParams
	l3VPNs []hostnetwork.L3VPNParams
	l2VNIs []hostnetwork.L2VNIParams
}

// KernelDatapathConfigurator configures the host via kernel netlink calls.
// It supports the full API surface.
type KernelDatapathConfigurator struct {
	conversion.KernelDatapathConfigValidator
	RouterMACPrefix string
	ReadFRRSource   func(context.Context) (net.IP, error)
	reconcileMu     sync.Mutex
}

var newVNIConfigurator = hostnetwork.NewVNIConfigurator
var removeIsolation = hostnetwork.ReconcileSRv6Isolation
var removeAllVRFs = hostnetwork.RemoveAllVRFs
var removeNonConfiguredVRFs = hostnetwork.RemoveNonConfiguredVRFs
var cleanupOrphanGuards = hostnetwork.CleanupOrphanVRFDefaultGuards

// InterfaceNameForFRR returns the name unchanged: in the kernel datapath FRR
// peers over the underlay network devices themselves.
func (k *KernelDatapathConfigurator) InterfaceNameForFRR(name string) string {
	return name
}

func (k *KernelDatapathConfigurator) Configure(ctx context.Context, config interfacesConfiguration) error { // nolint:gocognit
	routerMAC, err := hostnetwork.RouterMACForNode(k.RouterMACPrefix, config.nodeIndex)
	if err != nil {
		return fmt.Errorf("failed to generate router MAC: %w", err)
	}
	ovsClient := &hostnetwork.OVSClient{}
	defer ovsClient.Close()

	currentUnderlayIfaces, err := hostnetwork.UnderlayInterfaces(config.targetNamespace)
	if err != nil {
		return fmt.Errorf("failed to check if target namespace %s has underlay: %w", config.targetNamespace, err)
	}
	if len(config.Underlays) == 0 {
		return restoreUnderlay(ctx, ovsClient, config.targetNamespace, currentUnderlayIfaces)
	}

	slog.InfoContext(ctx, "configure interface start", "namespace", config.targetNamespace)
	defer slog.InfoContext(ctx, "configure interface end", "namespace", config.targetNamespace)
	apiConfig := conversion.APIConfigData{
		Underlays:     config.Underlays,
		L3VNIs:        config.L3VNIs,
		L2VNIs:        config.L2VNIs,
		L3VPNs:        config.L3VPNs,
		L3Passthrough: config.L3Passthrough,
	}
	hostConfig, err := conversion.APItoHostConfig(config.nodeIndex, config.targetNamespace, apiConfig)
	if err != nil {
		return fmt.Errorf("failed to convert config to host configuration: %w", err)
	}

	// This must run before underlay interfaces are added to the namespace.
	if err := ensureSysctlsForConfig(ctx, config); err != nil {
		return err
	}

	removeAllVNIs, err := areAllUnderlayInterfacesToBeRemoved(ctx, config, hostConfig)
	if err != nil {
		return err
	}
	if removeAllVNIs {
		// VXLAN tunnels are bound to the current underlay interfaces. If all underlay interfaces are being
		// replaced, tear down the VNIs first so they don't reference stale interfaces; they'll be recreated
		// on top of the new underlay.
		if err := hostnetwork.RemoveAllVNIs(ovsClient, config.targetNamespace); err != nil {
			slog.Warn("failed to remove vnis during underlay change", "err", err)
		}
		bridgerefresh.StopAllVNIs()
	}

	slog.InfoContext(ctx, "setting up underlay")

	if err := hostnetwork.SetupUnderlay(ctx, hostConfig.Underlay); err != nil {
		return fmt.Errorf("failed to setup underlay: %w", err)
	}

	remainingSource, err := remainingSRv6Source(config.Underlays[0].Spec.SRV6, hostConfig.Underlay.TunnelEndpoint)
	if err != nil {
		return err
	}
	if k.ReadFRRSource != nil && remainingSource != nil && len(hostConfig.L3VPNs) > 0 {
		if err := hostnetwork.CheckAppliedSRv6Source(ctx, config.targetNamespace, remainingSource); err != nil {
			return err
		}
	}
	failedDomains, err := prepareIsolationWithObsoleteCleanup(config.targetNamespace, hostConfig, remainingSource)
	if err != nil {
		return err
	}

	for i := range hostConfig.L3VNIs {
		hostConfig.L3VNIs[i].RouterMAC = routerMAC
	}
	vnisToKeep, resourceErrors := setupVNIs(ctx, ovsClient, config.targetNamespace, hostConfig, failedDomains)
	if err := hostnetwork.FinishSRv6Isolation(config.targetNamespace, hostConfig.L3VPNs, remainingSource,
		isolationTenantNames(hostConfig)...); err != nil {
		return errors.Join(append(resourceErrors, fmt.Errorf("retire SRv6 isolation after attachment setup: %w", err))...)
	}
	slog.InfoContext(ctx, "setting up passthrough")
	if hostConfig.L3Passthrough != nil {
		if err := hostnetwork.SetupPassthrough(ctx, *hostConfig.L3Passthrough); err != nil {
			resourceErrors = append(resourceErrors, overlayAttachmentError(
				openpeerrors.KindL3Passthrough, config.L3Passthrough[0].Name, err.Error()))
		}
	}

	configuredVNIs := make([]hostnetwork.VNIParams, 0, len(vnisToKeep.l3VNIs)+len(vnisToKeep.l2VNIs))
	configuredVRFs := map[string]bool{}
	for _, vni := range vnisToKeep.l3VNIs {
		configuredVNIs = append(configuredVNIs, vni.VNIParams)
		configuredVRFs[vni.VRF] = true
	}
	for _, l2vni := range vnisToKeep.l2VNIs {
		configuredVNIs = append(configuredVNIs, l2vni.VNIParams)
		configuredVRFs[l2vni.VRF] = true
	}
	for _, l3vpn := range vnisToKeep.l3VPNs {
		configuredVRFs[l3vpn.VRF] = true
	}

	slog.InfoContext(ctx, "removing deleted vnis")
	if err := hostnetwork.RemoveNonConfiguredVNIs(ovsClient, config.targetNamespace, configuredVNIs); err != nil {
		return errors.Join(append(resourceErrors, fmt.Errorf("failed to remove deleted vnis: %w", err))...)
	}
	bridgerefresh.StopForRemovedVNIs(vnisToKeep.l2VNIs)

	slog.InfoContext(ctx, "removing deleted l3vpns")
	if err := hostnetwork.RemoveNonConfiguredL3VPNs(vnisToKeep.l3VPNs); err != nil {
		return errors.Join(append(resourceErrors, fmt.Errorf("failed to remove deleted l3vpns: %w", err))...)
	}

	slog.InfoContext(ctx, "removing deleted vrfs")
	if err := removeNonConfiguredVRFs(config.targetNamespace,
		configuredVRFs); err != nil {
		resourceErrors = append(resourceErrors, fmt.Errorf("failed to remove deleted vrfs: %w", err))
		var removal *hostnetwork.VRFRemovalError
		if !errors.As(err, &removal) || !removal.OnlyOrphanGuards {
			return errors.Join(resourceErrors...)
		}
	}

	if len(config.L3Passthrough) == 0 {
		if err := hostnetwork.RemovePassthrough(config.targetNamespace); err != nil {
			return errors.Join(append(resourceErrors, fmt.Errorf("failed to remove passthrough: %w", err))...)
		}
	}
	return errors.Join(resourceErrors...)
}

func prepareIsolationWithObsoleteCleanup(targetNamespace string, hostConfig conversion.HostConfigData,
	remainingSource net.IP,
) (map[string]error, error) {
	failedDomains := map[string]error{}
	for {
		err := hostnetwork.PrepareSRv6Isolation(targetNamespace, hostConfig.L3VPNs, remainingSource, isolationTenantNames(hostConfig)...)
		if err == nil {
			return failedDomains, nil
		}
		var conflict *hostnetwork.VRFTableOwnershipError
		if errors.As(err, &conflict) {
			desired := map[string]bool{}
			for _, vni := range hostConfig.L3VNIs {
				desired[vni.VRF] = true
			}
			for _, vpn := range hostConfig.L3VPNs {
				desired[vpn.VRF] = true
			}
			for _, vni := range hostConfig.L2VNIs {
				desired[vni.VRF] = true
			}
			if err := hostnetwork.CleanupObsoleteIsolationVRF(targetNamespace, desired, conflict); err != nil {
				return nil, fmt.Errorf("reconcile SRv6 table ownership: %w", err)
			}
			continue
		}
		var guardError *hostnetwork.VRFGuardError
		if !errors.As(err, &guardError) {
			return nil, fmt.Errorf("reconcile SRv6 routing isolation: %w", err)
		}
		failedDomains[guardError.VRF] = err
		return failedDomains, nil
	}
}

// setupVNIs sets up every VNI of the datapath reconcile cyle. The underlay MTU
// and the VTEP loopback are node-wide, so it opens the router namespace once
// and resolves them once for the whole reconcile cycle.
func setupVNIs(
	ctx context.Context,
	ovsClient *hostnetwork.OVSClient,
	routerNamespace string,
	hostConfig conversion.HostConfigData,
	failedL3Domains map[string]error,
) (vnis, []error) {
	if len(hostConfig.L3VNIs) == 0 && len(hostConfig.L3VPNs) == 0 && len(hostConfig.L2VNIs) == 0 {
		return vnis{}, nil
	}

	ns, err := netns.GetFromPath(routerNamespace)
	if err != nil {
		// The namespace lives on the host, so failing to open it now does not
		// mean it will be missing on the next reconcile.
		openErr := fmt.Errorf("%w: failed to get network namespace %s: %w",
			openpeerrors.ErrTransient, routerNamespace, err)
		return vnisFromHostConfig(hostConfig), errorsForVNIs(hostConfig, openErr)
	}
	defer func() {
		if err := ns.Close(); err != nil {
			slog.Error("failed to close router namespace", "namespace", routerNamespace, "error", err)
		}
	}()

	configurator, err := newVNIConfigurator(ns, ovsClient)
	if err != nil {
		configuratorErr := fmt.Errorf("%w: %w", openpeerrors.ErrTransient, err)
		return vnisFromHostConfig(hostConfig), errorsForVNIs(hostConfig, configuratorErr)
	}

	if failedL3Domains == nil {
		failedL3Domains = map[string]error{}
	}
	configuredL3VNIs, l3VNIErrors := setupL3VNIs(ctx, configurator, hostConfig.L3VNIs, failedL3Domains)
	configuredL3VPNs, l3VPNErrors := setupL3VPNs(ctx, configurator, hostConfig.L3VPNs, failedL3Domains)

	configuredL2VNIs, l2VNIErrors := setupL2VNIs(ctx, configurator, hostConfig.L2VNIs, failedL3Domains)

	return vnis{
		l3VNIs: configuredL3VNIs,
		l3VPNs: configuredL3VPNs,
		l2VNIs: configuredL2VNIs,
	}, slices.Concat(l3VNIErrors, l3VPNErrors, l2VNIErrors)
}

// vnisFromHostConfig returns every VNI of the host configuration, so a failure
// to resolve the state they share keeps their devices for the next reconcile to
// retry.
func vnisFromHostConfig(hostConfig conversion.HostConfigData) vnis {
	return vnis{
		l3VNIs: hostConfig.L3VNIs,
		l3VPNs: hostConfig.L3VPNs,
		l2VNIs: hostConfig.L2VNIs,
	}
}

// errorsForVNIs reports err against every configured VNI, so each one shows up
// in its status with the reason it was not set up.
func errorsForVNIs(hostConfig conversion.HostConfigData, err error) []error {
	allErrors := make([]error, 0,
		len(hostConfig.L3VNIs)+len(hostConfig.L3VPNs)+len(hostConfig.L2VNIs))
	for _, vni := range hostConfig.L3VNIs {
		allErrors = append(allErrors, overlayAttachmentError(openpeerrors.KindL3VNI, vni.Name, err.Error()))
	}
	for _, l3vpn := range hostConfig.L3VPNs {
		allErrors = append(allErrors, overlayAttachmentError(openpeerrors.KindL3VPN, l3vpn.Name, err.Error()))
	}
	for _, vni := range hostConfig.L2VNIs {
		allErrors = append(allErrors, overlayAttachmentError(openpeerrors.KindL2VNI, vni.Name, err.Error()))
	}
	return allErrors
}

// A VNIConfigurator implements all three interfaces below. Each setup function
// accepts only the one it uses.
type l3VNIConfigurator interface {
	SetupL3VNI(context.Context, hostnetwork.L3VNIParams) error
}

type l3VPNConfigurator interface {
	SetupL3VPN(context.Context, hostnetwork.L3VPNParams) error
}

type l2VNIConfigurator interface {
	SetupL2VNI(context.Context, hostnetwork.L2VNIParams) error
}

// setupL3VNIs sets up every L3VNI through the configurator, and returns the
// ones it configured plus an error for each that failed. A failed L3VNI marks
// its routing domain as failed, so its L2VNIs are not set up on top of a
// missing routing domain.
func setupL3VNIs(
	ctx context.Context,
	configurator l3VNIConfigurator,
	l3VNIs []hostnetwork.L3VNIParams,
	failedL3Domains map[string]error,
) ([]hostnetwork.L3VNIParams, []error) {
	var configured []hostnetwork.L3VNIParams
	var errs []error
	for _, vni := range l3VNIs {
		slog.InfoContext(ctx, "setting up VNI", "vni", vni.VRF)
		err := failedL3Domains[vni.VRF]
		if !isVRFGuardError(err) {
			err = configurator.SetupL3VNI(ctx, vni)
		}
		if err != nil {
			errs = append(errs, overlayAttachmentError(openpeerrors.KindL3VNI, vni.Name, err.Error()))
			failedL3Domains[vni.VRF] = err
			if isVRFGuardError(err) {
				configured = append(configured, vni)
			}
			continue
		}
		configured = append(configured, vni)
	}
	return configured, errs
}

// setupL3VPNs sets up every L3VPN through the configurator, and returns the
// ones it configured plus an error for each that failed.
func setupL3VPNs(
	ctx context.Context,
	configurator l3VPNConfigurator,
	l3VPNs []hostnetwork.L3VPNParams,
	failedL3Domains map[string]error,
) ([]hostnetwork.L3VPNParams, []error) {
	var configured []hostnetwork.L3VPNParams
	var errs []error
	for _, l3vpn := range l3VPNs {
		slog.InfoContext(ctx, "setting up L3 VPN", "VRF", l3vpn.VRF)
		err := failedL3Domains[l3vpn.VRF]
		if !isVRFGuardError(err) {
			err = configurator.SetupL3VPN(ctx, l3vpn)
		}
		if err != nil {
			errs = append(errs, overlayAttachmentError(openpeerrors.KindL3VPN, l3vpn.Name, err.Error()))
			failedL3Domains[l3vpn.VRF] = err
			if isVRFGuardError(err) {
				configured = append(configured, l3vpn)
			}
			continue
		}
		configured = append(configured, l3vpn)
	}
	return configured, errs
}

// setupL2VNIs sets up every L2VNI whose routing domain is healthy, and
// returns the ones whose devices must stay on the node, plus an error for each
// L2VNI that failed. An L2VNI of a failed routing domain is reported and is not
// set up on top of the missing domain.
func setupL2VNIs(
	ctx context.Context,
	configurator l2VNIConfigurator,
	l2VNIs []hostnetwork.L2VNIParams,
	failedL3Domains map[string]error,
) ([]hostnetwork.L2VNIParams, []error) {
	var kept []hostnetwork.L2VNIParams
	var errs []error
	for _, vni := range l2VNIs {
		if cause, domainFailed := failedL3Domains[vni.VRF]; domainFailed {
			errs = append(errs, overlayAttachmentError(openpeerrors.KindL2VNI, vni.Name,
				fmt.Sprintf("L3 domain %q failed netlink provisioning", vni.VRF)))
			if isVRFGuardError(cause) {
				kept = append(kept, vni)
			}
			continue
		}
		err := setupL2VNI(ctx, configurator, vni)
		if err != nil {
			errs = append(errs, overlayAttachmentError(openpeerrors.KindL2VNI, vni.Name, err.Error()))
		}
		// A transient failure keeps the devices the VNI already has on the node,
		// possibly from an earlier reconcile, so the next one retries it; any
		// other failure leaves the VNI out, so the cleanup that follows removes
		// its devices.
		if err == nil || isErrorTransient(err) {
			kept = append(kept, vni)
		}
	}
	return kept, errs
}

func setupL2VNI(
	ctx context.Context,
	configurator l2VNIConfigurator,
	vni hostnetwork.L2VNIParams,
) error {
	slog.InfoContext(ctx, "setting up L2VNI", "vni", vni.VNI)
	if err := configurator.SetupL2VNI(ctx, vni); err != nil {
		return err
	}
	return bridgerefresh.StartForVNI(ctx, vni)
}

// isErrorTransient reports whether a setup failure may go away on the next
// reconcile. A check that does not depend on the state of the host, and would
// therefore fail the same way on every retry, belongs in validation before
// Configure and must not be marked transient.
func isErrorTransient(err error) bool {
	return errors.Is(err, openpeerrors.ErrTransient)
}

func overlayAttachmentError(kind v1alpha1.FailedResourceKind, name, message string) error {
	return &openpeerrors.ResourceError{
		Obj: v1alpha1.FailedResource{
			Kind:    kind,
			Name:    name,
			Reason:  v1alpha1.FailedResourceReasonOverlayAttachmentFailed,
			Message: message,
		},
	}
}

func restoreUnderlay(
	ctx context.Context,
	ovsClient *hostnetwork.OVSClient,
	targetNamespace string,
	currentUnderlayIfaces []hostnetwork.UnderlayInterface,
) error {
	slog.InfoContext(ctx, "underlay removed, cleaning up VNIs and underlay interfaces")
	var failures []error
	if err := hostnetwork.RemoveAllVNIs(ovsClient, targetNamespace); err != nil {
		failures = append(failures, fmt.Errorf("remove VNIs after underlay removal: %w", err))
	}
	if err := hostnetwork.RemoveAllL3VPNs(); err != nil {
		failures = append(failures, fmt.Errorf("remove L3VPNs after underlay removal: %w", err))
	}
	if err := removeAllVRFs(targetNamespace); err != nil {
		failures = append(failures, fmt.Errorf("remove managed VRFs: %w", err))
	}
	// Retain the exceptions if attachment or VRF cleanup is incomplete.
	if len(failures) == 0 {
		if err := removeIsolation(targetNamespace, nil); err != nil {
			failures = append(failures, fmt.Errorf("remove SRv6 isolation: %w", err))
		}
	}
	bridgerefresh.StopAllVNIs()
	if err := cleanupOrphanGuards(targetNamespace); err != nil {
		failures = append(failures, err)
	}
	if err := hostnetwork.RestoreUnderlay(ctx, targetNamespace, currentUnderlayIfaces); err != nil {
		failures = append(failures, fmt.Errorf("restore underlay interfaces: %w", err))
	}
	return errors.Join(failures...)
}

func ensureSysctlsForConfig(ctx context.Context, config interfacesConfiguration) error {
	slog.InfoContext(ctx, "ensuring sysctls")
	sysctls := []sysctl.Sysctl{
		sysctl.IPv4Forwarding(),
		sysctl.IPv6Forwarding(),
		sysctl.ArpAcceptAll(),
		sysctl.ArpAcceptDefault(),
		sysctl.AcceptUntrackedNADefault(),
		sysctl.AcceptUntrackedNAAll(),
		sysctl.DisableRPFilter("default"),
		sysctl.DisableRPFilter("all"),
	}
	if isSRV6(config.Underlays[0]) {
		sysctls = append(sysctls,
			sysctl.Seg6MakeFlowLabel(),
			sysctl.EnableSeg6All(),
		)
	}
	if err := sysctl.EnsureInNamespace(
		config.targetNamespace,
		sysctls...,
	); err != nil {
		return fmt.Errorf("failed to ensure sysctls: %w", err)
	}
	return nil
}

func isSRV6(underlay v1alpha1.Underlay) bool {
	return underlay.Spec.SRV6 != nil
}

// areAllUnderlayInterfacesToBeRemoved tells whether every underlay interface
// currently in the namespace is being replaced, considering both the host
// network devices and the CNI-provisioned interfaces.
func areAllUnderlayInterfacesToBeRemoved(
	ctx context.Context,
	config interfacesConfiguration,
	hostConfig conversion.HostConfigData,
) (bool, error) {
	existing, err := hostnetwork.UnderlayInterfaces(config.targetNamespace)
	if err != nil {
		return false, fmt.Errorf("failed to list existing underlay interfaces: %w", err)
	}

	toRemove := hostnetwork.UnderlayInterfacesToRemove(existing, hostConfig.Underlay.UnderlayInterfaces)
	allRemoved := len(toRemove) > 0 && len(toRemove) == len(existing)
	if allRemoved {
		slog.InfoContext(ctx, "all underlay interfaces removed, cleaning up VNIs before interface swap",
			"removed", toRemove,
			"requested", hostConfig.Underlay.UnderlayInterfaces,
		)
	}
	return allRemoved, nil
}

func isolationTenantNames(config conversion.HostConfigData) []string {
	names := make([]string, 0, len(config.L3VNIs))
	for _, vni := range config.L3VNIs {
		names = append(names, vni.VRF)
	}
	return names
}

func isVRFGuardError(err error) bool {
	var guardError *hostnetwork.VRFGuardError
	return errors.As(err, &guardError)
}

func remainingSRv6Source(config *v1alpha1.SRV6Config, endpoint *hostnetwork.UnderlayTunnelEndpointParams) (net.IP, error) {
	if config == nil {
		return nil, nil
	}
	if endpoint == nil {
		return nil, fmt.Errorf("SRv6 encapsulation requires a tunnel endpoint")
	}
	ip, _, err := net.ParseCIDR(endpoint.IPv6CIDR)
	if err != nil {
		return nil, fmt.Errorf("parse SRv6 tunnel endpoint: %w", err)
	}
	return net.ParseIP(conversion.SRv6EncapsulationSource(config, ip.String())), nil
}
