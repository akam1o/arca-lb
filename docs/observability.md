# Observability and Operations (v0.10.0)

[English](./observability.md) | [日本語](./observability.ja.md)

This document describes the v0.10.0 observability surface: Agent Prometheus
metrics, VirtualIP conditions and Kubernetes Events, alert rules, the Grafana
dashboard, recovery runbooks, and diagnostic collection. The alert thresholds
and recovery steps are designed for the failure modes verified in
[High Availability and Recovery Verification](./ha-recovery.md).

## Agent metrics

The Agent exposes Prometheus metrics on `metrics.address` + `metrics.path`
(default `127.0.0.1:9090/metrics`). Metrics are disabled unless
`metrics.enabled: true`. The bundled manifest keeps the listener on loopback;
use an authenticated proxy or a NetworkPolicy-restricted scrape path before
exposing it. OTLP tracing remains separate under `telemetry`.

### Metric reference

| Metric | Labels | Type | Meaning |
| --- | --- | --- | --- |
| `arca_lb_backend_up` | `vip`, `backend` | gauge | Backend health state on this Agent (`1` up, `0` down/unknown). |
| `arca_lb_vip_healthy_backends` | `vip` | gauge | Healthy backends for the VirtualIP on this Agent. |
| `arca_lb_vip_total_backends` | `vip` | gauge | Configured backends for the VirtualIP. |
| `arca_lb_vip_serving` | `vip` | gauge | `1` when at least one backend is healthy and the VIP is served locally. |
| `arca_lb_vip_route_advertised` | `vip` | gauge | `1` when the VIP address route is currently advertised by this Agent. |
| `arca_lb_vip_desired_generation` | `vip` | gauge | Latest VirtualIP generation received from Kubernetes. |
| `arca_lb_vip_applied_generation` | `vip` | gauge | Generation last applied to the data plane. |
| `arca_lb_vip_config_mismatch` | `vip` | gauge | `1` when desired and applied generations differ. |
| `arca_lb_config_propagation_seconds` | `vip` | histogram | Time from receiving a VirtualIP generation to applying it to the data plane. |
| `arca_lb_reconcile_total` | `vip` | counter | Completed reconcile cycles. |
| `arca_lb_reconcile_duration_seconds` | `vip` | histogram | Reconcile cycle duration. |
| `arca_lb_failures_total` | `vip`, `component` | counter | Reconcile failures by component (`dataplane`, `route`, `store`). |
| `arca_lb_vip_packets_total` | `vip`, `address`, `port`, `protocol`, `kind` | counter | VPP LB packets by counter kind (`existing_session`, `first_session`, `untracked`, `no_server`). |
| `arca_lb_vip_backend_flows` | `vip`, `backend` | gauge | Current VPP LB flow count per backend. |
| `arca_lb_vpp_interface_drops_total` | `interface` | counter | VPP interface packet drops. |
| `arca_lb_vpp_interface_rx_packets_total` | `interface` | counter | VPP interface received packets. |
| `arca_lb_vpp_interface_tx_packets_total` | `interface` | counter | VPP interface transmitted packets. |
| `arca_lb_vpp_reconnects_total` | — | counter | VPP reconnections performed by the Agent. |
| `arca_lb_vpp_errors_total` | `operation` | counter | VPP/API errors by operation. |
| `arca_lb_vpp_stats_poll_failures_total` | `source` | counter | Failed VPP CLI stats polls (`lb_vips`, `interfaces`). |
| `arca_healthcheck_probes_total` | `vip`, `backend`, `success` | counter | Health check probes (OTel instrument). |
| `arca_healthcheck_probe_duration_seconds` | `vip`, `backend`, `success` | histogram | Health check probe latency (OTel instrument). |
| `arca_healthcheck_probe_jobs_dropped_total` | `vip` | counter | Probe jobs dropped before queueing. |
| `arca_healthcheck_probe_results_dropped_total` | `vip` | counter | Probe results dropped before queueing. |
| `arca_lb_controller_connected` | — | gauge | `1` when the Controller-source Agent has an active stream. |
| `arca_lb_controller_status_fresh` | — | gauge | `1` when the last Controller contact is within `statusFreshness`. |
| `arca_lb_controller_last_sync_timestamp_seconds` | — | gauge | Unix timestamp of the last successful Controller synchronization. |
| `arca_lb_controller_last_contact_timestamp_seconds` | — | gauge | Unix timestamp of the last Controller contact. |
| `arca_lb_controller_applied_revision` | — | gauge | Last revision applied from the Controller. |

Per-VIP traffic and interface counters are collected by polling the VPP CLI
socket (`metrics.vppCliSocket`, default `/run/vpp/cli.sock`) every
`metrics.vppStatsInterval` (default `10s`). If the socket is unavailable, the
Agent keeps running and only skips these VPP CLI-derived metrics. The poller
tracks counter deltas and handles VPP counter resets after a VPP restart.

### Cardinality control

- Per-VIP series are labelled by `vip` (namespace/name) only; there is no node
  or cluster label on Agent metrics. The Agent's Prometheus `instance` label
  identifies the node.
- Backend series scale as `VIPs × backends` (`arca_lb_backend_up`,
  `arca_lb_vip_backend_flows`, health check probe metrics). Keep backend
  counts within the CRD limit (512 per VIP) and expect roughly one series per
  backend per metric.
- Traffic series scale as `VIPs × counter kinds` (4 kinds) and include
  `address`, `port`, and `protocol` for correlation. Stale series are removed
  when a VirtualIP is deleted or a backend disappears.
- Avoid adding arbitrary user labels or per-request labels to Agent metrics.
  VPP CLI-derived metrics are intentionally limited to the four fixed LB
  counter kinds and interface names.

## Controller metrics (v0.24.0)

The v2 Controller exposes an optional Prometheus endpoint configured by
`metrics.listenAddress` and `metrics.path` (default `/metrics`). It is
disabled by default; bind it to loopback or a management address. Each
Controller process has its own registry, so scrape both active-active replicas
separately.

| Metric | Labels | Type | Meaning |
| --- | --- | --- | --- |
| `arca_controller_storage_commit_duration_seconds` | — | histogram | Duration of `Store.Commit` calls (configuration write latency). |
| `arca_controller_storage_commit_errors_total` | — | counter | Failed `Store.Commit` calls. |
| `arca_controller_storage_up` | — | gauge | `1` when the last shared storage operation succeeded, `0` when it failed. |
| `arca_controller_storage_errors_total` | `operation` | counter | Failed shared storage operations (`get_revision`, `record_report`, `get_agent`, `watch`). |
| `arca_controller_apply_results_total` | `status` | counter | Accepted Agent apply results (`applied` or `failed`/NACK). |
| `arca_controller_delivery_latency_seconds` | `result` | histogram | Time from Controller sending a revision to an Agent apply result. |
| `arca_controller_agent_last_sync_timestamp_seconds` | `agent_uuid`, `node_name`, `target_ref`, `cluster_ref` | gauge | Unix timestamp of the last successful Agent synchronization. |
| `arca_controller_agent_last_heartbeat_timestamp_seconds` | `agent_uuid`, `node_name`, `target_ref`, `cluster_ref` | gauge | Unix timestamp of the last accepted Agent heartbeat/report. |
| `arca_controller_agent_last_delivery_latency_seconds` | `agent_uuid`, `node_name`, `target_ref`, `cluster_ref` | gauge | Latest send-to-apply-result latency for the Agent. |
| `arca_controller_agent_applied_revision` | `agent_uuid`, `node_name`, `target_ref`, `cluster_ref` | gauge | Last revision reported by the Agent. |
| `arca_controller_agent_nacks_total` | `agent_uuid`, `node_name`, `target_ref`, `cluster_ref` | counter | Failed/NACK apply results per Agent. |
| `arca_controller_revision` | — | gauge | Current configuration revision observed by this Controller. |
| `process_cpu_seconds_total`, `process_resident_memory_bytes`, `process_open_fds`, `go_goroutines` | — | process/Go | Standard process and Go runtime metrics. |

Use the commit histogram delta and `apply_results_total` delta together with
each Agent's ACK latency to distinguish storage write latency, Controller
distribution latency and data-plane convergence. The v0.24 lab regression
uses these metrics to record storage commit p95 and NACK counts per backend;
see [Performance and Scalability Verification](./performance.md#v0240-controller-regression).

## VirtualIP conditions and Kubernetes Events

The Operator aggregates Agent observations into the VirtualIP status. In
addition to `Ready`, `HealthCheckReady`, `Serving`, `RouteAdvertised`, and
`DataPlaneReady`, v0.10.0 adds:

| Condition | Meaning |
| --- | --- |
| `ConfigInSync` | `True` when all retained Agent observations are fresh for the current generation; `False` when some observations are stale; `Unknown` when no fresh Agent has reported. |

Agents emit Kubernetes Events when aggregated VirtualIP conditions change
status, reason, or message, and the Operator emits events for `Ready`/spec
validation changes. Event reasons are `<ConditionType>Changed` (for example
`ServingChanged`, `RouteAdvertisedChanged`, `ConfigInSyncChanged`). `Warning`
events indicate `False`/`Unknown` states and `Normal` events indicate recovery
to `True`. Event delivery is asynchronous; allow a few seconds for Events to
appear. Inspect them with:

```bash
kubectl get virtualips -A
kubectl describe virtualip <name> -n <namespace>
kubectl get events -A --field-selector involvedObject.kind=VirtualIP \
  --sort-by=.lastTimestamp
```

Typical diagnosis path:

1. `Ready=False` (`InvalidSpec`, `NoBackends`): fix the VirtualIP spec.
2. `HealthCheckReady=False`: fix the health check configuration.
3. `DataPlaneReady=False` or `Serving=False`: check backend health, Agent logs,
   and VPP connectivity.
4. `RouteAdvertised=False`: check FRR/vtysh and BGP session state.
5. `ConfigInSync` not `True` or stale Agent observations: check the Agent Pod
   on the affected node and Kubernetes API connectivity.

## Alert rules and runbooks

Apply the PrometheusRule (Prometheus Operator CRD):

```bash
kubectl apply -f deploy/observability/prometheus-rules.yaml
```

Import `deploy/observability/grafana-dashboard.json` into Grafana and select
the Prometheus datasource. The dashboard includes serving/route state, backend
health, health check latency, propagation/reconcile latency, desired vs applied
generation, failures, per-VIP packets, VPP drops, reconnects, and backend
flows.

The rules assume the scrape job name matches `.*arca-lb-agent.*` for
`ArcaLBAgentDown`; adjust the regex to match your Prometheus scrape
configuration.

### ArcaLBVirtualIPNotServing

- **Signal**: `arca_lb_vip_serving == 0` for 1m.
- **Likely causes**: all backends unhealthy, health check misconfiguration,
  data plane apply failure, or an Agent that cannot reach VPP.
- **Recovery**:
  1. `kubectl describe vip <name>` and check `Serving`, `DataPlaneReady`,
     `HealthCheckReady`, and Events.
  2. Check backend health: `curl`/probe the backend from the Agent node and
     inspect `arca_lb_backend_up`.
  3. Check Agent logs for `failed to apply VIP to data plane` and VPP API
     timeout/reconnect messages.
  4. Verify VPP: `vppctl show lb vips verbose` and `systemctl status vpp`.
  5. If VPP restarted, wait for the Agent reconnect/resync or restart the Agent
     Pod; see [High Availability and Recovery Verification](./ha-recovery.md).

### ArcaLBVirtualIPRouteNotAdvertised

- **Signal**: `arca_lb_vip_route_advertised == 0 and arca_lb_vip_serving == 1`
  for 1m (metric name: `arca_lb_vip_route_advertised`).
- **Likely causes**: FRR down, `vtysh` failure, BGP session down, or route
  reconciliation error.
- **Recovery**:
  1. Check `RouteAdvertised` condition and `RouteAdvertisedChanged` Events.
  2. On the node run `systemctl status frr` and
     `vtysh -c "show ip route" | grep <vip>`.
  3. Check `vtysh -c "show bgp summary"` and the BGP neighbor state.
  4. Inspect Agent logs for `failed to reconcile VIP address route`.
  5. Restart FRR if needed; the Agent safety-net reconcile re-announces the
     route.

### ArcaLBConfigMismatch

- **Signal**: `arca_lb_vip_config_mismatch == 1` for 2m.
- **Likely causes**: reconcile failure, VPP API timeout, rollout Lease held by
  a dead Agent during a disruptive drain, or a stuck Agent watch.
- **Recovery**:
  1. Compare `arca_lb_vip_desired_generation` and
     `arca_lb_vip_applied_generation`.
  2. Check `DataPlaneReady` condition and Agent logs for apply/store/route
     errors.
  3. Check rollout Lease expiry (`kubectl get lease -n arca-lb-system`); delete
     a stale Lease only after confirming the old Agent is gone.
  4. Check Agent connectivity to the Kubernetes API and VPP; see
     [High Availability and Recovery Verification](./ha-recovery.md).

### ArcaLBConfigPropagationSlow

- **Signal**: p95 `arca_lb_config_propagation_seconds` > 30s for 5m.
- **Likely causes**: disruptive VIP change draining (default 30s per node),
  rollout Lease serialization, VPP API timeout, or frequent reconciles.
- **Recovery**:
  1. Check whether the change is a disruptive VIP attribute/tuning change
     (expected ~30s drain per node).
  2. Check `Rollout` Lease holder and VPP API timeouts in Agent logs.
  3. Review `arca_lb_reconcile_duration_seconds` and CPU/memory pressure on
     the Agent Pod.
  4. Reduce `retained_vip_tuning_drift_drain` only after confirming it is safe
     for established connections.

### ArcaLBReconcileFailures

- **Signal**: `increase(arca_lb_failures_total[5m]) > 0`.
- **Likely causes**: data plane apply failure, route reconciliation failure, or
  local store persistence failure (for example disk exhaustion).
- **Recovery**:
  1. Use the `component` label (`dataplane`, `route`, `store`) and check Agent
     logs for the matching error.
  2. `store`: check disk space on the Agent state volume and restart the Agent
     after freeing space.
  3. `dataplane`: check VPP status and API socket/timeout.
  4. `route`: check FRR/vtysh and BGP connectivity.

### ArcaLBBackendUnhealthy

- **Signal**: `arca_lb_backend_up == 0` for 2m.
- **Likely causes**: backend process/port down, network partition, or health
  check path/expected status mismatch.
- **Recovery**:
  1. Probe the backend from the Agent node using the configured health check.
  2. Check `HealthCheckReady` and backend status in `kubectl describe vip`.
  3. Verify backend firewalls/routing and the health check port/path.
  4. If the backend is intentionally draining, remove it from the VIP spec.

### ArcaLBHealthCheckFailures

- **Signal**: more than 10 failed probes in 5m for a VIP/backend.
- **Likely causes**: backend slow/timeout, probe timeout too low, or network
  loss.
- **Recovery**:
  1. Check `arca_healthcheck_probe_duration_seconds` p95 and probe timeout
     (`healthCheck.timeoutSeconds`).
  2. Check backend latency and network path from the Agent node.
  3. Tune `intervalSeconds`/`timeoutSeconds` only after measuring backend
     response time.

### ArcaLBVPPReconnects

- **Signal**: `increase(arca_lb_vpp_reconnects_total[10m]) > 0`.
- **Likely causes**: VPP restart/crash or API socket disruption.
- **Recovery**:
  1. Check `systemctl status vpp` and VPP logs on the node.
  2. Verify the host interface and `lb conf` are restored (the lab uses a
     systemd timer; production should persist VPP startup configuration).
  3. Confirm `arca_lb_vip_config_mismatch` returns to 0 after resync.

### ArcaLBVPPInterfaceDrops

- **Signal**: more than 100 interface drops in 5m.
- **Likely causes**: interface down/misconfigured, GRE/encap issue, or packet
  burst exceeding buffers.
- **Recovery**:
  1. `vppctl show interface <iface>` and `vppctl show errors`.
  2. Verify interface state, MTU, GRE tunnels, and VPP host-interface config.
  3. Check `no server configured` / `untracked packet` LB counters for
     unhealthy or missing backends.

### ArcaLBVPPStatsPollFailures

- **Signal**: more than 3 failed polls in 15m.
- **Likely causes**: VPP CLI socket missing/unresponsive or VPP restarting.
- **Recovery**:
  1. Verify `metrics.vppCliSocket` exists and VPP is running.
  2. Check Agent logs for `failed to poll VPP LB VIP counters` or
     `failed to poll VPP interface counters`.
  3. This only affects CLI-derived traffic/interface metrics; traffic serving
     and alerting on other metrics continue.

### ArcaLBAgentDown

- **Signal**: Prometheus target `up == 0` for a job matching `.*arca-lb-agent.*`.
- **Likely causes**: Agent Pod crash/eviction, node failure, metrics listener
  down, or scrape path/RBAC issue.
- **Recovery**:
  1. `kubectl get pods -n arca-lb-system -o wide` and check the Agent Pod on
     the node.
  2. Check Agent logs and the `/readyz` endpoint on `127.0.0.1:9090`.
  3. Verify scrape connectivity/authentication to the loopback metrics
     listener (proxy/NetworkPolicy).
  4. Check node health and kubelet/k3s-agent status.

### ArcaLBControllerStorageDown

- **Signal**: `arca_controller_storage_up == 0` for 30s.
- **Likely causes**: etcd/MySQL/PostgreSQL outage, network path from the
  Controller to storage, authentication/TLS failure, or storage disk full.
- **Recovery**:
  1. Identify the Controller `instance` and `operation` in
     `arca_controller_storage_errors_total`; check Controller logs for storage
     errors.
  2. Check the backend health with native tools (`etcdctl endpoint health`,
     `mysqladmin ping`, `pg_isready`) and free disk space.
  3. Verify failed commits were not applied: `arca_controller_storage_commit_errors_total`
     increased and the revision did not advance.
  4. Restore the backend; confirm `arca_controller_storage_up` returns to `1`
     and a new commit converges on all Agents.

### ArcaLBControllerStorageErrors

- **Signal**: `increase(arca_controller_storage_errors_total[5m]) > 0`.
- **Likely causes**: storage outage, transient read/write timeout,
  compare-and-swap conflict, or quota/disk exhaustion.
- **Recovery**:
  1. Check the Controller logs and backend health; inspect the `operation`
     label (`get_revision`, `record_report`, `get_agent`, `watch`) to see which
     storage path failed.
  2. Confirm failed changes were rejected and not delivered to Agents.
  3. Retry the change after storage is healthy; verify the revision advances and
     Agents report `Applied` with fresh status.

### ArcaLBControllerStorageCommitErrors

- **Signal**: `increase(arca_controller_storage_commit_errors_total[5m]) > 0`.
- **Likely causes**: storage outage, transient write timeout, compare-and-swap
  conflict, or quota/disk exhaustion.
- **Recovery**:
  1. Check the Controller logs and backend health; distinguish a client
     conflict from a backend failure.
  2. Confirm failed changes were rejected and not delivered to Agents.
  3. Retry the change after storage is healthy; verify the revision advances and
     Agents report `Applied` with fresh status.

### ArcaLBControllerAgentSyncStale

- **Signal**: `(arca_controller_agent_applied_revision < on(instance) arca_controller_revision)
  or (time() - arca_controller_agent_last_heartbeat_timestamp_seconds > 10)`
  for 30s (Controller view, labels `node_name`, `cluster_ref`, `target_ref`,
  `agent_uuid`).
- **Likely causes**: Agent disconnected from all Controllers, WAN partition,
  Agent process failure, credential revocation, or an Agent that cannot apply
  the latest revision.
- **Recovery**:
  1. Identify the affected node from `node_name`, `cluster_ref`, `target_ref`
     and `agent_uuid`; compare `arca_controller_agent_last_heartbeat_timestamp_seconds`
     and `arca_controller_agent_applied_revision`.
  2. Check the Agent `/status` endpoint and logs for reconnect errors or NACKs.
  3. Check network reachability to each Controller endpoint and whether the
     Agent certificate is revoked/rotated.
  4. After recovery, confirm the last-sync timestamp advances and the applied
     revision matches the Controller revision.

### ArcaLBAgentControllerDisconnected

- **Signal**: `(arca_lb_controller_connected == 0) or
  (arca_lb_controller_status_fresh == 0)` for 30s (Agent view, `instance` is
  the Agent node).
- **Likely causes**: Controller outage, WAN partition, Agent process failure, or
  stale Controller contact. Existing VPP/FRR forwarding continues.
- **Recovery**:
  1. Identify the affected Agent node from the `instance` label and check
     `arca_lb_controller_last_contact_timestamp_seconds`.
  2. Check Controller processes/endpoints and the Agent logs for reconnect
     errors; verify that the other Agent nodes remain connected.
  3. After recovery, confirm `arca_lb_controller_connected` and
     `arca_lb_controller_status_fresh` return to `1` and the applied revision
     advances.

### ArcaLBAgentSyncStale

- **Signal**: `time() - arca_lb_controller_last_contact_timestamp_seconds > 10`
  for 30s (Agent view, `instance` is the Agent node).
- **Likely causes**: Controller unreachable, Agent restart/reconnect loop,
  credential revocation, or apply failure on this node.
- **Recovery**:
  1. Identify the affected Agent `instance` and compare
     `arca_lb_controller_last_contact_timestamp_seconds` and
     `arca_lb_controller_applied_revision`.
  2. Check the Agent `/status` and logs, Controller availability, and network
     path to Controller endpoints.
  3. After recovery, confirm the last-sync timestamp advances and applied
     revision matches the Controller revision.

### ArcaLBAgentNACK

- **Signal**: `increase(arca_controller_agent_nacks_total[5m]) > 0`.
- **Likely causes**: VPP/FRR apply failure, invalid snapshot/delta, VPP API
  timeout, or restore reconciliation required.
- **Recovery**:
  1. Identify the affected node from `node_name`/`agent_uuid` and inspect
     `report get --uuid` / Controller logs for the failure message.
  2. Check VPP/FRR state and Agent logs for the failed revision; the Agent
     retains the previous good configuration and continues forwarding.
  3. Fix the data plane or reconcile restore, then verify the next revision is
     applied and the NACK counter stops increasing.

### ArcaLBControllerDeliverySlow

- **Signal**: p95 `arca_controller_delivery_latency_seconds` > 5s for 5m.
- **Likely causes**: storage write latency, slow Agent apply/reconnect,
  Controller CPU/memory pressure, or a large snapshot.
- **Recovery**:
  1. Check `arca_controller_agent_last_delivery_latency_seconds` and last
     sync/heartbeat per node to identify the slow Agent.
  2. Compare `arca_controller_storage_commit_duration_seconds` and backend
     health to separate storage latency from Agent/data-plane latency.
  3. Inspect the affected Agent logs for reconnect backoff, VPP/FRR errors, and
     resource pressure.

## Diagnostic collection

Use the bundled script to collect a Kubernetes and/or systemd diagnostic
bundle (use `arcalbctl doctor` and `arcalbctl vip list --status` for
synchronization and NACK diagnosis):

```bash
./scripts/collect-diagnostics.sh /tmp/arcalb-diagnostics.tar.gz
./scripts/collect-diagnostics.sh --mode systemd \
  --systemd-host root@controller.example.test \
  --systemd-host ubuntu@lb01.example.test \
  --controller-endpoint controller.example.test:9443 \
  --controller-cert /path/client.crt --controller-key /path/client.key \
  --controller-ca /path/ca.crt /tmp/arcalb-systemd.tar.gz
```

The Kubernetes bundle contains node and Pod status, Operator/Agent workload
specs; the systemd bundle contains unit states, journal logs, redacted configs,
Agent `/status` and metrics, Controller metrics, VPP/FRR state, config
validation, doctor and VIP status output. See
[CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).
- all VirtualIP specs/status and `kubectl describe` output (conditions/events);
- Kubernetes Events for VirtualIPs and all namespaces;
- Operator and Agent logs (current and previous containers);
- Agent `/metrics` snapshots when `wget` is available inside the Agent Pod.

For node-level data plane issues, also collect on each LB node:

```bash
systemctl status vpp frr k3s-agent
journalctl -u vpp -n 200 --no-pager
journalctl -u frr -n 200 --no-pager
vppctl show lb vips verbose
vppctl show interface
vtysh -c "show ip route" | grep <vip>
```

Attach the bundle to bug reports or incident tickets; redact any sensitive
addresses before sharing.

## Verified lab checks

`test/e2e/proxmox/observability-tests.sh` verifies on the Proxmox lab that the
Agent metrics endpoint exposes serving/route, backend health, health check
latency, per-VIP traffic and backend flows, VPP interface drops, propagation
history, and ConfigInSync; that backend failure transitions emit
`ServingChanged` Events and update metrics; and that the diagnostic bundle
contains the expected files.

`test/e2e/proxmox/v025-recovery-tests.sh` additionally verifies Controller and
Agent synchronization metrics during single/total Controller outages, storage
outages and a WAN partition. It evaluates the v0.25 alert-rule conditions with
`controller_alert_eval.py` to confirm that affected Controller/Agent nodes are
identified (`ArcaLBControllerStorageDown`, `ArcaLBControllerStorageErrors`,
`ArcaLBAgentControllerDisconnected`, `ArcaLBAgentSyncStale`,
`ArcaLBAgentNACK`) and that conditions clear after recovery using the runbooks
above. Results are summarized in
[Compatibility, Version Skew and Support Matrix](./compatibility.md#support-matrix-and-validation-evidence).

## kubectl plugin assessment

A dedicated `kubectl arca-lb` plugin is **not required for v0.10.0**. The
existing resources and tooling cover the verified failure scenarios:

- `kubectl get vip` / `kubectl describe vip` show backend counts, per-agent
  status, all conditions, and condition-change Events.
- `kubectl get events --field-selector involvedObject.kind=VirtualIP` shows
  failure transitions.
- `scripts/collect-diagnostics.sh` gathers the full bundle with standard
  `kubectl`.

Revisit a plugin if operators need multi-cluster aggregation, interactive
drain/rollout controls, or Octavia/Kubernetes diff workflows that cannot be
expressed with `kubectl` and the CRD status. Until then, keeping the standard
CRD status/Events contract avoids an extra binary and RBAC surface.
