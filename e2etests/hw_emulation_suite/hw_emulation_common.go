// SPDX-License-Identifier:Apache-2.0

package qemu_e2e

import (
	"github.com/onsi/ginkgo/v2"
	"github.com/openperouter/openperouter/e2etests/pkg/config"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
)

var (
	Updater         *config.Updater
	inspectReporter *k8s.InspectReporter
)

var GroutSupport = ginkgo.Label("grout-support")
var QEMUSupport = ginkgo.Label("qemu-support")

const Established = true
