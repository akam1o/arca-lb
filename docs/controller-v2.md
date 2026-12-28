# Controller, Storage Interface and Dedicated etcd

[English](./controller-v2.md) | [日本語](./controller-v2.ja.md)

This document describes the v0.16.0 Controller foundation: a common storage
API, a dedicated arca-lb etcd backend, deployment targets and Agent
registrations, CRD import through the Operator, and the mTLS bidirectional
gRPC Agent stream.

The v0.16 Controller is implemented separately from the legacy v1 Controller
(`cmd/arcalb-controller` / `internal/controller/{api,config,grpc,auth}`). The
new binary is `arcalb-controller-v2`; legacy v1 wire behavior remains frozen.

## Architecture

```
Operator / admin ── mTLS ManagementService ──┐
                                             ▼
                              arca-lb-controller-v2
                                 │              │
                    Storage API│              │AgentService (bidirectional gRPC)
                                 ▼              ▼
                    dedicated etcd        Agents (mTLS identity + UUID)
                    /arca-lb/controller/v1
```

- The Controller owns placement validation, revisioned configuration, Agent
  enrollment/authentication, snapshot distribution, ACK/NACK and heartbeat
  state.
- Storage is accessed only through `internal/controller/store.Store`; the
  etcd implementation (`internal/controller/store/etcd`) uses a dedicated
  arca-lb etcd cluster and key prefix. It never accesses Kubernetes' internal
  etcd.
- In v1.0.0, Controller mode with stateless Agents (`agent.source: controller`)
  is recommended for new installations, while Kubernetes Direct CRD watch
  (`agent.source: kubernetes`) remains supported for single-cluster upgrades
  and compatibility. See [Stateless Controller-Stream Agent](./stateless-agent.md).

## Storage API

`internal/controller/store` defines targets, LB clusters, VirtualIPs, Agent
registrations and reports plus an atomic `Commit(ChangeSet)` and revision
watch.

- `GetRevision` / `List*` return errors on backend failures. An empty list is
  returned only for a successful read, so a failed etcd read can never be
  mistaken for intentional deletion of all VIPs.
- `Commit` writes all changes and the next revision in one etcd transaction.
  Identical writes are no-ops and do not advance the revision.
- Configuration changes (targets, LB clusters, VirtualIPs) advance the revision
  and notify watchers. Agent registration and Agent report updates do not
  advance the configuration revision.
- `ImportSnapshot` atomically imports a source-owned snapshot. Resources owned
  by another source are never overwritten or pruned; repeated imports are
  idempotent.
- `Commit` supports compare-and-swap with `ExpectedRevision` and idempotency
  with `IdempotencyKey`. Replaying the same key and changes returns the
  original revision with `Idempotent=true`; reusing a key for different changes
  fails with `ErrConflict`. Invalid batches are rejected before any mutation.
- Every configuration revision records a `ChangeRecord` in history. `ListChanges`
  returns paginated, revision-ordered records; `ChangesSince` walks all pages.
  `PruneChanges` removes old history; a request whose range was pruned returns
  `ErrHistoryLost` so the caller can rebuild from a full snapshot.
- The default etcd prefix is `/arca-lb/controller/v1`, separate from the
  legacy v1 `/arca-lb` layout.

The in-memory backend (`internal/controller/store/memory`) implements the same
API for tests.

## PostgreSQL and MySQL (v0.17.0)

`internal/controller/store/sqlstore` implements the same Store contract on
MySQL and PostgreSQL through database/sql, with dialect-specific embedded
migrations under `internal/controller/store/sqlstore/migrations/`.

- Configuration rows, the revision row, change-history row, idempotency row and
  Agent/status rows are committed in one SQL transaction. A failure or CAS
  conflict rolls back all changes, so failed changes never advance revision or
  reach Agents.
- `SELECT ... FOR UPDATE` on the revision row serializes concurrent writers;
  only one conflicting compare-and-swap write succeeds.
- Schema migrations are recorded in `schema_migrations` and are idempotent.
  Re-running migrations preserves configuration, revision and history. A
  dialect-specific advisory lock serializes migrations when multiple Controller
  replicas start against the same fresh database.
- Watch polls revision-ordered history and emits every revision; if history is
  pruned while a watcher is behind it emits `ErrHistoryLost`, and the Controller
  sends a full snapshot to recover.
- `storage.type` accepts `etcd`, `mysql` or `postgres`; SQL backends support
  either structured connection fields or an explicit `dsn`, password files,
  connection pool settings and `watchPollInterval`.

Shared conformance tests in `internal/controller/store/testsuite` run against
memory, etcd, MySQL and PostgreSQL: idempotent import/ownership, CAS conflict,
atomic failed batch, idempotency replay/key reuse, history pagination and
revision-ordered notifications, history-loss detection/full snapshot fallback,
and idempotent schema migrations. Real backend integration tests use
`-tags=integration` with `ETCD_ENDPOINTS`, `MYSQL_DSN` and `POSTGRES_DSN`.

## DeploymentTarget and AgentRegistration

- `DeploymentTarget` stores `name`, `type` (`Kubernetes`, `BareMetal`, `VM`),
  `region` and `owner`.
- `LBCluster` stores `targetRef`, member `nodes`, `allowedNamespaces`,
  `vipRanges`, `active` and `owner`. In the CRD, `LBCluster.spec.targetRef` is
  optional and immutable; when omitted the Operator maps the cluster to its
  configured default Kubernetes target (`--controller-target-name`, default
  `kubernetes`; `--controller-target-type`, default `kubernetes`;
  `--controller-target-region`, default empty).
- `AgentRegistration` binds an immutable `agentUUID` to `targetRef`,
  `clusterRef`, `nodeName`, the mTLS `authIdentity`, version and capabilities.
- Existing `VirtualIP.spec.clusterRef` values are preserved during import;
  missing values map to `default`. When an installation has legacy default
  VIPs but no explicit `default` LBCluster CRD, the Operator synthesizes the
  implicit `default` cluster from Kubernetes nodes not claimed by other
  clusters.

## Operator CRD import

When the Operator is started with `--controller-endpoint`, it watches
`LBCluster` and `VirtualIP` CRDs and sends a complete, pruned
`ManagementService.ImportSnapshot` request (`source=kubernetes`):

```text
--controller-endpoint=controller.example.test:9443
--controller-cert-file=/etc/arca-lb/operator/client.crt
--controller-key-file=/etc/arca-lb/operator/client.key
--controller-ca-file=/etc/arca-lb/operator/ca.crt
--controller-target-name=kubernetes
--controller-target-type=kubernetes
--controller-target-region=tokyo
```

The Operator uses mTLS and must present an identity listed in
`grpc.managementIdentities`. Import runs on CRD changes and periodically
(default 30 seconds). Reapplying the same CRDs produces no new revision.

## Agent gRPC protocol

The protobuf definition is `api/proto/controller/v1/controller.proto` and the
generated package is `pkg/controllerapi/v1`.

### Enrollment

`AgentService.Enroll` authenticates the client certificate and extracts its
identity (URI SAN preferred, then DNS SAN, then CN). It verifies:

- the target exists;
- the LB cluster exists, belongs to that target, and lists the node;
- an existing UUID registration is bound to the same mTLS identity.

Enrollment returns the immutable Agent UUID and binds it to the certificate
identity. A different certificate presenting the same UUID is rejected with
`PermissionDenied`.

### Bidirectional stream

`AgentService.Stream` is Agent-initiated. The first message is `AgentHello`
with the Agent UUID and last applied revision.

1. The Controller verifies the client certificate identity against the
   registered `authIdentity`, and verifies target/cluster/node membership.
2. It sends an initial full `ConfigSnapshot` containing only the Agent's
   cluster policy and VirtualIPs whose `clusterRef` matches the registration.
3. Committed configuration changes trigger a new full snapshot for that
   cluster. A failed snapshot read sends a retryable `ControllerError` and does
   not send an empty snapshot; an intentional deletion of all VIPs does send an
   empty snapshot.
4. The Agent sends `ApplyResult` with the revision and `APPLIED` or `FAILED`
   plus an error reason. The Controller records the revision-specific result
   and returns `ApplyAck`; unknown/unsent revisions are rejected.
5. The Agent sends `AgentHeartbeat` with its applied revision. The Controller
   returns `HeartbeatAck` with the current revision and whether resync is
   required.
6. Agent reports are stored per UUID; a stream can only update its own report.
   Agent certificates cannot call `ManagementService`, and each stream only
   receives its own cluster's configuration.

## Configuration

See `deploy/config/controller-v2.yaml`. Required settings:

| Setting | Description |
| --- | --- |
| `grpc.listenAddress` | gRPC listen address (default `:9443`) |
| `grpc.certFile` / `grpc.keyFile` | Controller server certificate/key |
| `grpc.clientCAFile` | CA verifying Agent and Operator client certificates |
| `grpc.managementIdentities` | mTLS identities allowed to call `ManagementService` |
| `rest.listenAddress` | HTTPS REST listen address; empty disables REST (example `:9444`) |
| `rest.allowedIdentities` | Optional allowlist of client certificate identities for REST |
| `authorization.targetPolicies` | Optional identity-to-deployment-target authorization allowlists |
| `metrics.listenAddress` | Optional Prometheus metrics listen address; empty disables metrics (example `127.0.0.1:9100`) |
| `metrics.path` | Metrics HTTP path (default `/metrics`, must start with `/`) |
| `storage.type` | `etcd`, `mysql` or `postgres` |
| `storage.etcd.endpoints` | Dedicated arca-lb etcd endpoints |
| `storage.etcd.keyPrefix` | Default `/arca-lb/controller/v1` |
| `storage.etcd.tls` / certificate files | etcd client TLS |
| `storage.mysql.*` / `storage.postgres.*` | SQL connection fields or `dsn`, password file, TLS/SSL settings, pool and `watchPollInterval` |

The optional metrics listener exposes process/Go metrics, storage commit
duration/errors and availability, delivery latency, per-Agent NACKs, last sync
and heartbeat timestamps, and accepted Agent apply results (applied or NACK). Bind
it to loopback or a management address and scrape it only over a protected
path. See [Observability and Operations](./observability.md) for the metric
names and the [v0.24 Controller regression results](./performance.md#v0240-controller-regression)
for measured storage write and distribution latency.

Run:

```bash
./bin/arcalb-controller-v2 --config deploy/config/controller-v2.yaml
```

## Verification

Automated tests cover:

- storage idempotent import, ownership preservation, revisioned watch, failed
  read vs intentional empty VIP set;
- real etcd integration (`-tags=integration`, `ETCD_ENDPOINTS`) including
  restart persistence and Controller restart rebuilding the same placement;
- enrollment, initial full snapshot, revision-specific ACK/NACK, heartbeat and
  resync indication;
- rejection of node impersonation, cross-cluster ManagementService access and
  status writes for another Agent;
- Operator import mapping missing `targetRef` to the configured Kubernetes
  target while preserving `clusterRef`, ownership and active state, including
  synthesizing the implicit `default` cluster for legacy VIPs.

Run the real backend integration tests against dedicated etcd, MySQL and
PostgreSQL endpoints:

```bash
docker run -d --rm --name arcalb-etcd-test -p 23790:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd \
  --name test --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
ETCD_ENDPOINTS=http://127.0.0.1:23790 \
MYSQL_DSN='root:root@tcp(127.0.0.1:13306)/arcalb_test?parseTime=true' \
POSTGRES_DSN='postgres://arcalb:arcalb@127.0.0.1:15432/arcalb_test?sslmode=disable' \
  go test -tags=integration -count=1 \
  ./internal/controller/store/etcd/... ./internal/controller/store/mysql/... \
  ./internal/controller/store/postgres/... ./internal/controller/v2/server/...
```

The same shared suite (`internal/controller/store/testsuite`) runs against all
three real backends; it verifies only one conflicting CAS write succeeds,
failed batches never apply, history pagination/ordering, history-loss fallback,
and schema-migration idempotency. MySQL/PostgreSQL reopen tests also verify
configuration and history persist across reconnects.

## Limitations

- v0.18 adds a stateless Controller-stream Agent source (`agent.source: controller`);
  the CRD watch source remains available for incremental node migration. See
  [Stateless Controller-Stream Agent](./stateless-agent.md).
- v0.19 adds active-active Controllers, session epochs and delta synchronization; see [Controller Availability and Delta Synchronization](./controller-availability.md).
- v0.20 adds direct management RPCs (`UpsertLBCluster`, `DeleteLBCluster`, `ListLBClusters`, `UpsertVirtualIP`, `DeleteVirtualIP`, `ListVirtualIPs`), the `arcalbctl` client and systemd packages; see [Bare Metal and VM Deployments](./bare-metal-vm.md).
- v0.21 adds management of multiple independent Kubernetes clusters, Agent-only Helm installs, status freshness and deletion reconciliation; see [Management Across Kubernetes Clusters](./multi-k8s.md).
- v0.22 adds the authenticated Controller REST API (`rest.listenAddress`) and direct Octavia Controller mode without Kubernetes; see [Authenticated Controller REST API and Direct Octavia Integration](./controller-rest.md).
- v0.23 adds target-level authorization, Agent certificate rotation/revocation and retirement, restore reconciliation with stale-snapshot protection, and version/CRD compatibility policy; see [Compatibility, Version Skew and Upgrade Policy](./compatibility.md), [Backup, Restore and Reconciliation](./backup-restore.md) and [Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md).
- v0.24 adds optional Controller Prometheus metrics and the automated 10-minute Controller regression test across etcd, PostgreSQL and MySQL; see [Performance and Scalability Verification](./performance.md) and [E2E Verification Environment](./e2e-lab.md).
- Dedicated etcd backup/restore and certificate rotation procedures are
  expanded in v0.23.
