# arca-lb Development Roadmap

English | [日本語](ROADMAP.ja.md)

arca-lb aims to provide high-performance Layer 4 load balancing for bare-metal and private cloud environments. Its core components are VPP for packet processing, BGP and ECMP for horizontal scaling, Kubernetes CRDs for configuration, and OpenStack Octavia integration.

**Implementation is complete through v1.0.0. Users can install, diagnose, upgrade and roll back using only published documentation and release artifacts.**

Through v1.5, run 10-minute (600-second) load tests per configuration. Measure operating limits and endurance after the v1.5 features are complete.

Dates are open and numerical targets are proposed acceptance criteria. Required tests use IPv4 GRE4, VPP, FRR and two nodes per LB cluster.

## v1.0.0 management and deployment model

- **Controller:** Validate configuration, detect conflicts, decide placement, authenticate Agents, distribute configuration and aggregate status. All replicas in a deployment share one backend: dedicated etcd, PostgreSQL or MySQL. It stores authoritative configuration for distribution, ownership, Agent registrations and revisions. Connections and caches are rebuilt as needed.
- **Management interfaces:** Kubernetes is optional. The Operator syncs CRD changes to the Controller and reports results in CRD status. The Octavia driver and REST API use the same validation. Only the owning source can change or delete a resource.
- **Agent:** Run as a DaemonSet on Kubernetes or under systemd on bare metal and VMs. Supply connection settings and credentials externally. Keep applied configuration, revision and backend health in memory only. Running Agents continue managing VPP, FRR and health checks during management outages.

### Target architecture for v1.0.0

```mermaid
flowchart TB
    subgraph K["Optional Kubernetes integration"]
        R["VirtualIP / LBCluster"] <--> O[Operator]
    end
    O <--> C["Controller HA"]
    D["Octavia Driver"] <--> C
    E["REST API"] <--> C
    C <--> S["Storage Interface"]
    S <--> DB[("One of dedicated etcd / PostgreSQL / MySQL")]
    A["Agent · Kubernetes"] <-->|gRPC / mTLS| C
    B["Agent · Bare metal / VM"] <-->|gRPC / mTLS| C
    A --> V1["Local VPP / FRR"]
    B --> V2["Local VPP / FRR"]
```

### Placement across Kubernetes clusters (v1.0.0 proposal)

Central Controllers manage all targets. Remote Kubernetes clusters can run just the Agent. Bare metal and VM deployments can operate without Kubernetes even on the management side.

```mermaid
flowchart TB
    T["DeploymentTarget: tokyo-k8s"] --> P["LBCluster: tokyo-public"]
    T --> I["LBCluster: tokyo-internal"]
    O["DeploymentTarget: osaka-k8s"] --> Q["LBCluster: osaka-public"]
    P --> A["Agent: lb01 · Tokyo"]
    I --> B["Agent: lb03 · Tokyo"]
    Q --> C["Agent: lb01 · Osaka"]
    V["VirtualIP: web"] -.->|spec.clusterRef| P
```

Solid arrows show membership and the dotted arrow shows VIP placement. Each `LBCluster` references one target through `spec.targetRef`. Display `target/LB cluster/node name` to operators and use an immutable Agent UUID for authentication and status tracking.

### Target configuration flow for v1.0.0

```mermaid
sequenceDiagram
    participant A as Agent
    participant C as Controller
    participant S as Storage
    participant O as Operator / Octavia / REST
    O->>C: Request configuration change
    C->>C: Check ownership, conflicts and placement
    C->>S: Commit configuration and change history atomically
    S-->>C: Committed revision
    A->>C: Connect with mTLS and subscribe
    C->>A: Full snapshot and revision
    alt Applied to VPP and FRR
        A->>C: ACK revision
    else Failed
        A->>C: NACK revision and reason
    end
    C->>O: Aggregated results
    Note over A,C: Same process reconnects. A restarted Agent requires a full snapshot
    A->>C: Reconnect with last applied revision
    C->>A: Delta if base matches and history exists, otherwise full snapshot
```

## Release plan

| Version | Priority | Goal |
| --- | --- | --- |
| RC preparation | P0 | Fix Octavia package version normalization and decide v1.0 support policy |
| v1.0.0-rc.1 | P0 | Freeze features and test installation, upgrade, rollback and 10-minute loads with release artifacts |
| v1.0.0-rc.2 (if needed) | P0 | Fix release blockers and retest the corrected artifacts |
| v1.0.0 | P0 | Meet the production release criteria |
| v1.0.1 (if needed) | P0 | Ship backward-compatible fixes for issues found after release |
| v1.1.0 and beyond | P2 | Consider IPAM and automatic address allocation first |

P0 covers top priorities and mandatory release criteria. P1 covers production readiness work. P2 covers future candidates.

## RC preparation: required before tagging

- [x] Share [Octavia version normalization](scripts/octavia-version.sh) between [build and artifact verification](.github/workflows/build.yml). Map both `v1.0.0-rc.1` and `v1.0.0-rc1` to Python version `1.0.0rc1` while preserving Git and Helm tag conventions.
- [x] Added [regression tests](scripts/octavia-version-test.sh) for dotted and undotted RC, alpha and beta versions and stable releases. Locally confirmed RC wheel and sdist filenames from `uv build` match [release verification](scripts/release-verify.sh) expectations and verification rejects an empty release directory.
- [x] Decide v1.0.x security maintenance, v0.27.x transition coverage, backports and EOL in the [security policy](SECURITY.md). **Approved:** 12 months for v1.0.x through 2027-12-27 and 90 days for v0.27.x through 2027-03-27 from the v1.0.0 release date (2026-12-27), with the previously published v0.26.x deadline through 2027-03-27 retained and v0.25.x and older EOL.
- [x] Document SemVer and backward compatibility, retention of `arca.io/v1alpha1`, upgrade paths and known limitations in the [support matrix](docs/compatibility.md) and draft English and Japanese release notes. Added SemVer/backward-compatibility policy, retained `v1alpha1`, upgrade/rollback paths and known limitations; published [English](docs/release-notes-v1.0.0.md) and [Japanese](docs/release-notes-v1.0.0.ja.md) release notes with official support limited to verified deployment/database/scale combinations.

## v1.0.0-rc.1: Feature freeze and release artifact validation

- [x] Verify that the GitHub release is a prerelease with all required assets. Check signatures, checksums and SBOMs and pull the OCI Helm chart and RC-tagged images. Verified `v1.0.0-rc.1` as a published prerelease with 27 required assets; checksum manifest, SBOM JSON, Octavia wheel `1.0.0rc1`, OCI chart `1.0.0-rc.1`, image manifests and CI Cosign verification passed.
- [x] Using only published instructions and artifacts, test clean installs in Kubernetes Controller and Direct modes, across multiple clusters and under systemd on bare metal and VMs without Kubernetes. Create a VIP, verify traffic and delete it. Verified systemd quickstart and bare-metal/VM installs, Controller multi-cluster Agent-only Helm installs, REST/Octavia without Kubernetes, and Direct-mode kind quickstart in CI using v1.0.0-rc.1 artifacts.
- [x] Stage an upgrade from v0.27.0 to v1.0.0-rc.1 and roll back to v0.27.0. Check VIPs, ownership, routes and traffic in mixed Helm and systemd deployments. `staged-upgrade-tests.sh` upgraded Controller, systemd Agents and DaemonSet Agents within N/N-1 and rolled back to v0.27.0 with traffic preserved; `baremetal-vm-tests.sh` verified package upgrade/rollback and OS reboot recovery.
- [x] Run the [10-minute load test](test/e2e/proxmox/endurance-tests.sh) separately on etcd, PostgreSQL and MySQL. Require zero unexpected restarts or convergence failures. All three backends passed 600 s with 100 steady VIPs + 1 toggle, 120 changes each, zero unexpected restarts/NACKs/commit errors/convergence failures/misdeliveries (commit avg/p95: etcd 11.1/16.2 ms, PostgreSQL 10.3/12.2 ms, MySQL 12.8/18.0 ms).
- [x] Retest single and total Controller outages, storage failure, WAN partitions, backup restoration, Agent/VPP/FRR restarts, total backend failure and recovery, Operator failover, certificate rotation and revocation. `v025-recovery-tests.sh` passed all etcd/PostgreSQL/MySQL outage, storage, WAN, restore/restart scenarios with zero connection failures; `backup-restore-tests.sh`, `v023-security-tests.sh`, `v026-planned-shutdown-tests.sh`, `failure-tests.sh`, `ha-operator-tests.sh` and Kubernetes drain tests all passed.
- [x] Link each release criterion below to artifact versions, environment, outcome and test records. Once all pass, finalize the support matrix, maintenance dates and release notes. Recheck stable artifacts and signatures before publication. Linked criteria, artifact versions, environments and outcomes in [v1.0.0 Release Notes and Verification Evidence](docs/release-notes-v1.0.0.md) and [E2E lab](docs/e2e-lab.md); finalized support matrix, maintenance dates and English/Japanese release notes; stable artifact verification is enforced by the `v1.0.0` release workflow before publication.

### v1.0.0-rc.2 (if needed)

Limit changes to release blockers. Rerun failed tests, regression tests covering affected components and the 10-minute load test with corrected artifacts. Skip further candidates when all mandatory criteria pass.

## Parallel validation (P1)

These items carry over from v0.23.0. Defer official support until dedicated lab tests pass and assess them separately from IPv4 GRE4 release readiness.

- [ ] Run [Octavia](docs/octavia-compatibility.md) Tempest tests on OpenStack covering creation, updates, deletion and status resynchronization.
- [ ] Verify [IPv6 and dual-stack](docs/ipv6-dual-stack.md) connectivity, route withdrawal and re-advertisement per address family.

## Implementation history (v0.16.0–v0.27.0)

## v0.27.0: Compatibility, security and release preparation

- [x] Document compatibility guarantees and deprecation notice for REST, gRPC, CRDs, configuration and Helm values in the [compatibility policy](docs/compatibility.md). Specify upgrade paths and supported version skew from v0.25.x to v1.0.0. Clarify distribution and support for [legacy components](docs/legacy-components.md), including the old Controller. Added v0.27.0 compatibility/version-skew/deprecation policy (one-minor-at-a-time upgrade path v0.25.x → v0.26.x → v0.27.x → v1.0.0, N/N-1 skew only, REST/gRPC/CRD/config/Helm guarantees) and clarified that legacy v1 Controller, REST v1, gRPC ConfigSync and legacy Agent packages are not distributed or supported in v0.27.0.
- [x] Evaluate migration to `v1beta1` while preserving existing `v1alpha1` resources. Recommend Controller mode for new installations. Decide whether to change Helm defaults after testing upgrades and rollback on existing Kubernetes Direct deployments. Neither change is required for v1.0.0. Kept `arca.io/v1alpha1` as the sole served/storage CRD in v1.0.0 with no `v1beta1` migration now, recommended Controller mode for new installations, and kept Helm defaults (`operator.enabled: true`, `agent.source: kubernetes`) unchanged to preserve Kubernetes Direct upgrade/rollback compatibility; documented the decision and revisit trigger.
- [x] Update supported versions in [SECURITY.md](SECURITY.md) and publish security maintenance windows, backport rules, EOL and reporting contacts. Recheck dependencies and images for vulnerabilities, RBAC, socket permissions, certificate rotation and revocation. Updated supported versions (v0.27.x active, v0.26.x 90-day maintenance window, v0.25.x and older EOL), backport rules, EOL and GitHub Security Advisories contact; rechecked govulncheck/Trivy, RBAC, socket permissions, certificate rotation/revocation and target authorization.
- [x] Verify signatures and SBOMs for Operator, Controller and Agent images and signatures and checksums for binaries (including `arcalbctl`) and systemd packages. Publish the Helm chart via OCI and provide a versioned Octavia Python package. Added the Controller image build with SBOM/signing/image archive, signed checksum manifest covering binaries/systemd packages/image archives/chart/Octavia packages, Helm chart publication to `oci://ghcr.io/akam1o/charts` and versioned Octavia wheel/sdist (`0.27.0`).
- [x] Verify ordering from tag creation through artifact attachment, retries after failure and RC prerelease handling. Block stable publication if required artifacts are missing. Reworked release workflows to create an idempotent draft release, upload artifacts with `--clobber`, verify all required assets/SBOMs/image signatures/OCI chart/Octavia package and sign the checksum manifest before publishing; RC tags publish as prereleases and missing assets block stable publication via `scripts/release-verify.sh`.
- [x] Index installation, operations, API and development guides in both READMEs. Preserve existing links and provide Kubernetes and systemd quick starts covering first VIP creation, traffic checks and deletion. Indexed guides in both READMEs and added Kubernetes and systemd quick starts from artifact signature/checksum verification through first VIP creation, traffic verification and deletion.
- [x] **Acceptance:** A first-time user can reproduce every step from signature verification to VIP deletion with only the published instructions and candidate artifacts. Verified candidate package checksums, config validation, packaged Helm chart and Octavia wheel, and followed the systemd quick start (package install, etcd, mTLS Controller/Agents, target/cluster, first VIP, doctor, status, traffic, deletion and VPP/FRR cleanup) on the lab; added `kind-quickstart.sh` for candidate chart install/first VIP/deletion in CI and validated release verification gating and release workflow ordering.

## v0.26.0: CLI, configuration validation and planned shutdowns

- [x] **First issue:** Add `config validate` to [arcalbctl](cmd/arcalbctl/main.go). Use the Controller and Agent configuration loaders to detect unknown keys, missing required fields and invalid values before startup. Identify affected fields, redact secrets and exit nonzero on errors. Added `arcalbctl config validate --controller-config/--agent-config` using the strict loaders with field paths (`agent.unknownField`, `storage.type`, etc.), secret redaction to `[REDACTED]` and nonzero exit; unit and lab tests cover valid, unknown, duplicate, missing, invalid and secret cases.
- [x] Build on `agent list`, `report` and `vip list`. Add `doctor` checks for Controller connectivity, certificates and Agent synchronization. Expose desired and applied revisions and NACK reasons per VIP. Extend [diagnostic collection](scripts/collect-diagnostics.sh) to systemd deployments. Added `arcalbctl doctor` (certificate, connectivity, agent-sync, virtual-ips checks), `arcalbctl vip list --status` (desired/applied revision, inSync, NACK reasons, per-Agent state) and Kubernetes/systemd/mixed diagnostic collection with redacted configs, units, journal, status, metrics, VPP/FRR, config validation and doctor output.
- [x] Test graceful Controller and Agent shutdowns, Kubernetes node drains, systemd restarts and OS shutdowns. Include certificate rotation and planned database maintenance. Document when routes stay advertised or are withdrawn, the impact on existing and new connections and the recovery order. Controller graceful stop now ends long-lived Agent streams promptly (0-1 s). `v026-planned-shutdown-tests.sh` passed config validate/doctor/vip status, graceful Controller/Agent stop/restart, systemd restart, certificate rotation, planned etcd maintenance, lb04 OS reboot and systemd bundle with zero existing/new connection failures; `v026-kubernetes-drain-tests.sh` passed node drain (DaemonSet retained, 0 failures), graceful Agent pod restart (6 s, 0 failures) and Kubernetes bundle. Documented in [CLI Diagnostics, Configuration Validation and Planned Shutdowns](docs/planned-shutdown.md).
- [x] **Acceptance:** On Kubernetes and systemd, operators can follow the runbook to distinguish configuration errors from synchronization failures and verify routes and connectivity after planned downtime. Config validation errors, doctor check names, status revisions/NACK reasons, diagnostic bundles, shutdown behavior and recovery order are documented and verified on both deployment types.

## v0.25.0: Recovery under load and support scope

- [x] Use the representative v0.24.0 configuration to test single and total Controller outages, storage outages and WAN partitions separately. Set downtime and convergence limits in advance and assess existing and new connections separately. `v025-recovery-tests.sh` ran 100-VIP etcd/PostgreSQL/MySQL configurations with 15 s Controller/WAN and 30 s storage recovery limits, held storage outage 35 s and WAN partition 45 s, and used `recovery_traffic_probe.py` to measure existing keep-alive and new connections separately with 0 failures in every scenario.
- [x] Combine [backup restoration](docs/backup-restore.md) with Agent restarts. Prevent stale distribution and new advertisements before synchronization. Verify deleted VIPs stay deleted after recovery. All three backends blocked stale revision 110 against restored revision 109, reconciled to revision 111 with `forceSnapshot=true`, kept deleted VIPs absent, and a restarted lb04 with cleared VPP/FRR advertised 0 VIPs/routes before synchronizing to revision 113 in 2-5 s.
- [x] Monitor delivery latency, NACKs, last Agent sync and storage outages. Test whether operators can identify affected nodes from alerts and confirm recovery using the runbook. Added Controller/Agent delivery, NACK, last-sync/heartbeat/revision and storage-availability metrics, alert rules and runbooks; `controller_alert_eval.py` identified affected nodes in every scenario (disconnected Agents, both Controllers during storage outage, lb04 during WAN partition, lb03/lb04 restore NACKs) and conditions cleared after recovery.
- [x] **Acceptance:** Publish results and test evidence by deployment type, storage backend and scale in the [compatibility matrix](docs/compatibility.md). Define compatibility for APIs, CRDs and configuration. Exclude unverified combinations from official support. Updated the support matrix with per-deployment/storage/scale evidence and explicitly excluded OpenStack Tempest, IPv6/dual-stack, 500/1000 VIPs, Kubernetes Agent-only with SQL storage, other storage versions, REST/Octavia at 100-VIP scale and N-2 skew.

## v0.24.0: 10-minute Controller regression tests

The [v0.14.0 run at 200 VIPs](docs/performance.md) predates the Controller. Track changes across releases using a fixed representative configuration on the current distribution path.

- [x] **First issue:** Isolate the `kubectl` dependencies in the [endurance test](test/e2e/proxmox/endurance-tests.sh). Run traffic and periodic changes for 600 seconds with two Controllers and two systemd Agents. Measure revision commit, each Agent's ACK and the observed traffic change separately. Fail the run on missing measurements. The legacy kubectl soak test moved to `legacy-kubernetes-endurance-tests.sh`; the new script runs Controller A/B on `pve01`, two systemd Agents on `lb03`/`lb04`, and a client driver that records REST commit, per-Agent ACK and observed traffic change on one clock, failing on missing measurements, NACKs, restarts or misdeliveries. Controller Prometheus metrics expose storage commit latency/errors and Agent apply results.
- [x] Run the same representative configuration for 10 minutes each on etcd, PostgreSQL and MySQL. Record distribution latency, NACKs, database write latency and per-process CPU and RSS. All three backends passed 600 s with 100 steady VIPs plus one toggle VIP and 120 changes: commit avg/p95 11.8/15.0 ms (etcd), 10.2/13.3 ms (PostgreSQL), 12.4/15.7 ms (MySQL); zero NACKs and commit errors; 240 applied ACKs per backend; Controller CPU <=0.007 cores, peak RSS <=38.8 MB; Agent CPU <=0.013 cores, peak RSS <=53.6 MB. Starting two Controllers against fresh MySQL exposed a concurrent migration race, fixed with an advisory-lock migration lock and concurrent-start integration tests.
- [x] **Acceptance:** Verify zero unexpected restarts, convergence failures, stale routes or misdeliveries. Publish test conditions and results. All runs had zero unexpected restarts, steady/transition traffic failures, misdeliveries, missing routes or stale toggle VIP/route; conditions and results are published in [Performance and Scalability Verification](docs/performance.md) and [E2E Verification Environment](docs/e2e-lab.md).

## v0.16.0: Controller, storage interface and etcd

- [x] Implement a common storage API and dedicated arca-lb etcd backend separate from the [legacy v1 Controller](docs/legacy-components.md). Never access Kubernetes' internal etcd directly. Distribute only committed changes and distinguish failed reads from intentional deletion of all VIPs. Added `internal/controller/store` (atomic revisioned `Commit`, watch, idempotent `ImportSnapshot`), dedicated etcd backend under `/arca-lb/controller/v1` and in-memory test backend; failed reads return errors and never become empty snapshots, while intentional VIP deletion does send an empty snapshot. See [Controller, Storage Interface and Dedicated etcd](docs/controller-v2.md).
- [x] Manage `DeploymentTarget` (type and region) and `AgentRegistration` (UUID, target and authentication identity) in the Controller. Import existing CRDs idempotently through the Operator, map missing `targetRef` values to the original Kubernetes cluster and preserve `clusterRef` and ownership. Controller stores targets, LB clusters, VIPs, registrations and reports; Operator `ControllerImportReconciler` imports on CRD changes/periodically, maps missing `LBCluster.spec.targetRef` to the configured Kubernetes target, preserves `clusterRef` and source ownership, and repeated imports do not advance revision.
- [x] Define an Agent-initiated bidirectional gRPC stream using Protocol Buffers. Match mTLS identities to registered nodes and cluster membership to authorize configuration access and status reports. Added `api/proto/controller/v1/controller.proto` / `pkg/controllerapi/v1` with `ManagementService` and `AgentService.Enroll/Stream`; enrollment binds immutable UUID to mTLS identity, streams receive only their cluster snapshot, ACK/NACK/heartbeats are revision-specific, and Agent certificates cannot call management APIs or update another Agent's report.
- [x] **Acceptance:** Use a test client to verify enrollment, initial full snapshots, revision-specific ACK/NACK and heartbeats. Reject node impersonation and rebuild configuration from the same placement after a Controller restart. Go mTLS test client passed enrollment, snapshot isolation, ACK/NACK, heartbeat/resync, impersonation and cross-cluster rejection; real etcd integration test passed Controller restart rebuilding the same placement and post-restart revision delivery.

## v0.17.0: PostgreSQL, MySQL and shared tests

- [x] Commit SQL configuration updates and change history in one transaction. Define consistent compare-and-swap, idempotency, revision-ordered notifications, pagination and full resynchronization after history loss across backends. Added `sqlstore` with embedded MySQL/PostgreSQL migrations and shared Store semantics: `ExpectedRevision` CAS, `IdempotencyKey` replay/key-reuse rejection, atomic failed-batch rollback, revision-ordered `ListChanges` pagination, `ChangesSince`, `PruneChanges` + `ErrHistoryLost` full-snapshot fallback, and Controller watch resync on history loss. See [Controller, Storage Interface and Dedicated etcd](docs/controller-v2.md).
- [x] **Acceptance:** Run the same tests on all three backends. Only one conflicting write succeeds, failed changes never reach Agents and configuration converges after reconnects and schema migrations. Shared `internal/controller/store/testsuite` passed on real etcd, MySQL 8.4 and PostgreSQL 16 (plus memory): CAS conflict, failed batch not applied, failed/conflicting commits not sent to Agent streams, history pagination/ordering, history-loss fallback, idempotent migrations, and reopen persistence for MySQL/PostgreSQL/etcd.

## v0.18.0: Stateless Agent migration

- [x] Bind the Agent UUID to the mTLS certificate identity and verify registered target and LB cluster membership. Confirm that identically named nodes cannot fetch another target's configuration or overwrite each other's status. Controller enrollment binds UUID to certificate identity and reuses identity-matched registration; stateless Agent config uses UUID/certificate identity; server tests verify same node names on different targets get isolated snapshots/UUIDs/reports and cross-target impersonation is rejected.
- [x] Migrate nodes incrementally with one configuration source per node. Replace Agent CRD watches, direct status writes and capability Leases with Controller distribution, status reporting and capability negotiation. Prevent duplicate application and unintended `LBCluster` deactivation during migration. Added `agent.source: kubernetes|controller`; Controller source opens no Kubernetes client/status updater/Lease/watcher and negotiates capabilities via Enrollment/Hello. Operator LBCluster controller accepts Controller `AgentRegistration` with `controller-source` capability as an alternative to capability Leases during migration.
- [x] Retire the local database. ACK successful application to VPP and FRR. NACK failures with a reason and recover from partial application using the previous good configuration in memory. Always request a full snapshot at startup. Controller-source Agent opens no bbolt DB, keeps last good snapshot in memory, validates/applies snapshots with rollback, ACKs APPLIED/NACKs FAILED with revision, and requests a full snapshot at startup.
- [x] **Acceptance:** Run without a database or Kubernetes API credentials. If only the Agent restarts while Controllers are unreachable, inspect retained VPP and FRR state and wait without bulk deletion. After a node reboot loses configuration, suppress new advertisements until full synchronization and health checks succeed. Tests verify stateless startup with unreachable Controller performs no dataplane/router mutations and retains state; health-checked VIPs do not advertise until probes succeed; reboot/full-sync path starts with empty memory state. See [Stateless Controller-Stream Agent](docs/stateless-agent.md).

## v0.19.0: Controller availability and delta synchronization

- [x] Simulate a WAN partition at one site. Keep routes advertised during isolation alone and withdraw them locally on total backend failure. Verify continued updates elsewhere and automatic resynchronization on recovery. Stateless Agent keeps VPP/FRR and advertised routes during Controller outage; local health-check failure withdraws routes locally via Applier; active-active replicas continue serving other sites; reconnect reconciles from current revision.
- [x] Run two active Controllers. Compare revisions across replicas and prevent duplicate deliveries or reports from stale sessions from rolling back applied state. Shared storage watch delivers each revision once to the stream's replica; monotonic per-Agent session epochs in shared storage reject stale session/revision reports across replicas; tests cover commit on replica B delivered to stream on replica A and stale stream A rejected after stream B applies.
- [x] Reconnect with exponential backoff and jitter. Send deltas for matching base revisions and fall back to full snapshots on mismatch or missing history. Added `ConfigDelta` protobuf and Agent delta application; Controller sends cluster-scoped deltas from change history when base matches, and full snapshot on startup, mismatch, history loss, target/cluster policy change or history read failure; Agent reconnect uses jittered exponential backoff.
- [x] **Acceptance:** Test single and total Controller outages, storage failure and Kubernetes API disconnection separately. Suspend commits during storage outages while running Agents maintain forwarding. Verify configuration and status convergence after recovery and zero cross-cluster deliveries. Record reconnection and convergence times. Tests cover single Controller outage reconnect via delta (observed under 1s with 10-30ms test backoff), active-active outage continuity, storage outage commit failure/heartbeat unchanged/recovery delta convergence, Kubernetes-API-free stateless Agent, stale-session rejection and same-node-name/different-target isolation. See [Controller Availability and Delta Synchronization](docs/controller-availability.md).

## v0.20.0: Bare metal and VM deployments

- [x] Register Agents on `BareMetal` and `VM` deployment targets and verify placement using the same `VirtualIP` schema as Kubernetes. Added direct management RPCs (`UpsertLBCluster`/`DeleteLBCluster`/`ListLBClusters`, `UpsertVirtualIP`/`DeleteVirtualIP`/`ListVirtualIPs`), `arcalbctl`, and server/lab tests for both target types using the shared placement validation.
- [x] Distribute Controller and Agent packages, systemd units and connection examples. Document external storage, certificates, VPP and FRR prerequisites, socket permissions and startup order. Install without Kubernetes. `make packages` and the release workflow produce `arcalb-controller`/`arcalb-agent` archives with units, installers and examples; see [Bare Metal and VM Deployments](docs/bare-metal-vm.md).
- [x] Authenticate each node. Enforce access on the control plane so nodes can only read their cluster's configuration and report their own status. Reject cross-cluster reads and status writes. One mTLS identity maps to one registration/placement (explicit UUID cross-cluster enrollment rejected), streams are cluster-scoped, cross-cluster revisions send no message, and Agent certificates cannot call `ManagementService` or another node's stream/report.
- [x] **Acceptance:** On both physical hosts and VMs outside Kubernetes, reproduce installation, VIP creation, updates and deletion, automatic recovery after OS reboot, package upgrades and rollback. `baremetal-vm-tests.sh` verifies physical `pve01` packages/systemd/CRUD/upgrade/rollback, external etcd without Kubernetes, and VPP 25.10/FRR 10.7 systemd Agents on `lb03`/`lb04` with real GRE4 traffic, full OS reboot recovery (new boot ID; VIP applied and traffic restored in seconds), and package upgrade/rollback preserving config, UUID and revision. Full OS reboot is not run on the shared Proxmox host `pve01`; see [E2E Verification Environment](docs/e2e-lab.md).

## v0.21.0: Management across Kubernetes clusters

- [x] Register a `DeploymentTarget` per remote Kubernetes cluster and install only the Agent via Helm. Place multiple LB clusters on one target and reuse node names on another. Verify isolation of configuration, routes and status. The Helm chart supports `operator.enabled=false`, `agent.source=controller`, `--skip-crds`, node-local certificates and optional cluster auto-resolution; node-overlap validation is scoped by target; lab verified two k3s clusters, three LBClusters and reused node names.
- [x] Show last synchronization time and status freshness during management outages. On reconnection, reconcile against current configuration and remove routes and VPP entries for VIPs deleted during the outage. Added `lastSyncUnixNano`, `fresh`, `statusAgeSeconds` to reports, Controller `statusFreshness`, Agent `/status` with connected/last-sync/freshness fields, and delta/full-snapshot deletion reconciliation; see [Management Across Kubernetes Clusters](docs/multi-k8s.md).
- [x] **Acceptance:** Manage two independent remote Kubernetes clusters from one control plane. Disconnect one management link, verify continued traffic there and successful updates in the other cluster, then confirm automatic convergence after reconnection. `multi-k8s-tests.sh` verified Agent-only Helm installs on `tokyo-k8s`/`osaka-k8s`, cluster A update in 1 s during cluster B isolation, stale status in 0–5 s while B forwarding continued, and automatic removal of the VIP deleted during the outage in 0–1 s after reconnect (5 s total convergence).

## v0.22.0: OpenStack integration and REST API

- [x] Connect the Octavia driver and authenticated REST API directly to the Controller. Test VIP creation, updates, deletion, status queries and retries without Kubernetes. Added the mTLS HTTPS REST API (`rest.listenAddress`, `rest.allowedIdentities`) with CRUD/status/revision endpoints, annotations in the store/proto, identity-derived ownership (`rest:<identity>`), `Idempotency-Key`/CAS retries, and Octavia driver `connection_mode = controller` using a direct Controller REST client and status watcher. See [Authenticated Controller REST API and Direct Octavia Integration](docs/controller-rest.md).
- [x] **Acceptance:** Apply the same placement rules to Operator, Octavia and REST requests. Reject cross-owner changes and deletions and prevent duplicate creation on retries. Operator `ImportSnapshot`, gRPC management, REST and Octavia share placement validation and ownership enforcement; REST/gRPC/Operator reject cross-owner mutations and REST retries/duplicate creates are idempotent or conflict without duplicating VIPs. `rest-octavia-tests.sh` passed without Kubernetes against Controller `v0.22.0-rc1`, external etcd and two systemd VPP/FRR Agents with real GRE4 traffic, Octavia driver updates/retries/deletion and REST/gRPC cross-owner checks.

## v0.23.0: Security, disaster recovery, compatibility and upgrades

- [x] Restore backups of each backend in a separate environment. Reconcile ownership, registrations and revisions against running configuration before resuming distribution to prevent stale updates. Record recovery time and potential data loss. Added `ReconcileRestore` / `arcalbctl restore reconcile`, `forceSnapshot`/`minimumRevision` revision fencing, stale-snapshot blocking for Agents ahead of a restored Controller, invalid-registration cleanup and ownership/tombstone preservation. `backup-restore-tests.sh` restored etcd, MySQL and PostgreSQL backups into separate environments, blocked stale snapshots and recorded recovery to the reconciled revision in 4 s / 8 s / 5 s with lost update window `(4,5]`. See [Backup, Restore and Reconciliation](docs/backup-restore.md).

- [x] Combine target-level authorization with `LBCluster` namespace and VIP range restrictions. Reject placement on another tenant's target and changes to that tenant's Agent registrations. Added `authorization.targetPolicies` for management and REST identities, filtering lists by authorized targets, and applying checks to targets, clusters, VIPs, snapshots, Agent registrations/reports and revocations. `v023-security-tests.sh` verified gRPC and REST isolation between tenants.
- [x] Test Agent enrollment, certificate rotation and revocation, and node retirement across all deployment types. Reject reconnects with revoked credentials, impersonation of another cluster, unauthorized configuration reads and status writes. Added leaf certificate fingerprints, automatic rotation with old-fingerprint revocation, revocation tombstones (`RevokeAgentRegistration` / `arcalbctl agent revoke`) and active-stream rejection. Unit tests and `v023-security-tests.sh` verified rotation, old-certificate rejection and retirement on Kubernetes/VM/BareMetal paths.
- [x] Specify supported Operator, Controller and Agent versions, upgrade order and the allowed version skew period. Test staged upgrades and rollback with a mix of DaemonSet and systemd Agents. Documented N/N-1 support and a 7-day skew window in [Compatibility, Version Skew and Upgrade Policy](docs/compatibility.md); `staged-upgrade-tests.sh` upgraded Controller, systemd Agents and Helm DaemonSet Agents in stages from v0.22.0 to v0.23.0-rc1 and rolled back with traffic preserved.

- [x] Keep `v1alpha1` per the [CRD policy](docs/crd-validation.md). Document compatibility for existing manifests, defaults, status and Helm values, including deprecation notice periods. v0.23.0 keeps served/storage `v1alpha1`; compatibility and two-minor-release deprecation notice policy are documented and legacy v0.12.0 Helm values are rendered by `chart-test.sh`.
- [x] Upgrade sequentially from v0.12.0 using Helm and test rollback to the previous version at each step. Record CRD and VIP retention, traffic disruption and missing or stale routes. `helm-upgrade-tests.sh` installed v0.12.0 over the lab CRDs/VIPs, upgraded sequentially through every release to v0.23.0-rc1, rolled back to the previous release at every step (then re-applied for the next step), probed traffic and verified CRD/VIP/LBCluster UIDs, VPP/FRR routes and traffic continuity: maximum probe gap was 1420–1428 ms with no missing/stale routes after readiness.

## Implementation history (v0.8.0–v0.15.0)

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
- [x] Run endurance tests to detect resource leaks and performance degradation. Added `test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh` and ran a 600 s soak with continuous traffic; results, thresholds, and resource-growth summary are in [Performance and Scalability Verification](docs/performance.md).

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

- [x] Minimize RBAC permissions, container privileges and capabilities, and VPP API socket access. Tightened Operator/Agent RBAC verbs (enforced by `config/rbac/role_test.go`), Agent now runs non-privileged with read-only rootfs, all capabilities dropped except minimal `DAC_OVERRIDE` (FRR vty socket) and `NET_RAW` (ping health checks), RuntimeDefault seccomp and explicit `/run/vpp` `/run/frr` `/var/lib/arca-lb` mounts; verified in Proxmox lab.
- [x] Provide NetworkPolicy examples, software bills of materials (SBOMs), and signed container images. Added `deploy/kubernetes/networkpolicy-examples.yaml` and Helm optional policy, CycloneDX SBOM generation and keyless Cosign signing in release workflow, with verification commands in [Security Hardening](docs/security.md).
- [x] Document vulnerability reporting contacts and response procedures in `SECURITY.md`.

**Exit criteria:** Document supported configurations and features. Verify reproducible installation, upgrade, and rollback procedures in supported environments.

## v0.13.0: Data-plane partitions

In [failure test 10](docs/ha-recovery.md), the route through LB1 remained advertised when the client dropped traffic to LB1. First establish where the failure is visible.

- [x] Add a second vantage point to `failure-tests.sh` to distinguish client isolation from node-wide forwarding failure. Record per-path reachability, BGP paths and the duration of new connection failures. Added temporary GRE4 vantage VIP (`10.80.0.105`) reachable from client and peer/backend02; test 10 records client/peer isolation (paths, BGP, 39s/38s failure durations, no withdrawal); tests 11-12 record node-wide forwarding/VPP failures. See [Data-Plane Partitions and Path Exclusion](docs/data-plane-partitions.md).
- [x] Compare external probes with node forwarding state. Define automatic withdrawal and recovery criteria, document manual exclusion and check which failures BFD can detect. Criteria, manual BGP-level exclusion, and BFD coverage assessment documented in [Data-Plane Partitions and Path Exclusion](docs/data-plane-partitions.md).
- [x] Verify that only LB1 is excluded when its forwarding fails, new connections succeed through LB2 and LB1 re-advertises after recovery. Add regression tests ensuring isolated client or monitoring failures alone never trigger withdrawal. Test 10 holds client-only/monitoring-only isolation 35s (> reconcile interval) with no withdrawal; test 11 manual BGP exclusion withdraws only LB1 and LB2 serves; test 12 VPP failure automatically withdraws only LB1 (25s to BGP withdrawal, 26s new-connection failure, 56s total recovery) and LB1 re-advertises after VPP resume.

## v0.14.0: Bulk changes and recovery time

[v0.11.0 measurements](docs/performance.md) showed an Agent restart at 200 VIPs, delayed status updates at 500 and an OOM kill at 1,000.

- [x] Repeat the 100 and 200 VIP runs in the same lab. Record restart reasons, peak RSS, API writes and convergence time. 100 VIP create 36s / 922 status writes; 200 VIP 3 cycles: create 64-72s, update 16-33s, delete 42-43s, peak RSS 71.5-85.7 MB, zero restarts, API status writes recorded in [Performance and Scalability Verification](docs/performance.md).
- [x] Reduce redundant status writes, verify that healthy observations stay within their TTL and measure stale route withdrawal time on restart. Agent skips equivalent status writes within TTL/2 and duplicate HealthCheckReady writes; 100 VIPs idle 130s stayed `ConfigInSync=True` with fresh observations; `restart-recovery-tests.sh` measured 50/200 stale VIP cleanup in 10s/11s with zero remaining routes/VPP VIPs.
- [x] Run three create/update/delete cycles with 2 vCPUs and 4 GiB per LB, 200 VIPs and two backends per VIP. Target zero unexpected restarts and convergence within 120 seconds per operation. Benchmark 500 and 1,000 VIPs separately by configuration and publish only passing sizes as supported limits. 3 cycles passed with zero unexpected restarts and max convergence 72s (<120s). 500 VIP create did not converge in 240s; 1,000 VIP OOMKilled at 512 MiB. Published supported range for this lab configuration: 100 and 200 VIPs (200/400 backends).

## v0.15.0: Managing multiple LB clusters

For example, one Operator manages `public` and `internal` LB clusters with explicit placement per VIP. Start within one Kubernetes cluster and restrict each node and each VIP to one LB cluster.

- [x] Design the API alongside v0.13.0. Proposed: an `LBCluster` CRD defines node membership, allowed namespaces and VIP ranges; `VirtualIP.spec.clusterRef` selects the cluster. Reject unknown references, unauthorized placement, overlapping node membership and conflicting VIP addresses. Added cluster-scoped `LBCluster` CRD, immutable `VirtualIP.spec.clusterRef`, shared placement policy, optional admission webhooks and Operator `Ready=False` reasons (`UnknownCluster`, `NamespaceNotAllowed`, `AddressOutOfRange`, `NodeOverlap`, `AddressConflict`, `ClusterInactive`). See [Multiple LB Clusters](docs/multi-cluster.md).
- [x] Map existing VIPs without a reference exclusively to `default`, representing the original nodes. Block multi-cluster activation until all Agents are upgraded to prevent legacy Agents from applying unrelated VIPs. Implicit `default` owns unclaimed nodes for legacy VIPs; v0.15 Agents publish `arcalb-agent-<node>` capability Leases and non-default clusters stay `Active=False` (`AgentsNotUpgraded`) until every Agent Pod reports a fresh Lease.
- [x] Scope Agent VPP configuration, FRR advertisements, health checks and Operator status aggregation to cluster membership. Expose ready nodes, VIP counts and failures per cluster. Define Octavia placement and defaults. Agent watches `LBCluster`, filters VIPs, withdraws/removes foreign retained state, and Operator filters `agentStatuses` to cluster nodes; `LBCluster.status` exposes ready nodes, VIP/failure counts and per-node readiness. Octavia adds `default_cluster_ref` (default `default`) and flavor metadata `cluster_ref`.
- [x] Reject deletion of in-use clusters and direct VIP reassignment. Test migration by confirming withdrawal and VPP cleanup before advertising at the destination. `clusterRef` is immutable in CRD CEL and webhook; in-use `LBCluster` deletion is rejected by webhook and blocked by finalizer (VIPs keep serving). `multi-cluster-tests.sh` verified migration withdraws source VPP/FRR before destination advertisement.
- [x] **Acceptance:** Run concurrent VIP creation, updates and deletion across two clusters of two nodes each. Require zero foreign VPP entries or BGP advertisements. Verify traffic, routes and status remain healthy in one cluster throughout total failure and recovery of the other. Proxmox lab passed with `default` (lb01/lb02) and `internal` (lb03/lb04): 10 VIPs per cluster created/updated/deleted concurrently with zero foreign VPP/FRR state, traffic/routes healthy in both, invalid placements rejected, and default traffic/routes/status remained healthy while both internal nodes were stopped and after recovery.

## v1.0.0: Release criteria

- [x] Supply all required artifacts and publish signature, checksum and SBOM verification instructions, English and Japanese quick starts and the security support window. Published signed Operator/Controller/Agent images with SBOMs, signed checksum manifest, Helm OCI chart, versioned Octavia package, verification commands in [Security Hardening](docs/security.md), bilingual quick starts and [SECURITY.md](SECURITY.md) windows (v1.0.x through 2027-12-27, v0.27.x through 2027-03-27).
- [x] Pass shared conformance and restore tests on all three backends. Verify management without Kubernetes and test disconnects, restarts and full synchronization with no Agent database. Shared etcd/PostgreSQL/MySQL tests, `backup-restore-tests.sh`, `v025-recovery-tests.sh`, `baremetal-vm-tests.sh`, `multi-k8s-tests.sh`, `rest-octavia-tests.sh` and `v026-planned-shutdown-tests.sh` passed on v1.0.0-rc.1.
- [x] Test identically named nodes on different targets. Demonstrate configuration and status isolation both within a target hosting multiple LB clusters and across targets, and verify WAN partition recovery. `multi-k8s-tests.sh` verified two clusters, three LBClusters, reused node names, isolation, status freshness and WAN/management partition recovery on v1.0.0-rc.1.
- [x] Test Controller failover, total outage and recovery. Verify that Agents maintain forwarding and routing without direct Kubernetes API access and converge to current configuration after recovery. `v025-recovery-tests.sh` verified single/total Controller outage, storage outage, WAN partition and restore on all three backends; `multi-k8s-tests.sh` and stateless Agent tests verified forwarding without Kubernetes API access and convergence after recovery.
- [x] Verify installation, upgrades and recovery on local and remote Kubernetes, bare metal and VMs. Test authorization across clusters, forwarding during management outages and synchronization after reconnection. `baremetal-vm-tests.sh`, `multi-k8s-tests.sh`, `staged-upgrade-tests.sh`, `v023-security-tests.sh` and kind quickstart CI passed on v1.0.0-rc.1.
- [x] Verify migration from a single cluster, isolation between LB clusters and consolidation into `default` before downgrading to a legacy release. `multi-cluster-tests.sh` and `multi-k8s-tests.sh` verified cluster isolation and migration/cleanup; legacy v1 components are not distributed in v1.0.0 and migration to Controller v2 is documented.
- [x] Publish API backward compatibility and deprecation policies. Published SemVer/backward-compatibility, API/CRD/configuration compatibility, retention of `v1alpha1`, upgrade/rollback paths, deprecation notice period and known limitations in [Compatibility](docs/compatibility.md).
- [x] Pass the main recovery tests and 10-minute load tests on representative configurations. v1.0.0-rc.1 passed 600 s endurance tests on etcd/PostgreSQL/MySQL, v0.25 recovery/restore tests, backup restore, security, planned shutdown, failure and HA Operator tests.
- [x] Publish configurations, workloads and results. Explicitly identify long-term stability and operating limits as unverified. Published conditions/results in [E2E lab](docs/e2e-lab.md), [Performance](docs/performance.md) and [v1.0.0 Release Notes](docs/release-notes-v1.0.0.md); 72-hour stability and 500/1,000-VIP scale are explicitly listed as unverified.
- [x] Resolve all critical vulnerabilities. `govulncheck ./...` reported no vulnerabilities and CI Trivy scans passed with no fixable CRITICAL/HIGH on Operator, Controller and Agent images for v1.0.0-rc.1; no open critical advisories.
- [x] Validate monitoring, alerts, and recovery procedures. `v025-recovery-tests.sh` verified delivery/NACK/last-sync/storage metrics, alert rules and affected-node identification; observability tests and runbooks are documented in [Observability](docs/observability.md).
- [x] Pass installation, upgrade, and rollback tests. `baremetal-vm-tests.sh`, `staged-upgrade-tests.sh`, `multi-k8s-tests.sh`, kind quickstart CI and Helm chart tests passed on v1.0.0-rc.1.
- [x] List supported Kubernetes, VPP, FRR, and Octavia versions. Listed verified versions (Kubernetes 1.28+ with k3s v1.37.4 lab, VPP 25.10, FRR 10.7, OpenStack Octavia Zed+ compatibility scope with Tempest P1 deferred) in [Compatibility](docs/compatibility.md), [Installation](docs/installation.md) and quick starts.
- [x] Pass CI and release tests and update the core English and Japanese documentation. PR #161 and v1.0.0-rc.1 tag workflows passed (lint, vet, race tests, codegen, protobuf, govulncheck, Trivy, Helm chart, Octavia 186 tests, kind E2E/quickstart); English/Japanese docs, quick starts, release notes and security/compatibility policies updated.

## v1.x and beyond

Evaluate each candidate against user demand, overlap with existing functionality, and VPP support.

| Proposed version | Candidates |
| --- | --- |
| v1.1 | IPAM and automatic address allocation from pools |
| v1.2 | Optional Local Operators watch `LoadBalancer` Services, EndpointSlices and Gateway API resources (TCPRoute and UDPRoute) and sync them to the Controller, which owns placement and conflict detection |
| v1.3 | Automatic failover between LB clusters |
| v1.4 | Multi-VRF and stronger tenant isolation |
| v1.5 | Multi-region routing and Anycast |
| v1.x (unscheduled) | Evaluate central plus Regional Controllers for large or geographically distributed deployments (P1) and independent control planes per Kubernetes cluster for fully isolated environments (P2) |
| Unscheduled | BFD, weighted backends, extended session persistence, topology-aware routing, Terraform provider and web dashboard |

## Final load testing after v1.5 feature completion

- [ ] Scale from 100 to 200, 500 and 1,000 VIPs with two backends per VIP on all three storage backends. Run three create/update/delete cycles and measure convergence times and operating limits per configuration.
- [ ] Run continuous traffic and periodic updates for 72 hours at the largest passing scale of a representative configuration. Require zero unexpected restarts or convergence failures. Publish RSS, FD, goroutine and p99 trends and sizing recommendations.

Through v1.0.0, development focuses on Layer 4 reliability and operations. Layer 7 proxying, TLS termination, and a custom web UI are out of scope for these releases.
