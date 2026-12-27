# Backup, Restore and Reconciliation (v0.23.0)

[English](./backup-restore.md) | [日本語](./backup-restore.ja.md)

The Controller stores all configuration, ownership, Agent registrations,
reports, revision history and session epochs in the external backend (etcd,
MySQL or PostgreSQL). Back up the backend with its native tools and restore it
into a separate environment before pointing a Controller at it.

## What must be preserved

A restore must keep:

- `DeploymentTarget`, `LBCluster` and `VirtualIP` objects including `owner`
  and annotations;
- Agent registrations (immutable UUID, target/cluster/node, mTLS identity,
  certificate fingerprint and revocation state);
- the configuration revision and change history (needed for deltas; if history
  is missing the Controller falls back to full snapshots);
- Agent session epochs and reports so stale sessions cannot roll back state.

Native backend backups preserve all of these because they copy the Controller's
stored keys/rows unchanged.

## Backup commands

### etcd

Use a dedicated arca-lb etcd snapshot:

```bash
docker exec arcalb-etcd etcdctl \
  --endpoints http://127.0.0.1:2379 \
  snapshot save /etcd-data/arcalb-$(date +%Y%m%d-%H%M%S).db
docker cp arcalb-etcd:/etcd-data/arcalb-<timestamp>.db ./arcalb-etcd.db
```

The Controller key prefix is `/arca-lb/controller/v1` by default; the snapshot
contains the whole dedicated etcd, which is acceptable because it is not shared
with Kubernetes.

### MySQL

```bash
docker exec arcalb-mysql mysqldump \
  -uroot -p"$MYSQL_ROOT_PASSWORD" --single-transaction --routines \
  arcalb > arcalb-mysql.sql
```

Restore into a separate database or server:

```bash
docker exec -i arcalb-mysql-restore mysql \
  -uroot -p"$MYSQL_ROOT_PASSWORD" arcalb_restore < arcalb-mysql.sql
```

### PostgreSQL

```bash
docker exec arcalb-postgres pg_dump \
  -U arcalb -Fc arcalb > arcalb-postgres.dump
```

Restore into a separate database/server:

```bash
docker exec -i arcalb-postgres-restore pg_restore \
  -U arcalb -d arcalb_restore --clean --if-exists < arcalb-postgres.dump
```

## Restoring into a separate environment

1. Restore the backend backup into the new etcd cluster, MySQL database or
   PostgreSQL database. Keep the restored backend isolated until reconciliation
   is complete.
2. Configure the new Controller with the restored storage endpoint and the same
   `grpc`/`rest` certificates, `managementIdentities`, `rest.allowedIdentities`
   and `authorization.targetPolicies` as the source environment.
3. **Before starting Agents**, or immediately after they connect, run restore
   reconciliation through the management API:

   ```bash
   arcalbctl --endpoint controller.example.test:9443 \
     --cert /etc/arca-lb/operator/client.crt \
     --key /etc/arca-lb/operator/client.key \
     --ca /etc/arca-lb/operator/ca.crt \
     restore reconcile --min-revision <observed-running-revision>
   ```

   `--min-revision` is optional; use it when the highest running revision is
   known (for example from an Agent `/status` response). The Controller also
   reads restored Agent reports to determine the maximum observed revision.
4. Start/restart Agents and verify their reports converge to the new revision
   and status is fresh.
5. Only then expose the restored Controller to production clients.

## Restore safeguard and reconciliation behavior

### Stale snapshot protection

When an Agent reconnects with `lastAppliedRevision` greater than the restored
Controller revision, the Controller **does not send the older snapshot**.
Instead it records a `Failed` report for that Agent with the message
`restore reconciliation required: running revision X ahead of Controller
revision Y`, sends a retryable `restore_reconciliation_required` error, and
closes the stream. Running Agents keep their current VPP/FRR state and continue
forwarding while the operator reconciles. This prevents an older backup from
silently rolling back a newer running configuration.

### `ReconcileRestore`

`arcalbctl restore reconcile` (RPC `ManagementService.ReconcileRestore`):

1. Validates all restored targets, LBClusters and VirtualIPs against the shared
   placement rules (target existence, LBCluster spec validity, node-overlap
   absence, namespace/VIP-range/address placement). Invalid restored state is
   rejected with `FailedPrecondition` instead of being distributed.
2. Reconciles Agent registrations: non-revoked registrations whose
   target/cluster/node placement is no longer valid are removed. Revoked
   tombstones are retained so retired identities cannot enroll again.
3. Preserves resource ownership (`kubernetes`, `management`, `rest:<identity>`),
   annotations, certificate fingerprints and revocation state. Ownership checks
   remain enforced after restore.
4. Advances the configuration revision to
   `max(restored revision, restored Agent reports, --min-revision) + 1` in one
   atomic commit and records a `forceSnapshot` history marker. The revision
   fence forces every reconnecting Agent to receive a full snapshot at the new
   revision even if the restored revision equals the running revision but the
   configuration differs.
5. Returns previous revision, new revision, maximum observed revision, object
   counts, removed registration count and `forceSnapshot=true`.

`ReconcileRestore` is restricted to management identities; when
`authorization.targetPolicies` is configured, only identities with `"*"` target
access may run global restore reconciliation.

## Recovery time and data loss

The restore procedure intentionally discards changes committed after the backup
was taken. The lost update window is:

```text
(backup revision, max observed running revision]
```

Record before and after recovery:

- backup timestamp and revision;
- highest running revision observed on Agents (`--min-revision` / reports);
- `previousRevision`, `maxObservedRevision`, `newRevision` and
  `agentsRemoved` from `restore reconcile`;
- time from starting the restored Controller to all Agents reporting the new
  revision as `Applied` and fresh;
- any Agent that was retired/revoked or could not reconnect;
- the exact lost changes (revision range and affected targets/clusters/VIPs).

The Proxmox lab (`test/e2e/proxmox/backup-restore-tests.sh`) exercises this
procedure for etcd, MySQL and PostgreSQL with a running Agent whose revision is
ahead of the restored backup, verifies the stale-snapshot safeguard, reconciles,
and records recovery time and the lost update range. Results are summarized in
[E2E Verification Environment](./e2e-lab.md).

## Combining restore with Agent restarts

Restore reconciliation must be completed before restarting Agents that are
running ahead of the restored backup, because a restarted stateless Agent loses
its in-memory `lastAppliedRevision` and would otherwise accept the older
restored snapshot. Follow this order:

1. Restore the backend and start the restored Controller(s) while running
   Agents keep forwarding; confirm their reports show the stale-snapshot block
   (`restore reconciliation required`).
2. Run `arcalbctl restore reconcile`. This advances the revision with a
   `forceSnapshot` fence; wait until every Agent reports the new revision as
   `Applied` and fresh.
3. Only then restart Agents. A restarted Agent with no retained VPP/FRR state
   must not advertise VIPs or routes before its full snapshot is applied; once
   synchronized it must have exactly the restored VIP set and no VIPs deleted
   before the backup or after recovery.
4. Verify deleted VIPs stay absent from VPP/FRR after Agent restart and check
   `arca_controller_agent_nacks_total` / alerts for any Agent that rejected the
   restore revision.

The v0.25 lab (`test/e2e/proxmox/v025-recovery-tests.sh`) exercises this order
for etcd, MySQL and PostgreSQL, including a restarted Agent with cleared
VPP/FRR state while Controllers are down, and verifies that deleted VIPs do not
reappear.

## Notes

- Keep `storage.*` credentials and TLS files available in the restore
  environment; the Controller does not store them.
- If change history was not backed up or was pruned, Agents receive full
  snapshots instead of deltas. This is safe but increases reconnect payloads.
- Do not restore a backup while multiple Controllers are still serving the old
  environment against the same restored backend; isolate the old and new
  environments until cutover is complete.
