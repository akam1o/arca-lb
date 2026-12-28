# Multiple LB Clusters

[English](./multi-cluster.md) | [日本語](./multi-cluster.ja.md)

This document describes v0.15.0 multi-cluster management within one Kubernetes
cluster: `LBCluster` node membership and placement policy, `VirtualIP.spec.clusterRef`,
Agent-side isolation, the mixed-version activation gate, migration, and Octavia
placement.

## Overview

One Operator can manage multiple independent LB clusters. For example, `default`
(public-facing) and `internal` can have separate node sets and VIP ranges while
sharing one Kubernetes control plane.

- `LBCluster` is cluster-scoped and defines member nodes, allowed namespaces and
  VIP CIDR ranges.
- `VirtualIP.spec.clusterRef` selects the owning `LBCluster`. It is immutable.
- A node may belong to at most one `LBCluster`.
- Legacy `VirtualIP` objects without `clusterRef` belong to `default`.
- Agents only program VPP, health checks and FRR routes for VIPs owned by the
  cluster that contains their node. Foreign VIPs are never applied, and retained
  state is removed when ownership changes.
- The Operator aggregates `VirtualIP` status only from member nodes of the VIP's
  cluster and exposes per-cluster readiness, VIP counts and failures on
  `LBCluster.status`.

## LBCluster API

```yaml
apiVersion: arca.io/v1alpha1
kind: LBCluster
metadata:
  name: internal
spec:
  nodes:
    - arcalb-lb03
    - arcalb-lb04
  allowedNamespaces:
    - default
  vipRanges:
    - 10.82.0.0/24
```

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: internal-web
  namespace: default
spec:
  clusterRef: internal
  address: 10.82.0.100
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: 10.80.0.11
      weight: 1
```

### LBCluster spec fields

| Field | Description |
| --- | --- |
| `targetRef` | Optional immutable DeploymentTarget name. When omitted, the Operator maps it to its configured Kubernetes target. |
| `nodes` | Required non-empty list of Kubernetes node names. Nodes must be unique and may not overlap another `LBCluster`. |
| `allowedNamespaces` | Optional namespace allow-list. Empty allows all namespaces. |
| `vipRanges` | Optional list of IPv4/IPv6 CIDR prefixes. Empty allows all addresses. |

### LBCluster status fields

| Field | Description |
| --- | --- |
| `active` | True when the cluster may receive VIPs. The default cluster is always active for legacy compatibility; other clusters wait for the activation gate. |
| `totalNodes` / `readyNodes` | Member node count and count of Ready nodes with a fresh cluster-capable Agent registration. |
| `vipCount` / `failedVIPCount` | VirtualIPs placed in the cluster and those with invalid placement or `Ready=False`. |
| `nodeStatuses` | Per-node Kubernetes readiness, Agent registration, Agent version and last-seen time. |
| `conditions` | `Active`, `AllAgentsUpgraded`, and `NodesReady` conditions with reasons/messages. |

### Default cluster

When no explicit `LBCluster` named `default` exists, the default cluster is
implicit: it owns all nodes not claimed by another `LBCluster` and has no
namespace or VIP-range restriction. This preserves existing installations where
only `VirtualIP` objects exist. Creating an explicit `default` `LBCluster` lets
you define its node set, namespaces and ranges; unlisted nodes then belong to no
cluster.

## Placement validation

The shared placement policy (`internal/lbcluster`) is used by the Operator,
optional admission webhook and Agent. A VIP is rejected when:

- `clusterRef` names an unknown cluster (`UnknownCluster`);
- its namespace is not in `allowedNamespaces` (`NamespaceNotAllowed`);
- its address is outside `vipRanges` (`AddressOutOfRange`);
- two clusters claim the same node (`NodeOverlap`);
- its address is already used by a VIP in another cluster (`AddressConflict`);
- the selected non-default cluster is not active yet (`ClusterInactive`);
- the cluster spec is invalid (`ClusterSpecInvalid`).

The Operator marks `Ready=False` with the placement reason and does not program
the VIP. When the optional admission webhook is enabled
(`--enable-webhooks=true`), creation/update requests are rejected directly with
the same reason and deletion of an in-use `LBCluster` is rejected at admission.
Without the webhook, the Operator finalizer blocks deletion while VIPs still
reference the cluster, and Agents still enforce placement so foreign data-plane
state is never created. Enable the webhook for hard API-level rejection.

### Immutable placement and migration

`spec.clusterRef` is immutable in the CRD (CEL `self == oldSelf`) and in the
webhook. To migrate a VIP to another cluster:

1. Delete the source `VirtualIP`.
2. Wait until VPP VIP entries and FRR/BGP routes are withdrawn from every source
   node.
3. Create the destination `VirtualIP` (same or different name) with the new
   `clusterRef`.
4. Verify the destination nodes advertise the route and the source nodes have no
   VPP entry or route.

`test/e2e/proxmox/multi-cluster-tests.sh` automates this check.

## Mixed-version activation gate

Legacy Agents (before v0.15.0) watch every `VirtualIP` without cluster filtering.
To prevent them from applying VIPs that belong to another cluster:

- Each v0.15.0+ Agent publishes a per-node `Lease` named
  `arcalb-agent-<node>` in the registration namespace (`POD_NAMESPACE`,
  default `arca-lb-system`) with labels `app.kubernetes.io/name=arca-lb-agent`
  and annotations `arca.io/agent-version` and `arca.io/cluster-capable=true`.
- The Operator requires a fresh capable Lease for every Agent Pod before setting
  `Active=True` on a non-default `LBCluster`. Missing or stale Leases keep the
  cluster inactive with reason `AgentsNotUpgraded`.
- New Agents apply non-default VIPs only after the cluster is `Active`.
- The default cluster stays active during upgrades so existing legacy VIPs keep
  working.

Upgrade all Agents and the Operator before creating additional `LBCluster`
objects and explicit-cluster VIPs. The admission webhook also rejects explicit
non-default VIPs while the cluster is inactive.

## Agent and Operator scoping

- The Agent Watcher watches both `VirtualIP` and `LBCluster` resources.
- On startup, stale retained dataplane cleanup only preserves VIPs owned by the
  node's cluster; retained entries for foreign or invalid VIPs are withdrawn and
  removed.
- When a `VirtualIP` or `LBCluster` change removes ownership, the Agent stops
  health checks, withdraws the route and removes the VPP VIP.
- `VirtualIP.status.agentStatuses` and aggregate health/conditions are filtered
  to the member nodes of the VIP's cluster, so observations from a foreign node
  cannot keep a VIP healthy or extend its status TTL.
- `LBCluster.status` exposes per-cluster ready nodes, VIP counts and failures.

## Octavia placement

The Octavia driver adds:

- `[driver_arca] default_cluster_ref` (default `default`): cluster used when a
  flavor does not specify one.
- Flavor metadata `cluster_ref`: per-loadbalancer/listener cluster selection.

Octavia-created `VirtualIP` resources include `spec.clusterRef`. Existing VIPs
without the field remain in `default`. Changing `cluster_ref` on an existing
listener is rejected; migrate by deleting and recreating the listener/VIP after
confirming source cleanup.

## Verification (Proxmox lab)

The v0.15.0 lab uses two clusters of two nodes each:

| Cluster | Nodes | VIP range |
| --- | --- | --- |
| `default` | `arcalb-lb01`, `arcalb-lb02` | `10.80.0.0/24`, `10.82.0.0/24` |
| `internal` | `arcalb-lb03`, `arcalb-lb04` | `10.82.0.0/24` |

`ENABLE_MULTI_CLUSTER=1` creates and provisions `lb03`/`lb04` (VMIDs 136/137,
2 vCPU / 2 GiB each, VPP `10.80.0.23`/`.24`, Linux health `10.80.0.33`/`.34`),
backend GRE tunnels/loopbacks for `10.82.0.0/24`, and client BGP peers to
`192.168.1.47`/`.48`.

`test/e2e/proxmox/multi-cluster-tests.sh` passed:

- both clusters active with 2/2 ready nodes;
- concurrent create/update/delete of 10 VIPs per cluster: all healthy, zero
  foreign VPP entries or FRR routes on the non-owning nodes;
- traffic and BGP routes for default (`10.80.0.102`) and internal
  (`10.82.0.102`) VIPs;
- invalid placements rejected with `UnknownCluster`, `NamespaceNotAllowed`,
  `AddressOutOfRange`, `AddressConflict` and no dataplane programming;
- direct `clusterRef` patch rejected as immutable;
- migration withdrew source VPP/FRR state before destination advertisement;
- stopping VPP/FRR/k3s-agent on both internal nodes failed internal traffic and
  withdrew its BGP route while default traffic, routes, status and cluster
  readiness stayed healthy; recovery restored internal traffic/routes/status;
- deleting an in-use `LBCluster` stayed blocked by the finalizer and kept VIPs
  healthy; deletion completed after the VIPs were removed.

## Limitations

- Nodes and VIPs are restricted to one LB cluster each; a node cannot be shared
  by clusters.
- In Kubernetes Direct mode, LB nodes belong to a single Kubernetes cluster.
  For managing LB clusters across multiple independent Kubernetes clusters from
  a central Controller, see [Management Across Kubernetes Clusters](./multi-k8s.md).
- There is no automatic failover of VIPs between LB clusters; placement is
  explicit and `clusterRef` is immutable.
- The optional admission webhook provides API-level rejection; without it, the
  Operator marks invalid VIPs `Ready=False` and Agents enforce isolation, but
  the invalid object still exists in the API server until removed.
