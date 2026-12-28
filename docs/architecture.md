# arca-lb Architecture

[English](./architecture.md) | [日本語](./architecture.ja.md)

This document describes the architecture and design principles of arca-lb.

## Overview

arca-lb is a Layer 4 load balancer built on VPP (Vector Packet Processing) and FRR/BGP for bare metal, VMs, and Kubernetes. It supports two control-plane topologies:

1. **Controller mode (recommended for new installations)**: Active-active central Controllers (`arcalb-controller-v2`) backed by a shared datastore (dedicated etcd, PostgreSQL, or MySQL) validate configuration, decide placement, and stream snapshots/deltas over mTLS gRPC to stateless Agents running on Kubernetes (DaemonSet) or bare metal/VMs (`systemd`). Management interfaces include Kubernetes CRDs via the Operator, the mTLS Controller REST API, `arcalbctl`, and the OpenStack Octavia provider driver.
2. **Kubernetes Direct mode**: For single-cluster Kubernetes environments, the Operator reconciles `VirtualIP` and `LBCluster` CRDs while DaemonSet Agents watch the Kubernetes API directly using Informers and a local `bbolt` store.

## System Architecture

### Controller mode (recommended)

```mermaid
flowchart TB
    subgraph Mgmt["Management Interfaces"]
        K8s["Kubernetes API<br/>(VirtualIP / LBCluster CRDs) + Operator"]
        REST["Controller REST API (mTLS)"]
        Octavia["OpenStack Octavia Driver"]
        CLI["arcalbctl CLI"]
    end

    K8s <--> Ctrl["Controller v2 (Active-Active)<br/>Validation · Placement · Ownership · Status"]
    REST <--> Ctrl
    Octavia <--> Ctrl
    CLI <--> Ctrl

    Ctrl <--> Store[("Shared Storage<br/>etcd / PostgreSQL / MySQL")]
    Ctrl <-->|"gRPC / mTLS<br/>(Enroll · Snapshot · Delta · ACK/NACK)"| AgentSys["Stateless Agent (systemd)"]
    Ctrl <-->|"gRPC / mTLS<br/>(Enroll · Snapshot · Delta · ACK/NACK)"| AgentK8s["Stateless Agent (K8s DaemonSet)"]

    AgentSys --> DP1["Per-VIP Reconciler · HealthCheck Engine<br/>VPP DataPlane · FRR Router"]
    AgentK8s --> DP2["Per-VIP Reconciler · HealthCheck Engine<br/>VPP DataPlane · FRR Router"]
```

### Kubernetes Direct mode

```
┌─────────────────────────────────────────┐
│           kubectl / GitOps              │
│   (apply VirtualIP / LBCluster CRDs)    │
└────────────┬────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────┐
│      Kubernetes API Server              │
│  - VirtualIP / LBCluster CRDs           │
│  - CRD admission validation             │
└──────┬──────────────────────┬───────────┘
       │                      │
       ▼                      ▼
┌──────────────────┐ ┌───────────────────────────┐
│     Operator     │ │   Agent (per LB node)     │
│ ┌──────────────┐ │ │ ┌───────────────────────┐ │
│ │ VirtualIP &  │ │ │ │ K8s Watcher           │ │
│ │ LBCluster    │ │ │ │ (Informer + Event)    │ │
│ │ Reconcilers  │ │ │ └───────────┬───────────┘ │
│ └──────────────┘ │ │             ▼             │
│ ┌──────────────┐ │ │ ┌───────────────────────┐ │
│ │ Optional     │ │ │ │ Per-VIP Reconciler    │ │
│ │ Webhook      │ │ │ │ (goroutine per VIP)   │ │
│ └──────────────┘ │ │ └──┬─────────┬──────┬───┘ │
└──────────────────┘ │    ▼         ▼      ▼     │
                     │ ┌──────┐ ┌──────┐ ┌─────┐ │
                     │ │ Data │ │Router│ │ HC  │ │
                     │ │Plane │ │(FRR) │ │Engine│ │
                     │ └──┬───┘ └──────┘ └─────┘ │
                     │    │                      │
                     │ ┌──┴───────────────┐      │
                     │ │ bbolt Local Store│      │
                     │ └──────────────────┘      │
                     │ ┌──────────────────┐      │
                     │ │ OTel + Prometheus│      │
                     │ └──────────────────┘      │
                     └────────────┬──────────────┘
                                  │
                                  ▼
                     ┌────────────────────────────┐
                     │ VPP (Vector Packet Processing) │
                     │ - L4 Load Balancer Plugin  │
                     │ - Maglev Hashing           │
                     └────────────────────────────┘
```

## Component Details

### Controller v2 (`arcalb-controller-v2`)

In Controller mode, one or more active-active Controller replicas share a single storage backend (dedicated etcd 3.5.x, PostgreSQL 16, or MySQL 8.0):

1. **Authoritative Configuration & Ownership**: Validates `VirtualIP`, `LBCluster`, and `DeploymentTarget` resources, detects VIP conflicts, enforces single-owner mutation rules across management sources (Kubernetes Operator, REST API, Octavia, CLI), and increments monotonic revisions.
2. **Agent Registration & mTLS gRPC Stream**: Enrolls Agents by immutable UUID and SPIFFE/SAN identity, enforces per-target authorization policies, and pushes full snapshots or incremental deltas with session epochs.
3. **Status Aggregation**: Collects per-Agent ACK/NACK results and backend health reports and exposes aggregated status to the Operator, REST API, Octavia driver, and `arcalbctl`.
4. **Authenticated REST API**: Exposes an mTLS HTTPS API for direct VIP management without Kubernetes.

See [Controller, Storage Interface and etcd](./controller-v2.md), [Controller Availability and Delta Synchronization](./controller-availability.md), and [Authenticated Controller REST API](./controller-rest.md) for details.

### Operator (`arcalb-operator`)

The Operator runs as a Deployment in Kubernetes (HA by default with 2 replicas and leader election):

1. **VirtualIPReconciler**: Watches `VirtualIP` CRDs, validates `LBCluster` placement, manages Finalizers, and updates `.status` (`observedGeneration`, `healthyBackends`, `conditions`). When connected to Controller v2 (`--controller-endpoint`), it imports CRD changes into the Controller and reflects aggregated status back to the CRD.
2. **LBClusterReconciler**: Watches `LBCluster` CRDs, validates node membership and address ranges, blocks deletion of in-use clusters with Finalizers, tracks Agent readiness, and gates non-default cluster activation on cluster-capable Agent Leases.
3. **CRD admission validation**: OpenAPI/CEL rules validate `VirtualIP` and `LBCluster` specs at admission time (IP format, port range, protocol, DSCP, backend weights, health checks, immutable `clusterRef`). An optional validating webhook handles cross-resource checks.

### Agent (`arcalb-agent`)

One Agent runs on each LB node, either as a Kubernetes DaemonSet or as a `systemd` service on bare metal/VMs:

1. **Configuration Source**:
   - **Controller stream (`agent.source: controller`, stateless)**: Connects to Controller v2 over mTLS gRPC, applies snapshots/deltas atomically in memory, sends ACK/NACK, and rolls back to the last good in-memory snapshot if a new revision fails. No local database (`bbolt`) or Kubernetes API access is required.
   - **Kubernetes Direct (`agent.source: kubernetes`)**: Watches `VirtualIP` and `LBCluster` CRDs via `client-go` Informers, filters by cluster membership, and caches state in a local `bbolt` store for resilience during Kubernetes API outages.
2. **Per-VIP Reconciler**: Spawns one goroutine per VIP; computes desired-state diffs and reconciles DataPlane + Router.
3. **DataPlane (interface)**: Abstracts VPP control (`VPPDataPlane` for production, `NoopDataPlane` for testing).
4. **Router (interface)**: Abstracts FRR/BGP route management (`FRRRouter` for production, `NoopRouter` for testing).
5. **HealthCheck Engine**: Runs per-VIP probes (HTTP/HTTPS, TCP, Ping, TLS hello) and triggers reconciliation on state transitions.
6. **Metrics / Telemetry**: Exposes Prometheus metrics (`/metrics`), health/status endpoints (`/status`), and OpenTelemetry (OTLP) traces and metrics.

See [Stateless Controller-Stream Agent](./stateless-agent.md) and [Agent Update Flow](./agent-update-flow.md) for details.

### CLI (`arcalbctl`)

`arcalbctl` is the operational and diagnostic CLI for Controller mode:
- `arcalbctl config validate` validates Controller and Agent YAML files before rollout.
- `arcalbctl doctor` checks Controller, storage, certificates, and Agent sync health.
- `arcalbctl vip` / `cluster` / `target` / `agent` commands inspect and manage resources over mTLS.

## Data Flows

### VIP creation flow (Controller mode)

```
1. Operator / REST API / Octavia / arcalbctl → Controller v2
   Submit VirtualIP create/update request

2. Controller v2 → Validation & Storage (etcd / PostgreSQL / MySQL)
   Validate spec, check ownership/conflicts, persist new revision

3. Controller v2 → Stateless Agents (mTLS gRPC stream)
   Push delta (or full snapshot) to Agents in the target LBCluster

4. Agent → Per-VIP Reconciler → DataPlane (VPP) & Router (FRR)
   EnsureVIP() + SyncBackends() + AnnounceRoute()

5. Agent → HealthCheck Engine
   Start probes for the VIP backends

6. Agent → Controller v2
   Send ACK/NACK and backend health status
```

### Health check flow

```
1. HealthCheck Engine → Prober
   Probe() at configured interval

2. Prober → Backend Server
   HTTP/HTTPS, TCP, Ping, or TLS hello request

3. Prober → HealthCheck Engine
   V2ProbeResult (success/failure)

4. HealthCheck Engine → State Tracker
   Update rise/fall counters

5. HealthCheck Engine → Reconciler (callback)
   OnHealthChange(vipName)

6. Reconciler → DataPlane (VPP)
   SyncBackends() (add/remove unhealthy backends)

7. Reconciler → Router (FRR)
   WithdrawRoute() if no healthy backends remain
```

### VIP deletion flow

```
1. Management client → Controller v2 (or Kubernetes API in Direct mode)
   Delete VirtualIP

2. Controller v2 / Informer → Agent
   Deliver deletion delta / Delete event

3. Agent → HealthCheck Engine
   StopVIP()

4. Agent → Per-VIP Reconciler
   OnVIPDelete(vip)

5. Reconciler → DataPlane (VPP)
   DeleteVIP()

6. Reconciler → Router (FRR)
   WithdrawRoute()
```

## Design Principles

1. **Declarative, single-owner configuration**: Desired VIP state is defined declaratively (via CRDs, REST API, Octavia, or CLI). In Controller mode, each resource tracks its owning source so external controllers cannot silently overwrite one another.
2. **Stateless data-plane nodes**: In Controller mode, LB nodes hold no durable database. Replacement or reprovisioned nodes enroll with a client certificate and converge from the Controller snapshot.
3. **Event-driven reconciliation**: Configuration changes and health check transitions trigger immediate, diff-based reconciliation per VIP.
4. **Outage resilience**: Running Agents continue forwarding packets, running health checks, and managing FRR routes during Controller or Kubernetes API outages. Graceful shutdown preserves VPP state across restarts.
5. **Pluggable interfaces**: `DataPlane`, `Router`, and `Storage` are Go interfaces with mock/Noop implementations for unit and CI testing without VPP/FRR.
6. **Observability**: OpenTelemetry (OTLP) traces and metrics, Prometheus scrape endpoints, structured logs (`log/slog`), and `arcalbctl` diagnostics.

## Technology Stack

- **Language**: Go 1.27 module language version, built and tested with Go toolchain 1.27.5
- **Controller v2**: gRPC (`google.golang.org/grpc`), HTTPS REST (`gin`), storage drivers for `etcd/client/v3`, PostgreSQL (`lib/pq`), and MySQL (`go-sql-driver/mysql`)
- **Operator**: `sigs.k8s.io/controller-runtime`, CRD OpenAPI/CEL validation + optional admission webhook
- **Agent**: `go.fd.io/govpp v0.13.0` (VPP 25.10 binapi), FRR 10.x via `vtysh`, `client-go` Informers + `go.etcd.io/bbolt` (Kubernetes Direct mode only)
- **Observability**: Prometheus `client_golang` + OpenTelemetry

## Scalability

- **Controller v2**: Horizontally scalable active-active replicas sharing a single etcd/PostgreSQL/MySQL backend; session epochs prevent stale writes during failover.
- **Operator**: HA Deployment (`replicas: 2`) with leader election and PodDisruptionBudget.
- **Agent**: One Agent per LB node (DaemonSet or `systemd`), scaling horizontally with BGP ECMP. Per-VIP reconciler goroutines and worker-pool health checks process VIPs in parallel.

## Security

- **Controller mode**: Mutual TLS (mTLS) for Agent gRPC streams, management REST/gRPC APIs, and storage connections; SPIFFE/SAN identity binding; certificate rotation and revocation; per-target authorization policies.
- **Kubernetes**: Least-privilege RBAC, CRD OpenAPI/CEL admission validation, hardened non-privileged containers (`privileged: false`, read-only root filesystem, all capabilities dropped), optional NetworkPolicy.
- **Supply chain**: Cosign-signed container images, CycloneDX SBOMs, and signed SHA-256 checksum manifests for all release artifacts.

See [Security Hardening](./security.md) and [Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md) for details.

## Next Steps

- [Kubernetes Quick Start](./quickstart-kubernetes.md) or [systemd Quick Start](./quickstart-systemd.md) to deploy v1.0.0
- [Configuration Guide](./configuration.md) for Controller, Agent, and Operator settings
- [Development Environment](./development.md) to build and test locally
