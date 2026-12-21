// SPDX-License-Identifier:Apache-2.0

package frrconfig

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"github.com/openperouter/openperouter/internal/frr"
)

const (
	test           = "test"
	reload         = "reload"
	reloaderPath   = "/usr/lib/frr/frr-reload.py"
	vtyshPath      = "/usr/bin/vtysh"
	bootConfigPath = "/etc/frr/frr.conf"
)

// Update reloads the FRR configuration at the given path.
func Update(path string) error {
	return update(path, bootConfigPath, reloadAction, runVtysh)
}

func update(
	path, bootConfigPath string,
	reloadAction func(path string, action string) error,
	vtyshRunner func(...string) (string, error),
) error {
	slog.Info("config update", "path", path)
	if err := clearStaleISISInterfaces(path, vtyshRunner); err != nil {
		return err
	}
	if err := clearStaleISISRouter(path, vtyshRunner); err != nil {
		return err
	}
	if err := clearStaleBFD(path, vtyshRunner); err != nil {
		return err
	}
	if err := clearStaleBGPSrv6(path, vtyshRunner); err != nil {
		return err
	}
	if err := reloadAction(path, test); err != nil {
		return err
	}
	if err := writeBootConfig(path, bootConfigPath); err != nil {
		return err
	}
	return reloadAction(path, reload)
}

// writeBootConfig copies the configuration to the file FRR feeds to a daemon
// that watchfrr restarts (vtysh -b). Without it, a daemon that crashes comes
// back with the startup (empty) configuration, and nothing reapplies the desired one after the crash.
// The copy happens before the reload because the reload itself can crash a
// daemon (e.g. FRRouting/frr#23835).
func writeBootConfig(path, bootConfigPath string) error {
	config, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("failed to read config %s: %w", path, err)
	}
	// Renaming keeps a daemon restarting concurrently from reading a partial file.
	tmp := bootConfigPath + ".tmp"
	if err := os.WriteFile(tmp, config, 0600); err != nil {
		return fmt.Errorf("failed to write boot config %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, bootConfigPath); err != nil {
		return fmt.Errorf("failed to replace boot config %s: %w", bootConfigPath, err)
	}
	return nil
}

var execCommand = exec.Command

func reloadAction(path string, action string) error {
	reloadParameter := "--" + action
	cmd := execCommand("python3", reloaderPath, reloadParameter, "--logfile", "/dev/null", path)
	output, err := cmd.CombinedOutput()
	if err != nil {
		slog.Error("frr update failed", "action", action, "error", err, "output", frr.RedactPasswords(string(output)))
		return fmt.Errorf("frr update %s failed: %w", action, err)
	}
	slog.Debug("frr update succeeded", "action", action, "output", frr.RedactPasswords(string(output)))
	return nil
}

func runVtysh(commands ...string) (string, error) {
	args := make([]string, 0, len(commands)*2)
	for _, c := range commands {
		args = append(args, "-c", c)
	}
	cmd := execCommand(vtyshPath, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf(
			"vtysh command failed: cmd: %q, output: %q, err: %w",
			frr.RedactPasswords(strings.Join(commands, "\n")),
			frr.RedactPasswords(string(output)),
			err,
		)
	}
	slog.Debug(
		"frr update ran vtysh command",
		"command", frr.RedactPasswords(strings.Join(commands, "\n")),
		"output", frr.RedactPasswords(string(output)),
	)
	return string(output), nil
}

// clearStaleISISInterfaces works around an frr-reload.py ordering bug hit when an `isis passive` is
// removed: frr-reload emits "no isis passive" on an interface after it has
// already detached that interface from the ISIS instance, and FRR rejects the
// command with a YANG "area-tag" error, aborting the reload. Clearing the
// interface-level passive setting while the ISIS instance still exists
// fixes the issue, leading reloads to succeed. See openperouter issue #645
// and upstream FRR issue https://github.com/FRRouting/frr/issues/10133.
func clearStaleISISInterfaces(desiredConfigPath string, vtyshRunner func(...string) (string, error)) error {
	running, err := vtyshRunner("show running-config")
	if err != nil {
		return fmt.Errorf("failed to read running config: %w", err)
	}

	runningPassiveInterfaces := isisPassiveInterfaces(running)
	// Nothing to do if we have no running passive interfaces.
	if len(runningPassiveInterfaces) == 0 {
		return nil
	}

	desired, err := os.ReadFile(desiredConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read desired config %s: %w", desiredConfigPath, err)
	}
	desiredPassiveInterfaces := isisPassiveInterfaces(string(desired))

	passiveInterfacesToRemove := map[string]struct{}{}
	for runningPassiveInterface := range runningPassiveInterfaces {
		if _, found := desiredPassiveInterfaces[runningPassiveInterface]; !found {
			passiveInterfacesToRemove[runningPassiveInterface] = struct{}{}
		}
	}

	if len(passiveInterfacesToRemove) == 0 {
		return nil
	}

	commands := isisInterfaceTeardownCommands(passiveInterfacesToRemove)
	slog.Info("clearing stale ISIS interface state before reload", "commands", commands)
	if _, err := vtyshRunner(commands...); err != nil {
		return fmt.Errorf("failed to clear stale ISIS interface state: %w", err)
	}
	return nil
}

// clearStaleISISRouter works around an frr-reload.py bug hit when a `router
// isis` instance is removed: after deleting the instance, frr-reload.py
// re-enters its context to remove the nested lines, which recreates the
// instance and leaves an empty `router isis` stanza in the running config
// forever (openperouter issue #1033). Removing the stale instance through
// vtysh before the reload keeps it out of the reloader's diff, so the reload
// succeeds without the leftover stanza.
func clearStaleISISRouter(desiredConfigPath string, vtyshRunner func(...string) (string, error)) error {
	running, err := vtyshRunner("show running-config")
	if err != nil {
		return fmt.Errorf("failed to read running config: %w", err)
	}

	runningInstances := isisInstances(running)
	// Nothing to do if the running config holds no ISIS instance.
	if len(runningInstances) == 0 {
		return nil
	}

	desired, err := os.ReadFile(desiredConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read desired config %s: %w", desiredConfigPath, err)
	}
	desiredInstances := isisInstances(string(desired))

	instancesToRemove := map[string]struct{}{}
	for runningInstance := range runningInstances {
		if _, found := desiredInstances[runningInstance]; !found {
			instancesToRemove[runningInstance] = struct{}{}
		}
	}

	if len(instancesToRemove) == 0 {
		return nil
	}

	commands := isisRouterTeardownCommands(instancesToRemove)
	slog.Info("clearing stale ISIS router state before reload", "commands", commands)
	if _, err := vtyshRunner(commands...); err != nil {
		return fmt.Errorf("failed to clear stale ISIS router state: %w", err)
	}
	return nil
}

// clearStaleBFD works around an frr-reload.py bug hit when the last BFD
// profile is removed: after deleting the profile, frr-reload.py leaves the
// now empty `bfd` stanza in the running config forever (openperouter issue
// #1033). Removing the `bfd` node through vtysh before the reload keeps it
// out of the reloader's diff, so the reload succeeds without the leftover
// stanza.
func clearStaleBFD(desiredConfigPath string, vtyshRunner func(...string) (string, error)) error {
	running, err := vtyshRunner("show running-config")
	if err != nil {
		return fmt.Errorf("failed to read running config: %w", err)
	}

	// Nothing to do if the running config holds no `bfd` stanza.
	if !hasBFDStanza(running) {
		return nil
	}

	desired, err := os.ReadFile(desiredConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read desired config %s: %w", desiredConfigPath, err)
	}
	// The desired config renders the `bfd` stanza only when it holds BFD
	// profiles, so a stanza in both configs means the reload manages it.
	if hasBFDStanza(string(desired)) {
		return nil
	}

	slog.Info("clearing stale BFD state before reload")
	if _, err := vtyshRunner("configure terminal", "no bfd", "end"); err != nil {
		return fmt.Errorf("failed to clear stale BFD state: %w", err)
	}
	return nil
}

// clearStaleBGPSrv6 works around an frr-reload.py bug hit when the BGP-level
// `segment-routing srv6` stanza is removed: the reloader deletes the stanza
// with `no segment-routing srv6`, which flips the srv6-only setting off its
// default and leaves an empty `segment-routing srv6` stanza in the running
// config forever (openperouter issue #1033). Removing the stanza through
// vtysh before the reload, restoring the srv6-only default, keeps it out of
// the reloader's diff, so the reload succeeds without the leftover stanza.
func clearStaleBGPSrv6(desiredConfigPath string, vtyshRunner func(...string) (string, error)) error {
	running, err := vtyshRunner("show running-config")
	if err != nil {
		return fmt.Errorf("failed to read running config: %w", err)
	}

	runningStanzas := bgpSrv6Stanzas(running)
	// Nothing to do if the running config holds no BGP SRv6 stanza.
	if len(runningStanzas) == 0 {
		return nil
	}

	desired, err := os.ReadFile(desiredConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read desired config %s: %w", desiredConfigPath, err)
	}
	desiredStanzas := bgpSrv6Stanzas(string(desired))

	stanzasToRemove := map[string]struct{}{}
	for runningStanza := range runningStanzas {
		if _, found := desiredStanzas[runningStanza]; !found {
			stanzasToRemove[runningStanza] = struct{}{}
		}
	}

	if len(stanzasToRemove) == 0 {
		return nil
	}

	commands := bgpSrv6TeardownCommands(stanzasToRemove)
	slog.Info("clearing stale BGP SRv6 state before reload", "commands", commands)
	if _, err := vtyshRunner(commands...); err != nil {
		return fmt.Errorf("failed to clear stale BGP SRv6 state: %w", err)
	}
	return nil
}

func isisPassiveInterfaces(config string) map[string]struct{} {
	passiveInterfaces := map[string]struct{}{}
	currentInterface := ""

	for line := range strings.SplitSeq(config, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "interface "):
			currentInterface = strings.TrimPrefix(trimmed, "interface ")
		case trimmed == "isis passive" && currentInterface != "":
			passiveInterfaces[currentInterface] = struct{}{}
		case trimmed == "exit" || trimmed == "end":
			currentInterface = ""
		}
	}
	return passiveInterfaces
}

func isisInterfaceTeardownCommands(passiveInterfaces map[string]struct{}) []string {
	commands := make([]string, 0, 2+3*len(passiveInterfaces))
	commands = append(commands, "configure terminal")
	for iface := range passiveInterfaces {
		commands = append(commands,
			fmt.Sprintf("interface %s", iface),
			"no isis passive",
			"exit",
		)
	}
	commands = append(commands, "end")
	return commands
}

func isisInstances(config string) map[string]struct{} {
	instances := map[string]struct{}{}
	for line := range strings.SplitSeq(config, "\n") {
		if name, found := strings.CutPrefix(strings.TrimSpace(line), "router isis "); found {
			instances[name] = struct{}{}
		}
	}
	return instances
}

func isisRouterTeardownCommands(instances map[string]struct{}) []string {
	commands := make([]string, 0, 2+len(instances))
	commands = append(commands, "configure terminal")
	for instance := range instances {
		commands = append(commands, fmt.Sprintf("no router isis %s", instance))
	}
	commands = append(commands, "end")
	return commands
}

func hasBFDStanza(config string) bool {
	for line := range strings.SplitSeq(config, "\n") {
		if strings.TrimSpace(line) == "bfd" {
			return true
		}
	}
	return false
}

// bgpSrv6Stanzas returns the `router bgp` stanzas that hold a nested
// `segment-routing srv6` stanza, keyed by the `router bgp` line.
func bgpSrv6Stanzas(config string) map[string]struct{} {
	stanzas := map[string]struct{}{}
	routerBGP := ""
	for line := range strings.SplitSeq(config, "\n") {
		if line == "" {
			continue
		}
		// Top-level stanzas start in the first column in both the rendered
		// and the running config; indented lines belong to the current stanza.
		if line[0] != ' ' && line[0] != '\t' {
			routerBGP = ""
			if strings.HasPrefix(strings.TrimSpace(line), "router bgp ") {
				routerBGP = strings.TrimSpace(line)
			}
			continue
		}
		if trimmed := strings.TrimSpace(line); trimmed == "segment-routing srv6" && routerBGP != "" {
			stanzas[routerBGP] = struct{}{}
		}
	}
	return stanzas
}

func bgpSrv6TeardownCommands(stanzas map[string]struct{}) []string {
	commands := make([]string, 0, 2+6*len(stanzas))
	commands = append(commands, "configure terminal")
	for router := range stanzas {
		commands = append(commands,
			router,
			// `no segment-routing srv6` removes the stanza's children but
			// also flips srv6-only off its default, so re-enter the stanza
			// and restore srv6-only to drop it from the running config.
			"no segment-routing srv6",
			"segment-routing srv6",
			"srv6-only",
			"exit",
			"exit",
		)
	}
	commands = append(commands, "end")
	return commands
}
