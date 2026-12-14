// SPDX-License-Identifier:Apache-2.0

package bootstrap

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

// Host paths of the rendered files.
const (
	quadletDir      = "/etc/containers/systemd/openperouter"
	frrDaemonsPath  = quadletDir + "/frr/daemons"
	quadletFileMode = 0o644
	directoryMode   = 0o755
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

var templates = template.Must(template.New("").Option("missingkey=error").ParseFS(templatesFS, "templates/*.tmpl"))

// File is a rendered host file.
type File struct {
	// Path is the absolute host path of the rendered file.
	Path    string
	content []byte
	mode    fs.FileMode
}

type templateData struct {
	Deployment
	ControllerArgs string
	FRRDaemonsPath string
	IsGrout        bool
	GroutSocket    string
}

// Render produces the full set of files for the given configuration.
func Render(deployment Deployment) ([]File, error) {
	isGrout := deployment.Datapath == datapathGrout
	socket := "/var/run/grout/grout.sock"
	if override, ok := deployment.Grout.Env[groutSocketEnv]; ok {
		socket = override
	}
	data := templateData{
		IsGrout:        isGrout,
		GroutSocket:    socket,
		Deployment:     deployment,
		ControllerArgs: strings.Join(controllerArgs(deployment, socket), " "),
		FRRDaemonsPath: frrDaemonsPath,
	}

	type output struct {
		template string
		path     string
	}
	outputs := []output{
		{"controller.container.tmpl", "controller.container"},
		{"controllerpod.pod.tmpl", "controllerpod.pod"},
		{"frr-sockets.volume.tmpl", "frr-sockets.volume"},
		{"frr.container.tmpl", "frr.container"},
		{"reloader.container.tmpl", "reloader.container"},
		{"routerpod.pod.tmpl", "routerpod.pod"},
		{"daemons.tmpl", "frr/daemons"},
	}
	if isGrout {
		outputs = append(outputs,
			output{"grout.container.tmpl", "grout.container"},
			output{"grout.service.tmpl", "units/openperouter-grout-recovery.service"},
		)
		if deployment.Grout.AllowedCPUs != "" {
			outputs = append(outputs, output{"grout.slice.tmpl", filepath.Join("units", deployment.Grout.Slice)})
		}
	}

	files := make([]File, 0, len(outputs))
	for _, entry := range outputs {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, entry.template, data); err != nil {
			return nil, fmt.Errorf("render: %s: %w", entry.template, err)
		}
		files = append(files, File{
			Path:    filepath.Join(quadletDir, entry.path),
			content: buf.Bytes(),
			mode:    quadletFileMode,
		})
	}
	return files, nil
}

func controllerArgs(deployment Deployment, groutSocket string) []string {
	args := []string{
		"--frrconfig /etc/perouter/frr/frr.conf",
		"--pid-path /etc/perouter/frr/frr.pid",
		"--reloader-socket /etc/perouter/frr/frr.socket",
		"--mode host",
		"--namespace openperouter-system",
		"--cni-plugin-dirs=/opt/openperouter/cni/bin/",
		"--cni-cache-dir=/var/lib/openperouter/cni/cache",
		"--datapath=" + deployment.Datapath,
		"--loglevel=" + deployment.LogLevel,
		fmt.Sprintf("--health-probe-bind-address=:%d", deployment.HealthProbePort),
		fmt.Sprintf("--bgplistenlimit=%d", deployment.BGPListenLimit),
		"--ovssocket=" + deployment.OVSSocketPath,
	}
	if deployment.ControllerMaxReconcileBackoffSeconds != nil {
		args = append(args, fmt.Sprintf("--max-reconcile-backoff=%ds", *deployment.ControllerMaxReconcileBackoffSeconds))
	}
	if deployment.Datapath == datapathGrout {
		args = append(args, "--grout-socket="+groutSocket)
		if deployment.Grout.TapUnderlay {
			args = append(args, "--grout-tap-underlay")
		}
	}
	return append(args, "--host-configuration-dir=/etc/openperouter/configs")
}

// Write writes files under root, creating parent directories as needed.
// The output directory is fully owned by bootstrap and replaced on generation.
func Write(root *os.Root, files []File) error {
	if err := root.RemoveAll(strings.TrimPrefix(quadletDir, "/")); err != nil {
		return fmt.Errorf("clear generated output: %w", err)
	}
	for _, f := range files {
		if err := writeFile(root, strings.TrimPrefix(f.Path, "/"), f.content, f.mode); err != nil {
			return fmt.Errorf("write: %s: %w", f.Path, err)
		}
	}
	return nil
}

func writeFile(root *os.Root, path string, content []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := root.MkdirAll(dir, directoryMode); err != nil {
		return err
	}
	file, err := root.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		return errors.Join(err, file.Close())
	}
	return errors.Join(file.Chmod(mode), file.Close())
}
