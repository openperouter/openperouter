// SPDX-License-Identifier:Apache-2.0

// Package bootstrap renders the systemd Quadlets and host configuration
// files of a hostmode OpenPERouter deployment from a single YAML file.
package bootstrap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	datapathGrout              = "grout"
	groutSocketEnv             = "GROUT_SOCK_PATH"
	datapathKernel             = "kernel"
	maxReconcileBackoffSeconds = math.MaxInt64 / int64(time.Second)

	defaultLogLevel        = "info"
	defaultOVSRunDir       = "/var/run/openvswitch"
	defaultOVSSocketPath   = "unix:/var/run/openvswitch/db.sock"
	defaultHealthProbePort = 9081
	defaultBGPListenLimit  = 65535
	routerHealthPort       = 9080
	maxPort                = 65535
)

var supportedLogLevels = []string{"debug", "info", "warn", "error"}

// Deployment holds the operator-compatible deployment knobs.
type Deployment struct {
	// StartAfter lists host services ordered before the router pod.
	StartAfter []string `yaml:"startAfter"`
	// Image is the router image used by the generated Quadlets.
	Image string `yaml:"image"`
	// Datapath selects the forwarding implementation.
	Datapath string `yaml:"datapath"`
	// Grout configures the optional Grout datapath.
	Grout GroutConfig `yaml:"grout"`
	// LogLevel sets the controller log level.
	LogLevel string `yaml:"logLevel"`
	// OVSSocketPath is the Unix socket address used to connect to OVS.
	OVSSocketPath string `yaml:"ovsSocketPath"`
	// OVSRunDir is the host directory containing the OVS socket.
	OVSRunDir string `yaml:"ovsRunDir"`
	// HealthProbePort is the controller health endpoint port.
	HealthProbePort int `yaml:"healthProbePort"`
	// BGPListenLimit sets the FRR BGP listen limit.
	BGPListenLimit int `yaml:"bgpListenLimit"`
	// ControllerMaxReconcileBackoffSeconds caps the delay between reconcile retries.
	ControllerMaxReconcileBackoffSeconds *int64 `yaml:"controllerMaxReconcileBackoffSeconds"`
}

// GroutConfig controls the optional Grout datapath.
type GroutConfig struct {
	// Env overrides environment variables in the Grout container.
	Env         map[string]string `yaml:"env"`
	TestMode    bool              `yaml:"testMode"`
	TapUnderlay bool              `yaml:"tapUnderlay"`
	MaxMTU      int               `yaml:"maxMTU"`
	Slice       string            `yaml:"slice"`
	AllowedCPUs string            `yaml:"allowedCPUs"`
}

var (
	groutEnvName    = regexp.MustCompile(`^GROUT_[A-Z0-9_]+$`)
	groutSocketName = regexp.MustCompile(`^/var/run/grout/[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)
	serviceName     = regexp.MustCompile(`^[A-Za-z0-9_:.@-]+[.]service$`)
	sliceName       = regexp.MustCompile(`^[A-Za-z0-9_]+(-[A-Za-z0-9_]+)*[.]slice$`)
	cpuSet          = regexp.MustCompile(`^[0-9]+(-[0-9]+)?([, ]+[0-9]+(-[0-9]+)?)*$`)
)

// ParseConfig strictly decodes, defaults, and validates a boot configuration.
func ParseConfig(data []byte) (Deployment, error) {
	deployment := Deployment{
		Datapath:        datapathKernel,
		LogLevel:        defaultLogLevel,
		OVSSocketPath:   defaultOVSSocketPath,
		OVSRunDir:       defaultOVSRunDir,
		HealthProbePort: defaultHealthProbePort,
		BGPListenLimit:  defaultBGPListenLimit,
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	// Reject unknown keys so typos cannot silently leave defaults in effect.
	decoder.KnownFields(true)
	if err := decoder.Decode(&deployment); err != nil {
		return Deployment{}, fmt.Errorf("parse: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Deployment{}, errors.New("parse: expected exactly one YAML document")
	}
	if err := validateConfig(deployment); err != nil {
		return Deployment{}, err
	}
	return deployment, nil
}

func validateConfig(deployment Deployment) error {
	if err := validateImage(deployment.Image); err != nil {
		return err
	}

	if deployment.Datapath != datapathKernel && deployment.Datapath != datapathGrout {
		return fmt.Errorf("validate: datapath: %q is not supported", deployment.Datapath)
	}
	if err := validateStartAfter(deployment.StartAfter); err != nil {
		return err
	}
	if err := validateGroutConfig(deployment.Grout); err != nil {
		return err
	}
	if !slices.Contains(supportedLogLevels, deployment.LogLevel) {
		return fmt.Errorf("validate: logLevel: %q is not supported, expected one of %v",
			deployment.LogLevel, supportedLogLevels)
	}
	if err := validateHostPath(deployment.OVSRunDir); err != nil {
		return fmt.Errorf("validate: ovsRunDir: %w", err)
	}
	if err := validateOVSSocket(deployment.OVSSocketPath, deployment.OVSRunDir); err != nil {
		return fmt.Errorf("validate: ovsSocketPath: %w", err)
	}
	if err := validateHealthProbePort(deployment.HealthProbePort); err != nil {
		return err
	}
	if deployment.BGPListenLimit < 1 || deployment.BGPListenLimit > maxPort {
		return fmt.Errorf("validate: bgpListenLimit: %d out of range 1-%d", deployment.BGPListenLimit, maxPort)
	}
	if b := deployment.ControllerMaxReconcileBackoffSeconds; b != nil {
		if *b < 1 || *b > maxReconcileBackoffSeconds {
			return fmt.Errorf("validate: controllerMaxReconcileBackoffSeconds: must be between 1 and %d, got %d", maxReconcileBackoffSeconds, *b)
		}
	}
	return nil
}

func validateStartAfter(services []string) error {
	for _, service := range services {
		if !serviceName.MatchString(service) || slices.Contains([]string{"grout.service", "openperouter-bootstrap.service", "controller.service", "frr.service", "reloader.service", "routerpod-pod.service", "controllerpod-pod.service", "openperouter-grout-recovery.service"}, service) {
			return fmt.Errorf("validate: startAfter: invalid dependency %q", service)
		}
	}
	return nil
}

func validateGroutConfig(grout GroutConfig) error {
	if grout.MaxMTU < 0 {
		return errors.New("validate: grout maxMTU must be nonnegative")
	}
	if grout.Slice != "" && !sliceName.MatchString(grout.Slice) {
		return fmt.Errorf("validate: grout slice: invalid slice %q", grout.Slice)
	}
	if grout.AllowedCPUs != "" && (grout.Slice == "" || !validCPUSet(grout.AllowedCPUs)) {
		return errors.New("validate: grout allowedCPUs requires a slice and a CPU list")
	}
	for name, value := range grout.Env {
		if !groutEnvName.MatchString(name) || strings.ContainsAny(value, "\r\n\x00\\\"%$") {
			return fmt.Errorf("validate: grout.env: invalid assignment for %q", name)
		}
	}
	if socket, ok := grout.Env[groutSocketEnv]; ok && !groutSocketName.MatchString(socket) {
		return fmt.Errorf("validate: grout.env: %s must name a socket under /var/run/grout", groutSocketEnv)
	}
	return nil
}

func validCPUSet(value string) bool {
	if !cpuSet.MatchString(value) {
		return false
	}
	for _, entry := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' }) {
		first, last, isRange := strings.Cut(entry, "-")
		start, err := strconv.ParseInt(first, 10, 32)
		if err != nil {
			return false
		}
		if isRange {
			end, err := strconv.ParseInt(last, 10, 32)
			if err != nil || end < start {
				return false
			}
		}
	}
	return true
}

func validateImage(image string) error {
	if image == "" {
		return errors.New("validate: image: required")
	}
	if strings.ContainsAny(image, " \t\n\"'\\%$") {
		return fmt.Errorf("validate: image: invalid image reference %q", image)
	}
	return nil
}

func validateHealthProbePort(port int) error {
	if port < 1 || port > maxPort {
		return fmt.Errorf("validate: healthProbePort: %d out of range 1-%d", port, maxPort)
	}
	if port == routerHealthPort {
		return fmt.Errorf("validate: healthProbePort: %d is used by the router health check",
			routerHealthPort)
	}
	return nil
}

func validateHostPath(p string) error {
	if !filepath.IsAbs(p) || filepath.Clean(p) != p {
		return fmt.Errorf("%q must be a clean absolute path", p)
	}
	if strings.ContainsAny(p, " \t\n:%$\"'\\") {
		return fmt.Errorf("%q contains unsupported characters", p)
	}
	return nil
}

func validateOVSSocket(socket, runDir string) error {
	path, ok := strings.CutPrefix(socket, "unix:")
	if !ok {
		return fmt.Errorf("%q must be a unix: socket address", socket)
	}
	if err := validateHostPath(path); err != nil {
		return err
	}
	if filepath.Dir(path) != runDir {
		return fmt.Errorf("%q must be located in ovsRunDir %q", socket, runDir)
	}
	return nil
}
