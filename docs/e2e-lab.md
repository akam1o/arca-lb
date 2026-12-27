# E2E Verification Environment

[English](./e2e-lab.md) | [日本語](./e2e-lab.ja.md)

This guide describes the end-to-end (E2E) verification environments for the
current v2 Operator + Agent path:

1. **kind E2E** (CI-friendly): Kubernetes control loop with the Agent's noop
   data plane. It detects regressions in VirtualIP creation, updates, and
   deletion in CI without VPP or FRR.
2. **Proxmox lab** (real data plane): Kubernetes + VPP + FRR + GRE4 backends +
   a client VM, used to verify the real VPP LB programming, FRR/BGP route
   advertisement, traffic forwarding, and ECMP across two LB nodes.

## 1. kind E2E (CI)

`test/e2e/kind-e2e.sh` creates a kind cluster, builds the Operator and Agent
images, deploys them with the noop data plane, and verifies:

- VirtualIP creation and `Ready` / `DataPlaneReady` / `Serving` /
  `RouteAdvertised` conditions with 2/2 healthy backends;
- backend update (2 → 1 backend) and `observedGeneration` advancement;
- VirtualIP deletion and removal from the API server.

Requirements: Docker, kind, kubectl.

```bash
# Local run (IMAGE_PLATFORM defaults to linux/amd64; set
# IMAGE_PLATFORM=linux/arm64 on Apple Silicon for a local kind cluster)
./test/e2e/kind-e2e.sh

# Keep the cluster for inspection
KEEP_CLUSTER=1 ./test/e2e/kind-e2e.sh
```

The same script runs in the `e2e-kind` CI job.

## 2. Proxmox lab

The lab lives on the Proxmox VE host `192.168.1.11` (`pve01`). Scripts and
instructions are in [`test/e2e/proxmox/`](../test/e2e/proxmox/).

### Topology

| VMID | Name | Management IP | Data-plane IP | Role |
| ---: | --- | --- | --- | --- |
| 130 | `arcalb-cp` | `192.168.1.41` | — | k3s server (tainted control plane) |
| 131 | `arcalb-lb01` | `192.168.1.42` | VPP `10.80.0.21`, Linux health `10.80.0.31` | k3s agent, VPP 25.10, FRR 10.7 |
| 132 | `arcalb-lb02` | `192.168.1.43` | VPP `10.80.0.22`, Linux health `10.80.0.32` | k3s agent, VPP 25.10, FRR 10.7 |
| 133 | `arcalb-backend01` | `192.168.1.44` | `10.80.0.11` | HTTP backend, VIPs on `lo`, GRE tunnels to LB nodes |
| 134 | `arcalb-backend02` | `192.168.1.45` | `10.80.0.12` | HTTP backend, VIPs on `lo`, GRE tunnels to LB nodes |
| 135 | `arcalb-client` | `192.168.1.46` | `10.80.0.10` | curl client, FRR BGP peer, ECMP route |
| 136 | `arcalb-lb03` (optional) | `192.168.1.47` | VPP `10.80.0.23`, Linux health `10.80.0.33` | v0.15 multi-cluster node (`ENABLE_MULTI_CLUSTER=1`) |
| 137 | `arcalb-lb04` (optional) | `192.168.1.48` | VPP `10.80.0.24`, Linux health `10.80.0.34` | v0.15 multi-cluster node (`ENABLE_MULTI_CLUSTER=1`) |

All VMs are cloned from the Ubuntu 24.04 cloud-init template (VMID `9004`) on
storage `zfs01`. The data-plane NIC (`ens19`) is attached to the isolated bridge
`vmbr120`; management and Kubernetes traffic use `vmbr0`.

The Linux `ens19` address on the LB nodes (`.31`/`.32`) is intentionally
different from the VPP host-interface address (`.21`/`.22`). Health checks and
management traffic use the Linux address, while client traffic to the VIP is
routed to the VPP host-interface. This avoids duplicate ARP ownership between
Linux and VPP.

### Prerequisites

- Root SSH access to `192.168.1.11` (Proxmox VE host, VMID template `9004` on
  `zfs01`, SSH public key `/root/akamio.pub`).
- SSH access as `ubuntu` to `192.168.1.41`–`192.168.1.46` with the matching
  private key.
- `docker` and `kubectl` on the workstation.
- Internet access from the VMs for k3s, VPP (fd.io packagecloud), and FRR
  (deb.frrouting.org) packages.

### Create the VMs

Run on the Proxmox host:

```bash
ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/create-lab.sh
```

For the v0.15.0 two-cluster (2 nodes × 2 clusters) lab, set
`ENABLE_MULTI_CLUSTER=1` when creating and provisioning the lab:

```bash
ENABLE_MULTI_CLUSTER=1 ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/create-lab.sh
ENABLE_MULTI_CLUSTER=1 ./test/e2e/proxmox/provision.sh
```

This adds `lb03`/`lb04`, backend GRE tunnels and loopbacks for `10.82.0.0/24`,
and client BGP peers to `192.168.1.47`/`.48`.

`create-lab.sh` is idempotent: it creates `vmbr120` if needed and clones VMIDs
130–135 only when they do not already exist.

### Provision Kubernetes, VPP, FRR, and backends

From the workstation:

```bash
./test/e2e/proxmox/provision.sh
```

The script:

1. Installs k3s server on `arcalb-cp` and joins `arcalb-lb01`/`arcalb-lb02`.
2. Installs VPP `25.10-release` (matching `go.fd.io/govpp v0.13.0` binapi) and
   pins the packages; installs FRR 10.7 (with `mgmtd`, matching the Agent
   image's FRR tools); configures the VPP host interface, `lb conf
   ip4-src-address`, and FRR BGP sessions.
3. Configures the client with FRR BGP peers and ECMP routes for
   `10.80.0.100/32` and `10.80.0.102/32`.
4. Configures the backends with loopback VIPs (`10.80.0.100`, `10.80.0.102`),
   GRE tunnels to both LB nodes, and an HTTP server on port 80 (`/healthz`
   returns `ok`; `/` returns the backend hostname).
5. Builds `arcalb-operator`/`arcalb-agent` images natively on the Linux
   control-plane VM (Docker is installed there if needed, avoiding slow
   cross-platform builds on macOS) and loads them into both LB nodes (set
   `BUILD_IMAGES=0` to reuse already loaded images), deploys the CRD, RBAC,
   Operator, and Agent DaemonSet, and waits for rollout.

### Run the lifecycle and traffic smoke test

Fetch a kubeconfig from the control plane:

```bash
ssh ubuntu@192.168.1.41 'sudo cat /etc/rancher/k3s/k3s.yaml' \
  | sed 's|https://127.0.0.1:6443|https://192.168.1.41:6443|' \
  > /tmp/arcalb-kubeconfig
export KUBECONFIG=/tmp/arcalb-kubeconfig

./test/e2e/proxmox/smoke-test.sh
```

`smoke-test.sh` verifies for the GRE4 VIP `10.80.0.102`:

- VirtualIP status conditions and backend counts;
- active VIP and backend counts in VPP on both LB nodes;
- FRR static route and BGP advertisement on the client;
- GRE4 traffic from the client and ECMP distribution through both LB nodes;
- backend update (remove/restore `10.80.0.12`) and active VPP backend counts;
- deletion: Kubernetes object, active VPP VIP, FRR route, BGP route, and traffic
  are all removed.

### Run the high-availability and failure tests

```bash
./test/e2e/proxmox/failure-tests.sh
```

`failure-tests.sh` automates the v0.9.0-v0.13.0 scenarios: identical reapply and
backend add/remove preserving the VIP and existing keep-alive connections, VIP
attribute change drain/recreate, abrupt Agent pod termination, VPP restart
automatic reconnect/resync, FRR restart route re-advertisement, all-backends
failure BGP withdrawal/recovery, LB node failure/ECMP failover, rapid
health-check flapping route transition measurement, client/monitoring isolation
and node-wide data-plane partition behavior with a second vantage point, and
per-node Kubernetes API disconnection. Results, measurements, and limitations
are documented in [High Availability and Recovery Verification](./ha-recovery.md)
and [Data-Plane Partitions and Path Exclusion](./data-plane-partitions.md).

For local DB corruption, disk exhaustion on the Agent store filesystem,
Operator outage, and Kubernetes API server outage:

```bash
./test/e2e/proxmox/chaos-tests.sh
```

For v0.10.0 observability checks (Agent metrics, per-VIP traffic/flows, VPP
interface drops, ConfigInSync, condition Events, diagnostic bundle):

```bash
./test/e2e/proxmox/observability-tests.sh
```

For v0.11.0 performance and scalability checks (bulk VIP convergence, Agent
resource usage, Kubernetes API request rate, traffic throughput/latency,
packet sizes, CPU core comparison, and endurance):

```bash
RUN_BULK=0 RUN_TRAFFIC=1 ./test/e2e/proxmox/performance-tests.sh
RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=200 BULK_CYCLES=3 ./test/e2e/proxmox/performance-tests.sh
./test/e2e/proxmox/restart-recovery-tests.sh
./test/e2e/proxmox/set-lb-cores.sh 1
DURATION_SECONDS=600 ./test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh
```

See [Performance and Scalability Verification](./performance.md) for
procedures, measurements, bottlenecks, and verified ranges.

For v0.15.0 multi-cluster placement, isolation and failure recovery (requires
`ENABLE_MULTI_CLUSTER=1`):

```bash
./test/e2e/proxmox/multi-cluster-tests.sh
```

It creates `default` (lb01/lb02) and `internal` (lb03/lb04) `LBCluster`
resources and verifies concurrent VIP create/update/delete, zero foreign
VPP/BGP state, placement rejection, immutable `clusterRef`, migration
withdrawal/cleanup, deletion protection, and default traffic/status continuity
during total internal-cluster failure and recovery. See
[Multiple LB Clusters](./multi-cluster.md).

For v0.20.0 bare-metal/VM deployment without Kubernetes (requires
`ENABLE_MULTI_CLUSTER=1`, and lb03/lb04 with 4 GiB RAM because VPP's sysctl
reserves 1024 × 2 MiB hugepages; `create-lab.sh` now creates them with 4 GiB):

```bash
VERSION=v0.20.0-rc1 make packages
VERSION=v0.20.0 make packages
OLD_VERSION=v0.20.0-rc1 NEW_VERSION=v0.20.0 \
  ./test/e2e/proxmox/baremetal-vm-tests.sh
```

The script runs external etcd in Docker on `arcalb-cp` (not Kubernetes),
installs the Controller and bare-metal Agent packages on the physical
`pve01` host, stops `k3s-agent` and runs the systemd VPP/FRR Agent packages on
`lb03`/`lb04`, manages `BareMetal` and `VM` targets/clusters/VIPs with
`arcalbctl`, checks node authorization (`PermissionDenied` for Agent
certificates on `ManagementService` and no cross-cluster VPP programming),
verifies GRE4 traffic through both backends, reboots both VM nodes, and
upgrades/rolls back Agent and Controller packages. Test services are stopped
and `k3s-agent` is restored on exit unless `KEEP_LAB=1`. See
[Bare Metal and VM Deployments](./bare-metal-vm.md).

For v0.21.0 management across two independent Kubernetes clusters (requires
`ENABLE_MULTI_CLUSTER=1`, built packages `VERSION=v0.21.0`, Helm and kubectl on
the workstation, and Docker on `arcalb-cp`):

```bash
VERSION=v0.21.0 make packages
HELM_BIN=/path/to/helm ./test/e2e/proxmox/multi-k8s-tests.sh
```

The script builds the Agent image on `arcalb-cp`, creates an independent k3s
cluster on `lb03`/`lb04` (Kubernetes node names `arcalb-lb01`/`arcalb-lb02`),
runs the central Controller package on `pve01` with external etcd on
`arcalb-cp`, installs only the Agent via Helm in both clusters, and verifies
multi-LBCluster placement on one target, reused node names on another target,
status freshness during a management outage, cluster A updates while cluster B
is isolated, and deletion reconciliation after reconnection. It restores
cluster A's CRD-source workloads and rejoins `lb03`/`lb04` on exit unless
`KEEP_LAB=1`. See [Management Across Kubernetes Clusters](./multi-k8s.md).

For v0.22.0 OpenStack Octavia and authenticated REST API acceptance without
Kubernetes (requires `ENABLE_MULTI_CLUSTER=1` lab, built packages
`VERSION=v0.22.0-rc1`, Docker on `arcalb-cp`, and the local
`octavia-driver/.venv`):

```bash
VERSION=v0.22.0-rc1 make packages
./test/e2e/proxmox/rest-octavia-tests.sh
```

The script starts the Controller package on `pve01` with gRPC `:9443` and
REST `:9444` over mTLS, external etcd on `arcalb-cp`, and VPP/FRR Agents on
`lb03`/`lb04` outside Kubernetes. It verifies REST CRUD, allowed identities,
ownership isolation, idempotent create/delete retries, stale revision
conflicts, placement rejection and Agent status queries. It then runs the real
Octavia provider driver in `connection_mode = controller` through the
Controller REST API (via an SSH tunnel), verifies GRE4 traffic through both
backends, retries listener creation without duplicating the VIP, checks
cross-owner rejection from REST and gRPC management, updates member weight,
member set and health monitor, and deletes the VIP with VPP/FRR/BGP cleanup.
It restores `k3s-agent` on `lb03`/`lb04` on exit unless `KEEP_LAB=1`. See
[Authenticated Controller REST API and Direct Octavia Integration](./controller-rest.md).

For v0.23.0 security, backup/restore and upgrade acceptance (requires
`ENABLE_MULTI_CLUSTER=1` lab, packages `VERSION=v0.23.0-rc1`, downloaded
v0.22.0 packages for staged upgrade, Docker on `arcalb-cp`, Helm/kubectl on the
workstation, and `mysql:8.0.32`/`postgres:16-alpine`/`etcd` images on
`arcalb-cp`):

```bash
VERSION=v0.23.0-rc1 make packages
./test/e2e/proxmox/v023-security-tests.sh
./test/e2e/proxmox/backup-restore-tests.sh
HELM_BIN=/path/to/helm ./test/e2e/proxmox/staged-upgrade-tests.sh
HELM_BIN=/path/to/helm ./test/e2e/proxmox/helm-upgrade-tests.sh
```

- `v023-security-tests.sh` verifies tenant target authorization for gRPC and
  REST, certificate rotation with the same identity, old-certificate rejection,
  Agent revocation/retirement and reconnect rejection.
- `backup-restore-tests.sh` backs up and restores etcd, MySQL and PostgreSQL
  into separate environments while an Agent is running ahead of the restored
  revision, verifies stale-snapshot blocking, runs `arcalbctl restore
  reconcile`, checks ownership/UUID preservation and records recovery time.
- `staged-upgrade-tests.sh` mixes systemd Agents on `lb03`/`lb04` with a Helm
  Agent-only DaemonSet on cluster A, upgrades Controller and Agents one stage at
  a time from v0.22.0 to v0.23.0-rc1, and rolls back with traffic preserved.
- `helm-upgrade-tests.sh` installs v0.12.0 over the existing CRDs/VIPs and
  sequentially upgrades through each release to v0.23.0-rc1, rolling back to the
  previous release at every step while probing traffic and checking CRD/VIP
  retention and routes.

For v0.24.0 Controller 10-minute regression (requires `ENABLE_MULTI_CLUSTER=1`
lab, packages `VERSION=v0.24.0-rc1`, Docker on `arcalb-cp` with the etcd,
PostgreSQL and MySQL images, and SSH access to the lab; no Kubernetes or
`kubectl` dependency):

```bash
VERSION=v0.24.0-rc1 make packages
DURATION_SECONDS=600 VIP_COUNT=100 CHANGE_INTERVAL=5 STORAGE_BACKEND=all \
  RESULTS_DIR=/tmp/arcalb-v024 ./test/e2e/proxmox/endurance-tests.sh
```

The script starts Controller A as the systemd `arcalb-controller` service on
`pve01` (`:9443` gRPC, `:9444` REST, metrics `127.0.0.1:19100`) and Controller
B as a second process (`:9543` gRPC, REST disabled, metrics
`127.0.0.1:19101`) sharing one external etcd, MySQL or PostgreSQL backend. Two
systemd Agents on `lb03`/`lb04` point to different Controllers and run real
VPP/FRR with GRE4 traffic. The representative configuration creates 100 steady
VIPs (`10.90.0.1`-`10.90.0.100`) plus one toggle VIP (`10.82.0.102`), then
toggles the toggle VIP between one and two backends every 5 seconds for 600
seconds while the client VM probes traffic with unique source ports (avoiding
VPP LB flow-table affinity from previous backends). The driver timestamps the
REST commit, each Agent's ACK from the authenticated status API, and the
observed traffic change on one clock; the analyzer fails on missing
measurements, NACKs, restarts, steady traffic failures, misdeliveries, or
missing/stale VIPs and routes. It restores `k3s-agent` on `lb03`/`lb04` and
the original lab workloads on exit unless `KEEP_LAB=1`. The legacy kubectl
soak test moved to `legacy-kubernetes-endurance-tests.sh`. See
[Performance and Scalability Verification](./performance.md#v0240-controller-regression)
for conditions and results.

For v0.25.0 recovery under load, monitoring and restore/restart acceptance
(requires the same multi-cluster lab, packages `VERSION=v0.25.0-rc1`, Docker on
`arcalb-cp`, and no `kubectl` dependency):

```bash
VERSION=v0.25.0-rc1 make packages
VIP_COUNT=100 STORAGE_BACKEND=all RESULTS_DIR=/tmp/arcalb-v025 \
  ./test/e2e/proxmox/v025-recovery-tests.sh
```

The script uses the representative v0.24 configuration (100 steady VIPs + one
toggle VIP, two active-active Controllers and two systemd Agents with real
VPP/FRR) on each storage backend and runs single Controller A/B outages, total
Controller outage, storage outage, a WAN partition isolating lb04 from its
Controller, and a backup/restore sequence with Agent restart. Each scenario
uses `recovery_traffic_probe.py` to measure existing keep-alive connections and
new connections separately (zero failures required), and
`controller_alert_eval.py` to evaluate the v0.25 alert rules and confirm that
the affected Controller or Agent node is identified and that alerts clear after
recovery. Default convergence limit is 15 s; storage outage is held 35 s and
the WAN partition 45 s so the 30 s alert hold windows are exercised. The
restore phase verifies stale snapshot blocking, `restore reconcile`, NACK
alerts per Agent, deleted VIP removal, no VIP/route advertisement before
synchronization on a restarted Agent, and that deleted VIPs stay deleted after
recovery. The original k3s lab is restored on exit unless `KEEP_LAB=1`. See
[Compatibility, Version Skew and Support Matrix](./compatibility.md#support-matrix-and-validation-evidence)
for the support matrix and results.

For v0.26.0 CLI diagnostics and planned shutdown acceptance (systemd and
Kubernetes; requires packages `VERSION=v0.26.0-rc1`, local `make build` for
`bin/arcalbctl`, and the existing cluster A for the Kubernetes phase):

```bash
VERSION=v0.26.0-rc1 make packages
make build
RESULTS_DIR=/tmp/arcalb-v026-planned ./test/e2e/proxmox/v026-planned-shutdown-tests.sh
RESULTS_DIR=/tmp/arcalb-v026-k8s ./test/e2e/proxmox/v026-kubernetes-drain-tests.sh
```

- `v026-planned-shutdown-tests.sh` validates real/invalid Controller and Agent
  configuration files (field identification, secret redaction), checks
  `vip list --status` and `doctor`, then exercises graceful Controller and
  Agent stop/start, systemd restart, certificate rotation, planned etcd
  maintenance, OS reboot of lb04 with traffic pinned to lb03, and the systemd
  diagnostic bundle with existing/new connection probes.
- `v026-kubernetes-drain-tests.sh` drains `arcalb-lb01`, verifies the
  DaemonSet Agent keeps VPP/FRR state and traffic, performs a graceful Agent
  pod restart, and validates the Kubernetes diagnostic bundle.
See [CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).

For v0.27.0 candidate-artifact quickstart acceptance (systemd lab and kind):

```bash
VERSION=v0.27.0-rc1 make packages
make build
RESULTS_DIR=/tmp/arcalb-v027-quickstart ./test/e2e/proxmox/v027-quickstart-tests.sh
./test/e2e/kind-quickstart.sh
```

- `v027-quickstart-tests.sh` verifies candidate package checksums, config
  validation, packaged Helm chart and Octavia wheel, then follows the systemd
  quickstart (package install, etcd, mTLS Controller/Agents, target/cluster,
  first VIP creation, `doctor`, `vip list --status`, traffic, deletion and
  VPP/FRR cleanup).
- `kind-quickstart.sh` builds candidate images and packaged Helm chart, installs
  the chart from the package, creates the first VirtualIP with noop dataplane,
  waits for Ready/Serving/RouteAdvertised and deletes it.
See [Kubernetes Quick Start](./quickstart-kubernetes.md) and
[systemd Quick Start](./quickstart-systemd.md).

For v1.0.0-rc.1 release artifact validation (published RC packages and v0.27.0
packages for staged upgrade/rollback; cluster A kubeconfig and Helm/kubectl on
the workstation for Kubernetes/multi-cluster tests):

```bash
export VERSION=v1.0.0-rc.1
RESULTS_DIR=/tmp/arcalb-v100-tests/quickstart-systemd ./test/e2e/proxmox/v027-quickstart-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/security ./test/e2e/proxmox/v023-security-tests.sh
./test/e2e/proxmox/rest-octavia-tests.sh
OLD_VERSION=v0.27.0 NEW_VERSION=$VERSION ./test/e2e/proxmox/baremetal-vm-tests.sh
OLD_VERSION=v0.27.0 NEW_VERSION=$VERSION IMAGE_TAG=$VERSION \
  ./test/e2e/proxmox/staged-upgrade-tests.sh
VERSION=$VERSION IMAGE_TAG=$VERSION-lab ./test/e2e/proxmox/multi-k8s-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/planned-shutdown ./test/e2e/proxmox/v026-planned-shutdown-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/k8s-drain ./test/e2e/proxmox/v026-kubernetes-drain-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/endurance ./test/e2e/proxmox/endurance-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/recovery ./test/e2e/proxmox/v025-recovery-tests.sh
./test/e2e/proxmox/backup-restore-tests.sh
KUBECONFIG=/tmp/arcalb-kubeconfig ./test/e2e/proxmox/failure-tests.sh
KUBECONFIG=/tmp/arcalb-kubeconfig ./test/e2e/proxmox/ha-operator-tests.sh
```

These use the same lab and restore the original k3s/CRD-source state on exit.
The v1.0.0-rc.1 acceptance evidence is summarized in
[v1.0.0 Release Notes and Verification Evidence](./release-notes-v1.0.0.md#release-verification-evidence).

For v0.12.0 HA Operator failover (leader Lease handoff, VIP traffic continuity,
and status reconciliation) and Helm chart validation:

```bash
./test/e2e/proxmox/ha-operator-tests.sh
./test/helm/chart-test.sh
```

See [Installation Guide](./installation.md) for Helm install/upgrade/rollback
and [Security Hardening](./security.md) for the hardened Agent verification.

### Notes on the lab data plane

- **GRE4 VIP** (`10.80.0.102`) is used for traffic verification: VPP
  encapsulates the client packet to the backend's GRE tunnel; the backend
  decapsulates it, delivers it to the VIP configured on `lo`, and replies with
  source IP equal to the VIP.
- **L3DSR VIP** (`10.80.0.100`) is kept for control-plane verification. L3DSR
  requires the backend to map the DSCP marking back to the VIP (for example a
  stateless rewrite/TPROXY-style dataplane). A plain HTTP server bound to the
  real IP replies from the real IP and will be rejected by the client. See
  [Backend Server Setup](./backend-setup.md).
- **NAT4** additionally requires `lb conf ip4-src-address` and the `lb set
  interface nat4 in <interface>` return-path feature; on a single interface the
  return-path feature also sees inbound client packets, so the lab uses GRE4.
- The lab pins VPP to `25.10-release` because `govpp v0.13.0` binapi is
  generated from VPP 25.10. The agent also compensates for known VPP LB API
  quirks (see [Troubleshooting](./troubleshooting.md)).
- `arcalb-vpp-config.timer` re-applies the VPP host-interface and `lb conf`
  settings every 5 seconds so they survive a VPP restart. The Agent reconnects
  automatically after a VPP restart, clears cached state, and triggers a full
  VirtualIP resync.

### Verified results (v0.8.0 lab run)

- k3s `v1.37.4+k3s1`, VPP `25.10-release`, FRR `10.7.1`.
- VirtualIP create/update/delete passed on both LB nodes.
- GRE4 VIP `10.80.0.102:80`: 24/24 HTTP requests succeeded; both backends were
  used; VPP flow counters increased on both LB nodes (ECMP).
- FRR static route (`10.80.0.102/32 Null0`) was present on both LB nodes and
  advertised to the client BGP peer; deletion withdrew it from both VPP, FRR,
  and BGP.
- `web-vip` L3DSR control-plane VIP was programmed in VPP with 2 backends and
  advertised via FRR/BGP.
- `failure-tests.sh` passed all thirteen failure/recovery and data-plane partition scenarios; see
  [High Availability and Recovery Verification](./ha-recovery.md).
- v0.15.0 `multi-cluster-tests.sh` passed with two clusters of two nodes each
  (`default`: lb01/lb02, `internal`: lb03/lb04): concurrent CRUD isolation,
  zero foreign VPP/BGP state, placement rejection, immutable `clusterRef`,
  migration cleanup, in-use cluster deletion protection, and default cluster
  continuity during total internal failure/recovery. See
  [Multiple LB Clusters](./multi-cluster.md).
- v0.20.0 `baremetal-vm-tests.sh` passed with Controller `v0.20.0-rc1` upgraded
  to `v0.20.0` and rolled back on physical `pve01`, external etcd on
  `arcalb-cp` (Docker, no Kubernetes), and VPP 25.10 / FRR 10.7 systemd Agents
  on `lb03`/`lb04` (k3s-agent stopped):
  - `BareMetal` (`pve01`, noop dataplane) VIP create/update/delete revisions
    5–7 applied in 0–1 s; VM (`lb03`/`lb04`) VIP create/update/delete
    revisions 8–12 applied in 0–2 s, VPP/FRR/BGP state appeared and was
    withdrawn in 0–1 s, and GRE4 HTTP traffic reached both backends.
  - Agent certificates were rejected by `ManagementService` with
    `PermissionDenied`; bare-metal VIPs were absent from VM VPP state.
  - Full OS reboot: `lb03` returned with a new boot ID in 9 s and `lb04` in
    8 s; both Agents applied revision 12 in 1 s, VPP restored the VIP in 3–4 s,
    FRR restored the route immediately, and client HTTP succeeded.
  - Agent package upgrade `v0.20.0-rc1 → v0.20.0 → v0.20.0-rc1` and
    Controller package upgrade/rollback preserved config, UUID, revision 12 and
    traffic; registration versions reported the package version. Physical
    `pve01` Agent package upgrade/rollback also passed.
  - Full OS reboot was intentionally not run on shared Proxmox host `pve01`;
    it ran the physical bare-metal package/systemd/control-plane path while
    full VPP/FRR reboot recovery ran on the dedicated VM LB nodes.
- v0.21.0 `multi-k8s-tests.sh` passed with two independent k3s clusters
  (`tokyo-k8s` on `arcalb-cp`/lb01/lb02, `osaka-k8s` on lb03/lb04 with node
  names `arcalb-lb01`/`arcalb-lb02`), central Controller on `pve01` and
  external etcd on `arcalb-cp` (Docker):
  - Agent-only Helm releases (`operator.enabled=false`, source `controller`)
    auto-resolved three LBClusters from targetRef + node name and applied
    revision 8 in 0–1 s; per-node VPP/BGP state was isolated across clusters
    and targets, and GRE4 traffic reached tokyo and osaka VIPs.
  - Blocking lb03/lb04 -> pve01:9443 set Agent `/status` `connected=false`
    immediately and `status_fresh=false` in 4–5 s; Controller reports became
    stale in 0–3 s; cluster B forwarding continued. A cluster A VIP update
    applied in 1 s and stayed healthy while B was isolated; an osaka VIP
    deletion stayed pending while the old VIP continued forwarding.
  - Restoring the link converged both osaka Agents to revision 10 in 0–1 s,
    reports fresh, VPP/FRR/BGP state removed in 0–1 s, traffic to the deleted
    VIP failed, `lastSyncUnixNano` advanced, and total reconnection convergence
    was 5 s.

- v0.22.0 `rest-octavia-tests.sh` passed without Kubernetes using Controller
  `v0.22.0-rc1`, external etcd on `arcalb-cp`, and systemd VPP/FRR Agents on
  `lb03`/`lb04` (`k3s-agent` stopped):
  - REST over mTLS rejected an unlisted identity (`403`), created a VIP with
    annotations and owner `rest:rest-client` (`201`), replayed the same
    `Idempotency-Key` idempotently (`200`, unchanged revision), rejected
    duplicate/key reuse (`409`), placement violations (`400`) and cross-owner
    updates/deletes (`403`); owner update applied, stale `resourceVersion`
    returned `409`, status became ready with both Agents fresh, and delete was
    idempotent (`204`, then `404`).
  - The real Octavia provider driver in Controller mode created a GRE4 VIP via
    the REST API with owner `rest:octavia-driver`; lb03/lb04 VPP and FRR plus
    client BGP converged in 0–1 s, and HTTP traffic reached both backends.
    Listener create retry kept exactly one VIP, REST and gRPC management
    rejected cross-owner deletion (`403` / `PermissionDenied`), and
    cross-cluster address conflict was rejected.
  - Member weight (`5`), member removal/restore and health-monitor interval
    updates converged with traffic preserved (0 s wait for client HTTP after
    each update); member removal shifted all traffic to the remaining backend
    and restore returned traffic to both backends. Driver deletion removed the
    Controller VIP, VPP/FRR/BGP state in 0–1 s, and client traffic failed
    within 2 s.

- v0.23.0 security and recovery tests passed:
  - `v023-security-tests.sh`: tenant-a was restricted to `vm-site` for gRPC and
    REST (cluster/VIP/Agent changes and cross-tenant reads rejected with
    `PermissionDenied`/`403`); lb03 certificate rotation kept the same UUID,
    changed the fingerprint and rejected the old certificate; lb04 revocation
    rejected reconnect and the remaining Agent stayed healthy.
  - `backup-restore-tests.sh`: etcd, MySQL and PostgreSQL backups were restored
    into separate environments with a running Agent at revision 5 while the
    restored Controller was at revision 4. The stale revision-4 snapshot was
    blocked and reported; `restore reconcile` produced revision 6 with
    `forceSnapshot=true`; recovery from restored Controller start to Agent
    revision 6 was 4 s (etcd), 8 s (MySQL), 5 s (PostgreSQL); lost update window
    was `(4,5]`; REST ownership (`rest:rest-client`), annotations, Agent UUID
    and cross-owner rejection were preserved.
  - `staged-upgrade-tests.sh`: mixed systemd Agents on lb03/lb04 and Helm
    DaemonSet Agents on cluster A upgraded in four stages from v0.22.0 to
    v0.23.0-rc1 (Controller, lb03, DaemonSet, lb04) with k8s and VM GRE4 traffic
    preserved, then rolled back to v0.22.0 with traffic preserved.
  - `helm-upgrade-tests.sh`: existing CRD/VIPs (VirtualIP UID
    `4727669a-e569-4248-aed8-51abb68d9c13`, default LBCluster and
    `web-vip-gre4`) were retained while Helm upgraded sequentially from v0.12.0
    through v0.13.0 … v0.22.0 to v0.23.0-rc1 and rolled back to the previous
    release at every step (and re-applied the new release for the next step).
    CRDs, VIP/LBCluster UIDs, VPP entries on lb01/lb02 and FRR routes were
    retained at every step. The 0.2 s traffic probe recorded 0–4 failed samples
    per rollout/rollback with maximum gap 1420–1428 ms; after readiness there
    were no missing or stale routes.

- v0.24.0 Controller regression passed on all three storage backends:
  - `endurance-tests.sh` ran 600 s per backend with Controller A/B on `pve01`
    and systemd Agents on `lb03`/`lb04` sharing external etcd v3.5.17,
    PostgreSQL 16 or MySQL 8.0.32. Each run created 100 steady VIPs plus the
    `10.82.0.102` toggle VIP and completed 120 backend changes (every 5 s) with
    5,695 (etcd), 5,979 (PostgreSQL) and 5,996 (MySQL) HTTP probe requests.
  - Commit avg/p95 was 11.8/15.0 ms (etcd), 10.2/13.3 ms (PostgreSQL) and
    12.4/15.7 ms (MySQL); each Agent ACK avg/p95 was 5.4/7.6 and 5.0/6.7 ms
    (etcd), 45.6/47.3 and 103.5/107.0 ms (PostgreSQL), and 78.2/86.0 and
    73.2/76.4 ms (MySQL); observed traffic change avg/p95 was 606/1088,
    623/1063 and 613/1053 ms respectively.
  - Storage commit latency avg/p95 was 4.1/10 ms (etcd), 4.7/10 ms
    (PostgreSQL) and 6.5/10 ms (MySQL) with zero commit errors, zero NACKs and
    240 applied ACKs per backend. Controller CPU was <=0.007 cores and peak RSS
    <=38.8 MB; Agent CPU was <=0.013 cores and peak RSS <=53.6 MB.
  - All runs had zero unexpected restarts, missing measurements, steady traffic
    failures, transition failures, misdeliveries, missing routes or stale
    toggle VIP/route; the original lab k3s cluster and VIPs were restored.
    Starting two Controllers against fresh MySQL exposed a concurrent
    migration race, fixed by serializing SQL migrations with an advisory lock
    and covered by concurrent-start integration tests.

- v0.25.0 recovery-under-load, monitoring and restore/restart tests passed on
  all three storage backends:
  - `v025-recovery-tests.sh` ran the 100-VIP representative configuration
    through single Controller A/B outages, total Controller outage, a 35 s
    storage outage, a 45 s WAN partition isolating lb04, and backup restore
    with Agent restart. All convergence times stayed within the pre-set 15 s
    Controller/WAN and 30 s storage limits, and every existing-connection and
    new-connection probe had 0 failures.
  - Alert evaluation identified the affected nodes in every scenario:
    disconnected Agents, both Controllers during storage outage, lb04 only
    during WAN partition, and lb03/lb04 NACKs during restore-blocked
    reconnects; conditions cleared after recovery using the documented
    runbooks.
  - Restore blocked stale revision 110 while running Agents were ahead of
    backup revision 109, reconciled to revision 111 with `forceSnapshot=true`,
    and a restarted lb04 with cleared VPP/FRR advertised 0 VIPs/routes before
    synchronization. Deleted VIPs stayed absent from VPP/FRR after recovery.
    Full conditions and measurements are in
    [Performance and Scalability Verification](./performance.md#v0250-recovery-under-load-monitoring-and-restorerestart).

- v0.26.0 CLI diagnostics and planned shutdown tests passed:
  - `v026-planned-shutdown-tests.sh` passed `config validate` (field
    identification, secret redaction, nonzero errors), `vip list --status`
    (101 VIPs inSync at desired=applied revision), `doctor` (healthy and
    unhealthy node identification), graceful Controller stop/start (stop 0-1 s,
    0 existing/new probe failures, recovery 3-4 s), graceful Agent stop/start
    (0 failures, recovery 2 s), systemd restart (0 failures, recovery 2 s),
    Agent certificate rotation (UUID preserved, fingerprint changed, 0
    failures), planned etcd maintenance (0 failures, recovery 17 s), lb04 OS
    reboot with traffic pinned to lb03 (boot 19 s, services/Agent 6 s, recovery
    26 s, 0 failures), and the systemd diagnostic bundle.
  - `v026-kubernetes-drain-tests.sh` drained `arcalb-lb01` in 14 s with the
    DaemonSet Agent retained and 0 existing/new probe failures; graceful Agent
    pod replacement recovered in 6 s with 0 failures; Kubernetes diagnostic
    bundle contents verified. Details are in
    [CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).

- v0.27.0 candidate-artifact quickstart acceptance passed:
  - `v027-quickstart-tests.sh` verified candidate package checksums, config
    validation, packaged Helm chart and Octavia wheel, then installed the
    candidate systemd Controller/Agent packages, created the first VirtualIP,
    passed `doctor`/`vip list --status` and traffic, and deleted the VIP with
    VPP/FRR and traffic cleanup.
  - `kind-quickstart.sh` validates the packaged Helm chart install, first
    VirtualIP conditions and deletion on kind in CI; the v0.27.0 RC/stable
    release workflows additionally verify signatures, SBOMs, checksums, Helm
    OCI publication and Octavia packages before publishing.

- v1.0.0-rc.1 release artifact validation passed (published RC packages and
  `v1.0.0-rc.1` tag):
  - GitHub prerelease `v1.0.0-rc.1` published with 27 required assets; checksum
    manifest, SBOM JSON, Octavia wheel `1.0.0rc1`, OCI chart `1.0.0-rc.1`,
    image manifests and CI Cosign verification passed.
  - Systemd quickstart (`v027-quickstart-tests.sh`) verified candidate package
    checksums, config validation, chart/Octavia artifacts, first VIP, traffic
    and deletion with VPP/FRR cleanup.
  - `baremetal-vm-tests.sh` verified bare-metal/VM install, CRUD, traffic, OS
    reboot recovery and v0.27.0 ↔ v1.0.0-rc.1 package upgrade/rollback.
  - `multi-k8s-tests.sh` verified two Kubernetes clusters, three LBClusters,
    Agent-only Helm Controller mode, status freshness during management outage
    and convergence after reconnect (13 s for deleted VIP removal).
  - `staged-upgrade-tests.sh` verified v0.27.0 → v1.0.0-rc.1 Controller,
    systemd Agent and DaemonSet Agent staged upgrade and rollback to v0.27.0
    with traffic preserved in mixed Helm/systemd deployment.
  - `rest-octavia-tests.sh` verified REST ownership/idempotency and Octavia
    driver CRUD/updates/traffic/deletion without Kubernetes.
  - `endurance-tests.sh` passed 600 s on etcd, PostgreSQL and MySQL with 100
    steady VIPs + 1 toggle, 120 changes each, zero unexpected restarts/NACKs/
    commit errors/convergence failures/misdeliveries (commit avg/p95: etcd
    11.1/16.2 ms, PostgreSQL 10.3/12.2 ms, MySQL 12.8/18.0 ms).
  - `v025-recovery-tests.sh` passed all etcd/PostgreSQL/MySQL single/total
    Controller outage, storage outage, WAN partition, restore + Agent restart
    scenarios with zero existing/new connection failures and stale VIPs.
  - `backup-restore-tests.sh` passed etcd/MySQL/PostgreSQL restore
    reconciliation and stale-snapshot protection; `v023-security-tests.sh`
    passed target authorization, certificate rotation/revocation and node
    retirement; `v026-planned-shutdown-tests.sh` passed planned shutdown,
    DB maintenance, OS reboot and diagnostics with zero traffic failures.
  - `failure-tests.sh` passed all 13 failure/partition/API-disconnect tests;
    `ha-operator-tests.sh` passed Operator leader failover (19 s) with traffic
    continuity; `v026-kubernetes-drain-tests.sh` passed node drain and graceful
    Agent pod restart with zero traffic failures.

### Destroy the lab

```bash
ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/destroy-lab.sh
# Optionally remove vmbr120 too:
REMOVE_BRIDGE=1 ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/destroy-lab.sh
```

## Files

| Path | Purpose |
| --- | --- |
| `test/e2e/kind-e2e.sh` | kind E2E for Operator + Agent (noop data plane) |
| `test/e2e/proxmox/create-lab.sh` | Create Proxmox VMs and isolated bridge |
| `test/e2e/proxmox/provision.sh` | Provision k3s, VPP, FRR, backends, client, and arca-lb |
| `test/e2e/proxmox/smoke-test.sh` | Full VirtualIP lifecycle, VPP/FRR/BGP, traffic, ECMP checks |
| `test/e2e/proxmox/failure-tests.sh` | HA/failure tests (drain/recreate, restart, failover, route withdrawal, flapping, client/monitor isolation, data-plane partitions, API disconnect) |
| `test/e2e/proxmox/chaos-tests.sh` | Local Agent DB corruption, disk exhaustion, Operator outage, and Kubernetes API server outage checks |
| `test/e2e/proxmox/observability-tests.sh` | v0.10.0 metrics, conditions/events, and diagnostic bundle checks |
| `test/e2e/proxmox/performance-tests.sh` | v0.11.0 traffic and bulk VIP scalability tests |
| `test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh` | Legacy v0.11.0 kubectl-based soak/endurance test |
| `test/e2e/proxmox/endurance-tests.sh` | v0.24.0 10-minute Controller regression test (etcd/PostgreSQL/MySQL, no kubectl) |
| `test/e2e/proxmox/controller_regression_driver.py` | Client-side v0.24.0 REST change and traffic probe driver |
| `test/e2e/proxmox/analyze_controller_regression.py` | v0.24.0 regression summary validator (fails on missing measurements) |
| `test/e2e/proxmox/v025-recovery-tests.sh` | v0.25.0 Controller/storage/WAN outage, monitoring and restore/restart recovery test |
| `test/e2e/proxmox/recovery_traffic_probe.py` | v0.25.0 existing-connection and new-connection traffic probe |
| `test/e2e/proxmox/controller_alert_eval.py` | v0.25.0 alert-condition evaluator identifying affected Controller/Agent nodes |
| `test/e2e/proxmox/v026-planned-shutdown-tests.sh` | v0.26.0 config validate, doctor, systemd planned shutdown/restart, certificate rotation, DB maintenance and OS reboot test |
| `test/e2e/proxmox/v026-kubernetes-drain-tests.sh` | v0.26.0 Kubernetes node drain, graceful Agent pod restart and diagnostics bundle test |
| `test/e2e/proxmox/v027-quickstart-tests.sh` | v0.27.0 candidate artifact checksum/chart/Octavia and systemd quickstart first-VIP traffic/deletion test |
| `test/e2e/kind-quickstart.sh` | v0.27.0 kind candidate chart install, first VirtualIP and deletion quickstart test |
| `test/e2e/proxmox/set-lb-cores.sh` | Change LB VM vCPU cores for comparison runs |
| `test/e2e/proxmox/perf-server/` | Lightweight Go HTTP server for deterministic payload tests |
| `test/e2e/proxmox/ha-operator-tests.sh` | HA Operator leader failover and status recovery test |
| `test/e2e/proxmox/restart-recovery-tests.sh` | v0.14.0 stale route/VPP cleanup timing on Agent restart |
| `test/e2e/proxmox/multi-cluster-tests.sh` | v0.15.0 multi-LB-cluster placement, isolation, migration and failure recovery |
| `test/e2e/proxmox/baremetal-vm-tests.sh` | v0.20.0 bare-metal/VM systemd packages, CRUD, authorization, reboot, upgrade and rollback |
| `test/e2e/proxmox/multi-k8s-tests.sh` | v0.21.0 two Kubernetes clusters, Agent-only Helm, status freshness and outage reconciliation |
| `test/e2e/proxmox/rest-octavia-tests.sh` | v0.22.0 authenticated REST API and direct Octavia Controller mode without Kubernetes |
| `test/e2e/proxmox/octavia-controller-acceptance.py` | Octavia driver acceptance helper used by `rest-octavia-tests.sh` |
| `test/e2e/proxmox/v023-security-tests.sh` | v0.23.0 target authorization, certificate rotation/revocation and node retirement |
| `test/e2e/proxmox/backup-restore-tests.sh` | v0.23.0 etcd/MySQL/PostgreSQL backup/restore reconciliation and stale-snapshot protection |
| `test/e2e/proxmox/staged-upgrade-tests.sh` | v0.23.0 mixed DaemonSet/systemd staged upgrade and rollback |
| `test/e2e/proxmox/helm-upgrade-tests.sh` | v0.23.0 sequential Helm upgrade from v0.12.0 with per-step rollback and traffic probe |
| `test/helm/chart-test.sh` | Helm chart lint/render/HA/security validation |
| `test/e2e/proxmox/conn_probe.py` | Keep-alive connection probe used by failure tests |
| `test/e2e/proxmox/destroy-lab.sh` | Destroy lab VMs |
