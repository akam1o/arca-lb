# Management Across Kubernetes Clusters

[English](./multi-k8s.md) | [日本語](./multi-k8s.ja.md)

v0.21.0 manages multiple independent Kubernetes clusters from one central
Controller. Each remote Kubernetes cluster is a `DeploymentTarget`; only the
stateless Agent is installed there via Helm. The Controller owns placement,
configuration distribution, Agent authorization, revisions and status.

## Topology and placement model

```text
Controller (central, mTLS gRPC)
  ├─ DeploymentTarget tokyo-k8s (Kubernetes)
  │    ├─ LBCluster tokyo-public    → Agent nodes arcalb-lb01
  │    └─ LBCluster tokyo-internal  → Agent nodes arcalb-lb02
  └─ DeploymentTarget osaka-k8s (Kubernetes)
       └─ LBCluster osaka-public    → Agent nodes arcalb-lb01, arcalb-lb02
```

- A `DeploymentTarget` has a unique name and type `Kubernetes`. Register one
  per remote cluster.
- One target can contain multiple `LBCluster` objects as long as their node
  sets do not overlap within that target.
- Node names are scoped by target: `arcalb-lb01` in `tokyo-k8s` and
  `arcalb-lb01` in `osaka-k8s` are different Agents and may have different
  cluster membership, configuration, routes and status. Duplicate node names
  within the same target are still rejected with `NodeOverlap`.
- `VirtualIP` placement uses the same schema and rules as Kubernetes:
  `clusterRef` selects the owning `LBCluster`, namespaces and CIDR ranges are
  enforced, `clusterRef` is immutable, and two clusters cannot own the same VIP
  address.

## Agent-only Helm installation

The chart `deploy/helm/arca-lb` supports installing only the Agent for the
Controller source:

```bash
helm install arca-lb-agent oci://ghcr.io/akam1o/charts/arca-lb \
  --version 1.0.0 \
  --namespace arcalb-remote --create-namespace \
  --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=controller.example.test:9443 \
  --set agent.controller.targetRef=tokyo-k8s \
  --set agent.image.tag=v1.0.0
```

What this renders:

- `DaemonSet/arca-lb-agent` and `ConfigMap/arca-lb-agent-config`;
- `ServiceAccount/arca-lb-agent` with `automountServiceAccountToken: false`;
- **no** Operator Deployment, PodDisruptionBudget, Kubernetes ClusterRole or
  ClusterRoleBinding (the Controller-source Agent does not use the Kubernetes
  API);
- `--skip-crds` avoids installing `VirtualIP`/`LBCluster` CRDs in the remote
  cluster.

### Node-local certificates and auto cluster resolution

Each Agent must present a unique mTLS identity bound to its node registration.
For a multi-node remote cluster, place unique certificates on every node at
`/etc/arca-lb/agent-certs/`:

```text
/etc/arca-lb/agent-certs/ca.crt
/etc/arca-lb/agent-certs/client.crt
/etc/arca-lb/agent-certs/client.key
```

The DaemonSet mounts this host directory read-only. Use a unique URI SAN (for
example `spiffe://tokyo-k8s/arcalb-lb01`) per node. `agent.controller.existingSecret`
can mount a Secret instead, but one Secret is shared by all DaemonSet pods and is
therefore suitable only when the identity is unique to a single node (for
example a single-node cluster); multi-node clusters should use node-local
certificates.

Set `agent.controller.targetRef`; leave `agent.controller.clusterRef` empty to
let the Controller resolve the unique `LBCluster` on that target that contains
the Kubernetes node name. This lets one Agent DaemonSet serve multiple
`LBCluster` objects on one target. If the node is not yet in any cluster, or is
in more than one cluster, enrollment is rejected and the Agent retries until
the placement is fixed. An explicit `clusterRef` remains supported.

The Helm values also expose `heartbeatInterval`, `statusFreshness`,
`reconnectMin` and `reconnectMax`. The packaged binary reports its build
version; the chart supplies `.Chart.AppVersion` when `controller.version` is
empty.

### Register targets, clusters and VIPs

Use `arcalbctl` against the central Controller:

```bash
export CTL='arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt'

$CTL target upsert --name tokyo-k8s --type Kubernetes --region tokyo
$CTL target upsert --name osaka-k8s --type Kubernetes --region osaka

$CTL cluster upsert --name tokyo-public --target tokyo-k8s \
  --nodes arcalb-lb01 --allowed-namespaces default --vip-ranges 10.80.0.0/24
$CTL cluster upsert --name tokyo-internal --target tokyo-k8s \
  --nodes arcalb-lb02 --allowed-namespaces default --vip-ranges 10.80.0.0/24
$CTL cluster upsert --name osaka-public --target osaka-k8s \
  --nodes arcalb-lb01,arcalb-lb02 --allowed-namespaces default --vip-ranges 10.82.0.0/24

$CTL vip upsert --namespace default --name tokyo-web --cluster tokyo-public \
  --address 10.80.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz
$CTL vip upsert --namespace default --name osaka-web --cluster osaka-public \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz
```

Inspect registrations and status with `agent list` and `report get`:

```bash
$CTL agent list
$CTL report get --uuid <agent-uuid>
```

## Synchronization time and status freshness

The Controller stores the last successful apply time and computes report
freshness from the last heartbeat using `statusFreshness` in the Controller
configuration (default `30s`):

```yaml
# controller.yaml
statusFreshness: 30s
```

`ManagementService.GetAgentReport` / `arcalbctl report get` now return:

- `lastSyncUnixNano`: time of the last successful snapshot/delta apply;
- `lastHeartbeatUnixNano`: last ACK/NACK or heartbeat;
- `statusAgeSeconds`: age of the last heartbeat at read time;
- `fresh`: true when the heartbeat age is within `statusFreshness`.

A failed apply updates `lastHeartbeat` and the failure status but does not
advance `lastSyncUnixNano`. When a management link is disconnected, the
Controller keeps serving the last report; once the heartbeat is older than
`statusFreshness`, `fresh` becomes false while the Agent keeps forwarding.

The Agent exposes local status at `GET http://127.0.0.1:9090/status` (on
Kubernetes, the host-network Pod port on the node):

```json
{
  "ready": true,
  "connected": false,
  "status_fresh": false,
  "last_sync_time": "2026-12-27T03:50:50Z",
  "last_sync_unix_nano": 1798343450000000000,
  "last_controller_contact_time": "2026-12-27T03:51:01Z",
  "last_controller_contact_unix_nano": 1798343461000000000,
  "applied_revision": 8
}
```

`statusFreshness` in the Agent configuration (default `30s`) controls
`status_fresh`; `/readyz` remains ready after the initial successful sync so
the node continues forwarding during a management outage. During a link outage
the last sync time stays at the last applied revision and `connected` /
`status_fresh` turn false.

## Reconnection and deletion during an outage

When the management link returns, the Agent reconnects with its last applied
revision:

1. If retained history matches, the Controller sends a cluster-scoped delta
   containing changes committed during the outage (including VIP deletions).
2. If history is missing, a base mismatch exists, or target/cluster policy
   changed, the Controller sends a full snapshot.
3. The stateless applier reconciles the desired set: deleted VIPs are removed
   from VPP and their FRR/BGP routes are withdrawn, health checks are stopped,
   and new or updated VIPs are applied with rollback on failure.
4. The Agent ACKs the new revision; the report becomes fresh and
   `lastSyncUnixNano` advances.

Other targets continue receiving updates while one link is down because each
Agent stream is cluster-scoped and commits from storage are delivered per
revision without cross-cluster messages.

## Verification (Proxmox lab)

`test/e2e/proxmox/multi-k8s-tests.sh` runs two independent k3s clusters from a
central Controller on physical `pve01` with external etcd on `arcalb-cp`
(Docker, not Kubernetes):

- `tokyo-k8s`: `arcalb-cp` + `arcalb-lb01`/`arcalb-lb02`, Helm Agent-only
  release, two LBClusters (`tokyo-public`, `tokyo-internal`);
- `osaka-k8s`: separate k3s server/agent on `lb03`/`lb04` with Kubernetes node
  names `arcalb-lb01`/`arcalb-lb02` (same names as tokyo), one LBCluster
  (`osaka-public`).

Verified results:

- all four Agents auto-resolved their cluster from `targetRef` + node name and
  applied revision 8 within 0–1 s;
- each node programmed only its own cluster's VIP/route; same-named nodes on
  different targets had separate UUIDs, snapshots and reports; cross-cluster
  VPP state was absent;
- GRE4 traffic to the tokyo and osaka VIPs passed through the expected nodes;
- after blocking `lb03`/`lb04 → pve01:9443`, Agent `/status` reported
  `connected=false` immediately and `status_fresh=false` in 4–5 s; Controller
  reports for osaka became stale in 0–3 s; cluster B forwarding continued;
- while cluster B was isolated, a tokyo VIP update applied in 1 s and traffic
  stayed healthy; deleting the osaka VIP was committed centrally but the old
  VIP stayed in VPP and forwarding continued;
- after restoring the link, both osaka Agents applied revision 10 in 0–1 s,
  became fresh, removed VPP/FRR/BGP state in 0–1 s, traffic to the deleted VIP
  failed, `lastSyncUnixNano` advanced, and total reconnection convergence was
  5 s.

## Limitations

- The chart's `crds/` directory is always packaged with the chart; use
  `--skip-crds` for Agent-only remote installs.
- One shared Secret cannot provide unique per-node identities for a multi-node
  DaemonSet; use node-local certificates (`certHostPath`) or external
  per-node provisioning.
- Certificate rotation/revocation and node retirement are documented in
  [Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md);
  tenant target authorization is configured with `authorization.targetPolicies`
  ([Multi-Tenant Isolation Policy](./tenant-isolation.md)); backup/restore and
  reconciliation are in [Backup, Restore and Reconciliation](./backup-restore.md).
