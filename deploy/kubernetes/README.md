# Kubernetes Manifests

The current arca-lb deployment is the v2 CRD/operator layout under `config/`:

- `config/manager/manager.yaml` for the operator Deployment
- `config/agent/daemonset.yaml` for the agent DaemonSet
- `config/rbac/` for RBAC
- `config/crd/bases/` for generated CRDs

This directory contains optional Kubernetes add-on manifests:

- `deploy/kubernetes/networkpolicy-examples.yaml` — Operator and tenant NetworkPolicy examples.
- `deploy/kubernetes/octavia-rbac.yaml` — RBAC for the OpenStack Octavia provider driver (Kubernetes CRD mode).
- `deploy/kubernetes/vpp-exporter-daemonset.yaml` — Optional VPP exporter DaemonSet.

The removed legacy v1 controller/gRPC manifests (port `50051`) are intentionally not mirrored here. For central Controller v2 (`arcalb-controller-v2`, ports `9443`/`9444`), see `docs/controller-v2.md` and `docs/multi-k8s.md`.

## Observability and Helm

- `deploy/observability/prometheus-rules.yaml` defines Prometheus alerts and runbook links.
- `deploy/observability/grafana-dashboard.json` is the Grafana overview dashboard.
- `scripts/collect-diagnostics.sh` collects diagnostic bundles for Kubernetes (`--mode kubernetes`), systemd (`--mode systemd`), or mixed deployments.
- `deploy/helm/arca-lb/` is the Helm chart (also published at `oci://ghcr.io/akam1o/charts/arca-lb`), supporting HA Operator, hardened Agent, optional NetworkPolicy, and Agent-only Controller mode (`operator.enabled=false`, `agent.source=controller`).

See `docs/observability.md`, `docs/security.md`, and `docs/installation.md` for metrics, security, and Helm install/upgrade guidance.
