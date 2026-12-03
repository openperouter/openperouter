---
weight: 60
title: "Systemd Mode"
description: "Configuring OpenPERouter in systemd mode"
icon: "article"
date: "2025-06-15T15:03:22+02:00"
lastmod: "2025-06-15T15:03:22+02:00"
toc: true
---

In systemd mode, OpenPERouter is configured via static files on the host instead of Kubernetes Custom Resources. See the [Systemd Mode installation guide]({{< ref "../installation/systemd-mode.md" >}}) for deployment instructions.

## Bootstrap Configuration

The bootstrap unit reads a single file, `/var/lib/openperouter/boot.yaml`, and renders from it the runtime Quadlets (under `/etc/containers/systemd/openperouter/`) and FRR daemon settings. Do not edit the rendered files: they are overwritten at every boot. Changes take effect at the next boot.

```yaml
image: quay.io/openperouter/router:main
logLevel: info
healthProbePort: 9081
bgpListenLimit: 65535
controllerMaxReconcileBackoffSeconds: 30
ovsRunDir: /var/run/openvswitch
ovsSocketPath: unix:/var/run/openvswitch/db.sock
```

Bootstrap rejects unknown fields. If the boot file is invalid, bootstrap logs the error to stderr and exits before writing any rendered files. View the error with `journalctl -u openperouter-bootstrap.service`.

### Deployment Options

With the exception of `image`, these fields share their names and meanings with the `OpenPERouter` operator resource.

| Field | Required | Default | Notes |
|-------|----------|---------|-------|
| `image` | Yes | None | Router image used by the generated Quadlets. |
| `logLevel` | No | `info` | `debug`, `info`, `warn`, `error`. The operator values `all` and `none` are not supported. |
| `healthProbePort` | No | `9081` | Controller health endpoint and container health check. |
| `bgpListenLimit` | No | `65535` | 1-65535. |
| `controllerMaxReconcileBackoffSeconds` | No | controller default | At least 1 when set. |
| `ovsSocketPath` | No | `unix:/var/run/openvswitch/db.sock` | Must be a `unix:` socket inside `ovsRunDir`. |
| `ovsRunDir` | No | `/var/run/openvswitch` | Mounted into the controller. |
| `datapath` | No | `kernel` | Only `kernel` is supported for now. |

### FRR Daemons

The bootstrap unit writes `/var/lib/openperouter/frr/daemons` at boot. The generated FRR Quadlet mounts that file into the container. Bootstrap currently uses built-in daemon settings.

## Node Configuration

Each node requires a mandatory configuration file at `/var/lib/openperouter/node-config.yaml`. This file identifies the node and configures its unique index used for IPAM address allocation from the configured CIDRs.

The node index can be provided in two ways:

#### Static Node Index

Set `nodeIndex.index` to a unique integer per node:

```yaml
nodeIndex:
  index: 0
```

#### Deriving Node Index from an Interface

Instead of assigning a static index to each node, set `nodeIndex.interfaceName` to the name of a network interface on the host. The node index is derived from the host portion of an IP address on that interface, preferring IPv4 and falling back to IPv6 if no IPv4 address is found. For example, if the interface `eth0` has address `192.168.11.3/24`, the node index is `3`.

This allows deploying the same `node-config.yaml` to every node, since each node's index is determined automatically from its own network address.

`nodeIndex.index` and `nodeIndex.interfaceName` are mutually exclusive.

```yaml
nodeIndex:
  interfaceName: eth0
```

When an interface has multiple IP addresses, you can use the optional `nodeIndex.cidr` field to select which address to use. Only addresses within the specified CIDR are considered. This also allows explicitly selecting an IPv6 address over IPv4.

```yaml
nodeIndex:
  interfaceName: eth0
  cidr: "192.168.11.0/24"
```

#### Deprecated: logLevel

The `logLevel` field in `node-config.yaml` is deprecated. Set `logLevel` in the [bootstrap configuration](#bootstrap-configuration) instead. When `logLevel` is set in `node-config.yaml`, it still overrides the bootstrap value, and the controller logs a deprecation warning.

## Runtime Configuration

Put runtime files in `/var/lib/openperouter/configs` on the host. Changes
to those files reload live.

Each `openpe_*.yaml` file contains the `spec` part of the corresponding Kubernetes Custom Resources. A file can contain any combination of `underlay`, `l3vnis`, `l2vnis`, `bgppassthrough`, and `rawfrrconfigs` fields, where each entry follows the same schema as the `spec` section of the equivalent CR (Underlay, L3VNI, L2VNI, L3Passthrough, RawFRRConfig):

```yaml
underlays:
  - asn: 64514
    tunnelEndpoint:
      cidrs:
      - 100.65.0.0/24
    interfaces:
      - type: NetworkDevice
        networkDevice:
          interfaceName: eth0
    neighbors:
      - asn: 64512
        address: 192.168.111.1
l3vnis:
  - name: red
    vrf: red
    vni: 100
    hostSession:
      asn: 64514
      hostASN: 64515
      localCIDRs:
        - "192.169.10.0/24"
        - "2001:db8:1::/64"
l2vnis:
  - name: storage
    vni: 300
    vxlanPort: 4789
    routingDomain:
      type: L3VNI
      l3vni:
        name: red
    hostMaster:
      type: LinuxBridge
      linuxBridge:
        name: br-storage
```

### Splitting Configuration Across Files

Multiple files can coexist in the runtime configuration directory. This is useful when nodes share a common base configuration but require different underlays. For example, a shared VNI definition can live in one file while per-node underlay settings go in another:

```yaml
# openpe_vni.yaml - common across nodes
l3vnis:
  - name: red
    vrf: red
    vni: 100
```

```yaml
# openpe_underlay.yaml - node-specific
underlays:
  - asn: 64514
    tunnelEndpoint:
      cidrs:
      - 100.65.0.0/24
    interfaces:
      - type: NetworkDevice
        networkDevice:
          interfaceName: eth0
    neighbors:
      - asn: 64512
        address: 192.168.111.1
```

### Deferring Startup

If the controller should wait for external dependencies before starting, place an executable script at `/var/lib/openperouter/can_start.sh`. When present, it runs as an `ExecStartPre` step and the controller will not start until the script exits successfully.

Depending on the CNI, the network configuration might need to be complete before the controller starts. For example, DNS resolution might need to be working, or specific network interfaces might need to be available. The script can poll for these conditions and exit with success (code 0) when ready, or exit with failure (non-zero) to prevent startup.

### Dynamic Reload

Files in the runtime configuration directory are watched for changes and dynamically reloaded at runtime. Updating a file triggers a reconciliation cycle without restarting the service.

### Kubernetes Visibility

When a kubeconfig is available, the controller mirrors the static configuration to Kubernetes Custom Resources. Each statically-configured resource (underlay, L3VNI, L2VNI, L3Passthrough, RawFRRConfig) is created as a corresponding CR with a `openperouter.io/static-source` label. This makes the full cluster configuration visible via `kubectl`:

```bash
kubectl get underlays -n openperouter-system -l openperouter.io/static-source=true
kubectl get l3vnis -n openperouter-system -l openperouter.io/static-source=true
```

The mirrored resources also go through webhook validation, ensuring that the static configuration is validated against the same rules as API-managed resources.

The static files remain the source of truth: any external modification to the mirrored CRs is reverted on the next reconciliation cycle, and deleting a mirrored CR causes it to be recreated.

### Merging with API Server Configuration

When a kubeconfig is available (exported by the hostbridge pod), configuration from the Kubernetes API server is merged with the file-based configuration. This allows managing part of the configuration via Kubernetes CRs while keeping the base overlay setup in static files that are applied at boot time.
