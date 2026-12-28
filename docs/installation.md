# arca-lb Installation Guide

[English](./installation.md) | [日本語](./installation.ja.md)

This document provides an overview of installation, upgrade, and rollback methods for arca-lb v1.0.0 across bare metal/VMs and Kubernetes.

For step-by-step first-time walkthroughs that include artifact signature/checksum verification, first VIP creation, traffic verification, and deletion, start with:

- [systemd Quick Start](./quickstart-systemd.md) (Controller v2 + systemd Agents on bare metal or VMs — recommended for new installations)
- [Kubernetes Quick Start](./quickstart-kubernetes.md) (Helm OCI chart on Kubernetes)

## Prerequisites

### Controller v2 (Controller mode)

- **Storage backend**: Dedicated etcd 3.5.x, PostgreSQL 16, or MySQL 8.0
- **TLS/mTLS certificates**: CA, Controller server certificate, management client certificates, and per-Agent client certificates (see [Agent Certificates](./agent-certificates.md))

### Agent (LB nodes)

- **VPP**: 25.10 (matches `govpp v0.13.0` binapi)
- **FRRouting**: 10.x with `mgmtd` (required for BGP route advertisements; optional when routing is disabled)
- **Backend servers**: Configured for L3DSR or GRE4 (see [Backend Server Setup](./backend-setup.md))

### Kubernetes (Operator / DaemonSet deployments)

- **Kubernetes**: 1.28+ with `kubectl`
- **Helm**: 3.19+ (for Helm OCI installation)

### Building from source

- **Go**: 1.27.5+
- **Docker**: 20.10+ (optional, for building container images)

## Installation Methods

### Method 1: Bare metal / VM with systemd packages (Controller mode, recommended)

Download and verify the signed v1.0.0 systemd packages (`arcalb-controller-v1.0.0-linux-amd64.tar.gz` and `arcalb-agent-v1.0.0-linux-amd64.tar.gz`) from GitHub Releases, or build them locally with `VERSION=v1.0.0 make packages`.

Each tarball contains the binary, systemd unit file, example configuration, and `install.sh`:

```bash
# Controller host
mkdir -p /tmp/arcalb-controller
tar -xzf arcalb-controller-v1.0.0-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh

# LB node (Agent)
mkdir -p /tmp/arcalb-agent
tar -xzf arcalb-agent-v1.0.0-linux-amd64.tar.gz -C /tmp/arcalb-agent
sudo /tmp/arcalb-agent/install.sh
```

Validate configurations before starting services:

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

For full setup (etcd/PostgreSQL/MySQL, certificates, target policies, and verification), see [systemd Quick Start](./quickstart-systemd.md) and [Bare Metal and VM Deployments](./bare-metal-vm.md).

### Method 2: Kubernetes with Helm OCI chart (recommended for Kubernetes)

The Helm chart is published to GHCR OCI (`oci://ghcr.io/akam1o/charts/arca-lb`) and is also available in the repository under `deploy/helm/arca-lb/`.

```bash
helm install arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
  --version 1.0.0 \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag=v1.0.0 \
  --set agent.image.tag=v1.0.0
```

The chart installs the `VirtualIP` and `LBCluster` CRDs (`crds/arca.io_virtualips.yaml`, `crds/arca.io_lbclusters.yaml`), RBAC, ServiceAccounts, Agent ConfigMap/DaemonSet, Operator Deployment, and an Operator PodDisruptionBudget (`minAvailable: 1`). Defaults provide a highly available Operator (`replicas: 2`, leader election enabled, preferred pod anti-affinity) and a hardened non-privileged Agent (`privileged: false`, read-only root filesystem, all capabilities dropped).

- **Controller mode on Kubernetes**: Configure the Operator with `--controller-endpoint` and Agents with `agent.source=controller` to connect to a central Controller v2. See [Kubernetes Quick Start](./quickstart-kubernetes.md#recommended-controller-mode-for-new-installations).
- **Remote Kubernetes cluster (Agent-only)**: Install only the Agent with `operator.enabled=false`, `agent.source=controller`, and `--skip-crds`. See [Management Across Kubernetes Clusters](./multi-k8s.md).
- **NetworkPolicy**: Enable optional Operator NetworkPolicy with `networkPolicy.enabled=true` and environment-specific CIDRs.

Validate the chart locally from a repository clone:

```bash
./test/helm/chart-test.sh
```

### Method 3: Kubernetes raw manifests (development / custom setups)

For local development or custom GitOps pipelines without Helm:

```bash
kubectl apply -f config/crd/bases/
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
```

Before applying `config/agent/`, install and start FRR on every LB node (the DaemonSet mounts `/run/frr` and uses `vtysh`). For development or data-plane-only testing without FRR, use `config/agent-no-frr/` instead:

```bash
kubectl apply -f config/agent-no-frr/
```

Verify CRDs and pods:

```bash
kubectl get crd virtualips.arca.io lbclusters.arca.io
kubectl get pods -n arca-lb-system
```

### Method 4: Build Docker images from source

Official signed images are published on GHCR (`ghcr.io/akam1o/arca-lb-controller`, `ghcr.io/akam1o/arca-lb-operator`, `ghcr.io/akam1o/arca-lb-agent`). To build locally from source:

```bash
docker build -f deploy/docker/Dockerfile.controller -t arcalb-controller:latest .
docker build -f deploy/docker/Dockerfile.operator -t arcalb-operator:latest .
docker build -f deploy/docker/Dockerfile.agent -t arcalb-agent:latest .
```

`make docker` builds the Operator and Agent images together.

The Agent image does not embed a default configuration file. When running it outside Kubernetes manifests, mount a config file and pass `--config`:

```bash
docker run --rm \
  -v "$PWD/deploy/config/agent.yaml:/etc/arca-lb/agent.yaml:ro" \
  arcalb-agent:latest \
  --config=/etc/arca-lb/agent.yaml
```

### Method 5: Run Agent outside Kubernetes with kubeconfig (Kubernetes Direct)

For bare-metal or VM nodes, Controller mode under `systemd` (Method 1) is recommended. If you specifically need a standalone Agent connecting directly to a Kubernetes API server via kubeconfig:

```bash
./bin/arcalb-agent --config /path/to/agent.yaml
```

```yaml
agent:
  source: kubernetes
kubernetes:
  kubeconfig: "/path/to/kubeconfig"
  namespace: "default"
```

## Verification

### Controller mode (systemd / central Controller)

```bash
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  doctor
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  vip list --status
```

### Kubernetes

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --tail=20
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --tail=20
```

If Agent metrics are enabled:

```bash
kubectl port-forward -n arca-lb-system ds/arca-lb-agent 9090:9090
curl http://localhost:9090/metrics
```

Create and verify a sample `VirtualIP`:

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
kubectl get vip
```

## Upgrade and Rollback

Follow the rolling upgrade order and N/N-1 skew policy documented in [Compatibility, Version Skew and Support Matrix](./compatibility.md): **Controller → Operator → Agents → Octavia**. Back up Controller storage before upgrading (see [Backup, Restore and Reconciliation](./backup-restore.md)).

### Helm-based upgrade

1. Review release notes and update CRDs first (Helm does not automatically upgrade files under `crds/`):

   ```bash
   kubectl apply -f deploy/helm/arca-lb/crds/
   ```

2. Upgrade the Helm release to the target version:

   ```bash
   helm upgrade arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
     --version 1.0.0 \
     --namespace arca-lb-system \
     --set operator.image.tag=v1.0.0 \
     --set agent.image.tag=v1.0.0 \
     --wait
   ```

3. Verify Operator/Agent rollouts, VIP status/conditions, and traffic. Operator rolling updates are protected by the PDB and leader election; Agent DaemonSet rollouts preserve VPP state across Pod replacement.

### systemd package upgrade

Upgrade Controller hosts one at a time, then Agent hosts one at a time, verifying `arcalbctl doctor` and traffic between nodes. See [Bare Metal and VM Deployments](./bare-metal-vm.md) for the full staged procedure.

### Manifest-based upgrade

Apply updated RBAC, CRDs, Operator, and Agent manifests in order, then wait for rollouts:

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/crd/bases/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system
```

### Rollback

- **Helm**: Run `helm history arca-lb -n arca-lb-system`, then `helm rollback arca-lb <revision> -n arca-lb-system --wait`.
- **systemd packages**: Reinstall the previous version's package tarball and restart the service; if storage schema or state was modified, follow [Backup, Restore and Reconciliation](./backup-restore.md).
- **Manifests**: Re-apply the previous version's manifests and image tags.
- **CRD/API rollback**: v1.0.0 retains `arca.io/v1alpha1` as the sole served and storage CRD version. Do not delete `VirtualIP` or `LBCluster` objects during rollback; they remain the source of truth for the data plane.

## Next Steps

- [Configuration Guide](./configuration.md) — Controller v2, Agent, Operator, and CRD settings
- [API Reference](./api.md) — CRD schema and Controller REST/gRPC APIs
- [Compatibility, Version Skew and Support Matrix](./compatibility.md) — Supported upgrade paths and support windows
