// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
)

var (
	Updater                 *config.Updater
	InspectReporter         *k8s.InspectReporter
	HostMode                bool
	GroutMode               bool
	SkipUnderlayPassthrough bool
)

var GroutSupport = ginkgo.Label("grout-support")

// GroutOnly marks specs that must run exclusively on the grout lanes. The grout
// lanes select them via the label filter and the non-grout lanes exclude them.
var GroutOnly = ginkgo.Label("grout-only")

// PodModeOnly is the opposite of the "systemdmode" label: that one marks specs
// that run only under systemd and is excluded by the pod lanes, this one marks
// specs that run only when openperouter runs in a pod, such as those reaching
// into the router pod's containers, and is excluded by the systemd lane.
var PodModeOnly = ginkgo.Label("podmode-only")

// OperatorOnly are tests that only run when the OpenPERouter is deployed via
// its operator.
var OperatorOnly = ginkgo.Label("operator-only")

// NonOperatorOnly are tests that only run when the OpenPERouter is not deployed via
// its operator.
var NonOperatorOnly = ginkgo.Label("non-operator-only")
