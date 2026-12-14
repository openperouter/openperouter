// SPDX-License-Identifier:Apache-2.0

package bootstrap

import (
	"fmt"
	"os"
	"testing"

	. "github.com/onsi/gomega"
)

const testImage = "quay.io/openperouter/router:main"

func TestParseConfig(t *testing.T) {
	const backoffLimitSeconds int64 = 9223372036

	defaults := Deployment{
		Image:           testImage,
		Datapath:        datapathKernel,
		LogLevel:        defaultLogLevel,
		OVSRunDir:       defaultOVSRunDir,
		OVSSocketPath:   defaultOVSSocketPath,
		HealthProbePort: defaultHealthProbePort,
		BGPListenLimit:  defaultBGPListenLimit,
	}
	customOVS := defaults
	customOVS.OVSRunDir = "/run/ovs"
	customOVS.OVSSocketPath = "unix:/run/ovs/db.sock"

	maxBackoff := defaults
	maxBackoff.ControllerMaxReconcileBackoffSeconds = new(backoffLimitSeconds)

	type testCase struct {
		name    string
		input   string
		want    Deployment
		wantErr string
	}
	logLevelCase := func(level string) testCase {
		want := defaults
		want.LogLevel = level
		return testCase{name: "log level " + level, input: bootConfig("logLevel: " + level), want: want}
	}
	tests := []testCase{
		{name: "defaults", input: bootConfig(""), want: defaults},
		logLevelCase("debug"),
		logLevelCase("info"),
		logLevelCase("warn"),
		logLevelCase("error"),
		{
			name: "customized",
			input: `image: quay.io/openperouter/router:v0.1.0
datapath: kernel
logLevel: debug
healthProbePort: 9181
bgpListenLimit: 4096
controllerMaxReconcileBackoffSeconds: 30
ovsRunDir: /run/openvswitch
ovsSocketPath: unix:/run/openvswitch/db.sock
`,
			want: Deployment{
				Image: "quay.io/openperouter/router:v0.1.0", Datapath: datapathKernel, LogLevel: "debug",
				OVSRunDir: "/run/openvswitch", OVSSocketPath: "unix:/run/openvswitch/db.sock",
				HealthProbePort: 9181, BGPListenLimit: 4096, ControllerMaxReconcileBackoffSeconds: new(int64(30)),
			},
		},
		{
			name:  "custom OVS directory",
			input: bootConfig("ovsRunDir: /run/ovs\novsSocketPath: unix:/run/ovs/db.sock"),
			want:  customOVS,
		},
		{name: "unknown field", input: bootConfig("foo: bar"), wantErr: "field foo not found"},
		{name: "duplicate key", input: bootConfig("image: duplicate"), wantErr: "already defined"},
		{name: "unsupported datapath", input: bootConfig("datapath: other"), wantErr: "datapath"},
		{name: "Router pod ordering rejects injected directives", input: bootConfig("startAfter: ['nmstate.service other.service']"), wantErr: "startAfter"},
		{name: "Router pod ordering rejects self dependency", input: bootConfig("startAfter: [routerpod-pod.service]"), wantErr: "startAfter"},
		{name: "Grout rejects slice paths", input: bootConfig("grout:\n  slice: ../grout.slice"), wantErr: "grout slice"},
		{name: "Grout rejects descending CPU ranges", input: bootConfig("grout:\n  slice: grout.slice\n  allowedCPUs: '1,6-0'"), wantErr: "allowedCPUs"},
		{name: "Grout CPU set needs a slice", input: bootConfig("grout:\n  allowedCPUs: '0-6'"), wantErr: "allowedCPUs"},
		{name: "reject separate Grout image", input: bootConfig("grout:\n  image: router:custom"), wantErr: "field image not found"},
		{name: "reject unsafe Grout environment value", input: bootConfig("grout:\n  env:\n    GROUT_MAX_MTU: |\n      9500\n      unsafe"), wantErr: "grout.env"},
		{name: "reject unshared Grout socket", input: bootConfig("grout:\n  env:\n    GROUT_SOCK_PATH: /tmp/grout.sock"), wantErr: "must name a socket under /var/run/grout"},
		{name: "negative Grout MTU", input: bootConfig("datapath: grout\ngrout:\n  maxMTU: -1"), wantErr: "maxMTU"},
		{name: "unknown Grout field", input: bootConfig("grout:\n  bogus: true"), wantErr: "field bogus not found"},
		{name: "loglevel all", input: bootConfig("logLevel: all"), wantErr: "logLevel"},
		{name: "loglevel none", input: bootConfig("logLevel: none"), wantErr: "logLevel"},
		{name: "no image field", input: "logLevel: info\n", wantErr: "image: required"},
		{name: "bad image", input: "image: a b\n", wantErr: "image"},
		{name: "health port zero", input: bootConfig("healthProbePort: 0"), wantErr: "healthProbePort"},
		{name: "health port too high", input: bootConfig("healthProbePort: 70000"), wantErr: "healthProbePort"},
		{name: "health port router", input: bootConfig("healthProbePort: 9080"), wantErr: "router health check"},
		{name: "listen limit zero", input: bootConfig("bgpListenLimit: 0"), wantErr: "bgpListenLimit"},
		{name: "listen limit high", input: bootConfig("bgpListenLimit: 65536"), wantErr: "bgpListenLimit"},
		{
			name:  "maximum backoff",
			input: bootConfig(fmt.Sprintf("controllerMaxReconcileBackoffSeconds: %d", backoffLimitSeconds)),
			want:  maxBackoff,
		},
		{
			name:    "backoff overflow",
			input:   bootConfig(fmt.Sprintf("controllerMaxReconcileBackoffSeconds: %d", backoffLimitSeconds+1)),
			wantErr: fmt.Sprintf("controllerMaxReconcileBackoffSeconds: must be between 1 and %d", backoffLimitSeconds),
		},
		{name: "backoff zero", input: bootConfig("controllerMaxReconcileBackoffSeconds: 0"), wantErr: "controllerMaxReconcileBackoffSeconds"},
		{name: "ovs run dir relative", input: bootConfig("ovsRunDir: run/ovs"), wantErr: "ovsRunDir"},
		{name: "custom run directory needs full socket", input: bootConfig("ovsRunDir: /run/ovs"), wantErr: "ovsSocketPath"},
		{name: "ovs socket not unix", input: bootConfig("ovsSocketPath: tcp:1.2.3.4:6640"), wantErr: "ovsSocketPath"},
		{name: "ovs socket outside run dir", input: bootConfig("ovsSocketPath: unix:/tmp/db.sock"), wantErr: "ovsRunDir"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got, err := ParseConfig([]byte(tt.input))
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).To(Succeed())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

func TestShippedExampleIsValid(t *testing.T) {
	g := NewWithT(t)
	data, err := os.ReadFile("../../systemdmode/bootstrap/boot.yaml.example")
	g.Expect(err).To(Succeed())
	_, err = ParseConfig(data)
	g.Expect(err).To(Succeed())
}

func bootConfig(fields string) string {
	return "image: " + testImage + "\n" + fields + "\n"
}
