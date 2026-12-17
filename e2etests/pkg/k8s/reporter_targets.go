// SPDX-License-Identifier:Apache-2.0

package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/openperouter/openperouter/e2etests/pkg/executor"
)

type routerPodTarget struct {
	namespace string
	selector  string
	container string
}

type routerContainerTarget struct {
	runtime string
	name    string
}

// WithRouterPods collects router_info from pods matching a selector at failure time.
func WithRouterPods(namespace, selector, container string) func(*InspectReporter) {
	return func(r *InspectReporter) {
		r.routerPods = append(r.routerPods, routerPodTarget{
			namespace: namespace, selector: selector, container: container,
		})
	}
}

// WithRouterContainers collects router_info from local runtime containers.
func WithRouterContainers(runtime string, names ...string) func(*InspectReporter) {
	return func(r *InspectReporter) {
		for _, name := range names {
			r.routerContainers = append(r.routerContainers, routerContainerTarget{runtime: runtime, name: name})
		}
	}
}

// WithNodePCIInfo collects PCI devices and drivers through the node-exec helpers.
func WithNodePCIInfo() func(*InspectReporter) {
	return func(r *InspectReporter) {
		r.collectNodePCI = true
	}
}

func (r *InspectReporter) dumpSupplementaryInfo(outputPath string) {
	if len(r.routerPods)+len(r.routerContainers) != 0 {
		r.dumpSupplementaryRouters(outputPath)
	}
	if r.collectNodePCI {
		r.dumpNodePCIInfo(outputPath)
	}
}

func (r *InspectReporter) dumpSupplementaryRouters(outputPath string) {
	scriptPath := filepath.Join(filepath.Dir(r.inspectPath), "router_info")
	script, err := os.ReadFile(scriptPath)
	if err != nil {
		writeDiagnostic(filepath.Join(outputPath, "supplementary", "router_info.log"), nil,
			fmt.Errorf("reading %s: %w", scriptPath, err))
		return
	}
	for _, target := range r.routerPods {
		r.dumpRouterPods(outputPath, script, target)
	}
	for _, target := range r.routerContainers {
		path := filepath.Join(outputPath, "supplementary", "containers", sanitizeTestName(target.name)+".log")
		dumpRouterTarget(path, script, target.runtime, "exec", "-i", target.name, "bash")
	}
}

func (r *InspectReporter) dumpRouterPods(outputPath string, script []byte, target routerPodTarget) {
	ctx, cancel := context.WithTimeout(context.Background(), nodeListTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, r.k8sClient,
		"get", "pods", "-n", target.namespace, "-l", target.selector, "-o", "json")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	logPath := filepath.Join(outputPath, "supplementary", "pods", sanitizeTestName(target.namespace),
		sanitizeTestName(target.selector)+"_discovery.log")
	if err := cmd.Run(); err != nil {
		writeDiagnostic(logPath, stderr.Bytes(), fmt.Errorf("listing router pods: %w", err))
		return
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &pods); err != nil {
		writeDiagnostic(logPath, stdout.Bytes(), fmt.Errorf("parsing router pods: %w", err))
		return
	}
	writeDiagnostic(logPath, []byte(fmt.Sprintf("Found %d pod(s)\n%s", len(pods.Items), stderr.Bytes())), nil)
	for _, pod := range pods.Items {
		path := filepath.Join(outputPath, "supplementary", "pods", sanitizeTestName(target.namespace),
			sanitizeTestName(pod.Metadata.Name)+"_"+sanitizeTestName(target.container)+".log")
		dumpRouterTarget(path, script, r.k8sClient,
			"exec", "-i", pod.Metadata.Name, "-n", target.namespace, "-c", target.container, "--", "bash")
	}
}

func (r *InspectReporter) dumpNodePCIInfo(outputPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), nodeListTimeout)
	defer cancel()
	nodes, err := r.nodeNames(ctx)
	if err != nil {
		writeDiagnostic(filepath.Join(outputPath, "supplementary", "pci", "discovery.log"), nil, err)
		return
	}
	for _, node := range nodes {
		var output bytes.Buffer
		for _, flag := range []string{"-vvv", "-k"} {
			fmt.Fprintf(&output, "$ lspci %s\n", flag)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			out, err := executor.ForNode(node).CommandContext(ctx, "lspci", flag)
			cancel()
			output.WriteString(out)
			if err != nil {
				fmt.Fprintf(&output, "\nCommand failed: %v\n", err)
				ginkgo.GinkgoWriter.Printf("PCI inspection failed for %s: %v\n", node, err)
			}
		}
		writeDiagnostic(filepath.Join(outputPath, "supplementary", "pci", sanitizeTestName(node)+".log"),
			output.Bytes(), nil)
	}
}

func dumpRouterTarget(path string, script []byte, command string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), inspectTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdin = bytes.NewReader(script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	output, err := cmd.CombinedOutput()
	writeDiagnostic(path, output, err)
}

func writeDiagnostic(path string, output []byte, collectionErr error) {
	if collectionErr != nil {
		ginkgo.GinkgoWriter.Printf("inspection failed for %s: %v\n%s", path, collectionErr, output)
		output = fmt.Appendf(output, "\nCollection failed: %v\n", collectionErr)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		ginkgo.GinkgoWriter.Printf("creating diagnostic directory for %s: %v\n", path, err)
		return
	}
	if err := os.WriteFile(path, output, 0644); err != nil {
		ginkgo.GinkgoWriter.Printf("writing diagnostic %s: %v\n", path, err)
	}
}
