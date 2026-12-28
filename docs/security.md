# Security Hardening

[English](./security.md) | [日本語](./security.ja.md)

This document describes the v0.12.0 security posture for arca-lb: least
privilege RBAC, container hardening, VPP/FRR socket access, NetworkPolicy
examples, SBOMs, signed images, and verification commands. Vulnerability
reporting is in [SECURITY.md](../SECURITY.md).

## RBAC least privilege

The Operator and Agent ClusterRoles are defined in `config/rbac/role.yaml` and
mirrored in the Helm chart (`deploy/helm/arca-lb/templates/rbac.yaml`):

| Component | Resource | Verbs | Why |
| --- | --- | --- | --- |
| Operator | `arca.io/virtualips` | get, list, watch, update | Reconcile and manage finalizers |
| Operator | `arca.io/virtualips/status` | get, update | Publish Ready and aggregate status |
| Operator | `arca.io/virtualips/finalizers` | update | Cleanup protection |
| Operator | `arca.io/lbclusters` | get, list, watch, update | LBCluster reconcile and finalizers |
| Operator | `arca.io/lbclusters/status` | get, update, patch | Cluster readiness and counts |
| Operator | `arca.io/lbclusters/finalizers` | update | Block deletion while VIPs reference the cluster |
| Operator | `pods`, `nodes` | get, list, watch | Agent capability gate and node readiness |
| Operator | `coordination.k8s.io/leases` | get, list, watch, create, update, patch, delete | Leader election and Agent capability Leases |
| Operator | `events` | create, patch | Condition-change Events |
| Agent | `arca.io/virtualips` | get, list, watch | Informer watch |
| Agent | `arca.io/virtualips/status` | get, update | Per-agent health/status observations |
| Agent | `arca.io/lbclusters` | get, list, watch | Cluster membership and placement filtering |
| Agent | `coordination.k8s.io/leases` | get, create, update | Disruptive rollout serialization and capability Lease publication |
| Agent | `events` | create, patch | Condition-change Events |

`config/rbac/role_test.go` enforces that the Agent does not have `create`,
`patch`, or `delete` on statuses, `delete`/`patch` on leases, or read/delete
verbs on events. Operators should not add wildcard verbs or resources.

## Container hardening

### Operator

- Runs as non-root UID/GID 1000.
- `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`.
- All Linux capabilities dropped; `RuntimeDefault` seccomp profile.
- Metrics listener binds to `127.0.0.1:8080` by default; only the health probe
  port `:8081` is exposed.

### Agent

The bundled Agent DaemonSet and Helm chart run with:

```yaml
securityContext:
  privileged: false
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: ["ALL"]
    add: ["DAC_OVERRIDE", "NET_RAW"]
```

A pod-level `seccompProfile: RuntimeDefault` and a writable `emptyDir` at
`/tmp` are also configured. The Agent runs as root UID inside the container
because node-local VPP/FRR sockets are owned by host groups (`vpp`, `frr`,
`frrvty`). `DAC_OVERRIDE` is required so the container root can open the
FRR vty socket regardless of host group IDs; `NET_RAW` is required only for
ICMP `ping` health checks. All other capabilities are dropped and privilege
escalation is disabled. Operators with fixed host GIDs can replace
`DAC_OVERRIDE` with matching `supplementalGroups` and remove `NET_RAW` if ping
health checks are not used.

Host paths are limited to the node-local runtime directories required by the
data plane:

- `/run/vpp` (VPP API/CLI sockets; directory mount preserves reconnect after
  VPP restarts and socket recreation)
- `/run/frr` (FRR `vtysh` socket)
- `/var/lib/arca-lb` (bbolt local state; used only in Kubernetes Direct mode, not by stateless `agent.source: controller` Agents)

The Agent image includes FRR client tools (`vtysh`) and `iputils`; it does not
bundle VPP or FRR daemons.

### VPP API socket access

The Agent needs read/write access to the VPP API/CLI sockets and FRR vty socket
on each LB node. The sockets are exposed via hostPath directory mounts because
VPP recreates the socket inode on restart; mounting individual socket files can
leave the container with a stale inode. Operators should restrict node access
to root/vpp/frr groups and ensure the Agent Pod is only scheduled on dedicated
LB nodes (for example with node labels/taints and `agent.nodeSelector` in Helm).

## NetworkPolicy examples

`deploy/kubernetes/networkpolicy-examples.yaml` provides:

- an Operator NetworkPolicy allowing only kubelet health probes on `:8081` and
  egress to the Kubernetes API server and DNS;
- a tenant-namespace default-deny ingress example.

**Important:** the Agent uses `hostNetwork: true`. Kubernetes NetworkPolicy
does not apply to hostNetwork Pods. Restrict Agent traffic with node firewalls,
security groups, and dedicated LB node networks. Adjust example CIDRs
(`10.43.0.0/16`, `192.168.1.0/24`) to match your cluster.

The Helm chart can render the Operator policy with `networkPolicy.enabled=true`
and configurable CIDRs.

## SBOMs, signed images and signed release artifacts (v1.0.0)

Release builds (`.github/workflows/build.yml`) produce and attach:

- CycloneDX SBOMs generated with Trivy for Operator, Controller and Agent:
  `arca-lb-operator-<version>.cdx.json`,
  `arca-lb-controller-<version>.cdx.json`,
  `arca-lb-agent-<version>.cdx.json`;
- keyless Sigstore Cosign signatures for pushed GHCR image tags (GitHub Actions
  OIDC, transparency log enabled) for Operator, Controller and Agent;
- SHA-256 checksums for image, binary, systemd package, Helm chart and Octavia
  package archives;
- a release-wide `arcalb-<version>-checksums.txt` manifest signed keyless with
  Cosign (`arcalb-<version>-checksums.txt.sig` and `.pem`);
- Helm chart `arca-lb-<chart-version>.tgz` published to
  `oci://ghcr.io/akam1o/charts` and attached to the release;
- versioned Octavia Python wheel/sdist (`octavia_arca_driver-<version>-py3-none-any.whl`
  and `octavia_arca_driver-<version>.tar.gz`) attached to the release.

Tag pushes create a **draft** GitHub release. Artifact jobs upload to the draft
with `--clobber` (safe retries); the `release-verify` job downloads all assets,
generates and signs the checksum manifest, verifies required assets, SBOM JSON,
image signatures and the OCI Helm chart, and only then publishes the release.
RC tags containing `-` are published as prereleases. Stable publication is
blocked if any required artifact is missing; a failed job leaves the draft
unpublished.

Verify a release image signature:

```bash
cosign verify \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/akam1o/arca-lb-agent:v1.0.0
# repeat for arca-lb-operator and arca-lb-controller
```

Verify the checksum manifest and downloaded artifacts:

```bash
cosign verify-blob \
  --certificate arcalb-v1.0.0-checksums.txt.pem \
  --signature arcalb-v1.0.0-checksums.txt.sig \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  arcalb-v1.0.0-checksums.txt
sha256sum -c arcalb-v1.0.0-checksums.txt
```

Verify an SBOM against a downloaded image:

```bash
trivy sbom arca-lb-agent-v1.0.0.cdx.json
```

Install the versioned Octavia package and OCI Helm chart:

```bash
pip install octavia_arca_driver-1.0.0-py3-none-any.whl
helm pull oci://ghcr.io/akam1o/charts/arca-lb --version 1.0.0
```

### v1.0.0 security recheck

- `go run golang.org/x/vuln/cmd/govulncheck@v1.3.0 ./...` and CI Trivy scans
  passed (no fixable CRITICAL/HIGH in Operator, Controller or Agent images).
- RBAC tests (`config/rbac/role_test.go`) and Helm RBAC rendering confirm
  least-privilege Operator/Agent verbs; Controller v2 has no Kubernetes API
  RBAC surface.
- VPP/FRR socket permissions and hostPath mounts remain restricted to
  `/run/vpp`, `/run/frr` and `/var/lib/arca-lb`; Agent capabilities remain
  `DAC_OVERRIDE` and `NET_RAW` only.
- Certificate rotation/revocation, target authorization and certificate
  rotation with zero existing/new connection failures are rechecked with the
  v0.23 security and v0.26 planned-shutdown acceptance tests on v1.0.0-rc.1.
- Release artifact ordering, prerelease/stable publication, checksum/signature
  manifest, Helm OCI push, Controller image signature/SBOM and versioned
  Octavia package are verified in the v1.0.0-rc.1 and v1.0.0 release
  workflows. Supported-version, backport and EOL policy is in
  [SECURITY.md](../SECURITY.md).

## Vulnerability reporting and response

See [SECURITY.md](../SECURITY.md) for the private GitHub Security Advisory
reporting channel, supported versions, response targets, disclosure process,
and out-of-scope items.

## Agent certificate rotation and revocation (v0.23.0)

Agent registrations pin the leaf certificate SHA-256 fingerprint. Rotating a
node certificate with the same identity updates the fingerprint and revokes the
old one; revoking a registration creates a tombstone that rejects reconnects
and active streams. Target-level authorization (`authorization.targetPolicies`)
restricts management/REST identities to deployment targets. See
[Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md)
and [Backup, Restore and Reconciliation](./backup-restore.md).
