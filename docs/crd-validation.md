# CRD Version and Validation Assessment (v0.12.0)

[English](./crd-validation.md) | [日本語](./crd-validation.ja.md)

This document records the v0.12.0 assessment of migrating the VirtualIP CRD
from `v1alpha1` to `v1beta1` and the division of validation responsibilities
between CRD OpenAPI/CEL and the optional admission webhook.

## Current state

- API group/version: `arca.io/v1alpha1` (storage and served version).
- CRD: `config/crd/bases/arca.io_virtualips.yaml` and
  `deploy/helm/arca-lb/crds/arca.io_virtualips.yaml`.
- Structural OpenAPI schema plus CEL `x-kubernetes-validations` rules for
  field-level and cross-field checks (address family/encap compatibility,
  health-check timeout < interval, required HTTP/TCP blocks, unique backend
  addresses, numeric ranges, length/pattern limits).
- Optional validating webhook (`--enable-webhooks`, Go validation in
  `internal/operator/webhook`) is disabled by default in the bundled manifest
  and Helm chart.

## v1beta1 migration decision

**Decision for v0.12.0/v1.0.0:** keep `v1alpha1` as the served/storage version;
do not introduce `v1beta1` in this release. Revisit `v1beta1` after v1.0.0 or
when a breaking schema change requires a new version.

Rationale:

1. The VirtualIP schema is already structurally validated by CRD OpenAPI/CEL,
   so a version bump is not needed for validation hardening.
2. Introducing `v1beta1` while keeping `v1alpha1` objects requires conversion
   strategy (None vs Webhook), conversion webhook serving/certificates, and a
   storage-version migration procedure. That operational surface is not
   justified before v1.0.0.
3. Existing manifests, Octavia driver (`arca.io/v1alpha1`), and lab tooling
   target `v1alpha1`; keeping it avoids unnecessary compatibility churn.

Migration path when needed:

1. Add `v1beta1` types with identical or converted schema and generated
   deepcopy/CRD.
2. Serve both `v1alpha1` and `v1beta1`; use `strategy: None` if schemas are
   wire-compatible, otherwise add a conversion webhook with TLS certificates.
3. Migrate stored objects by reading/writing or an explicit storage-version
   migration Job; verify `kubectl get virtualips.v1alpha1.arca.io` and
   `v1beta1` views.
4. Deprecate `v1alpha1` only after a documented deprecation window.

## Validation responsibility matrix

| Concern | CRD OpenAPI / CEL | Admission webhook | Operator / Agent |
| --- | --- | --- | --- |
| Required fields, enums, ranges, lengths, patterns | Yes (schema) | Mirrors for early user-facing errors | No |
| Address family vs encapType (IPv4/IPv6) | Yes (CEL) | Yes | Defensive check |
| Unique backend addresses, max backends | Yes (CEL/schema) | Yes | Defensive |
| Health check required block and timeout < interval | Yes (CEL) | Yes | Defensive |
| Cross-namespace VIP address conflict across LBClusters | Not possible in CEL | Yes (`LBCluster`/`VirtualIP` live validation) | Shared `internal/lbcluster` placement policy |
| LBCluster node overlap, namespace/VIP ranges, clusterRef immutability | Immutable `clusterRef` in CEL | Yes (live node/VIP reads) | LBClusterReconciler, Agent filter, finalizers |
| Mixed-version multi-cluster activation | No | Rejects inactive cluster VIPs | Agent capability Lease gate |
| Cluster capacity/rollout safety | No | No | Rollout Lease, Agent reconcile |
| Agent/VPP state and conditions | No | No | Status updater, Operator aggregation |
| Octavia-specific mapping (flavor, member ports) | No | No | Octavia provider driver |

Guidelines:

- Keep self-contained field validation in the CRD (OpenAPI/CEL) so invalid
  objects are rejected even when the webhook is disabled.
- Use the admission webhook for semantic checks that need live cluster state or
  richer error messages; keep it optional and idempotent.
- Do not duplicate stateful reconciliation logic in admission; the Operator and
  Agent remain the source of truth for status and data-plane state.
- When adding fields, update CRD CEL, Go validation (`internal/virtualip/validation`),
  webhook tests, and Octavia driver validation together.

## Verification

- `api/v1alpha1/crd_validation_test.go` and `internal/virtualip/validation`
  tests cover accepted/rejected specs.
- `make verify-generate` ensures generated CRD/deepcopy artifacts match types.
- Helm chart CRD copy is validated by `test/helm/chart-test.sh`.
