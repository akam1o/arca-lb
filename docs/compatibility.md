# Compatibility, Version Skew and Support Matrix (v0.27.0)

[English](./compatibility.md) | [日本語](./compatibility.ja.md)

This document defines supported versions, the upgrade order, allowed version
skew, API/CRD/configuration compatibility, the official support matrix with
validation evidence, and the deprecation policy for manifests, defaults,
status, Helm values and configuration.

## Supported versions and skew

| Component | Supported with Controller v0.27.0 | Notes |
| --- | --- | --- |
| Controller | v0.27.x, v0.26.x | Storage schema and gRPC/REST APIs are backward compatible within this window |
| Operator | v0.27.x, v0.26.x | Older Operators may omit newer optional fields but remain valid |
| Agent (DaemonSet or systemd) | v0.27.x, v0.26.x | Agent protocol is compatible; older Agents ignore newer optional fields |
| Octavia driver | v0.27.x, v0.26.x | Both Kubernetes CRD mode and Controller REST mode remain supported |
| CRD API | `arca.io/v1alpha1` | Served and storage version; no conversion webhook required |

**Skew window:** a mixed `N` / `N-1` deployment is supported for staged rollout
or rollback for up to **7 days** (or until the next Controller minor upgrade,
whichever comes first). Running `N-2` components with an `N` Controller is not
supported. New v0.27 changes are documentation/release-process/CLI-compatible and add no required wire or CRD fields; the Controller rejects
no valid v0.26 request.

### Upgrade paths from v0.25.x to v1.0.0

Upgrade one minor version at a time within the `N` / `N-1` skew window. Directly
mixing v0.25.x components with a v0.27.x or v1.0.0 Controller is not supported;
run the intermediate release or use backup/restore with reconciliation.

| From | To | Supported path | Notes |
| --- | --- | --- | --- |
| v0.25.x | v0.26.x | Rolling Controller → Operator → Agents → Octavia | Backup storage first; verify CRD/VIP/traffic after each stage |
| v0.26.x | v0.27.x | Rolling Controller → Operator → Agents → Octavia | v0.27 is artifact/policy/CLI preparation; storage/CRD schema unchanged |
| v0.25.x | v1.0.0 | v0.25.x → v0.26.x → v0.27.x → v1.0.0 | One minor at a time; N/N-1 skew only |
| v0.27.x | v1.0.0 | Rolling upgrade within N/N-1 | Release-artifact validation applies to v1.0.0-rc.1 |

Rollback is supported in reverse order within the same N/N-1 window. Keep a
storage backup from before the first upgrade step and remove configuration keys
unknown to the rollback target before starting older binaries. Release
candidates (`-rc.N`) use the same compatibility rules and are published as
prereleases; stable publication is blocked until all required assets and
signatures are verified.

### Upgrade order

1. **Back up storage** (etcd snapshot, MySQL dump or PostgreSQL dump). See
   [Backup, Restore and Reconciliation](./backup-restore.md).
2. **Upgrade Controller replicas one at a time.** Storage migrations are
   idempotent and serialized with an advisory lock across active-active
   replicas sharing the same storage.
3. **Upgrade the Operator** (if Kubernetes CRD import is used). Existing
   `LBCluster`/`VirtualIP` CRDs and status remain valid.
4. **Upgrade Agents** in a rolling manner: systemd nodes one node at a time,
   then Kubernetes DaemonSet pods via Helm. Both deployment types may run
   together during the skew window.
5. **Upgrade the Octavia driver package** on Octavia API hosts and restart the
   API service.

### Rollback order

Roll back in the reverse order where possible: Octavia driver, Agents, Operator,
then Controller. Within the supported `N` / `N-1` skew window the previous
version reads the same storage and CRD schema. Configuration parsing is strict:
remove any configuration fields introduced after the target rollback version
before starting the older binary. If a new Agent certificate rotation or
restore-reconciliation revision fence was performed, verify Agent enrollment and
reports after rolling back to an older Controller (older Controllers do not
enforce certificate fingerprints or restore fencing).

## API, CRD and configuration compatibility

- **gRPC (`controller/v1`)**: additive-only changes within the supported skew
  window; field numbers are never reused. Agents and management clients may
  ignore unknown fields.
- **REST (`/api/v1`)**: additive endpoints and response fields; existing
  ownership (`rest:<identity>`), idempotency and error semantics are preserved.
  New optional request fields are ignored by older servers only if they do not
  reject unknown JSON; clients should use the documented fields for the target
  server version.
- **CRD (`arca.io/v1alpha1`)**: existing manifests, `spec` defaults, status
  fields and `kubectl` print columns remain valid. New fields are optional and
  additive; status additions are backward compatible and clients must ignore
  unknown status fields. `LBCluster.spec.targetRef` and
  `VirtualIP.spec.clusterRef` remain immutable. A future `v1beta1` requires both
  versions served, conversion tests and a documented storage migration.
- **Controller configuration**: YAML parsing is strict. New settings are
  optional and defaulted; existing `deploy/config/controller-v2.yaml` keys keep
  their behavior. v0.26 adds `arcalbctl config validate`, `doctor` and
  `vip list --status` without changing configuration keys; see
  [CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).
- **Agent configuration**: strict YAML with `controller.*`, `dataplane.*`,
  `routing.*` and `metrics.*` unchanged within the skew window.
- **Helm values**: additive with defaults; v0.12.0–v0.24.0 values remain
  accepted (validated by `test/helm/chart-test.sh`).
- **Octavia driver**: both Kubernetes CRD mode and v0.22+ Controller REST mode
  remain supported; existing `octavia.conf` options remain valid.

### Deprecation notice period

- Removing or renaming a CRD field, Helm value, CLI flag, status field, REST
  field or configuration key requires a deprecation notice of at least **two
  minor releases** (or six months, whichever is longer) and a migration note in
  the release notes.
- Deprecated fields remain accepted and functional during the notice period.
- Deprecation notices are recorded in this document, the API reference and the
  release notes.

## Support matrix and validation evidence

The matrix below is the official support scope for v0.27.0. A combination is
officially supported only when it appears with validation evidence. Results are
from the Proxmox lab and automated suites; exact conditions and measurements are
in [E2E Verification Environment](./e2e-lab.md) and
[Performance and Scalability Verification](./performance.md).

| Deployment type | Configuration source / storage | Scale verified | Evidence | Support status |
| --- | --- | --- | --- | --- |
| systemd bare metal/VM | Controller v2, two active-active Controllers + two systemd Agents; etcd 3.5.17 | 100 steady VIPs + 1 toggle VIP | v0.24.0 600 s regression; v0.25.0 single/total Controller outage, storage outage, WAN partition, restore + Agent restart, 100 VIPs; v0.26.0 config validate, doctor, planned shutdown/restart/reboot; v0.27.0 candidate artifact quickstart (signature/checksum/chart/Octavia checks, first VIP, traffic, deletion) | Supported |
| systemd bare metal/VM | Controller v2; PostgreSQL 16 | 100 steady VIPs + 1 toggle VIP | v0.24.0 600 s regression; v0.25.0 recovery/restore tests; v0.26.0 config/doctor/planned shutdown (etcd) | Supported |
| systemd bare metal/VM | Controller v2; MySQL 8.0.32 | 100 steady VIPs + 1 toggle VIP | v0.24.0 600 s regression; v0.25.0 recovery/restore tests; v0.26.0 config/doctor/planned shutdown (etcd) | Supported |
| Kubernetes Operator + DaemonSet Agent (CRD source) | Kubernetes API / CRDs; no Controller storage | 100 and 200 VIPs | v0.14.0 bulk/soak, v0.23.0 staged upgrade and Helm upgrade/rollback | Supported for CRD source |
| Kubernetes Agent-only Helm (Controller source) | Controller v2 + etcd 3.5.17 | Multi-cluster functional scenario | v0.21.0 multi-Kubernetes tests, v0.23.0 mixed DaemonSet/systemd upgrade | Supported for documented multi-cluster use; 100-VIP scale not separately measured on this path |
| Kubernetes Agent-only Helm (Controller source) | Controller v2 + PostgreSQL/MySQL | — | Not run on this deployment path in v0.24/v0.25 | Not officially supported until validated |
| Mixed Helm DaemonSet + systemd Agents | Controller v2 + etcd 3.5.17 | Existing CRD/VIP set | v0.23.0 staged upgrade/rollback | Supported for upgrade/rollback |
| Direct Controller REST / Octavia Controller mode | Controller v2 + etcd (lab) | Functional CRUD/traffic scenario | v0.22.0 Octavia acceptance | Supported for REST CRUD and Controller mode; 100-VIP scale and other storage backends not separately measured on this path |

v0.25.0 recovery results: the 100-VIP representative configuration passed all
single/total Controller outage, storage outage, WAN partition and restore/restart
scenarios on etcd, PostgreSQL and MySQL with zero existing/new connection
failures and zero stale VIPs or misdeliveries. Recovery times and alert-node
identification evidence are in
[Performance and Scalability Verification](./performance.md#v0250-recovery-under-load-monitoring-and-restorerestart).
v0.26.0 adds CLI/config validation and planned shutdown evidence for the
systemd etcd configuration (graceful Controller/Agent stop/restart, certificate
rotation, planned etcd maintenance, OS reboot) and Kubernetes node
drain/graceful Agent pod restart in
[CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).
v0.27.0 adds candidate artifact verification and quickstart acceptance evidence
for the systemd etcd configuration (candidate package checksums, packaged Helm
chart and Octavia wheel, first VIP creation, `doctor`/status, traffic and VIP
deletion with VPP/FRR cleanup); see [systemd Quick Start](./quickstart-systemd.md)
and [Kubernetes Quick Start](./quickstart-kubernetes.md).

### Unverified combinations excluded from official support

The following are explicitly **not** claimed as officially supported in
v0.27.0:

- OpenStack Tempest execution against a real OpenStack deployment (P1, deferred).
- IPv6 and dual-stack connectivity/route-withdrawal validation (P1, deferred).
- 500 and 1,000 VIPs on the lab 2 vCPU / 4 GiB Agent profile (not passing in
  v0.14; final scale validation is scheduled after v1.5).
- Kubernetes Agent-only Helm deployment with PostgreSQL or MySQL storage.
- MySQL versions other than the validated 8.0.32 lab image, PostgreSQL versions
  other than 16, and etcd versions other than 3.5.x.
- Controller REST/Octavia direct mode at 100-VIP scale or with SQL storage.
- Any `N-2` version-skew combination with a v0.27 Controller.

## v1beta1 evaluation and v1.0.0 direction (v0.27.0)

The v1.0.0 release keeps `arca.io/v1alpha1` as the sole served and storage CRD
version. Introducing `v1beta1` is not required for v1.0.0 and would add a
conversion webhook, dual-version storage migration and ongoing maintenance
surface without a schema-breaking requirement. Existing `v1alpha1` manifests,
status fields and immutability rules remain valid. Revisit `v1beta1` only when
a concrete field/type incompatibility requires it; the migration would serve
both versions, add conversion tests and publish a documented storage migration
before any deprecation.

### Controller mode recommendation and Helm defaults

Controller mode is the recommended configuration source for new installations
(central active-active Controller, shared external etcd/PostgreSQL/MySQL,
stateless Agents on systemd or remote Kubernetes). The Helm chart defaults are
kept unchanged for v1.0.0 (`operator.enabled: true`, `agent.source: kubernetes`)
so existing Kubernetes Direct installations continue to upgrade and roll back
without changing their configuration source. New deployments can select
Controller mode explicitly with `operator.enabled=false`, `agent.source=controller`
and the documented Controller endpoint/certificate values. This decision is
backed by the v0.23 sequential Helm upgrade/rollback and staged mixed
DaemonSet/systemd tests and the v0.26 Kubernetes drain/Agent restart tests.

### Legacy component distribution and support

The legacy v1 Controller (`cmd/arcalb-controller`), its REST/gRPC v1 APIs and
legacy v1 Agent packages are not distributed in v0.27.0 release packages or
images and are not supported for new or upgraded production deployments. The
supported Controller is `arcalb-controller-v2` (Controller v2) with mTLS
Agent streams and external storage. Legacy source remains in the repository
only for historical unit/integration tests and migration reference; see
[Legacy Components](./legacy-components.md). Operators upgrading from a legacy
v1 deployment must migrate to Controller v2 using the documented snapshot
import and Agent migration path before claiming v1.0.0 support.

## Verification

- `make verify-generate` and `make test` keep CRD/Go validation and generated
  artifacts aligned; concurrent SQL migration startup tests cover active-active
  Controllers.
- `test/helm/chart-test.sh` renders the chart with current and legacy values.
- `test/e2e/proxmox/staged-upgrade-tests.sh` exercises staged Controller,
  Operator, DaemonSet Agent and systemd Agent upgrades/rollback within the
  supported skew.
- `test/e2e/proxmox/helm-upgrade-tests.sh` upgrades sequentially from v0.12.0
  and rolls back to the previous release at each step.
- `test/e2e/proxmox/endurance-tests.sh` runs the 10-minute Controller regression
  across etcd, PostgreSQL and MySQL.
- `test/e2e/proxmox/v025-recovery-tests.sh` runs outage, storage, WAN partition,
  monitoring/alert and restore/restart recovery scenarios with existing and new
  connection probes.
- `test/e2e/proxmox/v026-planned-shutdown-tests.sh` and
  `test/e2e/proxmox/v026-kubernetes-drain-tests.sh` verify config validate,
  doctor, diagnostic bundles, graceful shutdowns, node drain, certificate
  rotation, planned database maintenance and OS reboot.
- `scripts/release-verify.sh` and the release workflows verify signatures,
  SBOMs, checksums, Helm OCI publication, versioned Octavia packages and
  draft-to-published release ordering; see [Security Hardening](./security.md).
