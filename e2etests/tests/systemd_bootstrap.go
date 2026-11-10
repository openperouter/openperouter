// SPDX-License-Identifier:Apache-2.0

package tests

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/openperouter/openperouter/e2etests/pkg/executor"
	"github.com/openperouter/openperouter/e2etests/pkg/k8s"
	"github.com/openperouter/openperouter/e2etests/pkg/k8sclient"
)

var _ = ginkgo.Describe("Systemd bootstrap", ginkgo.Label("systemdmode"), func() {
	ginkgo.AfterEach(func() {
		dumpIfFails(k8sclient.New())
	})

	// The systemd lane sets debug in boot.yaml. Seeing debug on the running
	// controller confirms bootstrap applied the setting instead of using the info default.
	ginkgo.It("starts the controller with debug logging on every node", func() {
		nodes, err := k8s.GetNodes(k8sclient.New())
		gomega.Expect(err).To(gomega.Succeed())
		gomega.Expect(nodes).NotTo(gomega.BeEmpty())
		for _, node := range nodes {
			gomega.Eventually(controllerLogLevel).
				WithArguments(node.Name).
				WithPolling(time.Second).
				WithTimeout(time.Minute).
				Should(gomega.Equal("debug"), "controller on node %s", node.Name)
		}
	})
})

func controllerLogLevel(nodeName string) (string, error) {
	output, err := executor.ForContainer(nodeName).Exec("podman", "inspect", "controller", "--format", "{{json .}}")
	if err != nil {
		return "", fmt.Errorf("inspecting controller on node %s: %w: %s", nodeName, err, output)
	}
	var controller struct {
		Config struct{ Cmd []string }
		State  struct{ Running bool }
	}
	if err := json.Unmarshal([]byte(output), &controller); err != nil {
		return "", fmt.Errorf("parsing controller container: %w", err)
	}
	if !controller.State.Running {
		return "", fmt.Errorf("controller container is not running")
	}
	for _, arg := range controller.Config.Cmd {
		if level, ok := strings.CutPrefix(arg, "--loglevel="); ok {
			return level, nil
		}
	}
	return "", fmt.Errorf("controller log level argument is missing")
}
