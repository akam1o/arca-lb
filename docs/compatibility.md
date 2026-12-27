# Compatibility, Version Skew and Upgrade Policy (v0.23.0)

[English](./compatibility.md) | [日本語](./compatibility.ja.md)

This document defines the supported Operator, Controller, Agent and Octavia
driver versions, the upgrade order, the allowed version-skew window, CRD
`v1alpha1` compatibility and the deprecation policy for manifests, defaults,
status and Helm values.

## Supported versions and skew

| Component | Supported with Controller v0.23.0 | Notes |
| --- | --- | --- |
| Controller | v0.23.x, v0.22.x | Storage schema and gRPC APIs are backward compatible within this window |
| Operator | v0.23.x, v0.22.x | Older Operators may omit newer annotations/fields but remain valid |
| Agent (DaemonSet or systemd) | v0.23.x, v0.22.x | Agent protocol is compatible; older Agents ignore newer optional fields |
| Octavia driver | v0.23.x, v0.22.x | Both Kubernetes CRD mode and Controller REST mode remain supported |
| CRD API | `arca.io/v1alpha1` | Served and storage version; no conversion webhook required |

**Skew window:** a mixed `N` / `N-1` deployment is supported for staged rollout
or rollback for up to **7 days** (or until the next Controller minor upgrade,
whichever comes first). Running `N-2` components with an `N` Controller is not
supported. The Controller rejects no valid v0.22 request; new v0.23 fields are
additive and optional.

### Upgrade order

1. **Back up storage** (etcd snapshot, MySQL dump or PostgreSQL dump). See
   [Backup, Restore and Reconciliation](./backup-restore.md).
2. **Upgrade Controller replicas one at a time.** Storage migrations are
   idempotent; active-active replicas share the same storage.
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
version reads the same storage and CRD schema. If a new Agent certificate
rotation or restore-reconciliation revision fence was performed, verify Agent
enrollment and reports after rolling back to an older Controller (older
Controllers do not enforce certificate fingerprints or restore fencing).

## CRD `v1alpha1` compatibility policy

The CRD remains `arca.io/v1alpha1` (served and storage) in v0.23.0, following
[CRD Version and Validation Assessment](./crd-validation.md).

- Existing manifests, `spec` defaults, status fields and `kubectl` print columns
  remain valid. New fields must be optional and additive.
- Status additions are backward compatible; clients must ignore unknown status
  fields. Existing `Ready`, `Serving`, `RouteAdvertised`, `DataPlaneReady` and
  `LBCluster` conditions keep their meaning.
- `LBCluster.spec.targetRef` and `VirtualIP.spec.clusterRef` remain immutable.
- A future `v1beta1` requires both versions served, conversion tests and a
  documented storage migration before `v1alpha1` can be deprecated.

### Deprecation notice period

- Removing or renaming a CRD field, Helm value, CLI flag or status field
  requires a deprecation notice of at least **two minor releases** (or six
  months, whichever is longer) and a migration note in the release notes.
- Deprecated fields remain accepted and functional during the notice period.
- Deprecation notices are recorded in this document, the API reference and the
  changelog/release notes.

## Helm values and manifest compatibility

- The Helm chart version is aligned with the release (`0.23.0` / `v0.23.0`).
- Existing v0.12.0–v0.22.0 values remain accepted; new values are additive and
  defaulted. `operator.enabled`, `agent.enabled`, `agent.source`,
  `agent.controller.*` and existing image/resource/security values keep their
  behavior.
- CRDs are packaged under `deploy/helm/arca-lb/crds/`; Helm does not upgrade
  existing CRDs automatically. Upgrade CRDs explicitly with
  `kubectl apply -f deploy/helm/arca-lb/crds/` (or the release manifest)
  before relying on new optional schema fields.
- The Octavia driver remains compatible with both Kubernetes CRD mode and the
  v0.22+ Controller REST mode. Existing `octavia.conf` values remain valid;
  new options (`connection_mode`, `controller_*`) are optional and default to
  the previous Kubernetes mode.

## Verification

- `make verify-generate` and `make test` keep the CRD/Go validation and
  generated artifacts aligned.
- `test/helm/chart-test.sh` renders the chart with current and legacy values.
- `test/e2e/proxmox/staged-upgrade-tests.sh` exercises staged Controller,
  Operator, DaemonSet Agent and systemd Agent upgrades/rollback within the
  supported skew.
- `test/e2e/proxmox/helm-upgrade-tests.sh` upgrades sequentially from v0.12.0
  and rolls back to the previous release at each step.
