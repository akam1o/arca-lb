# arca-lb

English | [日本語](README.ja.md)

**arca-lb** is a Layer 4 load balancer built on VPP (Vector Packet Processing) and FRR/BGP for bare metal, VMs, and Kubernetes. It combines wire-rate packet processing, ECMP horizontal scaling, and an auditable control plane managed through Kubernetes CRDs, an mTLS Controller REST API, `arcalbctl`, or OpenStack Octavia.

## Part of the Arca infrastructure stack

arca-lb is one component of Arca, an open-source infrastructure stack for self-hosted clouds, Kubernetes and OpenStack environments, edge clusters, labs, and small service providers.

Related projects:

- **arca-router**: VPP/FRR-based software router
- **arca-dns**: Anycast DNS infrastructure with DNSSEC support
- **arca-storage**: Software-defined storage with CSI/Cinder/Manila integration

## Why this project matters

Private-cloud and edge operators need vendor-neutral networking components that are reproducible, inspectable, and automatable. arca-lb provides VPP-based L4 load balancing while keeping configuration distribution, health checking, route announcements, and recovery behavior explicit and verifiable.

## Release Artifacts

- **Controller image**: `ghcr.io/akam1o/arca-lb-controller`
- **Operator image**: `ghcr.io/akam1o/arca-lb-operator`
- **Agent image**: `ghcr.io/akam1o/arca-lb-agent`
- **Helm chart (OCI)**: `oci://ghcr.io/akam1o/charts/arca-lb`
- **Packages & binaries**: systemd Controller/Agent tarballs, standalone binaries (`arcalbctl`, etc.), and the OpenStack Octavia Python wheel/sdist are published on [GitHub Releases](https://github.com/akam1o/arca-lb/releases) with Cosign signatures, Cyclonedx SBOMs, and signed SHA-256 checksums.

## Features

- **High-performance data plane**: Wire-rate L4 packet processing via the VPP LB plugin (`L3DSR`, `GRE4`/`GRE6`, `NAT4`/`NAT6`).
- **Automatic BGP/ECMP routing**: Dynamic VIP route announcements and withdrawal through FRRouting (`mgmtd`).
- **Flexible health checks**: Per-VIP HTTP/HTTPS, TCP, Ping, and TLS hello probes with configurable intervals and rise/fall thresholds.
- **Central Controller v2 & stateless Agents (recommended)**: Active-active Controllers backed by dedicated etcd, PostgreSQL, or MySQL distribute configuration over mTLS gRPC streams with delta sync and epoch fencing. Stateless Agents keep applied state in memory and continue forwarding during control-plane outages.
- **Bare metal, VM, and Kubernetes support**: Run Agents as a Kubernetes DaemonSet or under systemd on Linux hosts without Kubernetes. Manage multiple LB clusters and multiple independent Kubernetes clusters from a single central Controller.
- **Multiple management interfaces**: Declarative Kubernetes CRDs (`VirtualIP`, `LBCluster`), authenticated mTLS Controller REST API, `arcalbctl` CLI, and an OpenStack Octavia provider driver (Kubernetes CRD mode or direct Controller REST mode).
- **Kubernetes Direct mode**: Optional Operator + DaemonSet Agent deployment without a central Controller for single-cluster Kubernetes setups.
- **Security and lifecycle**: Least-privilege RBAC, hardened non-privileged containers, per-target authorization policies, Agent certificate enrollment/rotation/revocation, and backend backup/restore reconciliation.
- **Observability and operations**: OpenTelemetry traces/metrics, Prometheus endpoints, alert rules and runbooks, `arcalbctl config validate` / `doctor` / `vip list --status`, diagnostic bundles, and verified planned-shutdown procedures.
- **Stable v1.0.x line**: Feature-frozen compatibility line with SemVer guarantees, documented upgrade/rollback paths, and 12-month security maintenance (see [SECURITY.md](SECURITY.md) and [Compatibility](docs/compatibility.md)).

## Architecture

### Recommended Controller mode (bare metal, VMs, and Kubernetes)

```mermaid
flowchart TB
    subgraph Mgmt["Management Interfaces"]
        K8s["Kubernetes CRDs<br/>(VirtualIP / LBCluster) + Operator"]
        REST["Controller REST API (mTLS)"]
        Octavia["OpenStack Octavia Driver"]
        CLI["arcalbctl CLI"]
    end

    K8s <--> Ctrl["Controller v2 (Active-Active)"]
    REST <--> Ctrl
    Octavia <--> Ctrl
    CLI <--> Ctrl

    Ctrl <--> Store[("Shared Storage<br/>etcd / PostgreSQL / MySQL")]
    Ctrl <-->|"gRPC / mTLS<br/>(snapshot + delta sync)"| AgentK8s["Stateless Agent<br/>(Kubernetes DaemonSet)"]
    Ctrl <-->|"gRPC / mTLS<br/>(snapshot + delta sync)"| AgentSys["Stateless Agent<br/>(Bare Metal / VM systemd)"]

    AgentK8s --> DP1["Local VPP DataPlane & FRR/BGP"]
    AgentSys --> DP2["Local VPP DataPlane & FRR/BGP"]
```

In **Kubernetes Direct mode**, the Operator reconciles `VirtualIP` CRDs while DaemonSet Agents watch the Kubernetes API directly using Informers and a local `bbolt` store. See [Architecture](docs/architecture.md) for both topologies.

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

## Quick Start

For production or evaluation deployments, start from the verified v1.0.0 quick starts using published release artifacts:

- **Kubernetes (Helm OCI)**: [Kubernetes Quick Start](docs/quickstart-kubernetes.md) — artifact verification, Helm install (`oci://ghcr.io/akam1o/charts/arca-lb`), first VIP, traffic check, and cleanup.
- **Bare metal / VM (systemd)**: [systemd Quick Start](docs/quickstart-systemd.md) — artifact verification, Controller v2 + etcd + systemd Agent setup, mTLS certificates, first VIP, traffic check, and cleanup.

### Build from source (development)

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make deps
make build
```

Built binaries are placed in `bin/` (`arcalb-controller-v2`, `arcalb-agent`, `arcalb-operator`, `arcalbctl`). See [Installation Guide](docs/installation.md) and [Development Environment](docs/development.md) for local Kubernetes (`kind`) and lab setups.

## Project Structure

```
arca-lb/
├── api/
│   ├── v1alpha1/           # VirtualIP and LBCluster CRD types (kubebuilder)
│   ├── proto/              # gRPC protobuf definitions (Controller v2 & legacy v1)
│   └── openapi/            # OpenAPI specifications
├── cmd/
│   ├── arcalb-controller-v2/ # Central Controller v2 binary
│   ├── arcalb-agent/       # Agent binary (Controller stream & K8s Direct)
│   ├── operator/           # Kubernetes Operator binary
│   ├── arcalbctl/          # Operational & diagnostic CLI
│   └── arcalb-controller/  # Legacy v1 Controller (undistributed in v1.0.0)
├── config/                 # Kubernetes manifests (CRD, RBAC, manager, agent, samples)
├── deploy/                 # Helm chart, Dockerfiles, systemd units, example configs, observability
├── internal/
│   ├── controller/         # Controller v2 storage, gRPC, REST API, reconciliation
│   ├── operator/           # Operator reconciler and optional webhook
│   ├── agent/              # Agent config, VPP dataplane, FRR routing, health checks, reconciler
│   ├── lbcluster/          # LBCluster placement and membership logic
│   ├── virtualip/          # Shared VirtualIP validation and models
│   └── common/             # Shared utilities and telemetry
├── octavia-driver/         # OpenStack Octavia provider driver (Python)
├── scripts/                # Packaging, release verification, and diagnostic bundle scripts
├── docs/                   # Documentation (English and Japanese)
└── test/                   # Integration and E2E lab test suites
```

## Requirements

- **Go**: 1.27.5+ (development)
- **VPP**: 25.10 (Agent runtime; matches `govpp v0.13.0` binapi)
- **FRRouting**: 10.x with `mgmtd` (Agent runtime, optional when BGP routing is disabled)
- **Controller storage** (Controller mode): etcd 3.5.x, PostgreSQL 16, or MySQL 8.0
- **Kubernetes**: 1.28+ and Helm 3.19+ (optional; required for Operator / DaemonSet deployments)
- **Docker**: 20.10+ (optional, for building container images)

## Makefile Targets

```bash
make help             # Show available targets
make deps             # Download Go module dependencies
make build            # Build Controller v2, Operator, Agent, and arcalbctl binaries
make test             # Run unit tests with race detector and coverage
make lint             # Run golangci-lint v2
make manifests        # Generate CRD manifests (controller-gen)
make generate         # Generate deepcopy methods (controller-gen)
make verify-generate  # Verify generated CRD and deepcopy files are up to date
make proto            # Generate Protocol Buffers and gRPC code
make packages         # Build bare-metal/VM systemd packages (linux/amd64)
make docker           # Build Operator and Agent Docker images
make clean            # Remove build artifacts
```

## Documentation

See `docs/` for detailed guides (all documents are available in English and Japanese), [ROADMAP.md](ROADMAP.md) for the release roadmap, and [SECURITY.md](SECURITY.md) for vulnerability reporting and support timelines.

### Getting Started & Installation
- [Kubernetes Quick Start](docs/quickstart-kubernetes.md) — v1.0.0 artifact verification, Helm OCI install, first VIP, traffic check, and deletion
- [systemd Quick Start](docs/quickstart-systemd.md) — v1.0.0 artifact verification, systemd packages, Controller/Agent setup, first VIP, and deletion
- [Installation Guide](docs/installation.md) — Overview of deployment modes, Helm OCI, systemd packages, manifests, and upgrades
- [Configuration Guide](docs/configuration.md) — Controller v2, Agent, Operator, and CRD configuration reference
- [Backend Server Setup Guide](docs/backend-setup.md) — Configuring real servers for L3DSR, GRE4, loopback VIPs, and MTU
- [Bare Metal and VM Deployments](docs/bare-metal-vm.md) — systemd packages, external storage, node authorization, and management without Kubernetes

### Architecture & Integration
- [Architecture](docs/architecture.md) — Controller mode and Kubernetes Direct mode architecture and component design
- [API Reference](docs/api.md) — `VirtualIP` / `LBCluster` CRD reference, Controller REST API, and gRPC API overview
- [Controller, Storage Interface and etcd](docs/controller-v2.md) — Controller v2 storage backends (etcd/PostgreSQL/MySQL), mTLS Agent stream, and CRD import
- [Stateless Controller-Stream Agent](docs/stateless-agent.md) — Stateless Agent mode, snapshot rollback, migration, and outage behavior
- [Controller Availability and Delta Synchronization](docs/controller-availability.md) — Active-active Controllers, session epochs, delta sync, and failover
- [Authenticated Controller REST API and Direct Octavia Integration](docs/controller-rest.md) — mTLS REST API, ownership/idempotency, and Octavia without Kubernetes
- [Multiple LB Clusters](docs/multi-cluster.md) — `LBCluster` membership, placement, activation gate, migration, and Octavia placement
- [Management Across Kubernetes Clusters](docs/multi-k8s.md) — Central Controller managing Agent-only Helm installations across Kubernetes clusters
- [OpenStack Octavia Integration](docs/octavia.md) — Octavia provider driver setup (Kubernetes CRD and Controller REST modes)
- [Octavia Operations Guide](docs/octavia-operations.md) — Status checks, reconciliation, and route ERROR recovery
- [Octavia Compatibility and Operations](docs/octavia-compatibility.md) — API support matrix, idempotency, recovery, Tempest, and upgrades
- [Tenant Isolation Policy](docs/tenant-isolation.md) — Multi-tenant RBAC, address pools, and data-plane boundaries
- [IPv6 and Dual-Stack Support](docs/ipv6-dual-stack.md) — Supported IPv6/dual-stack scope and limitations

### Operations, Security & Releases
- [Observability and Operations](docs/observability.md) — Metrics, alerts, dashboards, runbooks, and diagnostics
- [CLI Diagnostics, Configuration Validation and Planned Shutdowns](docs/planned-shutdown.md) — `arcalbctl config validate`, `doctor`, diagnostic bundles, and graceful maintenance
- [Backup, Restore and Reconciliation](docs/backup-restore.md) — Storage backup/restore, stale-snapshot protection, and reconciliation
- [Agent Enrollment, Certificate Rotation, Revocation and Retirement](docs/agent-certificates.md) — Certificate lifecycle and per-target authorization
- [Security Hardening](docs/security.md) — RBAC, container hardening, NetworkPolicy, SBOMs, signed images, and artifact verification
- [Troubleshooting](docs/troubleshooting.md) — Common Controller, Operator, Agent, VPP, FRR, and backend issues
- [Compatibility, Version Skew and Support Matrix](docs/compatibility.md) — v1.0 support matrix, SemVer, upgrade paths, and deprecation policy
- [v1.0.0 Release Notes and Verification Evidence](docs/release-notes-v1.0.0.md) — Release highlights, compatibility, known limitations, and linked test records
- [Legacy Components](docs/legacy-components.md) — Legacy v1 support status and deprecation plan

### Development & Verification
- [Development Environment](docs/development.md) — Local setup, build/test workflow, and release process
- [Contribution Guide](docs/contributing.md) — Issue reporting, PR workflow, and coding conventions
- [Agent Update Flow](docs/agent-update-flow.md) — Detailed trace from configuration update through reconciler to VPP `ApplyVIP`
- [E2E Verification Environment](docs/e2e-lab.md) — `kind` and Proxmox VPP/FRR lab test suites
- [High Availability and Recovery Verification](docs/ha-recovery.md) — Failure scenarios, measurements, and limitations
- [Data-Plane Partitions and Path Exclusion](docs/data-plane-partitions.md) — Vantage points, automatic/manual exclusion, and BFD coverage
- [Performance and Scalability Verification](docs/performance.md) — Load test procedures, measurements, bottlenecks, and verified ranges
- [CRD Validation Assessment](docs/crd-validation.md) — `v1alpha1` vs `v1beta1` decision and CEL/webhook responsibilities

## Contributing

Contributions are welcome. See [docs/contributing.md](docs/contributing.md) for guidelines.

## Contact

For questions or bug reports, open an issue on [GitHub Issues](https://github.com/akam1o/arca-lb/issues). For security vulnerabilities, see [SECURITY.md](SECURITY.md) or use [GitHub Security Advisories](https://github.com/akam1o/arca-lb/security/advisories).

## License

Apache License 2.0
