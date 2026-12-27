# Multi-Tenant Isolation Policy (v0.12.0)

[English](./tenant-isolation.md) | [日本語](./tenant-isolation.ja.md)

arca-lb is a cluster-scoped L4 data-plane controller. This document defines the
tenant isolation model, supported boundaries, and required operational policies
for multi-tenant clusters.

## Isolation model

| Layer | Isolation mechanism | Boundary |
| --- | --- | --- |
| VirtualIP resources | Namespace-scoped CRDs | Tenants create VirtualIPs only in their own namespace via RBAC |
| Control plane RBAC | Operator/Agent cluster-scoped; tenants get namespace Roles | Tenants cannot read/update other namespaces or status subresources |
| Data plane | Shared VPP/FRR per LB node | No per-tenant VPP instance; all VIPs share the node data plane and BGP process |
| Routing | Shared FRR static routes + BGP | VIP address routes are global; duplicate addresses conflict |
| Observability | Per-VIP metrics/status include namespace/name | Metrics endpoints are node-local loopback; scrape access must be restricted |
| Octavia | `driver_arca.namespace` + `project_id` annotation | Octavia deployments sharing one namespace must enforce project ownership at the API layer |

### Namespace RBAC for tenants

Grant tenants a Role/RoleBinding in their namespace only:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: virtualip-editor
  namespace: tenant-a
rules:
  - apiGroups: ["arca.io"]
    resources: ["virtualips"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["arca.io"]
    resources: ["virtualips/status"]
    verbs: ["get"]
```

Do not grant tenants ClusterRole access to VirtualIPs across namespaces, and do
not grant access to `config/rbac/role.yaml` Agent/Operator roles.

## Required tenant policies

1. **Disjoint VIP address/port pools per tenant.** The CRD schema validates a
   single object, not cross-namespace uniqueness. VPP/FRR key data-plane state
   by VIP address/port, so two namespaces must not create the same
   `(address, port, protocol)`. Allocate non-overlapping address pools per
   tenant (external IPAM or admission policy) and document ownership.
2. **Namespace ownership of backends.** Backends are plain IP addresses; a
   tenant must only reference backend addresses allocated to that tenant.
   Network firewalls/VRF/segmentation prevent cross-tenant backend spoofing.
3. **No shared namespace for untrusted tenants.** The Operator and Agent watch
   all namespaces by default (`kubernetes.namespace: ""`). If isolation is
   required, run dedicated arca-lb installations per tenant cluster/namespace
   or use separate clusters; a single Agent cannot enforce per-tenant VPP
   isolation.
4. **Limit noisy-neighbor effects.** Set namespace ResourceQuota/LimitRange for
   CRD counts (if using a policy controller), and size Agent memory/CPU based on
   the v0.11 performance guidance.
5. **Octavia project checks.** The Octavia driver stores `project_id` as an
   annotation; Octavia API RBAC remains the enforcement point for project
   ownership. Do not share a single `driver_arca.namespace` across untrusted
   Octavia deployments without separate API-level project isolation.

## Target-level authorization (v0.23.0)

The Controller can combine target-level authorization with LBCluster namespace
and VIP-range restrictions. Configure management/REST identity policies:

```yaml
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: tenant-a
      targets: ["tokyo-k8s"]
```

When `targetPolicies` is configured:

- An identity may only create/update/delete targets, LBClusters, VirtualIPs,
  snapshots, Agent registrations and revocations for its listed targets;
  wildcard `"*"` grants all targets. Unlisted identities are denied.
- `ListLBClusters`, `ListVirtualIPs` and `ListAgentRegistrations` return only
  resources on authorized targets, and REST list/get operations are filtered
  or rejected the same way.
- Placement on another tenant's target is rejected with `PermissionDenied` /
  `403` even when the LBCluster namespace/VIP range would otherwise be valid.
- Changing Agent registrations or reports on another tenant's target is
  rejected. Revoking an Agent requires authorization for that Agent's target.
- LBCluster `allowedNamespaces`, `vipRanges`, node membership and cross-cluster
  address conflict checks remain enforced in addition to target authorization.

When `targetPolicies` is empty, the legacy behavior (all management/REST
identities may manage all targets) is preserved. See
[Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md).

## Known limitations

- No built-in IPAM or cross-namespace VIP uniqueness admission check in
  v0.12.0; operators must enforce disjoint address pools. Target-level
  authorization in v0.23.0 restricts which identities may manage which
  targets, while LBCluster namespace/VIP ranges restrict placement.
- Agent runs as a privileged node-level DaemonSet (without Linux capabilities
  as of v0.12.0) and can observe all namespaces it watches.
- FRR BGP and VPP LB state are shared per node; a misbehaving tenant VIP can
  consume flow table/VPP memory or affect BGP routes.
- NetworkPolicy does not apply to the hostNetwork Agent; use node firewalls.

## Verification checklist

- Tenant ServiceAccount can CRUD VirtualIPs only in its namespace; `kubectl
  auth can-i` checks for cross-namespace access return `no`.
- No duplicate `(address, port, protocol)` exists across namespaces.
- Operator/Agent RBAC matches `config/rbac/role.yaml`; no wildcard verbs.
- Agent Pod securityContext is non-privileged with all capabilities dropped.
