---
weight: 30
title: "Installation"
description: "Installation guide for OpenPERouter"
icon: "article"
date: "2025-06-15T15:03:22+02:00"
lastmod: "2026-12-09T00:00:00+01:00"
toc: true
---

This guide covers the installation of OpenPERouter using different deployment methods.

## Prerequisites

Before installing OpenPERouter, ensure you have:

- A Kubernetes cluster (v1.21 or later)
- `kubectl` configured to communicate with your cluster
- Cluster administrator privileges (for creating namespaces and CRDs)
- Network interfaces configured for BGP peering with external routers
- Linux kernel **5.18 or later** when using EVPN VNIs with VXLAN VNI filtering, or when full IPv6 EVPN support is required. SRv6-only deployments are unaffected (see [VLAN-aware VNI dataplane]({{< ref "../concepts/vlan-aware-datapath.md" >}}) and [Sysctl Configuration]({{< ref "../configuration/sysctl.md" >}}))
- Upgrading from a release with the per-VNI dataplane is not supported; the whole installation must be wiped and re-provisioned: delete the openperouter installation and its router namespace, then re-install; see [VLAN-aware VNI dataplane]({{< ref "../concepts/vlan-aware-datapath.md" >}})
- For OpenShift: `oc` CLI tool and cluster admin access

## Installation Methods

OpenPERouter offers several deployment methods to suit different environments and preferences:

### Method 1: All-in-One Manifests (Quick Start)

The simplest way to install OpenPERouter is using the all-in-one manifests. This method is ideal for testing and development environments.

#### Standard Installation

The manifests do not depend on the container runtime, so the same manifest works
with containerd, CRI-O, or clusters mixing both:

```bash
kubectl apply -f https://raw.githubusercontent.com/openperouter/openperouter/main/config/all-in-one/openpe.yaml
```

### Method 2: Kustomize Installation

Kustomize provides more flexibility for customizing the deployment. This method is recommended for production environments.

#### Default Configuration

Create a `kustomization.yaml` file:

```yaml
namespace: openperouter-system

resources:
  - github.com/openperouter/openperouter/config/default?ref=main
```

Then apply it:

```bash
kubectl apply -k .
```

### Method 3: Helm Installation

Helm provides the most flexibility for configuration and is recommended for production deployments.

#### Add the Helm Repository

```bash
helm repo add openperouter https://openperouter.github.io/openperouter
helm repo update
```

#### Install OpenPERouter

```bash
helm install openperouter openperouter/openperouter
```

#### Customize Installation

You can customize the installation by creating a values file:

```yaml
# values.yaml
openperouter:
  logLevel: "info"
  frr:
    image:
      repository: "quay.io/frrouting/frr"
      tag: "10.7.1"
```

Then install with custom values:

```bash
helm install openperouter openperouter/openperouter -f values.yaml
```

## Platform-Specific Instructions

### OpenShift

When running on OpenShift, additional Security Context Constraints (SCCs) must be configured:

```bash
oc adm policy add-scc-to-user privileged -n openperouter-system -z controller
oc adm policy add-scc-to-user privileged -n openperouter-system -z perouter
```

## Verification

After installation, verify that all components are running correctly:

```bash
kubectl get pods -n openperouter-system
```

You should see pods for:

- `openperouter-controller-*` (controller daemonset)
- `openperouter-router-*` (router daemonset)
- `openperouter-nodemarker-*` (node index allocator deployment)
- `openperouter-webhook-*` (admission webhook deployment, two replicas)
- `openperouter-certcontroller-*` (webhook certificate controller deployment)

The admission webhooks run as two active/active replicas, so creating and
updating OpenPERouter resources keeps working while one replica is restarted,
rescheduled or drained. The certificate controller generates and rotates the
webhook serving certificate. Operator installations do not run it, because OLM
manages the webhook certificates.

## Next Steps

After successful installation:

1. Configure the [underlay connection]({{< ref "configuration/#underlay-configuration" >}}) to your external router
2. Set up [VNI configurations]({{< ref "configuration/#l3-vni-configuration" >}}) for your EVPN overlays
3. Test the integration with [BGP-speaking components]({{< ref "examples" >}})

For troubleshooting, check the [contributing guide]({{< ref "contributing" >}}) for development environment setup and debugging information.
