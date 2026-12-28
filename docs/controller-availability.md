# Controller Availability and Delta Synchronization

[English](./controller-availability.md) | [日本語](./controller-availability.ja.md)

v0.19.0 makes the Controller safe to run active-active across replicas and adds
revision-based delta synchronization between Controller and stateless Agents.

## Active-active Controllers

Multiple `arcalb-controller-v2` replicas share one storage backend (etcd, MySQL
or PostgreSQL). Configuration and revision state live in storage, not in a
Controller process, so any replica can serve ManagementService and AgentService
requests.

- Committed changes are visible to every replica through the shared store watch
  (native etcd revision watch or SQL revision-history polling).
- Each Agent stream is served by one replica; only that stream receives each
  revision, avoiding duplicate delivery from another replica.
- Every Agent stream allocates a monotonic session epoch in shared storage
  (`NextAgentSession`). Reports carry their session epoch and revision, and
  `RecordAgentReport` atomically rejects stale sessions or lower revisions.
  An old stream from a previous Controller or reconnected session therefore
  cannot roll back the latest applied state.
- Same-named nodes on different targets remain isolated by immutable Agent UUID,
  target/cluster membership and per-UUID reports.

## Delta synchronization and full fallback

`ConfigDelta` carries `base_revision`, `revision`, VIP upserts and VIP delete
references. The Controller sends a delta when the Agent's base revision matches
retained change history:

1. On reconnect, `AgentHello.last_applied_revision` is the base revision.
2. On live changes, the last revision sent on the stream is the base revision.
3. History is read in revision order from the shared store. Only changes for
   the Agent's cluster are included.
4. A full `ConfigSnapshot` is sent instead when:
   - the base revision is 0 (process startup), ahead of current or otherwise
     mismatched;
   - requested history is missing/pruned (`ErrHistoryLost`);
   - target or LBCluster policy changed;
   - a delete history entry lacks cluster ownership;
   - reading history fails (the Agent receives a retryable error, never an
     empty snapshot).
5. The stateless Agent applies deltas to its last good in-memory configuration
   with the same ACK/NACK and rollback behavior as full snapshots.

Agent reconnect uses exponential backoff with jitter (`reconnectMin` to
`reconnectMax`).

## Failure behavior

| Failure | Behavior |
| --- | --- |
| Single Controller outage | Agents on the failed replica reconnect to another replica or after restart using their last applied revision; running Agents keep forwarding with the last good configuration |
| Total Controller outage | No new configuration is delivered; Agents keep VPP/FRR state and routes advertised; local health-check failure still withdraws routes locally; full/delta sync resumes automatically on recovery |
| Storage outage | Commits fail and are not committed; Agents receive no failed change and continue forwarding; heartbeats/reports continue where possible; after storage recovery commits resume and Agents converge |
| Kubernetes API disconnection | Controller-source Agents do not use the Kubernetes API at all; CRD-source behavior is unchanged |
| WAN partition at one site | Isolated Agents keep routes for existing healthy backends and withdraw locally on total backend failure; other sites continue receiving updates; reconnection reconciles against current revisions |

## Verification

Tests cover:

- two active-active Controllers sharing storage: commit on replica B is
  delivered once as a delta to an Agent stream on replica A;
- stale session/revision reports rejected across replicas, leaving the newer
  applied report unchanged;
- reconnect deltas from a matching base revision, including changes accumulated
  while disconnected, and full-snapshot fallback for pruned history, ahead base
  revisions and cluster policy changes;
- stateless Agent outage test: state preserved during Controller downtime,
  reconnect on the same endpoint, delta convergence after restart (observed
  under 1s with test backoff 10-30ms);
- storage outage test: failed commit is not delivered, heartbeat sees unchanged
  revision, recovery commit converges via delta and report updates;
- existing same-node-name/different-target isolation and cross-cluster rejection
  tests continue to pass;
- shared store conformance tests across memory, etcd, MySQL and PostgreSQL
  include monotonic session epochs and stale-report rejection.

## Limitations

- Delta history is retained in storage until pruned; for backup, restore, and
  reconciliation procedures see [Backup, Restore and Reconciliation](./backup-restore.md).
- Active-active Controllers rely on the shared storage backend for serialization;
  split-brain storage is out of scope.
