# arca-lb Installation Guide

This document explains how to install arca-lb.

## Prerequisites

### Operator

- **Kubernetes**: 1.28+ (cluster)
- **kubectl**: configured for the target cluster
- **controller-gen**: for CRD generation (development only)

### Agent

- **Kubernetes**: 1.28+ (cluster, for VirtualIP CRD watching)
- **VPP**: 25.10 (recommended, runtime; matches the `govpp v0.13.0` binapi generated for VPP 25.10)
- **FRRouting**: 10.x with `mgmtd` (node-local runtime, required for BGP advertisements; the Agent image includes FRR client tools that expect a compatible host FRR version)

### Build tools

- **Go**: 1.27.5+ (for building from source)
- **Docker**: 20.10+ (optional, for container images)

## Installation Methods

### Method 1: Kubernetes (recommended)

#### 1. Build binaries (or use pre-built images)

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make build
```

#### 2. Generate and install the CRD

```bash
make manifests
kubectl apply -f config/crd/bases/
```

Verify the CRD is registered:

```bash
kubectl get crd virtualips.arca.io
```

#### 3. Deploy the Operator

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
```

Verify the Operator is running:

```bash
kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator
```

#### 4. Deploy the Agent (DaemonSet)

Before applying the Agent DaemonSet, install and start FRR on every LB node. The
DaemonSet mounts the node's `/run/frr` directory and uses `vtysh` to add or
remove static VIP routes. Configure BGP peers and static-route redistribution in
the node-local FRR configuration.

```bash
kubectl apply -f config/agent/
```

The bundled `config/agent/daemonset.yaml` is the production manifest and requires
node-local FRR. For development or data-plane-only validation where route
announcements are intentionally disabled, use the no-FRR manifest instead:

```bash
kubectl apply -f config/agent-no-frr/
```

Verify the Agent is running on each LB node:

```bash
kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent
```

#### 5. Create a VirtualIP

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
```

Verify:

```bash
kubectl get vip
```

### Method 1b: Helm chart (HA Operator, recommended)

The chart is published to GHCR OCI (`oci://ghcr.io/akam1o/charts/arca-lb`) and
is also available under `deploy/helm/arca-lb/`:

```bash
helm install arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
  --version 0.27.0 \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag=v0.27.0 \
  --set agent.image.tag=v0.27.0
```

For a complete first-time walkthrough including artifact signature/checksum
verification, first VIP creation, traffic check and deletion, see the
[Kubernetes Quick Start](./quickstart-kubernetes.md) and
[systemd Quick Start](./quickstart-systemd.md).

The chart installs the VirtualIP CRD (`crds/arca.io_virtualips.yaml`), RBAC,
ServiceAccounts, Agent ConfigMap/DaemonSet, Operator Deployment, and an
Operator PodDisruptionBudget (`minAvailable: 1`). Defaults provide a highly
available Operator (`replicas: 2`, leader election enabled, preferred pod
anti-affinity) and a hardened Agent (`privileged: false`, read-only root
filesystem, all capabilities dropped). Optional Operator NetworkPolicy can be
enabled with `networkPolicy.enabled=true` and environment-specific CIDRs.

For a remote Kubernetes cluster managed by a central Controller, install only
the Agent with `operator.enabled=false`, `agent.source=controller` and
`--skip-crds`; see [Management Across Kubernetes Clusters](./multi-k8s.md).

Validate the chart locally:

```bash
./test/helm/chart-test.sh
```

The equivalent HA Operator configuration (2 replicas + leader election) was
verified in the Proxmox lab with `test/e2e/proxmox/ha-operator-tests.sh`:
deleting the leader Operator pod moved the leader Lease to the standby and
restored status reconciliation in ~15 s while VIP traffic continued.

### Method 2: Build Docker images

#### 1. Build images

```bash
make docker
```

Or build individually:

```bash
docker build -f deploy/docker/Dockerfile.operator -t arcalb-operator:latest .
docker build -f deploy/docker/Dockerfile.agent -t arcalb-agent:latest .
```

#### 2. Push to your registry and update manifests

Edit `config/manager/` and `config/agent/` manifests to reference your image registry.

The Agent image does not include a default configuration file. When running it
outside the Kubernetes manifest, mount a config file and pass it explicitly:

```bash
docker run --rm \
  -v "$PWD/deploy/config/agent.yaml:/etc/arca-lb/agent.yaml:ro" \
  arcalb-agent:latest \
  --config=/etc/arca-lb/agent.yaml
```

### Method 3: Run Agent outside Kubernetes

The Agent can connect to a K8s API server from outside the cluster using a kubeconfig file:

```bash
./bin/arcalb-agent --config /path/to/agent.yaml
```

With the agent config pointing to a kubeconfig:

```yaml
kubernetes:
  kubeconfig: "/path/to/kubeconfig"
  namespace: "default"
```

**Note**: The Agent requires `sudo` if VPP socket access requires elevated privileges.

## Initial Configuration

### Agent configuration

1. Copy the example config

```bash
cp deploy/config/agent.example.yaml deploy/config/agent.yaml
```

2. Edit the config

Update `deploy/config/agent.yaml` with your data plane (VPP socket path), routing (FRR settings), and Kubernetes connection settings. See the [Configuration Guide](./configuration.md) for full reference.

## Verification

### Check the Operator

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --tail=20
```

### Check the Agent

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --tail=20
```

If metrics are enabled:

```bash
# Port-forward to the agent metrics port
kubectl port-forward -n arca-lb-system ds/arca-lb-agent 9090:9090
curl http://localhost:9090/metrics
```

### Create and verify a VirtualIP

```bash
# Create a VIP
kubectl apply -f - <<EOF
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: test-vip
spec:
  address: 203.0.113.100
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 10.0.1.1
      weight: 1
EOF

# Check status
kubectl get vip test-vip -o yaml

# Clean up
kubectl delete vip test-vip
```

## Upgrade and Rollback

### Helm-based upgrade

1. Review release notes and update CRDs first (Helm does not automatically
   upgrade files under `crds/`):

   ```bash
   kubectl apply -f deploy/helm/arca-lb/crds/
   ```

2. Upgrade the release with the new image tags:

   ```bash
   helm upgrade arca-lb deploy/helm/arca-lb \
     --namespace arca-lb-system \
     --set operator.image.tag=v0.12.0 \
     --set agent.image.tag=v0.12.0 \
     --wait
   ```

3. Verify Operator/Agent rollout, VIP status/conditions, and traffic. The
   Operator rolling update is protected by the PDB and leader election; the
   Agent DaemonSet rollout preserves VPP state across Agent Pod replacement.

### Manifest-based upgrade

Apply updated RBAC, CRDs, Operator, and Agent manifests in that order, then
wait for rollouts:

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/crd/bases/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system
```

### Rollback

- Helm: `helm history arca-lb -n arca-lb-system` then
  `helm rollback arca-lb <revision> -n arca-lb-system --wait`.
- Manifests: re-apply the previous version's manifests and image tags.
- CRD/API rollback: v0.12.0 keeps `arca.io/v1alpha1`; if a future release
  changes storage versions, follow its documented conversion/migration steps
  before rolling back. Do not delete VirtualIP objects during rollback; they
  are the source of truth for the data plane.

## Next Steps

- See the [Configuration Guide](./configuration.md) for detailed settings
- See the [API Reference](./api.md) for the VirtualIP CRD schema
