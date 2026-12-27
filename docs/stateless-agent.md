# Stateless Controller-Stream Agent (v0.18.0)

[English](./stateless-agent.md) | [日本語](./stateless-agent.ja.md)

v0.18.0 adds the stateless Agent source for incremental migration from the
Kubernetes CRD watch path to the v0.16/v0.17 Controller.

## Configuration source per node

`agent.source` selects exactly one configuration source per Agent process:

- `kubernetes` (default): existing CRD watcher, VirtualIP status updater,
  capability Lease and local bbolt store.
- `controller`: stateless mTLS gRPC stream to `arcalb-controller-v2`. This mode
  opens no Kubernetes API client, writes no CRDs/status/Leases, and opens no
  local database. Only the last good configuration is kept in memory.

```yaml
agent:
  id: lb01
  source: controller
controller:
  endpoint: controller.example.test:9443
  certFile: /etc/arca-lb/agent/client.crt
  keyFile: /etc/arca-lb/agent/client.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: kubernetes
  clusterRef: default
  nodeName: lb01
  version: "0.18.0"
  heartbeatInterval: 10s
  reconnectMin: 1s
  reconnectMax: 30s
```

The Agent certificate identity (URI SAN preferred, then DNS SAN, then CN) is
bound to the immutable Agent UUID. `controller.agentUUID` is optional; when
empty, enrollment is idempotent by certificate identity and placement, and the
Controller reuses the existing UUID. Identically named nodes on different
targets get separate UUIDs, snapshots and status reports. `controller.clusterRef`
may be left empty to resolve the unique `LBCluster` on `controller.targetRef`
that contains `controller.nodeName`; this is used by Agent-only Helm installs
across Kubernetes clusters. See [Management Across Kubernetes Clusters](./multi-k8s.md).

`GET /status` exposes `connected`, `status_fresh`, `last_sync_time`,
`last_controller_contact_time` and `applied_revision`; `statusFreshness` in the
Agent configuration (default `30s`) controls freshness while `/readyz` stays
ready so forwarding continues during a management outage.

## Snapshot application, ACK/NACK and rollback

1. At startup the Agent always requests a full snapshot (hello revision 0).
2. The snapshot is validated before any mutation.
3. Desired VIPs are applied to VPP/FRR; health-checked VIPs start with no
   advertised route until their probes report healthy backends.
4. If any VIP apply/remove or route operation fails, the Agent restores the
   previous good configuration from memory (data plane, routes and health
   checks) and sends `ApplyResult{FAILED, error}` (NACK).
5. On success it sends `ApplyResult{APPLIED}` for the snapshot revision (ACK).
6. Heartbeats carry the last applied revision; a Controller `resync_required`
   response causes reconnection and a new full snapshot.

## Outage and reboot behavior

- If the Agent restarts while Controllers are unreachable, it does not open a
  database and does not delete retained VPP/FRR state. It retries with
  exponential backoff and waits for a full snapshot before changing state.
- After a node reboot loses local dataplane configuration, no new route is
  advertised before full synchronization; health-checked VIPs wait for probe
  success before route announcement.
- The CRD source remains available for nodes not yet migrated. Migrate one node
  at a time by switching its Agent configuration and restarting it. During
  migration, the Operator LBCluster controller accepts either a capability
  Lease (CRD source) or a Controller AgentRegistration with capability
  `controller-source` (Controller source), preventing unintended LBCluster
  deactivation.

## Verification

- Stateless applier tests: partial snapshot failure rolls back to previous good
  configuration, health-gated route announcement/withdrawal, empty snapshot
  removal, invalid snapshot rejection without state changes.
- Controller + stateless client mTLS test: enrollment, full snapshot apply,
  ACK/report, revision 2 delivery, capability negotiation and clean shutdown.
- Startup with unreachable Controller: no dataplane/router mutation, retained
  state preserved.
- Same node name on different targets: isolated snapshots, UUIDs and reports;
  cross-target UUID impersonation rejected.
- Operator LBCluster test: Controller-registered capability prevents
  deactivation during migration and does not accept an Agent from another
  target.

## Limitations

- CRD-source Agents still use the local bbolt store for compatibility; the
  Controller source is stateless.
- Delta synchronization and active-active Controller behavior are covered in
  [Controller Availability and Delta Synchronization](./controller-availability.md).
- Bare-metal/VM packaging and systemd deployment are covered in [Bare Metal and VM Deployments](./bare-metal-vm.md).
