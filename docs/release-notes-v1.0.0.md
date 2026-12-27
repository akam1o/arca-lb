# arca-lb v1.0.0 Release Notes

[English](./release-notes-v1.0.0.md) | [日本語](./release-notes-v1.0.0.ja.md)

**Status:** v1.0.0-rc.1 is the release-candidate validation build; v1.0.0 is the
stable release (2026-12-27). See
[v1.0.0 Release Verification Evidence](./release-notes-v1.0.0.md#release-verification-evidence)
for the test records linked to each release criterion.

## Highlights

- Production-oriented L4 load balancer for bare metal, VMs and Kubernetes:
  VPP data plane, FRR/BGP ECMP routing, health checks and L3DSR/NAT/GRE
  forwarding.
- Stateless Agent with mTLS Controller streams; active-active Controller v2
  with shared etcd, PostgreSQL or MySQL storage and no Agent database.
- Kubernetes Direct mode (Operator + DaemonSet Agent) and recommended Controller
  mode (systemd or remote Kubernetes Agents, including multi-cluster and
  Agent-only Helm installations).
- Authenticated Controller REST API and OpenStack Octavia provider driver
  (Kubernetes CRD and Controller REST modes), with versioned Python wheel/sdist.
- Security and operations: least-privilege RBAC, hardened containers, Agent
  certificate rotation/revocation, target authorization, diagnostics
  (`arcalbctl config validate`, `doctor`, `vip list --status`, diagnostic
  bundles), metrics/alerts/runbooks and planned-shutdown procedures.
- Verifiable releases: signed Operator/Controller/Agent images with SBOMs,
  signed SHA-256 checksum manifest for binaries, systemd packages, image
  archives, Helm chart and Octavia packages, Helm OCI chart
  (`oci://ghcr.io/akam1o/charts/arca-lb`) and draft-to-published release gating.

## Compatibility and upgrade

- Release tags follow Semantic Versioning (`v1.0.x` is a stable compatibility
  line; patch releases are backward-compatible fixes/security updates).
- `arca.io/v1alpha1` is retained as the sole served and storage CRD version in
  v1.0.0. No `v1beta1` migration is included.
- Supported upgrade path: v0.27.x → v1.0.x (rolling Controller → Operator →
  Agents → Octavia) within the N/N-1 skew window. v0.25.x and v0.26.x must
  upgrade through v0.27.x first. Back up storage and retain the previous
  artifacts for rollback.
- Helm chart defaults remain `operator.enabled: true` and
  `agent.source: kubernetes` to preserve Kubernetes Direct upgrade/rollback
  compatibility. Controller mode is recommended for new installations and is
  selected explicitly.
- Supported versions, maintenance windows, backport rules and EOL dates are in
  [SECURITY.md](../SECURITY.md) and [Compatibility](./compatibility.md):
  v1.0.x security maintenance through 2027-12-27; v0.27.x transition maintenance
  through 2027-03-27; v0.26.x previously published through 2027-03-27; v0.25.x
  and older EOL.

## Breaking changes and deprecations

- No breaking API, CRD, configuration or Helm value changes from v0.27.0.
- Legacy v1 Controller (`cmd/arcalb-controller`), REST API v1, gRPC
  `ConfigSync` and legacy v1 Agent packages remain undistributed and
  unsupported in v1.0.0. Use Controller v2 (`arcalb-controller-v2`) and the v2
  Agent; see [Legacy Components](./legacy-components.md).

## Known limitations and unverified areas

- OpenStack Octavia Tempest execution and IPv6/dual-stack connectivity/route
  withdrawal are P1 items and remain unverified/outside official support.
- 500 and 1,000 VIPs are not supported on the lab 2 vCPU / 4 GiB Agent profile;
  long-term (72-hour) stability is unverified (planned after v1.5).
- Kubernetes Agent-only Helm with PostgreSQL/MySQL storage, REST/Octavia at
  100-VIP scale or SQL storage, and storage versions other than etcd 3.5.x,
  PostgreSQL 16 and MySQL 8.0.32 are outside official support.
- Backend weights are metadata only in the current VPP LB path; Layer 7
  features are out of scope.

## Artifacts and verification

Release assets, signatures, SBOMs, checksum manifest and OCI Helm chart are
described in [Security Hardening](./security.md) and
[Kubernetes Quick Start](./quickstart-kubernetes.md) /
[systemd Quick Start](./quickstart-systemd.md). Use the v1.0.0 tag for stable
artifacts or `v1.0.0-rc.1` for the release candidate; Python package version
normalization maps `v1.0.0-rc.1` to `1.0.0rc1`.

## Release verification evidence

The release criteria in the roadmap are linked to artifact versions,
environment, outcome and test records in
[v1.0.0 Release Verification Evidence](./release-notes-v1.0.0.md#release-verification-evidence).

| Criterion | Artifact version | Environment | Outcome / record |
| --- | --- | --- | --- |
| Release asset verification (prerelease, signatures, checksums, SBOMs, OCI chart, RC images) | v1.0.0-rc.1 | GitHub Release / GHCR | PASS: prerelease published with 27 required assets; checksum manifest, SBOM JSON, Octavia wheel `1.0.0rc1`, OCI chart `1.0.0-rc.1`, image manifests and CI Cosign verification passed |
| Clean installs (Kubernetes Direct/Controller modes, multiple clusters, systemd bare metal/VM) | v1.0.0-rc.1 | Proxmox lab / CI kind | PASS: systemd quickstart (`v027-quickstart-tests.sh`), systemd bare-metal/VM (`baremetal-vm-tests.sh`), Controller multi-cluster Agent-only Helm (`multi-k8s-tests.sh`), REST/Octavia without Kubernetes (`rest-octavia-tests.sh`), Direct-mode kind chart quickstart in RC CI |
| Staged upgrade and rollback v0.27.0 → v1.0.0-rc.1 | v0.27.0, v1.0.0-rc.1 | Proxmox lab mixed Helm/systemd | PASS: `staged-upgrade-tests.sh` upgraded Controller, systemd Agents and DaemonSet Agents within N/N-1 and rolled back to v0.27.0 with traffic preserved; `baremetal-vm-tests.sh` verified package upgrade/rollback and OS reboot recovery |
| 10-minute load test (etcd, PostgreSQL, MySQL) | v1.0.0-rc.1 | Proxmox lab | PASS: `endurance-tests.sh` 600 s × 3 backends, 100 steady VIPs + 1 toggle, 120 changes each, zero unexpected restarts/NACKs/commit errors/convergence failures/misdeliveries (commit avg/p95: etcd 11.1/16.2 ms, PostgreSQL 10.3/12.2 ms, MySQL 12.8/18.0 ms) |
| Recovery and security retests | v1.0.0-rc.1 | Proxmox lab | PASS: `v025-recovery-tests.sh` (etcd/PostgreSQL/MySQL single/total Controller outage, storage outage, WAN partition, restore + Agent restart, zero existing/new connection failures), `backup-restore-tests.sh` (3 backends), `v023-security-tests.sh` (authorization, certificate rotation/revocation), `v026-planned-shutdown-tests.sh` (planned shutdown, DB maintenance, OS reboot, diagnostics), `v026-kubernetes-drain-tests.sh`, `failure-tests.sh` (VPP/FRR/backend failure, partitions, API disconnect), `ha-operator-tests.sh` |
| CI, unit, chart and Octavia tests | v1.0.0-rc.1 / main | GitHub Actions | PASS: PR #161 and tag workflows (lint, vet, race tests, codegen, protobuf, govulncheck, Trivy, Helm chart, Octavia ruff/mypy/186 pytest, kind E2E and candidate quickstart); stable artifact recheck is enforced by the v1.0.0 release workflow before publication |
