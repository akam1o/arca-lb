# arca-lb

**arca-lb** is a Kubernetes-native control plane for VPP-based Layer 4 load balancing, designed for environments that demand line-rate performance, operational simplicity, and horizontal scalability.

## Part of the Arca infrastructure stack

arca-lb is one component of Arca, an open-source infrastructure stack for
self-hosted clouds, Kubernetes/OpenStack environments, edge clusters, labs,
and small service providers.

Related projects:

- arca-router: VPP/FRR-based software router
- arca-dns: Anycast DNS infrastructure with DNSSEC support
- arca-storage: software-defined storage and CSI/Cinder/Manila integration

## Why this project matters

Modern private-cloud and edge operators often need vendor-neutral networking
components that are reproducible, inspectable, and automatable. arca-lb focuses
on Kubernetes-native L4 load balancing using VPP while keeping the control plane
explicit and auditable.

## Docker Images

- Operator: `ghcr.io/akam1o/arca-lb-operator`
- Agent: `ghcr.io/akam1o/arca-lb-agent`

## Features

- **Kubernetes-native**: Declarative VIP management via `VirtualIP` Custom Resource (CRD)
- **Operator pattern**: Kubernetes Operator handles validation, status, and lifecycle
- **High-performance data plane**: Wire-rate packet processing powered by the VPP L4 LB plugin
- **Pluggable interfaces**: DataPlane and Router interfaces for testability and extension
- **Flexible health checks**: Supports HTTP/HTTPS, TCP, Ping, and TLS hello probes with per-VIP configuration
- **Automatic route announcements**: BGP advertisements through FRR integration
- **Scalable**: One Agent per LB node, deployed as a DaemonSet or under systemd
- **Bare metal and VM support**: systemd packages and a stateless Agent for Linux hosts without Kubernetes
- **Multi-Kubernetes management**: one central Controller manages Agents installed via Helm in multiple independent Kubernetes clusters
- **Observable**: OpenTelemetry traces/metrics, Prometheus endpoints for Agent and Controller, structured logging
- **Controller regression tested**: optional Controller and Agent sync metrics, automated 10-minute two-Controller/two-Agent regression across etcd, PostgreSQL and MySQL, plus outage, storage, WAN partition and restore/restart recovery tests with alert-runbook verification
- **Operator diagnostics and planned maintenance**: `arcalbctl config validate`, `doctor` and `vip list --status`, Kubernetes/systemd diagnostic bundles, and verified graceful shutdown, drain, restart, certificate rotation and OS reboot behavior
- **OpenStack Octavia**: Provider driver for integration with OpenStack LBaaS API, including direct Controller REST mode without Kubernetes
- **Authenticated Controller REST API**: mTLS VirtualIP management directly against the central Controller
- **Security and recovery**: target-level authorization, Agent certificate rotation/revocation, backend backup/restore reconciliation, and version/CRD compatibility policy
- **Verifiable releases**: signed Operator/Controller/Agent images with SBOMs, signed checksum manifest for binaries and systemd packages, Helm OCI chart, versioned Octavia package and gated draft-to-published releases
- **v1.0.0**: feature-frozen stable compatibility line with 12-month security maintenance, published release notes and reproducible quick starts

## Architecture

```
┌─────────────────────────────────────────┐
│           kubectl / GitOps              │
│   (apply VirtualIP CRD manifests)       │
└────────────┬────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────┐
│      Kubernetes API Server              │
│  - VirtualIP CRD (arca.io/v1alpha1)     │
│  - CRD admission validation             │
└──────┬──────────────────────┬───────────┘
       │                      │
       ▼                      ▼
┌──────────────┐   ┌──────────────────────┐
│   Operator   │   │  Agent (per LB node) │
│  - Reconcile │   │  - K8s Informer      │
│  - Status    │   │  - Per-VIP Reconciler │
│  - Validation│   │  - Health Checks     │
└──────────────┘   │  - VPP DataPlane     │
                   │  - FRR Router        │
                   │  - bbolt Local Store  │
                   │  - OTel Telemetry    │
                   └──────────────────────┘
```

### VirtualIP Custom Resource Example

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 10.0.1.1
      weight: 1
    - address: 10.0.1.2
      weight: 1
  healthCheck:
    type: http
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
```

## Project Structure

```
arca-lb/
├── api/
│   └── v1alpha1/           # VirtualIP CRD types (kubebuilder)
├── cmd/
│   ├── operator/           # Operator (K8s controller) binary
│   └── arcalb-agent/       # Agent binary
├── config/                 # K8s manifests (generated + hand-written)
│   ├── crd/                # CRD YAML (controller-gen output)
│   ├── rbac/               # RBAC roles
│   ├── manager/            # Operator Deployment
│   ├── agent/              # Agent DaemonSet
│   └── samples/            # Example VirtualIP resources
├── internal/
│   ├── operator/           # Operator reconciler + optional webhook
│   ├── agent/              # Agent implementation
│   │   ├── config/         # Agent configuration
│   │   ├── dataplane/      # DataPlane interface (VPP, Noop)
│   │   ├── routing/        # Router interface (FRR, Noop)
│   │   ├── store/          # bbolt local persistence
│   │   ├── watcher/        # K8s informer-based CRD watcher
│   │   ├── reconciler/     # Per-VIP reconciler
│   │   └── healthcheck/    # Health check engine
│   └── pkg/otel/           # OpenTelemetry setup
├── octavia-driver/         # OpenStack Octavia provider driver (Python)
├── deploy/                 # Deployment artifacts
├── docs/                   # Documentation
└── test/                   # Tests
```

## Requirements

- **Go**: 1.27.5+ (development)
- **Kubernetes**: 1.28+ (runtime)
- **VPP**: 25.10 (recommended, Agent runtime; matches `govpp v0.13.0` binapi)
- **FRRouting**: 10.x with `mgmtd` (Agent runtime, optional)
- **controller-gen**: For CRD/deepcopy code generation
- **Docker**: 20.10+ (optional)

## Quickstart

### 1. Clone and build

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make deps
make build
```

### 2. Install the CRD

```bash
make manifests
kubectl apply -f config/crd/bases/
```

### 3. Deploy the Operator

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
```

### 4. Deploy the Agent (DaemonSet)

```bash
kubectl apply -f config/agent/
```

### 5. Create a VirtualIP

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
kubectl get vip
```

## Makefile Targets

```bash
make help          # Show available targets
make deps          # Download dependencies
make build         # Build operator and agent binaries
make test          # Run tests
make lint          # Run linters
make manifests     # Generate CRD manifests (controller-gen)
make generate      # Generate deepcopy methods (controller-gen)
make proto         # Generate Protocol Buffers code (v1)
make docker        # Build Operator and Agent images
make clean         # Remove build artifacts
```

## Documentation

For detailed documentation, see the `docs/` directory.

### Installation and quick starts
- [Installation Guide](docs/installation.md) - Installation steps and setup
- [Kubernetes Quick Start](docs/quickstart-kubernetes.md) - v0.27 artifact verification, Helm OCI install, first VIP, traffic and deletion
- [systemd Quick Start](docs/quickstart-systemd.md) - v0.27 artifact verification, packages, Controller/Agent, first VIP, traffic and deletion
- [Configuration Guide](docs/configuration.md) - How to configure Operator and Agent
- [Backend Server Setup Guide](docs/backend-setup.md) - How to configure backend servers
- [Bare Metal and VM Deployments](docs/bare-metal-vm.md) - systemd packages, external storage, node authorization, and management without Kubernetes

### Operations
- [CLI Diagnostics, Configuration Validation and Planned Shutdowns](docs/planned-shutdown.md) - config validate, doctor, diagnostic bundles and planned maintenance behavior
- [Observability and Operations](docs/observability.md) - metrics, alerts, dashboards, runbooks, and diagnostics
- [Backup, Restore and Reconciliation](docs/backup-restore.md) - backend backup/restore, stale-snapshot protection and reconcile procedure
- [Agent Enrollment, Certificate Rotation, Revocation and Retirement](docs/agent-certificates.md) - certificate rotation/revocation and target authorization
- [Compatibility, Version Skew and Support Matrix](docs/compatibility.md) - v1.0 support matrix, SemVer, upgrade paths, v1beta1 decision and deprecation policy
- [v1.0.0 Release Notes and Verification Evidence](docs/release-notes-v1.0.0.md) - release highlights, compatibility, known limitations and linked test records
- [Security Hardening](docs/security.md) - RBAC, container hardening, NetworkPolicy, SBOMs, signed images and release artifact verification
- [Troubleshooting](docs/troubleshooting.md) - Common issues and fixes
- [OpenStack Octavia Integration](docs/octavia.md) - Octavia provider driver setup
- [Octavia Operations Guide](docs/octavia-operations.md) - Octavia status checks and route ERROR recovery

### API and integration
- [API Reference](docs/api.md) - CRD API reference and REST API (v1)
- [Controller, Storage Interface and etcd](docs/controller-v2.md) - Controller v2, dedicated etcd, mTLS Agent stream, CRD import
- [Authenticated Controller REST API and Direct Octavia Integration](docs/controller-rest.md) - mTLS REST API, ownership/idempotency, and Octavia Controller mode without Kubernetes
- [Multiple LB Clusters](docs/multi-cluster.md) - LBCluster membership, placement, activation gate, migration, and Octavia placement
- [Management Across Kubernetes Clusters](docs/multi-k8s.md) - central Controller, Agent-only Helm installs, status freshness, and outage convergence
- [Octavia Compatibility and Operations](docs/octavia-compatibility.md) - API matrix, idempotency, recovery, Tempest, upgrades
- [Tenant Isolation Policy](docs/tenant-isolation.md) - multi-tenant RBAC, address pool, and data-plane boundaries

### Development and verification
- [Architecture](docs/architecture.md) - System architecture and design
- [Development Environment](docs/development.md) - Dev environment setup and workflow
- [Contribution Guide](docs/contributing.md) - How to contribute to the project
- [Agent Update Flow](docs/agent-update-flow.md) - Watcher → reconciler → VPP ApplyVIP trace
- [Stateless Controller-Stream Agent](docs/stateless-agent.md) - v0.18 stateless Agent source, rollback, migration and outage behavior
- [Controller Availability and Delta Synchronization](docs/controller-availability.md) - v0.19 active-active Controllers, session epochs, delta sync and failure behavior
- [Legacy Components](docs/legacy-components.md) - v1 compatibility, distribution/support status and deprecation plan
- [E2E Verification Environment](docs/e2e-lab.md) - kind and Proxmox VPP/FRR lab
- [High Availability and Recovery Verification](docs/ha-recovery.md) - failure scenarios, measurements, and limitations
- [Data-Plane Partitions and Path Exclusion](docs/data-plane-partitions.md) - vantage points, automatic/manual exclusion, BFD coverage
- [Performance and Scalability Verification](docs/performance.md) - load test procedures, measurements, bottlenecks, and verified ranges
- [CRD Validation Assessment](docs/crd-validation.md) - v1beta1 migration decision and CEL/webhook responsibilities
- [IPv6 and Dual-Stack Support](docs/ipv6-dual-stack.md) - supported IPv6/dual-stack scope and limitations

## Contributing

Contributions are welcome! See [docs/contributing.md](docs/contributing.md).

## Contact

For inquiries, open an issue on [GitHub Issues](https://github.com/akam1o/arca-lb/issues). For security reports, use [GitHub Security Advisories](https://github.com/akam1o/arca-lb/security/advisories).

## License

Apache License 2.0
