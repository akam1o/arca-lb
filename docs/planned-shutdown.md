# CLI Diagnostics, Configuration Validation and Planned Shutdowns (v0.26.0)

[English](./planned-shutdown.md) | [日本語](./planned-shutdown.ja.md)

This document describes the v0.26.0 operator tooling for validating
configuration, diagnosing synchronization failures, collecting systemd
diagnostics and planning Controller, Agent, Kubernetes and storage maintenance
without confusing configuration errors with delivery failures.

## Configuration validation before startup

`arcalbctl config validate` uses the same strict Controller and Agent
configuration loaders as the binaries. It checks unknown keys, duplicate YAML
keys, multiple YAML documents, missing required fields and invalid values
without requiring a Controller connection.

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

The command prints JSON with one result per file. Each error includes the
affected field path (for example `storage.type` or `agent.unknownField`) and a
message. Secret values (password, DSN, token, secret, API key) are replaced
with `[REDACTED]` before output, and the command exits nonzero when any file is
invalid. Run it before starting a new binary or after editing configuration to
distinguish configuration errors from synchronization failures.

## Doctor, VIP status and diagnostic collection

`arcalbctl doctor` verifies the local mTLS client certificate and CA bundle,
Controller connectivity, Agent synchronization and VirtualIP convergence:

```bash
CTL="arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt"
$CTL doctor
$CTL vip list --status
```

- `doctor` reports `healthy` and per-check results for `client-certificate`,
  `ca-certificate`, `controller-connectivity`, `agent-sync` and `virtual-ips`.
  Agent checks fail for missing/stale reports, non-`APPLIED` status, revision
  behind/ahead of the Controller revision, and NACK reasons. The command exits
  nonzero when any check fails.
- `vip list --status` keeps the existing `vip list` fields and adds
  `desiredRevision`, `appliedRevision`, `inSync`, `nackReasons` and per-Agent
  applied revision/status/freshness for every VirtualIP. `vip list` without
  `--status` is unchanged.

`scripts/collect-diagnostics.sh` now supports Kubernetes, systemd and mixed
deployments:

```bash
# Kubernetes
scripts/collect-diagnostics.sh --mode kubernetes /tmp/arcalb-k8s.tar.gz

# systemd Controller + Agents (localhost or user@host)
scripts/collect-diagnostics.sh --mode systemd \
  --systemd-host root@controller.example.test \
  --systemd-host ubuntu@lb01.example.test \
  --controller-endpoint controller.example.test:9443 \
  --controller-cert /path/client.crt --controller-key /path/client.key \
  --controller-ca /path/ca.crt \
  --controller-config /path/controller.yaml --agent-config /path/agent.yaml \
  /tmp/arcalb-systemd.tar.gz
```

The systemd bundle collects host/network info, unit states and journal logs for
`arcalb-controller`, `arcalb-controller-b`, `arcalb-agent`, VPP and FRR,
redacted configuration files, Agent `/status` and metrics, Controller metrics,
VPP/FRR state, `config validate`, `doctor` and `vip list --status` output. The
Kubernetes bundle keeps the existing VirtualIP/event/Operator/Agent/metrics
layout.

## Planned shutdown behavior and recovery order

| Planned action | Routes during action | Existing connections | New connections | Recovery / order |
| --- | --- | --- | --- | --- |
| Graceful Controller stop/restart | Agents retain VPP/FRR and keep advertising VIP routes; Agent streams end and reconnect when Controller returns | Unaffected | Unaffected | Stop/restart one Controller replica at a time; wait for `systemctl is-active`, REST `/readyz` and Agent `doctor` healthy; Controller graceful stop now ends Agent streams immediately (measured 0-1 s) |
| Graceful Agent stop/restart (systemd or Kubernetes pod) | VPP/FRR state is retained on the node; routes stay advertised; health checks stop while Agent is down | Unaffected | Unaffected | Restart the Agent, wait for fresh/current report and `doctor` healthy; Kubernetes DaemonSet pod adopts retained VPP state in ~6 s |
| Kubernetes node drain | `kubectl drain --ignore-daemonsets` does not evict the DaemonSet Agent; VPP/FRR and routes stay; Operator pod reschedules | Unaffected | Unaffected | Uncordon after maintenance; verify Agent pod, VIP status and traffic; for maintenance that stops kubelet/VPP/FRR on the node, treat it as a node failure (routes withdrawn, connections on that node reset) |
| OS reboot of an LB node | Node loses VPP/FRR/BGP state; its routes withdraw when services stop; surviving node keeps serving | Connections through the rebooted node reset; connections through the surviving node survive | New connections converge to the surviving node | Boot order: storage → VPP/FRR → Controller → Agent; verify boot ID, services active, Agent fresh/current, VPP VIPs and FRR routes, then ECMP traffic |
| Agent certificate rotation | Install new certificate/key with the same identity and restart Agent; VPP/FRR state and routes stay | Unaffected | Unaffected | Verify same Agent UUID, changed fingerprint, fresh/current report and `doctor` healthy; old certificate rejection follows v0.23 policy |
| Planned storage maintenance (etcd/PostgreSQL/MySQL) | Commits fail while storage is unavailable and are not applied; Agents keep forwarding and advertising with last good configuration | Unaffected | Unaffected | Perform native backup/maintenance/restore, confirm storage ready, verify a new commit advances revision and all Agents report applied/fresh; Controller storage metrics/alerts identify the affected Controllers |
| Restore/Agent restart | Follow [Backup, Restore and Reconciliation](./backup-restore.md); complete `restore reconcile` before restarting Agents ahead of the restored revision | Retained until reconciliation | Retained | Reconcile with `forceSnapshot`, wait for all Agents applied/fresh, then restart Agents and verify no pre-sync advertisements and deleted VIPs stay absent |

### Recommended recovery order

1. Run `arcalbctl config validate` before starting any changed binary; fix
   configuration errors first (field paths are reported).
2. Restore/confirm external storage health; verify Controllers with
   `arcalbctl doctor` and `vip list --status`.
3. Start/restart Agents one node at a time; wait for fresh `APPLIED` reports
   and `inSync=true`.
4. Verify routes and connectivity from the client: existing connections where
   the node stayed up, and new connections through every LB node after ECMP
   convergence.
5. Keep `scripts/collect-diagnostics.sh` output attached to incident records;
   use `doctor` check names to distinguish configuration errors, certificate
   problems, Controller connectivity and Agent NACKs.

## Lab verification (v0.26.0)

### systemd lab (100 VIP representative configuration, etcd)

`test/e2e/proxmox/v026-planned-shutdown-tests.sh` passed with 100 steady VIPs
plus the toggle VIP, two active-active Controllers and two systemd Agents:

| Check | Result | Measured |
| --- | --- | --- |
| `config validate` | PASS | valid files accepted; unknown/missing/invalid fields identified; secrets redacted; nonzero exit on errors |
| `vip list --status` / `doctor` | PASS | 101 VIPs all inSync at desired=applied revision; doctor healthy on both Controllers |
| Graceful Controller A stop/start | PASS | stop 0-1 s; existing/new probe 133/27 requests, 0 failures; VPP/FRR retained; doctor identified lb03 stale; recovery 3-4 s |
| Graceful Agent stop/start (lb03) | PASS | VPP/FRR retained; existing/new probe 111/22 requests, 0 failures; doctor identified stopped lb03; recovery 2 s |
| systemd restart Controller/Agent | PASS | existing/new probe 37/8 requests, 0 failures; recovery 2 s |
| Agent certificate rotation (lb04) | PASS | existing/new probe 36/7 requests, 0 failures; UUID preserved, fingerprint changed; doctor healthy |
| Planned etcd maintenance | PASS | existing/new probe 185/37 requests, 0 failures; commits failed during maintenance; recovery 17 s |
| OS reboot lb04 (traffic pinned to lb03) | PASS | boot detected in 19 s; services active and Agent fresh in 6 s; VPP/FRR restored; existing/new probe 279/56 requests, 0 failures; recovery 26 s |
| systemd diagnostic bundle | PASS | contains units, journal, Agent status/metrics, redacted configs, config validation, doctor and VIP status |

PostgreSQL and MySQL planned maintenance is covered by the v0.25
`v025-recovery-tests.sh` storage-outage scenarios (graceful `docker stop`/start,
35 s hold, existing/new connection failures 0, recovery 4-5 s) and
[Backup, Restore and Reconciliation](./backup-restore.md).

### Kubernetes lab

`test/e2e/proxmox/v026-kubernetes-drain-tests.sh` passed on cluster A
(Operator + DaemonSet Agent, `web-vip-gre4`):

- `kubectl drain arcalb-lb01 --ignore-daemonsets --delete-emptydir-data
  --force` took 14 s; the DaemonSet Agent pod stayed on the node, VPP/FRR VIP
  and route remained, and the existing/new probe recorded 146/30 requests with
  0 failures.
- Graceful Agent pod deletion/replacement recovered in 6 s; VPP/FRR state was
  retained, existing/new probe recorded 68/16 requests with 0 failures.
- The Kubernetes diagnostic bundle contained VirtualIPs, events, Agent logs and
  metrics.

See [E2E Verification Environment](./e2e-lab.md) for commands and
[Observability and Operations](./observability.md) for alert/runbook details.
