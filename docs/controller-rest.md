# Authenticated Controller REST API and Direct Octavia Integration (v0.22.0)

[English](./controller-rest.md) | [日本語](./controller-rest.ja.md)

v0.22.0 adds an authenticated HTTPS REST API directly to the central
Controller and a Controller mode for the Octavia provider driver. OpenStack
Octavia and REST clients can create, update, delete and query VirtualIPs
without Kubernetes or the Operator.

## Architecture

```text
Octavia API ── octavia-arca-driver ──┐
                                     │ HTTPS + mTLS (client certificate)
REST clients ── curl / Controller ───┤
                                     ▼
                         arca-lb-controller-v2
                            │              │
               Storage API  │              │ AgentService (mTLS gRPC)
                            ▼              ▼
                       etcd / SQL       stateless Agents
                                         (VM, BareMetal, Kubernetes)
```

- The REST API is served by `arcalb-controller-v2` alongside the existing
  `ManagementService` and `AgentService` gRPC services.
- REST requests share placement validation, ownership checks, revisioning and
  idempotency with gRPC management and Operator `ImportSnapshot`.
- The Octavia driver uses the REST API in `connection_mode = controller`
  instead of Kubernetes CRD operations. The existing Kubernetes mode remains
  the default (`connection_mode = kubernetes`).

## Authentication and ownership

The REST listener reuses the Controller's gRPC server certificate, key and
client CA (`grpc.certFile`, `grpc.keyFile`, `grpc.clientCAFile`) and requires
mutual TLS for every connection.

The client identity is extracted from the verified certificate in the same
order as the gRPC services: URI SAN, then DNS SAN, then Common Name.

```yaml
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator

rest:
  # Leave empty to disable the REST server.
  listenAddress: ":9444"
  # Optional allowlist of client certificate identities. Empty allows any
  # certificate signed by grpc.clientCAFile.
  allowedIdentities:
    - octavia-driver
    - rest-client
```

The owner of a REST-managed VirtualIP is derived from the authenticated
identity as `rest:<identity>` (for example `rest:octavia-driver`). REST
identities are also subject to `authorization.targetPolicies`: when policies
are configured, an identity may only create/update/delete/list VIPs on its
authorized deployment targets (see [Agent Enrollment, Certificate Rotation,
Revocation and Retirement](./agent-certificates.md)). Clients
cannot choose another owner. Cross-owner updates and deletions are rejected
with `403`, and gRPC management requests with the default `management` owner
cannot modify REST- or Octavia-owned VirtualIPs either. Operator imports keep
their `kubernetes` source ownership and return a conflict instead of
overwriting another owner's resources.

The same placement rules apply to Operator, Octavia and REST requests:

- the `clusterRef` LBCluster must exist;
- the namespace must be in `allowedNamespaces` when configured;
- the VIP address must be in `vipRanges` when configured;
- the VIP address must not conflict with another cluster;
- `spec.clusterRef` is immutable after creation;
- overlapping LBCluster node membership is rejected by the Controller.

## Endpoints

All endpoints are served over HTTPS with mutual TLS.

| Method | Path | Description |
| --- | --- | --- |
| `GET` | `/healthz` | Liveness check |
| `GET` | `/readyz` | Storage readiness check |
| `GET` | `/api/v1/revision` | Current Controller configuration revision |
| `GET` | `/api/v1/vips` | List VirtualIPs (optional `?cluster_ref=NAME`) |
| `POST` | `/api/v1/vips` | Create a VirtualIP (idempotent retry supported) |
| `GET` | `/api/v1/vips/{namespace}/{name}` | Get a VirtualIP |
| `PUT` | `/api/v1/vips/{namespace}/{name}` | Replace a VirtualIP |
| `DELETE` | `/api/v1/vips/{namespace}/{name}` | Delete a VirtualIP (idempotent) |
| `GET` | `/api/v1/vips/{namespace}/{name}/status` | Query aggregated Agent status |

### Request shape

`POST` and `PUT` accept the Kubernetes-compatible VirtualIP shape used by the
Octavia driver. `apiVersion` and `kind` are accepted but optional. Unknown
JSON fields are rejected.

```json
{
  "apiVersion": "arca.io/v1alpha1",
  "kind": "VirtualIP",
  "metadata": {
    "name": "web",
    "namespace": "default",
    "resourceVersion": "12",
    "annotations": {
      "arca.io/octavia-listener-id": "22222222-2222-4222-8222-222222222222"
    }
  },
  "spec": {
    "clusterRef": "vm-edge",
    "address": "10.82.0.102",
    "port": 80,
    "protocol": "TCP",
    "encapType": "GRE4",
    "backends": [
      {"address": "10.80.0.11", "weight": 1},
      {"address": "10.80.0.12", "weight": 1}
    ],
    "healthCheck": {
      "type": "http",
      "intervalSeconds": 2,
      "timeoutSeconds": 1,
      "riseCount": 1,
      "fallCount": 2,
      "http": {"port": 80, "path": "/healthz", "method": "GET", "expectedCodes": [200]}
    }
  }
}
```

- `metadata.annotations` is preserved in the Controller store and returned by
  REST and gRPC list/get calls. It is used by the Octavia driver for listener,
  pool, member and health-monitor mapping.
- On `PUT`, omitting `metadata.annotations` preserves existing annotations;
  supplying a map replaces the stored annotations.
- `metadata.resourceVersion` (or the `If-Match` header) enables optimistic
  concurrency control. A stale value returns `409`.

### Response shape

```json
{
  "apiVersion": "arca.io/v1alpha1",
  "kind": "VirtualIP",
  "metadata": {
    "name": "web",
    "namespace": "default",
    "generation": 7,
    "resourceVersion": "12",
    "annotations": {"arca.io/octavia-listener-id": "..."}
  },
  "owner": "rest:octavia-driver",
  "revision": 12,
  "spec": {"...": "..."},
  "status": {
    "observedGeneration": 7,
    "healthyBackends": 2,
    "totalBackends": 2,
    "ready": true,
    "backends": [{"address": "10.80.0.11", "healthy": true}],
    "agents": [
      {
        "agentUuid": "...",
        "targetRef": "vm-site",
        "nodeName": "lb03",
        "revision": 12,
        "status": "APPLY_STATUS_APPLIED",
        "fresh": true,
        "lastSyncTime": "2026-12-27T04:50:00Z",
        "statusAgeSeconds": 0
      }
    ],
    "conditions": [
      {"type": "Ready", "status": "True", "reason": "Configured", "observedGeneration": 7},
      {"type": "Serving", "status": "True", "reason": "Synced", "observedGeneration": 7},
      {"type": "RouteAdvertised", "status": "True", "reason": "Synced", "observedGeneration": 7},
      {"type": "DataPlaneReady", "status": "True", "reason": "Synced", "observedGeneration": 7}
    ]
  }
}
```

`metadata.generation` is the latest configuration revision that affected this
VirtualIP or its LBCluster. `status.observedGeneration` only reaches that
generation after the cluster Agents have reported the current configuration.
While a change is pending, `status.ready` is `false` and `observedGeneration`
lags `generation`; the Octavia status watcher therefore skips transient
provisioning errors until the Agents converge. Stale Agent reports produce
`Unknown` / `AgentStatusExpired` sync conditions, which the driver maps to a
degraded operating status. Failed applies produce `ApplyFailed`.

### Idempotency and retries

- `POST /api/v1/vips` accepts an optional `Idempotency-Key` header. Replaying
  the same key with the same owner, name, spec and annotations returns `200`
  with the original revision. Reusing a key for different changes returns
  `409`.
- Retrying a create with the same name, owner, spec and annotations is also
  idempotent (`200`). The same name with a different configuration returns
  `409`; a different owner returns `403`.
- `PUT` with a stale `resourceVersion`/`If-Match` returns `409`. Without a
  precondition the Controller retries compare-and-swap conflicts while
  rechecking ownership and placement.
- `DELETE` returns `204` for an existing or already-deleted VIP. Deleting
  another owner's VIP returns `403`.

### Error mapping

| HTTP status | Meaning |
| --- | --- |
| `200` | Successful read/update/idempotent replay |
| `201` | VirtualIP created |
| `204` | VirtualIP deleted (or already absent) |
| `400` | Invalid JSON/spec or placement validation failure |
| `401` | Missing or invalid client certificate |
| `403` | Identity not in `rest.allowedIdentities` or cross-owner mutation |
| `404` | VirtualIP not found |
| `409` | Duplicate configuration, stale revision or idempotency key reuse |
| `413` | Request body exceeds 1 MiB |

## curl example

```bash
curl --cacert /etc/arca-lb/rest/ca.crt \
  --cert /etc/arca-lb/rest/rest-client.crt \
  --key /etc/arca-lb/rest/rest-client.key \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: create-web-1' \
  --data-binary @web-vip.json \
  https://controller.example.test:9444/api/v1/vips

curl --cacert /etc/arca-lb/rest/ca.crt \
  --cert /etc/arca-lb/rest/rest-client.crt \
  --key /etc/arca-lb/rest/rest-client.key \
  https://controller.example.test:9444/api/v1/vips/default/web/status
```

## Octavia driver in Controller mode

Configure the driver to call the Controller REST API instead of Kubernetes:

```ini
[driver_arca]
connection_mode = controller
controller_endpoint = https://controller.example.test:9444
controller_ca_file = /etc/octavia/controller-ca.crt
controller_cert_file = /etc/octavia/octavia-driver.crt
controller_key_file = /etc/octavia/octavia-driver.key
controller_timeout = 10

namespace = default
default_encap_type = GRE4
default_dscp = 10
default_cluster_ref = vm-edge
status_sync_interval = 10
```

The driver's certificate identity (for example `octavia-driver`) must be in
`rest.allowedIdentities` (or any CA-signed certificate is allowed when the
list is empty). Its VirtualIPs are owned by `rest:octavia-driver`. The driver
derives a deterministic VirtualIP name from the Octavia load balancer and
listener IDs, sends a deterministic `Idempotency-Key` on create retries, and
polls the Controller REST status for Octavia operating-status updates.

See [OpenStack Octavia Integration](./octavia.md) for the complete driver
mapping and [Octavia Operations Guide](./octavia-operations.md) for status
troubleshooting.

## Verification

Automated tests cover:

- REST mTLS authentication, allowed identity enforcement, CRUD, status
  queries, annotations, idempotent create/delete retries, idempotency-key
  reuse rejection and stale `resourceVersion` conflicts;
- cross-owner update/delete rejection for REST identities, gRPC management
  and Operator `ImportSnapshot`, plus immutable `clusterRef` and placement
  rejection parity;
- Octavia driver Controller-mode client and status watcher tests.

The Proxmox acceptance test (`test/e2e/proxmox/rest-octavia-tests.sh`) runs
without Kubernetes: it starts the Controller package with external etcd and
two VM Agents, verifies REST CRUD/ownership/retry/status, then exercises the
real Octavia driver against the Controller REST API with VPP/FRR/BGP and GRE4
traffic through both backends, including create retry, member/health-monitor
updates, cross-owner rejection and deletion cleanup. See
[E2E Verification Environment](./e2e-lab.md).
