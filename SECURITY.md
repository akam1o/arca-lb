# Security Policy

## Reporting a Vulnerability

Please report security vulnerabilities **privately** using GitHub Security
Advisories:

1. Open the repository's **Security** tab and select **Report a vulnerability**
   (https://github.com/akam1o/arca-lb/security/advisories/new).
2. Include affected version/commit, component (Operator, Agent, Octavia driver,
   Helm chart, container image), reproduction steps, impact, and any suggested
   fix or mitigation.
3. Do not open a public issue, pull request, or discussion for an unfixed
   vulnerability. Do not include secrets, kubeconfigs, or production data in
   public artifacts.

We aim to acknowledge reports within 3 business days, provide an initial
assessment within 7 business days, and coordinate disclosure with the reporter.
Timelines may vary with severity and complexity; we will keep the reporter
updated through the advisory.

## Supported Versions

Security fixes are provided for the latest released minor version and the
current development branch. Older minor versions are best-effort only until
v1.0.0 establishes the long-term support policy.

| Version | Supported |
| --- | --- |
| v0.12.x (latest) | Yes |
| v0.11.x and older | Best effort |
| Unreleased `main` / feature branches | Development only |

## Security Measures

- **Least-privilege RBAC**: Operator and Agent ClusterRoles grant only the
  VirtualIP, status, Lease, and Event verbs they use. See
  `config/rbac/role.yaml` and `deploy/helm/arca-lb/templates/rbac.yaml`.
- **Container hardening**: Operator runs as non-root with a read-only root
  filesystem and all capabilities dropped. The Agent runs without `privileged`,
  with `allowPrivilegeEscalation: false`, a read-only root filesystem, all
  Linux capabilities dropped, and `RuntimeDefault` seccomp. Node-local VPP/FRR
  sockets are accessed through explicit hostPath mounts; see
  [Security Hardening](./docs/security.md).
- **Vulnerability scanning**: CI runs `govulncheck` and Trivy scans (fail on
  fixable CRITICAL/HIGH) for both images.
- **SBOMs**: Release builds generate CycloneDX SBOMs with Trivy and attach them
  to GitHub Releases.
- **Signed images**: Release images pushed to GHCR are signed keyless with
  Sigstore Cosign using GitHub Actions OIDC. Verify with `cosign verify` as
  documented in [Security Hardening](./docs/security.md).
- **Network policies**: Example NetworkPolicy manifests are provided in
  `deploy/kubernetes/networkpolicy-examples.yaml`. Note that the Agent uses
  `hostNetwork`, so node-level firewalls are required for Agent traffic.
- **Dependency and release hygiene**: Dependabot updates dependencies; release
  artifacts include SHA-256 checksums.

## Disclosure and Response Process

1. Triage and reproduce the report privately; assign severity (CVSS v3.1).
2. Develop and test a fix on a private branch; add regression tests.
3. Prepare a GitHub Security Advisory and release notes; request a CVE when
   appropriate.
4. Publish the advisory, patched release, signed images, and SBOMs together.
5. Credit the reporter unless they prefer to remain anonymous.

## Out of Scope

- Misconfiguration of node-local VPP, FRR, kubelet, or Kubernetes itself.
- Vulnerabilities in third-party VPP/FRR/Octavia packages without an arca-lb
  mitigation; report those upstream and notify us if arca-lb needs a workaround.
- Lab/test infrastructure credentials or intentionally permissive examples
  (for example placeholder NetworkPolicy CIDRs) left unchanged in production.
