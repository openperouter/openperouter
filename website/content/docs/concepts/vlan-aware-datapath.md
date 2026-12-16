---
weight: 12
title: "VLAN-aware VNI dataplane"
description: "How every VNI is realized in the kernel"
icon: "article"
date: "2026-11-27T00:00:00+01:00"
lastmod: "2026-12-09T00:00:00+01:00"
toc: true
---

OpenPERouter realizes every L2VNI and L3VNI with the same VLAN-aware device
model inside the router network namespace (`/var/run/netns/perouter`). The
model is internal: **there is nothing to configure**. Your CRs, the host-facing
veths, the gateway addresses, and the connectivity your workloads see are
unchanged.

## Device model

For a VNI with ID `<vni>`:

| Device | Role |
|--------|------|
| `br-vl-<vni>` | Private switching bridge with VLAN filtering on and no default PVID. It switches the VNI's ports and carries no addresses or VRF membership. |
| `vni<vni>` | External (`collect-metadata`) VXLAN device with VNI filtering, enslaved to the bridge. The internal VLAN is mapped to the VNI. |
| `br-pe-<vni>` | VLAN subinterface parented on `br-vl-<vni>`. It keeps the name FRR and downstream code already use, and owns the gateway addresses, the anycast MAC, and the VRF membership. |
| router-side veth (L2VNI) | Enslaved to `br-vl-<vni>` as an untagged access port on the private VLAN. |
| router-side veth (L3VNI) | When the VNI has a host veth, its router-side leg is enslaved to the VNI's VRF instead of the switching bridge. An L3VNI may have no host veth. |

The VLAN that ties these devices together is internal to the node. It exists
only on the VNI's own bridge and never appears on the wire.

## What this gives you

- **One model for standalone L2VNIs and L3VNIs.** Untagged (standalone) L2VNIs
  and L3VNIs are both built from the same VLAN-aware devices. Tagged trunk
  attachments are future work: `SetupL2VNI` currently attaches every L2VNI to
  the host through an untagged veth access port, and mapping an `L2Trunk`'s
  VLANs to their L2VNIs is deferred. The design shares one UDP port between
  tagged and untagged VNIs, so trunk support will not need a second VXLAN
  port.
- **Explicit VLAN isolation.** Every per-VNI bridge enables VLAN filtering and
  disables the default PVID before a port is enslaved, so no port inherits an
  implicit VLAN.
- **The same user-facing behavior.** EVPN routes, anycast gateways, VRF
  membership, and host attachments work as before.

## Requirements

VNI filtering requires **Linux kernel 5.18 or later** for all EVPN VNIs.
Deployments that use SRv6 only are unaffected.

A node that already runs the previous per-VNI VXLAN model cannot be
upgraded in place; it must be reset
before this version is installed; see [Resetting from the previous
dataplane](#resetting-from-the-previous-dataplane).

## Resetting from the previous dataplane

Upgrading from a release with the per-VNI dataplane is not supported: the
VLAN-aware model cannot run side by side with the per-VNI dataplane it
replaces, and nothing migrates anything automatically. A reset is a
destructive, one-way procedure: the openperouter installation,
including its custom resources, is deleted and every configuration is
re-created afterwards.

1. Save the custom resources you applied (Underlay, L2VNIs, L3VNIs and the
   rest), for example by exporting them to a manifest directory.

2. Delete every custom resource from the openperouter-system namespace and
   wait for the controller to remove the host state. The old controller
   tears the dataplane down when its configuration is gone:

   ```shell
   kubectl -n openperouter-system delete \
     underlay,l2vni,l3vni,l3vpn,l3passthrough,l2trunk,rawfrrconfig --all
   ```

   Watch the controller logs until the reconciles settle and the router
   namespace holds no `br-pe-*`, `vni*` or veth devices.

3. Delete the openperouter-system namespace:

   ```shell
   kubectl delete namespace openperouter-system
   ```

4. On every node that ran a router pod, delete the router namespace. It
   persists on the host after the pod is gone, and anything left inside it
   shares the configured UDP port with the new dataplane:

   ```shell
   sudo ip netns delete perouter
   ```

   Host-side bridges named `br-hs-<vni>` survive and are adopted by the new
   installation; they do not need to be removed.

5. Install the new version and re-apply your saved custom resources.

Skipping these steps leaves stale devices in the router namespace that share
the configured UDP port with the new dataplane, so its VXLAN devices fail
to come up.

## Verifying the device model

Check the node status for a failed Underlay:

```shell
kubectl -n openperouter-system get routernodeconfigurationstatus -o yaml
```

Inspect the device model in the router namespace:

```shell
sudo nsenter --net=/var/run/netns/perouter ip -d link show
```

`br-vl-<vni>` bridges show `vlan_filtering`, their `vni<vni>` devices show
`vnifilter`, and `br-pe-<vni>` is a VLAN interface.

## See also

- [EVPN concepts]({{< ref "/docs/concepts/evpn" >}})
- [EVPN configuration]({{< ref "/docs/configuration/evpn" >}})
- [Node status]({{< ref "/docs/configuration/node-status" >}})
