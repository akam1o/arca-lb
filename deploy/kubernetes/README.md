# Kubernetes Manifests

The current arca-lb deployment is the v2 CRD/operator layout under `config/`:

- `config/manager/manager.yaml` for the operator Deployment
- `config/agent/daemonset.yaml` for the agent DaemonSet
- `config/rbac/` for RBAC
- `config/crd/bases/` for generated CRDs

This directory only contains optional add-on manifests.
The removed v1 controller/gRPC manifests are intentionally not mirrored here.
Do not deploy an `arcalb-controller` Service or port 50051 stack for v2.

## Observability

- `deploy/observability/prometheus-rules.yaml` defines Prometheus alerts and runbook links.
- `deploy/observability/grafana-dashboard.json` is the Grafana overview dashboard.
- `scripts/collect-diagnostics.sh` collects a kubectl-only diagnostic bundle.
- `deploy/kubernetes/networkpolicy-examples.yaml` provides Operator/tenant NetworkPolicy examples.
- `deploy/helm/arca-lb/` is the Helm chart (HA Operator, hardened Agent, optional NetworkPolicy).

See `docs/observability.md`, `docs/security.md`, and `docs/installation.md` for metrics, security, and Helm install/upgrade guidance.
