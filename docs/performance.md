# Performance and Scalability Verification (v0.11.0)

[English](./performance.md) | [日本語](./performance.ja.md)

This document records the v0.11.0 performance and scalability measurements on
the Proxmox lab, the test procedures, observed bottlenecks, recommended
configurations, and verified operating ranges. The lab environment and
provisioning are described in [E2E Verification Environment](./e2e-lab.md);
failure behavior is covered in
[High Availability and Recovery Verification](./ha-recovery.md).

## Test environment

| Item | Value |
| --- | --- |
| Hypervisor | Proxmox VE on AMD Ryzen 7 PRO 4750GE, 16 vCPU, single NUMA node |
| Lab VMs | `arcalb-cp` (3 GiB), `arcalb-lb01`/`arcalb-lb02` (4 GiB, 2 vCPU by default), backends/client VMs |
| Kubernetes | k3s `v1.37.4+k3s1` (1 server + 2 agents) |
| Data plane | VPP `25.10-release`, AF_PACKET `host-ens19` interface, single main thread, DPDK plugin not loaded |
| Routing | FRR `10.7.1` |
| HugePages | 1024 × 2 MiB configured on LB VMs; VPP startup config does not use DPDK/HugePages |
| Load generator | Go `perf-server` on both backends (`/bytes/<n>` deterministic payload), `wrk` and `ab` on client VM |
| Traffic VIP | GRE4 `10.80.0.104:8081`, two backends (`10.80.0.11`, `10.80.0.12`) |
| Concurrency | 50 connections, 2 wrk threads, 5 s runs unless noted |

The lab is a virtualized, single-host, 2 vCPU/4 GiB profile. It is suitable for
functional performance comparisons and control-plane scaling tests, not for
line-rate bare-metal VPP benchmarking.

## Procedures

### Data-plane traffic test

```bash
export KUBECONFIG=/tmp/arcalb-kubeconfig
RUN_BULK=0 RUN_TRAFFIC=1 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=cores2 \
  ./test/e2e/proxmox/performance-tests.sh
```

The script builds the Go `perf-server` on the workstation for Linux amd64,
copies it to both backends, starts it as `arcalb-perf-server.service` on port
8081, creates the temporary GRE4 VIP, and runs:

- `wrk -t2 -c50 -d5s --latency /bytes/<64|1024|65536>` for request rate and
  transfer rate;
- `ab -k -n 20000 -c50 /bytes/64` for p50/p95/p99 latency;
- `wrk -H "Connection: close"` for new connections per second.

Raw output and a `summary-<label>.txt` are written under `RESULTS_DIR`.

### Control-plane bulk test

```bash
RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=100 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=bulk100 \
  ./test/e2e/proxmox/performance-tests.sh
```

The script generates `VIP_COUNT` VirtualIPs (GRE4 port 80, two backends, TCP
health check), then measures:

- create convergence: apply → all VIPs have `Ready`, `DataPlaneReady`,
  `Serving`, `RouteAdvertised`, `ConfigInSync=True` and current generation;
- update convergence: backend weight change (non-disruptive) for all VIPs;
- delete convergence: delete all VIPs until none remain;
- Agent CPU cores (`process_cpu_seconds_total` delta / elapsed), RSS,
  goroutines, open FDs, failure counter delta, and Kubernetes API request rate
  (`apiserver_request_total`, total and `resource="virtualips"`).

### CPU core comparison

```bash
./test/e2e/proxmox/set-lb-cores.sh 1   # changes Proxmox VM 131/132 cores and reboots
RUN_BULK=0 RUN_TRAFFIC=1 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=cores1 \
  ./test/e2e/proxmox/performance-tests.sh
./test/e2e/proxmox/set-lb-cores.sh 2   # restore the default
```

### Endurance test

```bash
DURATION_SECONDS=600 SAMPLE_INTERVAL=30 RESULTS_DIR=/tmp/arcalb-endurance RESULT_LABEL=cores2 \
  ./test/e2e/proxmox/endurance-tests.sh
```

Runs continuous `wrk` traffic through the GRE4 VIP while sampling Agent CPU,
RSS, goroutines, open FDs, failures, mismatch, serving/route state, health
check probe count, and pod restarts.

## Results

Measurements are from the lab runs on 2026-12-26 with 2 vCPU LB VMs unless
noted.

### Throughput, latency, and connection rate

| Payload | LB vCPU | Request rate | Transfer rate | p50 / p95 / p99 latency | New connections/s |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 64 B | 1 | 18,257 req/s | 3.13 MB/s | 2 / 2 / 4 ms | 7,182 /s |
| 64 B | 2 | 21,033 req/s | 3.61 MB/s | 2 / 2 / 3 ms | 6,408 /s |
| 64 B | 4 | 18,217 req/s | 3.13 MB/s | 2 / 2 / 3 ms | 6,130 /s |
| 1 KiB | 1 | 17,857 req/s | 19.45 MB/s | — | — |
| 1 KiB | 2 | 18,358 req/s | 19.99 MB/s | — | — |
| 1 KiB | 4 | 18,168 req/s | 19.79 MB/s | — | — |
| 64 KiB | 1 | 15,751 req/s | 0.96 GB/s | — | — |
| 64 KiB | 2 | 15,754 req/s | 0.96 GB/s | — | — |
| 64 KiB | 4 | 15,126 req/s | 0.92 GB/s | — | — |

Single temporary VIP creation to first successful traffic: **~1 s** in the
2 vCPU run (`vip_create_to_traffic` result; includes apply, health check rise
count 1, VPP programming, and first HTTP response).

Observations:

- Increasing LB VM vCPU from 1 to 4 did not improve throughput or latency;
  differences are within run-to-run noise (~±10%). The lab VPP uses the default
  single main thread and AF_PACKET host-interface, and the backend/client VMs
  share the same Proxmox host. LB CPU is not the bottleneck at this load.
- 64 KiB payloads reach ~0.96 GB/s with p50 latency remaining low; large
  payload runs are bounded by VM virtio/AF_PACKET and the Go backend rather
  than the control plane.
- New connection rate is ~6-7k/s at 50 concurrency; connection setup is more
  expensive than keep-alive requests.
- 64 B p99 latency of 3-4 ms with `ab`/`wrk` is stable; occasional higher wrk
  tail values observed in exploratory runs (up to ~200 ms) were not reproduced
  in the `ab` latency distribution and are attributed to client/backend
  scheduling on the shared host.

### Control-plane scaling

| Scale | Phase | Elapsed | Agent CPU (cores) | Agent RSS | Goroutines | API req/s (all / virtualips) | Result |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| 100 VIPs / 200 backends | create | 20 s | 0.073 | 55.4 MB (+13.4) | 238 | 119.5 / 79.2 | Converged, stable |
| 100 VIPs / 200 backends | update | 30 s | 0.076 | 63.9 MB (+8.0) | 243 | 83.5 / 66.7 | Converged, stable |
| 100 VIPs / 200 backends | delete | 21 s | 0.020 | 59.1 MB (−4.9) | 43 | 17.5 / 15.0 | Converged, stable |
| 200 VIPs / 400 backends | create | 73 s | — | — | — | 129.4 / 71.8 | Converged, but Agent restarted during run |
| 200 VIPs / 400 backends | update | 17 s | 0.082 | 54.2 MB | 33 | 161.5 / 104.5 | Converged |
| 200 VIPs / 400 backends | delete | 41 s | 0.034 | 53.9 MB | 43 | 36.9 / 15.4 | Converged |
| 500 VIPs / 1,000 backends | create | >600 s timeout | — | — | — | — | Not converged (`ConfigInSync=False` on many VIPs) |
| 1,000 VIPs / 2,000 backends | create | >600 s timeout | — | — | — | — | Agent OOMKilled at 256 MiB and 512 MiB limits |

Key findings and bottlenecks:

1. **Agent client-side API throttling (fixed).** With client-go defaults
   (QPS 5 / Burst 10), 100 VIPs did not converge within 600 s because status
   updates were throttled (`client-side throttling` log lines). v0.11.0 adds
   `kubernetes.qps` / `kubernetes.burst` (defaults 50 / 100) for the Agent
   status updater, watcher, and rollout client; the 100-VIP run then converged
   in ~20 s with zero failures.
2. **Status refresh and churn at 500 VIPs.** On the 2 vCPU lab, 500 VIPs
   produced many `ConfigInSync=False` VIPs because per-agent observations were
   not refreshed within the 2-minute status TTL. Agent/Operator status write
   churn and Kubernetes API/etcd load are the limiting factors on this VM
   profile. Larger deployments need more control-plane CPU and/or tuning of
   `agent.statusTTL`, `reconcileInterval`, and status update frequency.
3. **Agent memory limit at 1,000 VIPs.** The 1,000-VIP run exceeded both the
   original 256 MiB and the raised 512 MiB memory limits (OOMKilled); RSS was
   ~180-196 MB after restart while still processing the backlog, with ~1,390
   goroutines. The default manifest limit was raised to 512 MiB and requests to
   256 MiB as a baseline; 1,000+ VIPs require a higher memory limit (for
   example 1-2 GiB) and should be validated on the target control-plane sizing.
4. **Stale cleanup on restart is serial.** When an Agent restarts with many
   retained VPP VIPs, startup stale cleanup withdraws routes via FRR one by one
   (~0.15 s/VIP observed), extending startup time after a large failed run.
5. **VPP/FRR programming** is not the primary bottleneck for 100 VIPs; API
   status churn and memory are. Route announcement per VIP uses `vtysh`
   sequentially and becomes noticeable at large VIP counts.

## NUMA, HugePages, and DPDK assessment

The Proxmox lab VMs expose a single NUMA node, VPP uses AF_PACKET
`host-ens19` (not DPDK), and the DPDK plugin is not loaded. Therefore a
meaningful NUMA/HugePages/DPDK comparison cannot be performed in this lab:

- **NUMA**: single node; no cross-NUMA comparison possible. In production,
  pin VPP main/worker threads and NIC queues to the same NUMA node as the
  interface and memory.
- **HugePages**: LB VMs have 1024 × 2 MiB hugepages, but the lab VPP startup
  config does not use DPDK/HugePages for the host-interface path. Use
  `memory { main-heap-page-size ... }` / DPDK socket-memory settings on a
  DPDK-enabled host and measure with the same traffic script.
- **DPDK**: not available in the lab VPP installation (`vppctl show plugins`
  has no DPDK plugin). Production DPDK deployments should use dedicated CPU
  cores (`cpu { main-core, corelist-workers }`), 1 GiB or 2 MiB hugepages, and
  NIC queues; re-run the traffic procedure on that host to establish limits.

## Recommended configurations and verified ranges

| Scale | Verified in this lab? | Recommendation |
| --- | --- | --- |
| 100 VIPs / 200 backends / 2 LB nodes | **Yes** (stable, ~20 s create, ~30 s update, ~21 s delete) | 2 vCPU / 4 GiB LB VMs, Agent memory limit ≥512 MiB, `kubernetes.qps=50`, `burst=100`; default `reconcileInterval=30s`, `statusTTL=2m` |
| 200 VIPs / 400 backends / 2 LB nodes | Partial (converged, but Agent restart observed) | Validate with clean state and ≥1 GiB Agent limit; increase LB vCPU / control-plane capacity |
| 500-1,000 VIPs | No (timeout/OOM on 2 vCPU/4 GiB lab) | Use ≥4-8 vCPU LB nodes, ≥1-2 GiB Agent memory, longer status TTL or reduced status write frequency; benchmark before production |
| 10,000 VIPs / 100,000 backends / 32 LB nodes | Not tested in lab | Requires dedicated bare-metal/DPDK lab, HA control plane, sharding/namespace isolation, and capacity planning; treat v0.11 lab results as baseline only |

General guidance:

- Set Agent `kubernetes.qps`/`burst` to match the number of VIPs and status
  update rate; avoid unnecessarily high values that overload the API server.
- Size Agent memory for the number of VIPs/backends and retained state; raise
  the Pod limit above the default when running >100-200 VIPs per node.
- Keep `reconcileInterval` and `statusTTL` balanced: longer TTL reduces API
  writes but increases staleness; shorter intervals increase control-plane
  load.
- For data-plane throughput, validate on the target NIC/DPDK configuration;
  the lab's AF_PACKET/virtualized setup is not CPU-bound at the measured
  request rates.
- Keep the monitoring stack (v0.10.0) in place while load testing; watch
  `arca_lb_config_propagation_seconds`, `arca_lb_failures_total`,
  `arca_lb_vip_config_mismatch`, and Agent RSS/goroutines.

## Endurance results

See `test/e2e/proxmox/endurance-tests.sh` and the results below (600 s soak
with continuous HTTP traffic; raw CSV and `summary-cores2.txt` are generated
under `RESULTS_DIR`):

A 600 s soak with continuous `wrk` traffic through the existing GRE4 VIP
completed with 21 samples and **PASS**:

| Metric | Start | End | Max / Growth | Result |
| --- | ---: | ---: | ---: | --- |
| Agent RSS | 40.6 MB | 44.2 MB | 44.2 MB / +3.6 MB | PASS (threshold ≤32 MB) |
| Goroutines | 44 | 43 | max 44 / −1 | PASS (threshold ≤50) |
| Open FDs | 15 | 15 | +0 | PASS (threshold ≤20) |
| Failures delta | — | — | 0 | PASS |
| Config mismatch max | — | — | 0 | PASS |
| Serving / route / healthy VIPs min | — | — | 2 / 2 / 2 | PASS |
| Pod restarts | 16 | 16 | +0 | PASS |
| wrk requests/s / failures | — | 439.47 req/s | 0 failures | PASS |

The run used the Python E2E backend on `web-vip-gre4` (`wrk -t2 -c20`), so the
absolute request rate is backend-limited and is not a data-plane ceiling; the
purpose is stability/leak detection. No resource leak, health degradation, or
failure accumulation was observed over 10 minutes. Longer soak runs and
higher-rate loads should be repeated on target hardware.

## v0.14.0 bulk changes and recovery time

### Redundant status write reduction

The Agent status updater now skips a `VirtualIP` status write when the desired
AgentStatus (generation, backend health/bitmap, conditions) is equivalent to
the stored one and the last observation is fresher than half of
`agent.statusTTL` (60s for the default 2m TTL). Condition transition times are
preserved across equivalent updates. `UpdateHealthCheckCondition` also skips
duplicate `HealthCheckReady` writes. This keeps healthy observations within
their TTL while avoiding status churn on every safety-net reconcile.

- 100 VIPs idle for 130s (>2m TTL): all VIPs stayed `ConfigInSync=True` and
  every Agent observation remained within its TTL.
- 100 VIP create: 36s, 922 status writes; delete: 20s, **0 status writes**.
- 200 VIP cycles: create 64-72s with 6.3-7.4k initial status writes (initial
  observations/health transitions); update 16-33s with 1.5-3.3k writes;
  delete 42-43s with 116-134 writes. Steady-state refreshes are skipped.

### 200 VIP three-cycle acceptance run (2 vCPU / 4 GiB LB, 512 MiB Agent limit)

`RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=200 BULK_CYCLES=3 BULK_PHASES="create update delete"`:

| Cycle | Phase | Convergence | Peak RSS | Agent restarts | API status writes | Result |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| 1 | create | 64s | 71.5 MB | 0 | 6,329 | PASS |
| 1 | update | 18s | 77.4 MB | 0 | 1,684 | PASS |
| 1 | delete | 42s | 78.7 MB | 0 | 121 | PASS |
| 2 | create | 72s | 77.1 MB | 0 | 7,370 | PASS |
| 2 | update | 16s | 78.2 MB | 0 | 1,480 | PASS |
| 2 | delete | 42s | 79.5 MB | 0 | 116 | PASS |
| 3 | create | 64s | 75.8 MB | 0 | 6,508 | PASS |
| 3 | update | 33s | 85.7 MB | 0 | 3,301 | PASS |
| 3 | delete | 43s | 84.0 MB | 0 | 134 | PASS |

All operations converged within the **120s target** (max 72s), with **zero
unexpected Agent restarts** (restart reasons: none), zero config mismatch,
peak Agent RSS 85.7 MB, max goroutines 446 during create and 43 after delete.
`failures_delta` was 7-10 during initial create (health probe transitions),
0-1 during update, and negative during delete as series were removed.

### Stale route withdrawal on restart

`test/e2e/proxmox/restart-recovery-tests.sh` creates temporary VIPs, stops the
LB1 Agent runtime, deletes the VIPs from Kubernetes while LB1 is down, then
restarts LB1 and measures cleanup of stale retained VPP VIPs/FRR routes:

| Temporary VIPs | Elapsed (k3s-agent start → cleanup done) | Remaining routes / VPP VIPs |
| ---: | ---: | --- |
| 50 | 10s | 0 / 0 |
| 200 | 11s | 0 / 0 |

The Agent's startup stale cleanup withdrew all retained routes and removed
stale VPP VIPs before becoming Ready; no manual cleanup was required.

### 500 / 1,000 VIP benchmark and supported limit

- 500 VIPs (2 vCPU / 4 GiB LB, 512 MiB Agent limit): create did not converge
  within 240s; zero Agent restarts. Not a passing size for this configuration.
- 1,000 VIPs: earlier v0.11 runs OOMKilled at 256/512 MiB; not a passing size
  for this configuration (needs larger control-plane/Agent sizing and separate
  validation).
- **Published supported range for this lab configuration:** 100 and 200 VIPs
  (200 backends / 400 backends respectively) on 2 vCPU/4 GiB LB VMs with
  Agent memory limit 512 MiB, `kubernetes.qps=50`, `burst=100`. Larger sizes
  require a separate configuration benchmark before being published.

## Raw results and reproduction notes

The test scripts write raw command output and summaries to `RESULTS_DIR`:

- `environment-<label>.txt`: CPU/NUMA/HugePages/VPP/cluster environment;
- `summary-<label>.txt`: result rows in a machine-readable `RESULT phase=...`
  format;
- `wrk-*.txt`, `ab-*.txt`, `wrk-connection-close.txt`: raw load-generator
  output;
- `endurance-<label>.csv` and `summary-<label>.txt`: soak samples and
  resource-growth summary.

The scripts require `KUBECONFIG`, SSH access to the lab VMs as `ubuntu`,
`go` on the workstation to build `perf-server`, and install `wrk`/`ab` on the
client VM if missing. `set-lb-cores.sh` additionally requires root SSH access
to the Proxmox host (`192.168.1.11` by default).
