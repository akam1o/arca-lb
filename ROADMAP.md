# arca-lb Development Roadmap

English | [日本語](ROADMAP.ja.md)

arca-lb aims to provide high-performance Layer 4 load balancing for bare-metal and private cloud environments. Its core components are VPP for packet processing, BGP and ECMP for horizontal scaling, Kubernetes CRDs for configuration, and OpenStack Octavia integration.

**Our top priority for v1.0.0 is to measure how configuration changes affect traffic and how long recovery takes after failures in production-like environments.**

This proposed release plan starts after `v0.7.2`. Release dates are open. The checklists include verification of existing features. We will document completion with measurements, tests, and operational procedures.

## Release plan

| Version | Priority | Goal |
| --- | --- | --- |
| v0.8.0 | P0 | Document active code paths and establish regression testing |
| v0.9.0 | P0 | Measure traffic disruption and verify automatic recovery during changes and failures |
| v0.10.0 | P1 | Help operators detect and diagnose failures |
| v0.11.0 | P1 | Publish sizing guidance and operating limits based on reproducible measurements |
| v0.12.0 | P1 | Standardize installation and upgrades on Kubernetes and OpenStack |
| v1.0.0 | P0 | Meet the production release criteria |
| v1.x and beyond | P2 | Extend functionality based on user demand and validation results |

P0 covers top priorities and mandatory release criteria. P1 covers production readiness work. P2 covers future candidates.

## Upcoming work (proposed issues)

Items 4–8 share an end-to-end (E2E) environment. Record the configuration, observations, and pass/fail criteria for each test. Sizes are relative estimates.

| Order | Version | Task | Priority | Size |
| --- | --- | --- | --- | --- |
| 1 | v0.8.0 | Identify callers and users of the legacy Controller and VPP Syncer | P0 | S |
| 2 | v0.8.0 | Investigate Dependabot update failures and stabilize CI | P0 | S |
| 3 | v0.8.0 | Build an E2E environment with Kubernetes, VPP, and FRR | P0 | L |
| 4 | v0.9.0 | Check whether backend changes recreate VIPs and affect existing connections | P0 | M |
| 5 | v0.9.0 | Verify state recovery after an Agent restart | P0 | M |
| 6 | v0.9.0 | Verify automatic resynchronization after a VPP restart | P0 | M |
| 7 | v0.9.0 | Test BGP route withdrawal and re-advertisement when all backends fail and recover | P0 | M |
| 8 | v0.9.0 | Test ECMP failover across multiple load balancer nodes | P0 | L |
| 9 | v0.10.0 | Provide Grafana dashboards and Prometheus alert rules | P1 | M |
| 10 | v0.11.0 | Establish reproducible performance benchmarks | P1 | L |

## v0.8.0: Development infrastructure

- [x] Trace updates from the [Agent](cmd/arcalb-agent/main.go) through the [Reconciler](internal/agent/reconciler/v2_reconciler.go) to [VPP's ApplyVIP](internal/agent/dataplane/vpp.go). Documented in [Agent Update Flow](docs/agent-update-flow.md).
- [x] Review usage of the legacy Controller, REST API v1, and [legacy VPP Syncer](internal/agent/vpp/sync.go). Define compatibility commitments and deprecation steps. Documented in [Legacy Components](docs/legacy-components.md).
- [x] Inventory configuration options and environment variables. Align the English and Japanese documentation with the implementation. See [Configuration Guide](docs/configuration.md) and [Troubleshooting](docs/troubleshooting.md).
- [x] Resolve Dependabot update failures and review pending dependency PRs. Go toolchain/dependencies, Docker base images, GitHub Actions versions, and the Python lockfile/lint rules were updated and verified.
- [x] Run Go and Python tests, static analysis, Go race detection, and coverage measurement in CI. CI runs `make vet`, `make lint`, `make test` (race + coverage), Octavia driver lint/type/tests + coverage upload, and govulncheck.
- [x] Add integration tests and an E2E environment for the current Operator and Agent. Published [E2E Verification Environment](docs/e2e-lab.md) with kind E2E (`test/e2e/kind-e2e.sh`) and the Proxmox VPP/FRR/GRE4 lab (`test/e2e/proxmox/`).
- [x] Automate container vulnerability scanning and releases. CI scans Operator/Agent images with Trivy; pushing a `v*` tag creates a GitHub Release via `.github/workflows/release.yml`, which triggers image build/push and artifact attachment.

**Exit criteria:** New contributors can reproduce the environment from the instructions, and CI detects regressions in VIP creation, updates, and deletion.

## v0.9.0: High availability and recovery

Observe established TCP connections and new connections separately. Record traffic interruption, recovery time, packet loss, and any manual intervention. The table lists expected behavior to verify.

| Failure scenario | Expected behavior |
| --- | --- |
| Agent restart | Existing traffic continues and the Agent resynchronizes configuration after restart |
| Operator outage or Kubernetes API disconnection | Traffic continues with the last known good configuration; pending changes take effect after recovery |
| VPP restart | VIP and backend configuration is restored automatically |
| FRR restart | Eligible routes are advertised again |
| Partial backend failure | New connections go to healthy backends |
| All backends fail and recover | Routes are withdrawn and re-advertised according to policy |
| Load balancer node failure | ECMP routes converge and surviving nodes accept new connections |
| Local database corruption | State can be safely restored from Kubernetes configuration |

- [x] Test identical configuration reapplication, backend additions and removals, and VIP attribute changes separately. Document when VIP recreation is necessary. Documented in [High Availability and Recovery Verification](docs/ha-recovery.md).
- [x] Measure how connection draining and rolling upgrades affect established connections. Documented in [High Availability and Recovery Verification](docs/ha-recovery.md).
- [x] Measure route advertisement and withdrawal frequency when health check results fluctuate rapidly. Measured in `test/e2e/proxmox/failure-tests.sh` (test 9): 4 withdrawals and 4 re-advertisements over 4 cycles / 43-44s with 2s probes and rise/fall 1; documented in [High Availability and Recovery Verification](docs/ha-recovery.md).
- [x] Simulate process termination, network partitions, VPP API timeouts, and disk exhaustion. Process termination, data-plane-only network partition, per-node Kubernetes API disconnection, and VPP API timeout are automated in `test/e2e/proxmox/failure-tests.sh`; local DB corruption, disk exhaustion, Operator outage, and Kubernetes API server outage are automated in `test/e2e/proxmox/chaos-tests.sh`; results and limitations are documented in [High Availability and Recovery Verification](docs/ha-recovery.md).

**Exit criteria:** Automate the main failure tests and publish thresholds, measurements, known limitations, and conditions requiring manual recovery for each scenario. Current status and measurements: [High Availability and Recovery Verification](docs/ha-recovery.md).

## v0.10.0: Observability and operations

- [x] Monitor per-VIP traffic, backend health and latency, VPP packet drops, and BGP advertisement status. Implemented in the v2 Agent metrics endpoint (`arca_lb_vip_packets_total`, `arca_lb_vip_backend_flows`, `arca_lb_backend_up`, health check latency, `arca_lb_vpp_interface_drops_total`, `arca_lb_vip_route_advertised`); verified in `test/e2e/proxmox/observability-tests.sh` and documented in [Observability and Operations](docs/observability.md).
- [x] Expose configuration propagation time, failure counts, and differences between desired and actual state. Control metric cardinality. Added `arca_lb_config_propagation_seconds`, `arca_lb_failures_total`, desired/applied generation and `arca_lb_vip_config_mismatch` metrics; documented label/cardinality rules in [Observability and Operations](docs/observability.md).
- [x] Help operators locate failures using VirtualIP status, conditions, and Kubernetes events. Added `ConfigInSync` condition, Agent/Operator condition-change Kubernetes Events, and diagnosis guidance in [Observability and Operations](docs/observability.md).
- [x] Provide Grafana dashboards, PrometheusRule resources, and recovery instructions for each alert. Added `deploy/observability/grafana-dashboard.json`, `deploy/observability/prometheus-rules.yaml`, and per-alert runbooks in [Observability and Operations](docs/observability.md).
- [x] Document diagnostic data collection and assess the need for a `kubectl` plugin. Added `scripts/collect-diagnostics.sh` and documented the kubectl-only workflow and plugin assessment in [Observability and Operations](docs/observability.md).

**Exit criteria:** When representative v0.9.0 failures recur, operators can use alerts and runbooks to identify the cause and verify recovery.

## v0.11.0: Performance and scalability

These are proposed load test sizes. Measurements will determine supported limits.

| Test dimension | Small | Medium | Large |
| --- | ---: | ---: | ---: |
| VIPs | 100 | 1,000 | 10,000 |
| Total backends | 1,000 | 10,000 | 100,000 |
| Load balancer nodes | 2 | 8 | 32 |

- [x] Measure throughput, packets per second, connections per second, concurrent connections, and p50/p95/p99 latency. Lab baseline: 21,033 req/s (64 B), 18,358 req/s / 19.99 MB/s (1 KiB), 15,754 req/s / 0.96 GB/s (64 KiB), 6,408 new connections/s at 50 concurrency, p50/p95/p99 2/2/3 ms; procedures and raw results in [Performance and Scalability Verification](docs/performance.md).
- [x] Compare packet sizes, CPU core counts, and NUMA, HugePages, and DPDK settings. Measured 64 B / 1 KiB / 64 KiB payloads and 1/2/4 LB vCPU (no gain above 2 vCPU; VPP single main thread/AF_PACKET/backend bound). Lab has one NUMA node and no DPDK plugin; NUMA/HugePages/DPDK limitations and production guidance are documented in [Performance and Scalability Verification](docs/performance.md).
- [x] Measure time from VIP creation to first successful traffic and convergence time after bulk updates. Single VIP creation to first traffic: ~1 s. 100 VIPs/200 backends: create 20 s, update 30 s, delete 21 s; 200 VIPs converged in 73 s with an Agent restart; 500-1,000 VIPs timed out/OOM on the 2 vCPU/4 GiB lab (documented in [Performance and Scalability Verification](docs/performance.md)).
- [x] Measure CPU and memory usage for health checks and the Agent, goroutine counts, and Kubernetes API load. 100-VIP run: Agent 0.07 cores, RSS 55-64 MB, 238-243 goroutines, 119.5 API req/s total / 79.2 virtualips req/s; discovered client-go QPS 5/Burst 10 throttling (fixed with configurable `kubernetes.qps`/`burst` default 50/100) and OOM at 1,000 VIPs; see [Performance and Scalability Verification](docs/performance.md).
- [x] Run endurance tests to detect resource leaks and performance degradation. Added `test/e2e/proxmox/endurance-tests.sh` and ran a 600 s soak with continuous traffic; results, thresholds, and resource-growth summary are in [Performance and Scalability Verification](docs/performance.md).

**Exit criteria:** Publish the test environment, procedures, results, and bottlenecks. Document recommended configurations and verified operating ranges for each scale.

## v0.12.0: Kubernetes, OpenStack, and security

### Kubernetes

- [x] Validate the Helm chart and a highly available Operator configuration. Added `deploy/helm/arca-lb/` (HA Operator replicas=2, leader election, PDB, anti-affinity, hardened Agent, optional NetworkPolicy) validated by `test/helm/chart-test.sh`/CI; HA Operator failover verified in Proxmox lab with `test/e2e/proxmox/ha-operator-tests.sh` (~15 s failover, traffic continued).
- [x] Assess CRD migration to `v1beta1` and define validation responsibilities for CEL and admission webhooks. Decision: keep `v1alpha1` for v0.12/v1.0; migration path and CEL/webhook/Operator responsibility matrix documented in [CRD Validation Assessment](docs/crd-validation.md).
- [x] Define tenant isolation policies and verify IPv6 and dual-stack support. Policies in [Tenant Isolation Policy](docs/tenant-isolation.md) (namespace RBAC, disjoint VIP pools, shared VPP/FRR limitations); IPv6/dual-stack scope and validation matrix in [IPv6 and Dual-Stack Support](docs/ipv6-dual-stack.md) (IPv4 lab-verified; IPv6 API/validation/FRR supported, E2E requires IPv6 lab).

### OpenStack Octavia

- [x] Publish an Octavia API compatibility matrix and verify provider driver idempotency. Matrix and behavior in [Octavia Compatibility and Operations](docs/octavia-compatibility.md); idempotent conflict retry and status recovery covered by `octavia-driver/tests/test_idempotency_recovery.py` and CI driver tests.
- [x] Verify provisioning and operating status consistency and recovery from state divergence between Octavia and Kubernetes. Status mapping, stale-generation handling, periodic sync, callback retry, orphan reconciliation, and recovery procedures documented in [Octavia Compatibility and Operations](docs/octavia-compatibility.md) and tested in driver tests.
- [x] Add Tempest integration tests and document installation and upgrades. Added Tempest plugin smoke test skeleton under `octavia-driver/tempest/` with run prerequisites/coverage; installation, upgrade, and rollback procedures documented in [Octavia Compatibility and Operations](docs/octavia-compatibility.md). Tempest requires an OpenStack environment and is not executed in the Kubernetes-only lab.

### Security

- [x] Minimize RBAC permissions, container privileges and capabilities, and VPP API socket access. Tightened Operator/Agent RBAC verbs (enforced by `config/rbac/role_test.go`), Agent now runs non-privileged with read-only rootfs, all capabilities dropped, RuntimeDefault seccomp and explicit `/run/vpp` `/run/frr` `/var/lib/arca-lb` mounts; verified in Proxmox lab.
- [x] Provide NetworkPolicy examples, software bills of materials (SBOMs), and signed container images. Added `deploy/kubernetes/networkpolicy-examples.yaml` and Helm optional policy, CycloneDX SBOM generation and keyless Cosign signing in release workflow, with verification commands in [Security Hardening](docs/security.md).
- [x] Document vulnerability reporting contacts and response procedures in `SECURITY.md`.

**Exit criteria:** Document supported configurations and features. Verify reproducible installation, upgrade, and rollback procedures in supported environments.

## v1.0.0: Release criteria

- [ ] Publish API backward compatibility and deprecation policies.
- [ ] Pass the main recovery tests and document extended operation in a production-like environment.
- [ ] Publish benchmarks, recommended configurations, and verified operating limits.
- [ ] Resolve all critical vulnerabilities.
- [ ] Validate monitoring, alerts, and recovery procedures.
- [ ] Pass installation, upgrade, and rollback tests.
- [ ] List supported Kubernetes, VPP, FRR, and Octavia versions.
- [ ] Pass CI and release tests and update the core English and Japanese documentation.

## v1.x and beyond

Evaluate each candidate against user demand, overlap with existing functionality, and VPP support.

| Priority | Candidates |
| --- | --- |
| High | Kubernetes `LoadBalancer` Services, Gateway API (TCPRoute and UDPRoute), IPAM, BFD |
| Medium | Weighted backends, extended session persistence, multi-VRF, topology-aware routing, Terraform provider |
| Low | Web dashboard, multi-cluster management |

Through v1.0.0, development focuses on Layer 4 reliability and operations. Layer 7 proxying, TLS termination, and a custom web UI are out of scope for these releases.
