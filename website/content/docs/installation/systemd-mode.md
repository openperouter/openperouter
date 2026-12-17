---
weight: 10
title: "Systemd Mode"
description: "Deploy OpenPERouter on the host using Podman Quadlets and systemd"
icon: "article"
date: "2025-06-15T15:03:22+02:00"
lastmod: "2025-06-15T15:03:22+02:00"
toc: true
---

OpenPERouter can run outside of Kubernetes as a systemd service using Podman Quadlets. This allows OpenPERouter to start at boot time and establish overlay network connectivity before the Kubernetes cluster is up. The overlay provided by OpenPERouter can then serve as the foundation for all node network connectivity, including the network used by Kubernetes itself.

## Prerequisites

- Podman with Quadlet support. Grout uses Quadlet's `Notify=healthy` option.
- systemd
- The bootstrap and runtime router images available locally or through a registry reachable during startup. Missing images are pulled automatically.

## Setup

OpenPERouter ships a small one-shot unit, `systemdmode/openperouter-bootstrap.service`. At every boot it runs the `/bootstrap` entry point of the router image, which renders the runtime Quadlets and FRR daemon settings from `/var/lib/openperouter/boot.yaml`, and then starts them. Only the bootstrap unit is enabled; the runtime units are started by it.

Configure `/var/lib/openperouter/node-config.yaml` as described in
[Node Configuration]({{< ref "../configuration/systemd-mode.md" >}}#node-configuration).
Bootstrap does not create this file.

For a custom router image, edit `OPENPEROUTER_IMAGE` in
`systemdmode/openperouter-bootstrap.service` before installing the service file.
Set `image` in `boot.yaml` to the runtime image.

```bash
install -m 0644 systemdmode/openperouter-bootstrap.service /etc/systemd/system/
mkdir -p /var/lib/openperouter/configs
install -m 0600 systemdmode/bootstrap/boot.yaml.example /var/lib/openperouter/boot.yaml
# edit /var/lib/openperouter/boot.yaml
```

For offline boot, preload both image references into the host's rootful Podman
store with `sudo podman pull` while online or `sudo podman load -i <archive>`.
If both settings use the same image reference, preload it once.

```bash
systemctl daemon-reload
systemctl enable --now openperouter-bootstrap.service
```

### Redeploying

Configuration and image changes take effect at the next boot: edit `boot.yaml` and reboot the host.

For Grout, set `datapath: grout` and use a compatible runtime image such as `quay.io/openperouter/router:main-grout` in `boot.yaml`. Set the bootstrap service’s `OPENPEROUTER_IMAGE` to the same Grout image. It includes `/bootstrap`. Provision hugepages, TUN, and applicable VFIO devices for production. Check `systemctl status grout.service` and `podman exec grout grcli -e` after boot. Fix missing host prerequisites and reboot the node. A datapath change also requires a node reboot.

Before upgrading, move local overrides out of `/etc/containers/systemd/openperouter/`, which bootstrap wipes on each successful configuration render. Put container overrides in the corresponding `.container.d` directory under `/etc/containers/systemd/` and service overrides under `/etc/systemd/system/`. Verify that your Quadlet generator discovers the overrides from the new location. The old generated `/var/lib/openperouter/frr/daemons` is unused and can be removed after upgrading.

## Configuration

See the [Systemd Mode configuration guide]({{< ref "../configuration/systemd-mode.md" >}}) for details on node configuration, router configuration files, and how static and API server configuration are merged.

## Kubernetes-Side Deployment

When running OpenPERouter on the host via systemd, the Kubernetes cluster still needs a lightweight component: the **hostbridge** DaemonSet. The hostbridge pod runs on each node and exports API server credentials and configuration to the host, allowing the systemd-managed OpenPERouter to connect back to the Kubernetes API.

In this mode, the controller and router DaemonSets are **not** deployed -- they are replaced by the systemd-managed processes. The nodemarker is not deployed either, because node indexes come from the local node configuration. The admission webhook and its certificate controller still run in the cluster.

### Helm

Set `openperouter.hostmode` to `true`:

```bash
helm install openperouter openperouter/openperouter --set openperouter.hostmode=true
```

Or in a values file:

```yaml
openperouter:
  hostmode: true
```

This deploys only the hostbridge DaemonSet, the admission webhook and the certificate controller, skipping the controller, router and nodemarker.

### Kustomize

Use the `hostmode` overlay instead of the default configuration:

```yaml
namespace: openperouter-system

resources:
  - github.com/openperouter/openperouter/config/hostmode?ref=main
```

This overlay includes the hostbridge DaemonSet, the admission webhook and the certificate controller, but not the controller, router or nodemarker.

For the Grout datapath, use the `hostmode-grout` overlay instead, which also configures the admission webhook to accept Grout-only configuration such as L2Trunks:

```yaml
namespace: openperouter-system

resources:
  - github.com/openperouter/openperouter/config/hostmode-grout?ref=main
```

### Operator

The operator uses the same `hostmode` value. Set `openperouter.hostmode: true` in the operator's values to deploy the hostbridge DaemonSet instead of the controller and router.
