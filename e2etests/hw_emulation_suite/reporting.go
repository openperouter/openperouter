// SPDX-License-Identifier:Apache-2.0

package qemu_e2e

import "github.com/onsi/ginkgo/v2"

func dumpIfFails(additionalNamespaces ...string) {
	report := ginkgo.CurrentSpecReport()
	if !report.Failed() {
		return
	}

	inspectReporter.Dump(report.FullText(), additionalNamespaces...)
}
