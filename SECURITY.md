# Security Policy

## Reporting a Vulnerability

Please report security vulnerabilities **privately** using GitHub Security
Advisories:

1. Open the repository's **Security** tab and select **Report a vulnerability**
   (https://github.com/akam1o/arca-lb/security/advisories/new).
2. Include affected version/commit, component (Operator, Controller, Agent,
   Octavia driver, Helm chart, container image or systemd package),
   reproduction steps, impact, and any suggested fix or mitigation.
3. Do not open a public issue, pull request, or discussion for an unfixed
   vulnerability. Do not include secrets, kubeconfigs, or production data in
   public artifacts.

**Reporting contact:** GitHub Security Advisories is the primary private
channel (maintainer account: `@akam1o`). We aim to acknowledge reports within
3 business days, provide an initial assessment within 7 business days, and
coordinate disclosure with the reporter. Timelines may vary with severity and
complexity; we will keep the reporter updated through the advisory.

## Supported Versions and Maintenance Window

Security fixes are provided for the supported release lines listed below. The
v1.0.x line is the long-term security line with a **12-month maintenance window**
from the v1.0.0 release date (2026-12-27, through **2027-12-27**). v0.27.x is a
transition line covered for **90 days** from the v1.0.0 release date (through
**2027-03-27**). Previously published maintenance deadlines remain in effect;
older minor versions are EOL and best-effort only.

| Version | Security support | Window / notes |
| --- | --- | --- |
| v1.0.x | Active (latest, long-term line) | Security and regression fixes through 2027-12-27 (12 months from v1.0.0) |
| v0.27.x | Transition maintenance | Critical/high security and upgrade-blocker fixes through 2027-03-27 (90 days from v1.0.0) |
| v0.26.x | Previously published maintenance | Security fixes through 2027-03-27 (90 days after v0.27.0); no extension beyond that date |
| v0.25.x and older | EOL | Best effort only; no new security releases |
| Release candidates (`v1.0.0-rc.N`) | Prerelease | Same compatibility rules; superseded by the next RC or stable release |
| Unreleased `main` / feature branches | Development only | Not a supported release |

v1.0.x maintenance includes security fixes and backward-compatible regression
fixes. The next major release will publish its own maintenance and EOL dates;
v1.0.x EOL is not implied by a future minor release unless announced in an
advisory.

### Backport rules

A fix is backported to a supported maintenance line when it addresses:

- a critical or high severity security vulnerability (CVSS v3.1 >= 7.0);
- data loss, corruption or a security-relevant regression in a supported
  upgrade/rollback path;
- a defect that blocks a documented supported deployment or recovery procedure.

Backports to v1.0.x are limited to backward-compatible fixes and regression
tests; v0.27.x receives only critical/high security fixes and upgrade blockers
during its transition window. Backports contain only the minimal fix and
regression test, must pass the relevant unit/integration/lab checks for that
line, and are listed in the release notes. New features and non-security
refactors are not backported. Security releases are published as patch releases
with signed images, SBOMs, checksums/signatures and advisories coordinated with
the reporter.

## Security Measures

- **Least-privilege RBAC**: Operator and Agent ClusterRoles grant only the
  VirtualIP, status, Lease, and Event verbs they use. See
  `config/rbac/role.yaml` and `deploy/helm/arca-lb/templates/rbac.yaml`.
- **Container hardening**: Operator and Controller v2 run as non-root with a
  read-only root filesystem and all capabilities dropped. The Agent runs without
  `privileged`, with `allowPrivilegeEscalation: false`, a read-only root
  filesystem, all Linux capabilities dropped except the documented
  `DAC_OVERRIDE`/`NET_RAW`, and `RuntimeDefault` seccomp. Node-local VPP/FRR
  sockets are accessed through explicit hostPath mounts; see
  [Security Hardening](./docs/security.md).
- **Vulnerability scanning**: CI runs `govulncheck` and Trivy scans (fail on
  fixable CRITICAL/HIGH) for the Operator, Controller and Agent images; the
  v1.0.0 release recheck passed.
- **SBOMs**: Release builds generate CycloneDX SBOMs with Trivy for Operator,
  Controller and Agent images and attach them to GitHub Releases.
- **Signed images**: Release images pushed to GHCR are signed keyless with
  Sigstore Cosign using GitHub Actions OIDC. Verify with `cosign verify` as
  documented in [Security Hardening](./docs/security.md).
- **Signed binaries and packages**: Release binaries (including `arcalbctl`),
  systemd packages, image archives, SBOMs, Helm chart and Octavia packages are
  covered by a SHA-256 checksum manifest signed keyless with Cosign
  (`arcalb-<version>-checksums.txt` + `.sig` + `.pem`). Verify with
  `cosign verify-blob` and `sha256sum -c`.
- **Release gating**: Tag pushes create a draft release; workflows attach
  artifacts, verify required assets/signatures/SBOMs/OCI chart and only then
  publish the release. RC tags are published as prereleases; stable publication
  is blocked if any required artifact is missing. Retries reuse the draft and
  `--clobber` uploads.
- **Distribution channels**: Container images on GHCR (and optional Docker Hub),
  Helm chart on GHCR OCI (`oci://ghcr.io/akam1o/charts`), versioned Octavia
  Python wheel/sdist on the GitHub Release, and systemd packages/binaries on the
  GitHub Release.
- **Network policies**: Example NetworkPolicy manifests are provided in
  `deploy/kubernetes/networkpolicy-examples.yaml`. The Agent uses `hostNetwork`,
  so node-level firewalls are required for Agent traffic.
- **Dependency and release hygiene**: Dependabot updates dependencies; release
  artifacts include SHA-256 checksums and signatures.

## Disclosure and Response Process

1. Triage and reproduce the report privately; assign severity (CVSS v3.1).
2. Develop and test a fix on a private branch; add regression tests.
3. Prepare a GitHub Security Advisory and release notes; request a CVE when
   appropriate.
4. Publish the advisory, patched release, signed images, signed checksum
   manifest and SBOMs together.
5. Credit the reporter unless they prefer to remain anonymous.

## Out of Scope

- Misconfiguration of node-local VPP, FRR, kubelet, or Kubernetes itself.
- Vulnerabilities in third-party VPP/FRR/Octavia packages without an arca-lb
  mitigation; report those upstream and notify us if arca-lb needs a workaround.
- Lab/test infrastructure credentials or intentionally permissive examples
  (for example placeholder NetworkPolicy CIDRs) left unchanged in production.
- Legacy v1 Controller / REST v1 / gRPC ConfigSync / legacy v1 Agent packages,
  which are not distributed or supported in v1.0.0.
