# openperouter

![Version: 0.0.0](https://img.shields.io/badge/Version-0.0.0-informational?style=flat-square) ![Type: application](https://img.shields.io/badge/Type-application-informational?style=flat-square) ![AppVersion: v0.0.0](https://img.shields.io/badge/AppVersion-v0.0.0-informational?style=flat-square)

An open implementation of a PE router.

**Homepage:** <https://github.com/openperouter/openperouter>

## Source Code

* <https://github.com/openperouter/openperouter>

## Requirements

Kubernetes: `>= 1.21.0-0`

| Repository | Name | Version |
|------------|------|---------|
|  | crds | 0.0.0 |

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| crds.enabled | bool | `true` |  |
| crds.validationFailurePolicy | string | `"Fail"` |  |
| fullnameOverride | string | `""` |  |
| nameOverride | string | `""` |  |
| openperouter.affinity | object | `{}` | Affinity rules for all openperouter pods (router, controller, nodemarker, webhook, certcontroller, hostbridge). When unset, the webhook replicas prefer to run on different nodes. |
| openperouter.bgpListenLimit | int | `65535` | Maximum number of dynamic BGP sessions accepted via underlay listen ranges (FRR `bgp listen limit`, 1-65535). |
| openperouter.certController.resources | object | `{"requests":{"cpu":"10m","memory":"64Mi"}}` | Resources of the certcontroller container, which rotates the webhook certificate and injects its CA bundle. |
| openperouter.controller.cniCacheDir | string | `"/var/lib/openperouter/cni/cache"` | CNI cache directory for persistent CNI state across pod restarts |
| openperouter.controller.cniPluginDirs | list | `["/opt/openperouter/cni/bin/"]` | CNI plugin binary directories. The default matches the path baked into the controller image. Override only to use externally-provided binaries (e.g. host-mounted through extraHostPathMounts). The directory of the bundled plugins is always searched first. |
| openperouter.controller.extraHostPathMounts | list | `[]` | Additional host paths to mount into the controller container, for example a directory of user-provided CNI plugin binaries. Each entry takes name, hostPath and mountPath, and optionally type (a hostPath volume type) and readOnly (defaults to false). Add the mountPath of CNI plugins to cniPluginDirs. |
| openperouter.controller.healthProbePort | int | `9081` | Health probe port for liveness and readiness checks |
| openperouter.controller.resources | object | `{"requests":{"cpu":"250m","memory":"256Mi"}}` | Resources of the controller container. CPU and memory requests reserve scheduler capacity so reconciliation remains responsive on busy nodes. |
| openperouter.datapath | string | `"kernel"` | Datapath to use for L3 forwarding. "kernel" uses the standard Linux kernel datapath; "grout" adds a DPDK-accelerated sidecar that runs alongside FRR (FRR's dplane_grout module syncs routes automatically). |
| openperouter.frr.image.pullPolicy | string | `""` |  |
| openperouter.frr.image.repository | string | `"quay.io/openperouter/openperouter"` |  |
| openperouter.frr.image.tag | string | `""` |  |
| openperouter.frr.reloader.resources | object | `{"requests":{"cpu":"100m","memory":"128Mi"}}` | Resources of the reloader container in router pods. CPU and memory requests keep configuration reloads responsive. |
| openperouter.frr.reloader.vtyshTimeout | string | `""` | Timeout for vtysh commands used in health checks. Increase under heavy VNI load. Defaults to 10s. |
| openperouter.frr.resources | object | `{"requests":{"cpu":"250m","memory":"256Mi"}}` | Resources of the FRR container in router pods. CPU and memory requests keep BGP and BFD timely on busy nodes. |
| openperouter.grout.emulatedVFs | bool | `false` | Resolve the VFs of SR-IOV trunks from the netdevs named `<pf>v<index>` instead of the PF's virtfn sysfs links. Only for test environments where independent NICs emulate a PF's VFs, such as the QEMU e2e lab. |
| openperouter.grout.image.pullPolicy | string | `""` |  |
| openperouter.grout.image.repository | string | `"quay.io/openperouter/router"` |  |
| openperouter.grout.image.tag | string | `"main-grout"` |  |
| openperouter.grout.maxMTU | string | `""` | Maximum MTU grout accepts on its ports (GROUT_MAX_MTU). The underlay ports take the MTU of the underlay interfaces, so it must be at least as large as the underlay MTU. Larger values grow every packet buffer. Leave it empty to use the grout default (1800). |
| openperouter.grout.resources.limits.cpu | string | `"500m"` |  |
| openperouter.grout.resources.limits.memory | string | `"2Gi"` |  |
| openperouter.grout.resources.requests.cpu | string | `"250m"` |  |
| openperouter.grout.resources.requests.memory | string | `"512Mi"` |  |
| openperouter.grout.tapUnderlay | bool | `false` | Use TAP ports for grout underlay interfaces instead of PCI ports. |
| openperouter.grout.testMode | bool | `false` | Run grout in test mode. Test mode requires no hugepages and uses dummy FIB algorithms, which keeps memory usage low at the cost of real longest prefix match lookups. Leave it disabled for a hugepage-backed dataplane, requesting hugepages under grout.resources. |
| openperouter.hostmode | bool | `false` | If true, enables host mode deployment: deploys hostbridge DaemonSet instead of router and controller, and skips the nodemarker, since node indexes come from the local node configuration |
| openperouter.image.pullPolicy | string | `""` |  |
| openperouter.image.repository | string | `"quay.io/openperouter/router"` |  |
| openperouter.image.tag | string | `""` |  |
| openperouter.labels | object | `{}` |  |
| openperouter.logLevel | string | `"info"` | Controller log level. Must be one of: `debug`, `info`, `warn` or `error`. |
| openperouter.maxReconcileBackoffSeconds | int | `nil` | Maximum retry delay in seconds after failed API reconciliation. Unset uses the controller default rate limiter. |
| openperouter.nodeSelector | object | `{}` | Node selector to constrain all openperouter pods (router, controller, nodemarker, webhook, certcontroller, hostbridge) to nodes with matching labels. |
| openperouter.nodemarker.resources | object | `{"requests":{"cpu":"100m","memory":"128Mi"}}` | Resources of the nodemarker container, which allocates node indexes. |
| openperouter.ovsRunDir | string | `"/var/run/openvswitch"` | OVS run directory to mount. This is the directory containing the OVS socket. |
| openperouter.ovsSocketPath | string | `""` | OVS database socket path. Defaults to standard OVS location if not specified. |
| openperouter.podAnnotations | object | `{}` |  |
| openperouter.priorityClassName | string | `""` | Priority class for all openperouter pods (router, controller, nodemarker, webhook, certcontroller, hostbridge). Use system-node-critical, or system-cluster-critical where cluster policy requires it: Kubernetes protects both critical classes from node-pressure eviction, and the descheduler excludes critical pods by default. |
| openperouter.routerMACPrefix | string | `""` | MAC prefix combined with each node index to generate the shared L3VNI router MAC (for example, "02:00:00:00:00:00/32"). Leave empty to preserve existing bridge MAC behavior. |
| openperouter.runtimeClassName | string | `""` |  |
| openperouter.serviceAccounts.annotations | object | `{}` |  |
| openperouter.serviceAccounts.certController.name | string | `""` |  |
| openperouter.serviceAccounts.controller.name | string | `""` |  |
| openperouter.serviceAccounts.create | bool | `true` |  |
| openperouter.serviceAccounts.nodemarker.name | string | `""` |  |
| openperouter.serviceAccounts.perouter.name | string | `""` |  |
| openperouter.serviceAccounts.webhook.name | string | `""` |  |
| openperouter.tolerations | list | `[{"effect":"NoSchedule","key":"node-role.kubernetes.io/master","operator":"Exists"},{"effect":"NoSchedule","key":"node-role.kubernetes.io/control-plane","operator":"Exists"}]` | Tolerations for all openperouter pods (router, controller, nodemarker, webhook, certcontroller, hostbridge). Defaults to tolerating control-plane/master node taints so the pods can run there. |
| openperouter.updateStrategy.type | string | `"RollingUpdate"` |  |
| openperouter.webhook.resources | object | `{"requests":{"cpu":"100m","memory":"128Mi"}}` | Resources of the webhook container. It serves validating webhooks, so CPU and memory requests keep admission calls responsive. |
| rbac.create | bool | `true` |  |
| webhook.enabled | bool | `true` |  |

----------------------------------------------
Autogenerated from chart metadata using [helm-docs v1.14.2](https://github.com/norwoodj/helm-docs/releases/v1.14.2)
