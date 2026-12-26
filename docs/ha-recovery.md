# High Availability and Recovery Verification (v0.9.0)

[English](./ha-recovery.md) | [日本語](./ha-recovery.ja.md)

This document records the failure scenarios, automation, measurements, known
limitations, and manual recovery conditions verified for v0.9.0. The
reproducible environment is the Proxmox lab described in
[E2E Verification Environment](./e2e-lab.md); the automated checks live in
`test/e2e/proxmox/failure-tests.sh` and `test/e2e/proxmox/chaos-tests.sh`.

## Test environment

| Item | Value |
| --- | --- |
| Kubernetes | k3s `v1.37.4+k3s1`, 3 VMs (`arcalb-cp`, `arcalb-lb01`, `arcalb-lb02`) |
| Data plane | VPP `25.10-release`, FRR `10.7.1` |
| VIP | GRE4 `10.80.0.102:80`, backends `10.80.0.11` and `10.80.0.12` |
| Client | ECMP route via both LB VPP data IPs (`10.80.0.21`, `10.80.0.22`) |
| Agent defaults | `reconcileInterval: 30s`, `stateVerificationInterval: 30s`, `api_timeout: 5s`, rollout `leaseDuration: 2m` |
| Health check | HTTP `GET /healthz` every 2s, `riseCount: 2`, `fallCount: 2` |
| Disruptive change drain | `retained_vip_tuning_drift_drain` / `rolling_recreate_drain`: 30s |

## Failure scenarios and observed results

Measurements are from the lab run on 2026-12-25/26 and are wall-clock times
observed by `failure-tests.sh` or the manual chaos checks below.

| Scenario | Expected behavior | Observed result | Manual action |
| --- | --- | --- | --- |
| Agent restart (including abrupt pod deletion) | Existing traffic continues; Agent resynchronizes after restart | Existing HTTP keep-alive connection through the VIP survived `kubectl delete pod --grace-period=0 --force`; new Agent adopted the retained VPP VIP and backends and reconciled within ~1-2s | None |
| Operator outage / Kubernetes API disconnection | Traffic continues with last known good configuration; pending changes apply after recovery | Operator outage automated in `chaos-tests.sh` (test 3): scaling Operator to 0 kept VIP traffic working, VIP updates still applied via Agents, and scaling back to 2 restored status aggregation (`observedGeneration` caught up) in ~13-16s. Kubernetes API server outage automated in `chaos-tests.sh` (test 4): stopping `k3s` on the control-plane VM left VIP traffic working through both LB nodes; after restarting, API, Operator, Agents, and a post-recovery VIP change converged in ~11-19s total (Agents applied the change in ~7s). Per-node API disconnection automated in `failure-tests.sh` (test 13): blocking LB1's API traffic kept LB1 serving its cached configuration (2 backends) while LB2 applied a 1-backend change; after unblocking, LB1 reconnected and applied the pending change in ~3s. | None; verify API connectivity and Operator health |
| VPP restart | VIP and backend configuration restored automatically | Agent reconnects on the next reconcile, clears cached VPP state, and triggers full VirtualIP resync. Measured traffic recovery: 11s, 22s, 23s, and 24s across runs. `arcalb-vpp-config.timer` restores the lab host-interface and `lb conf` within ~5s. Existing TCP connections reset because VPP state is lost. | None in production when VPP startup config persists; lab uses the timer |
| FRR restart | Eligible routes are advertised again | Agent safety-net reconcile re-announces the static VIP route and BGP path; measured 21s-59s depending on reconcile phase (58s in the latest run) | None |
| Partial backend failure | New connections go to healthy backends | Removing a backend from the VIP does not recreate the VIP; new connections use only healthy backends. Existing keep-alive connections to the removed backend continued to be forwarded until closed (VPP flow entry retained). | None |
| All backends fail and recover | Routes withdrawn and re-advertised according to policy | Client BGP route withdrawn in ~3-8s after health checks failed; VIP `Serving=False` and `RouteAdvertised=False`; traffic failed. Recovery re-advertised BGP route and traffic within ~4-5s. | None |
| LB node failure | ECMP converges and surviving nodes accept new connections | Stopping FRR+VPP on LB1 withdrew its BGP path immediately; LB2 served traffic immediately after client route convergence. LB1 recovered in ~46-50s (43-49s in recent runs; VPP timer + Agent reconnect + route re-advertise) and ECMP resumed on both nodes. Existing connections on failed LB1 reset. | Upstream BGP/ECMP must converge; no BFD in v0.9.0 |
| Local database corruption | State can be safely restored from Kubernetes | Automated in `test/e2e/proxmox/chaos-tests.sh`: stop LB1 Agent runtime, delete `/var/lib/arca-lb/agent.db`, restart. Agent rebuilt local state from Kubernetes/VPP and traffic/route recovered in ~10-15s. | Remove corrupted DB and restart Agent (automated in lab) |

- **Kubernetes API disconnection**: per-node disconnection (test 13) blocked
  LB1's API traffic in both directions and reset its watch connection. The
  Agent kept the last known configuration in VPP and kept serving; pending
  changes on the API server applied after connectivity returned. A full API
  server outage (chaos test 4) showed the same cached-config behavior, and
  both Agents resumed receiving updates after the control plane returned.

## VIP recreation rules

The reconciler compares the applied VIP identity and forwarding attributes:

- **No VIP recreation** (VPP VIP index unchanged): identical reapply, backend
  addition/removal, backend weight metadata changes, health state changes.
  Backend set updates call `LbAddDelAs` only. Existing connections to a removed
  backend are not flushed and may continue until the flow times out or closes.
- **VIP recreation required**: VIP `address`, `port`, `protocol`, `encapType`,
  or effective L3DSR `dscp` changes. The reconciler withdraws the VIP address
  route, waits the configured drain duration, deletes and re-adds the VIP with
  the new attributes, then re-advertises the route. The rollout Lease
  serializes disruptive changes across LB nodes.
- **Tuning-only drift** (`new_flows_table_length`): with
  `retained_vip_tuning_drift_policy: rolling_recreate` (default), the same
  drain-and-recreate flow is used; `preserve` keeps the retained dataplane
  state.

Measured on the lab: changing the GRE4 VIP port 80 → 8080 withdrew the FRR
route on LB1 after ~30s of serialized drain and completed both-node
recreation/route re-advertisement in ~62s; restoring port 80 completed in
~63s (each node drains ~30s serialized by the rollout Lease). Existing connections during the drain window were still forwarded by the
old VPP state; after recreation, new connections use the new attributes and
callers should plan for connection reset.

## Draining and rolling upgrades

- Drain duration defaults to 30s per disruptive update and is serialized by the
  rollout Lease across nodes. With two LB nodes, a disruptive VIP change can
  take up to ~2 × drain duration plus reconcile time.
- An Agent DaemonSet rolling restart (or abrupt pod deletion) does not touch
  VPP; established connections survive, and the new pod adopts retained VIP
  state. The VPP/VIP state is persisted across Agent restarts by design.
- If an Agent is killed while holding a rollout Lease (for example during a
  disruptive VIP drain), the next disruptive update waits until the Lease
  expires (`rollout.leaseDuration`, default 2m). This was observed during an
  abrupt pod deletion during a drain. Operators can shorten `leaseDuration` or
  delete the stale Lease after confirming the old Agent is gone.

## VPP API timeout and chaos checks

- **VPP API timeout** (`api_timeout`, default 5s): pausing `vpp` with
  `SIGSTOP` caused the Agent reconcile to fail with
  `VPP API timeout after 5s during LbVipDump: context deadline exceeded`.
  The Agent stayed healthy, did not mutate configuration, and resumed normal
  operation immediately after `SIGCONT`. The timeout was observed within 34s
  including the reconcile interval; pending changes retry on the next
  reconcile (bounded by `agent.reconcileInterval`).
- **Process termination**: abrupt Agent pod deletion (`--grace-period=0
  --force`) was tested; existing connections survived and the new Agent
  recovered from retained VPP state.
- **Network partition**: v0.13.0 extends `failure-tests.sh` with a second
  vantage point and node-wide failure cases; see
  [Data-Plane Partitions and Path Exclusion](./data-plane-partitions.md).
  Test 10 blocks LB1 VPP MAC from the client only, then from the peer/monitor
  only, holding each > the 30s reconcile interval: the unaffected path, BGP
  path, and FRR route stayed present (isolated client/monitoring failures
  never withdraw). Test 11 blocks both vantage points while BGP/API stay up:
  forwarding-only failure is not auto-detected (no BFD/local forwarding probe),
  LB2 new connections succeed, manual BGP neighbor shutdown removes only LB1,
  and LB1 re-advertises after recovery and BGP restore. Test 12 pauses VPP on LB1: the Agent
  automatically withdraws only LB1, LB2 serves new connections, and LB1
  re-advertises after VPP recovery.
- **Disk exhaustion**: automated in `test/e2e/proxmox/chaos-tests.sh` using a
  256 KiB tmpfs filled before Agent startup on LB1. The Agent logged `failed to
  open local store` and could not become Ready, while VPP traffic through LB1
  continued. After freeing space the Agent became Ready in ~16-17s (24-25s total).
  A full filesystem during runtime is expected to fail bbolt persistence
  (health state, pending/last-applied config) and be logged; that running-write
  path was not separately measured because bbolt can keep writing within
  preallocated pages. Free disk space and restart the Agent; Kubernetes remains
  the source of truth.
- **Health check flapping**: automated in `failure-tests.sh` (test 9) by
  toggling `/tmp/arcalb-unhealthy` on both backends for 4 cycles over ~43-44s with
  2s probes and `riseCount`/`fallCount` 1. The FRR route transition log showed
  **4 withdrawals and 4 re-advertisements** (plus the initial up state): each
  health state transition produced one route withdrawal/advertisement with no
  extra damping. Tune `intervalSeconds`, `riseCount`, and `fallCount` for the
  desired BGP stability.

## Thresholds and configuration guidance

- `agent.reconcileInterval` (30s default) is the upper bound for detecting a
  broken VPP/FRR connection when no health transition triggers a reconcile.
  Lower values reduce VPP/FRR restart recovery time at the cost of more periodic
  API work.
- `dataplane.vpp.api_timeout` (5s default) prevents a stuck VPP API call from
  blocking a reconciler indefinitely; it is not a reconnection trigger by
  itself.
- `rollout.leaseDuration` (2m default) bounds takeover after an Agent dies while
  holding a disruptive-update lease.
- `retained_vip_tuning_drift_drain` / `rolling_recreate_drain` (30s default)
  control how long new traffic is steered away before a disruptive VIP recreate.
- Health check `intervalSeconds` × `fallCount` (plus reconcile latency) sets the
  all-backends-down route withdrawal time; observed ~3-7s with 2s interval and
  fallCount 2.

## Manual recovery conditions

1. **Stale rollout Lease** after an Agent crash during drain: wait for
   `rollout.leaseDuration` or delete the stale `Lease` object after verifying
   the holder is gone.
2. **Corrupted local DB**: stop the Agent, remove `/var/lib/arca-lb/agent.db`,
   restart; Kubernetes resyncs desired state.
3. **Data-plane-only network partition**: fix the network or remove the affected
   node from upstream ECMP/BGP (manual `vtysh` route withdrawal; see
   [Data-Plane Partitions and Path Exclusion](./data-plane-partitions.md)); no
   automatic BFD-based withdrawal yet.
4. **Disk full on an LB node**: free space and restart the Agent; check Agent
   logs for bbolt persistence errors.
5. **VPP configuration after VPP restart**: production nodes must persist VPP
   interface/`lb conf` configuration in VPP startup or a node service (the lab
   uses `arcalb-vpp-config.timer` every 5s).
