# Agent Enrollment, Certificate Rotation, Revocation and Retirement (v0.23.0)

[English](./agent-certificates.md) | [日本語](./agent-certificates.ja.md)

Every Controller-stream Agent authenticates with a client certificate signed
by the Controller's `grpc.clientCAFile`. The certificate identity (URI SAN
preferred, then DNS SAN, then CN) is bound to one immutable Agent UUID and one
target/cluster/node placement.

## Enrollment

1. The Controller verifies the client certificate chain and extracts the
   identity and leaf certificate SHA-256 fingerprint.
2. `AgentService.Enroll` validates the target, LBCluster and node membership.
3. The first successful enrollment creates an Agent UUID and records the
   certificate fingerprint in the registration. Later reconnects with the same
   identity and certificate reuse that UUID.
4. One identity maps to one placement. Presenting another UUID, another
   cluster/node, or an identity already revoked is rejected with
   `PermissionDenied`.
5. Agent certificates cannot call `ManagementService`, cannot open another
   Agent's stream, and streams are scoped to the Agent's cluster.

This applies to Kubernetes DaemonSet Agents and systemd Agents on
BareMetal/VM targets; the certificate identity and registration checks are
shared by all deployment types.

## Certificate rotation

Rotate a node certificate without changing its identity (for example the same
`spiffe://<target>/<node>` URI SAN) and with a new private key:

1. Issue a new certificate/key pair from the Controller client CA with the
   same identity and keep the old certificate available for rollback only until
   the new one is accepted.
2. Replace the certificate/key files on the node:
   - systemd: `/etc/arca-lb/agent/<node>.crt` and `.key` (or the paths in
     `controller.certFile`/`controller.keyFile`).
   - Kubernetes: update the node-local certificate directory or per-node Secret
     used by the Agent DaemonSet.
3. Restart the Agent (systemd `systemctl restart arcalb-agent`; Kubernetes
   restart/rollout the Pod).
4. The Agent calls `Enroll` with the same identity. The Controller keeps the
   existing UUID and placement, updates `certFingerprint`, and appends the
   previous fingerprint to `revokedFingerprints`.
5. The previous certificate is now rejected for both enrollment and streaming;
   any active stream using it is terminated on its next message/event. Verify
   with `arcalbctl agent list` (fingerprint changed) and Agent status/report
   (`APPLIED` at the current revision).

If the new certificate uses a different identity, update the Agent registration
(or let it enroll as a new registration if placement allows) and retire the old
registration.

## Revocation and node retirement

Revoke an Agent registration when a node is compromised, decommissioned or its
credential must be permanently invalidated:

```bash
arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt \
  agent revoke --uuid <agent-uuid> --reason "node retired"
```

- Revocation is a tombstone: the registration remains listed with
  `revoked=true`, `revokedAt`, `revocationReason` and its fingerprints, and the
  same identity cannot enroll again.
- Reconnect attempts and active streams using a revoked registration fail with
  `PermissionDenied`. The Agent keeps forwarding its last VPP/FRR state until
  the node is drained/stopped; revoking the control-plane credential does not
  itself remove data-plane configuration from the node.
- Complete retirement by removing the node from the LBCluster (`arcalbctl
  cluster upsert` without that node), waiting for remaining Agents to apply the
  updated placement/configuration, withdrawing traffic/draining the node, and
  then stopping the Agent and cleaning local VPP/FRR state. Delete any VIPs
  that are no longer needed.
- Use `arcalbctl agent list` to audit active, rotated and revoked
  registrations; certificate fingerprints and revocation lists are exposed in
  the management API.

## Target-level authorization

Controller configuration can restrict management and REST identities to
specific deployment targets:

```yaml
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: tenant-a
      targets: ["tokyo-k8s"]
```

When `authorization.targetPolicies` is empty, the legacy behavior (all
management/REST identities may manage all targets) is preserved. When
non-empty, an identity without a matching policy is denied target-scoped
operations. Policies apply to target, LBCluster, VirtualIP, snapshot,
Agent-registration, revocation and REST operations; list responses are filtered
to authorized targets. LBCluster namespace/VIP-range checks still apply on top
of target authorization. See [Multi-Tenant Isolation Policy](./tenant-isolation.md)
for the tenant boundary model.
