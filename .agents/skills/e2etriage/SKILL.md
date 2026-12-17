---
name: e2etriage
description: Triage e2e test failures by analyzing cluster dumps, logs, CRDs, and FRR state from the reporterpath directory
trigger: triage e2e, triage test failure, analyze test logs, why did the test fail, debug e2e
---

# Triage e2e test failures

InspectReporter collects failed-spec diagnostics under `--reporterpath` (normally
`/tmp/kind_logs` with the make targets). Each directory is the spec's full name
with runs of non-alphanumeric characters replaced by `_`.

Collection is best effort. Check collection errors before treating an absent
artifact or empty command output as evidence of a missing resource or route.

## Artifact layout

### Kubernetes state

- `inspect.log`: collection progress and failures, including unavailable namespaces.
- `nodes.yaml`: Kubernetes Node objects.
- `<namespace>/events.yaml`: namespace events.
- `<namespace>/overview/all.log`: resource overview.
- `<namespace>/pods/<pod>.yaml`: pod manifest and status.
- `<namespace>/pod_logs/<pod>_<container>.log`: recent container logs; previous
  logs have a `_previous.log` suffix.
- `<namespace>/<resource>/<name>.yaml`: resources such as `underlays`, `l2vnis`,
  `l3vnis`, `l3vpns`, `l3passthroughs`, `rawfrrconfigs`, `frrconfigurations`,
  and `routernodeconfigurationstatuses`.

Suite flags configure the OpenPERouter and FRR-K8s namespaces. Tests forward
their workload namespaces through the failure hook. Configuration CRs are
collected across namespaces.

### Router and workload state

- `node_info/<node>/router_info.log`: pod-mode FRR and Grout diagnostics.
- `node_info/<node>/root_netns_info.log`: node networking through the reloader.
- `node_info/<node>/router_netns_info.log`: router network namespace state.
- `node_info/<node>/device_state/<interface>.json`: saved Grout device state.
- `<namespace>/pod_network/<pod>.log`: shared pod network namespace through the
  first regular container, including interfaces, addresses, neighbors, link
  statistics, bridge FDB and all routing tables. Check `pod_network/collection.log`
  if pod discovery failed.

Router logs include FRR config, BGP summaries and per-neighbor routes,
IPv4/IPv6/VPN/EVPN routes, ISIS, interfaces, `rp_filter`, traffic-control state,
and Grout version/interfaces/addresses/routes/nexthops/statistics when available.
A failed Grout command is distinct from an absent `grcli` binary.

### Hostmode and static systemd suites

`HOST_INFO/<node>/` contains the self-contained `inspect_host` artifacts:

- `router/router_info_podman.log` or `router/router_info_crictl.log`: router state
  from the host-managed FRR container, including Grout diagnostics.
- `router/device_state/`: saved Grout device-state JSON files, when present.
- `podman/pods.log`, `podman/containers.log`, `podman/logs/<container>.log`:
  runtime state and recent logs, including Grout.
- `systemd/<unit>.status.log` and `<unit>.journal.log`: service state and logs,
  including `grout.service` and `openperouter-grout-recovery.service`.
- `root_network/`: node network state.
- `config_files.log` and `configs/`: static configuration collection and YAMLs.

Host and Kubernetes collection run independently. Host execution or copy errors
are also reported in Ginkgo output; available partial artifacts are copied.

### Supplementary e2e targets

Grout and hardware-emulation suites also collect:

- `supplementary/pods/<namespace>/<pod>_<container>.log`: FRR-K8s router state.
  A selector-specific `_discovery.log` records discovery results or errors.
- `supplementary/containers/<container>.log`: external fabric router state.
- `supplementary/pci/<node>.log`: PCI devices and bound drivers, hardware suite
  only, through the node-exec helper rather than a local container runtime.

Supplementary namespace, pod and container names use the same sanitization as
test names. Failed targets preserve partial output and do not block later targets.

## Triage approach

1. Map the failed spec name to `e2etests/tests/`, `hw_emulation_suite/`, or
   `systemd_static_suite/`.
2. Check `inspect.log`, supplementary discovery logs and Ginkgo output for
   collection errors before interpreting missing artifacts.
3. Check `<namespace>/events.yaml`, `pods/` and `pod_logs/` for scheduling,
   image, readiness or crash failures.
4. Compare `<namespace>/<resource>/` against the expected CR configuration,
   including `routernodeconfigurationstatuses` for degraded nodes.
5. Check router logs in `node_info/`, `HOST_INFO/` and `supplementary/` for BGP
   session state, missing routes, FRR configuration, EVPN propagation and FDB state.
6. Check workload `pod_network/` logs for missing addresses or routes.
7. For Grout, compare CLI state, saved device state and traffic-control state.
   On hardware check PCI drivers; on systemd check Grout and recovery journals.

## Example

A pod-mode Grout failure involving namespace `l3vni-test` might contain:

```text
/tmp/kind_logs/<sanitized-spec-name>/
  inspect.log
  nodes.yaml
  openperouter-system/
    events.yaml
    pods/router-abcde.yaml
    pod_logs/router-abcde_frr.log
    l3vnis/test.yaml
  frr-k8s-system/
    events.yaml
    frrconfigurations/test.yaml
  node_info/pe-kind-worker/router_info.log
  l3vni-test/
    pods/pod1.yaml
    pod_network/pod1.log
    pod_network/pod2.log
  supplementary/
    containers/clab_kind_leafA.log
    pods/frr_k8s_system/frr_k8s_daemon_f88qn_frr.log
```

A typical triage flow for this test:

1. Read `inspect.log`, supplementary discovery logs and Ginkgo output. Did
   collection succeed for the resources and targets being investigated?
2. Read `openperouter-system/events.yaml`, `l3vni-test/events.yaml` and the
   corresponding `pods/` manifests. Are all pods running? Any scheduling,
   image or readiness issues?
3. Read the controller logs under `openperouter-system/pod_logs/` and
   `node_info/pe-kind-worker/router_info.log`. Did the controller configure
   the expected VRF, and does it exist on the router?
4. Read `openperouter-system/l3vnis/test.yaml`. Does the L3VNI resource have
   the expected VNI and VRF? If the test creates it in another namespace,
   use that namespace's `l3vnis/` directory.
5. Read `frr-k8s-system/frrconfigurations/test.yaml`. Did FRR-K8s receive the
   expected configuration?
6. Read `node_info/pe-kind-worker/router_info.log` and
   `supplementary/pods/frr_k8s_system/frr_k8s_daemon_f88qn_frr.log`.
   Are the BGP sessions up and the expected VRF routes present? Check the
   `show bgp vrf all summary` and route output.
7. Read `supplementary/containers/clab_kind_leafA.log`. Is the leaf seeing
   EVPN routes from the router? Check `show bgp l2vpn evpn`.
8. Read `l3vni-test/pod_network/pod1.log` and `pod2.log` in the same directory.
   Do the workload network namespaces have the expected IP addresses and routes?
