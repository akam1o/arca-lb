# Bare Metal and VM Deployments (v0.20.0)

[English](./bare-metal-vm.md) | [日本語](./bare-metal-vm.ja.md)

v0.20.0 deploys the Controller (`arcalb-controller-v2`) and the stateless
Controller-stream Agent under systemd on Linux hosts and VMs without
Kubernetes. A `BareMetal` or `VM` `DeploymentTarget` uses the same
`LBCluster` placement policy and `VirtualIP` schema as Kubernetes: namespaces,
VIP CIDR ranges, node membership and cross-cluster address conflicts are
validated by the Controller.

## Components and packages

| Archive | Contents |
| --- | --- |
| `arcalb-controller-<version>-linux-amd64.tar.gz` | `arcalb-controller-v2`, `arcalbctl`, `arcalb-controller.service`, `controller.yaml.example`, `install.sh` |
| `arcalb-agent-<version>-linux-amd64.tar.gz` | `arcalb-agent`, `arcalb-agent.service`, `agent.yaml.example`, `install.sh` |

Build packages locally with:

```bash
make packages VERSION=v0.20.0
# dist/packages/arcalb-controller-v0.20.0-linux-amd64.tar.gz (+ .sha256)
# dist/packages/arcalb-agent-v0.20.0-linux-amd64.tar.gz (+ .sha256)
```

Release workflows attach both packages and their SHA-256 files to the GitHub
Release. Each package is self-contained and installs under `/usr/local`,
`/etc/arca-lb`, `/etc/systemd/system` and `/usr/local/share/doc/arca-lb`.

The installers are idempotent upgrades: they replace binaries and units, create
the unprivileged `arcalb` system user, preserve an existing
`/etc/arca-lb/{controller,agent}.yaml`, and record the installed version in
`/usr/local/lib/arca-lb/{controller,agent}.version`. Use `--no-start` to install
files and edit the configuration before the first start.

## Prerequisites

### Operating system and accounts

- Linux amd64 with systemd. Run installers as root (`sudo`).
- The Controller and Agent run as the `arcalb` system user. No Kubernetes
  kubeconfig, API credentials, CRD, Operator or local bbolt database is used by
  the Controller source.
- The Controller needs outbound access to external storage and inbound access
  to its mTLS gRPC port (default `:9443`). Agents need outbound access to the
  Controller endpoint and local access to VPP/FRR sockets.

### External storage

The Controller requires a dedicated external store; it never uses Kubernetes
etcd:

- **etcd** (recommended for HA): a dedicated arca-lb etcd cluster, preferably
  with TLS. Configure `storage.type: etcd`, `storage.etcd.endpoints`, key prefix
  (default `/arca-lb/controller/v1`) and TLS certificate paths. A single-node
  etcd is sufficient for a lab, but production deployments should run at least
  three members.
- **MySQL 8.x** or **PostgreSQL 13+**: configure `storage.type: mysql` or
  `postgres`, host/port/user/database and either `passwordFile` or a protected
  password. TLS (`tlsMode` / `sslMode`) is recommended. The Controller applies
  idempotent schema migrations at startup.

Active-active Controllers share one store; configuration revisions, change
history, Agent sessions and reports are stored there, so any Controller replica
can serve any Agent. See [Controller Availability and Delta Synchronization](./controller-availability.md).

### Certificates and mTLS identities

All gRPC clients are authenticated by mutual TLS. The Controller needs:

- `grpc.certFile` / `grpc.keyFile`: server certificate whose SAN matches the
  hostname or IP Agents and `arcalbctl` use in `controller.endpoint`.
- `grpc.clientCAFile`: CA bundle used to verify management and Agent client
  certificates.
- `grpc.managementIdentities`: certificate identities (URI SAN preferred, then
  DNS SAN, then CN) allowed to call `ManagementService`. Put the `arcalbctl`
  client identity here (for example `operator`).

Each Agent needs a client certificate signed by the same client CA. Use one
unique identity per node, for example a URI SAN such as
`spiffe://bare-metal-site/lb01` or a unique DNS SAN/CN. The identity is bound to
the Agent's immutable UUID and placement:

- One certificate identity can have only one registration (target, cluster and
  node). Supplying another UUID or another cluster/node is rejected.
- A node cannot open another node's stream, cannot report another UUID's status
  and cannot call `ManagementService`.
- A stream receives only its own cluster's snapshot and deltas. Commits that
  change only other clusters advance the Agent's known revision without sending
  a cross-cluster message.

Store certificates under `/etc/arca-lb/controller/` or `/etc/arca-lb/agent/`,
owned by `root:arcalb` with mode `0640` for certificates and `0600`/`0640` for
private keys readable by the `arcalb` service user. Example certificate layout:

```text
/etc/arca-lb/controller/ca.crt
/etc/arca-lb/controller/server.crt
/etc/arca-lb/controller/server.key
/etc/arca-lb/controller/etcd-client.crt   # only when etcd TLS is enabled
/etc/arca-lb/controller/etcd-client.key
/etc/arca-lb/controller/etcd-ca.crt
/etc/arca-lb/operator/client.crt          # management client for arcalbctl
/etc/arca-lb/operator/client.key
/etc/arca-lb/agent/ca.crt                 # same CA as grpc.clientCAFile
/etc/arca-lb/agent/client.crt             # unique identity per node
/etc/arca-lb/agent/client.key
```

The `arcalbctl` client certificate must present an identity listed in
`grpc.managementIdentities`.

### VPP

- Install VPP 25.10 (matching `go.fd.io/govpp v0.13.0` binapi) on every LB
  node; `vpp.service` must start before the Agent.
- Configure the VPP host interface, its IP address and `lb conf
  ip4-src-address` as for the Kubernetes Agent. For example, on a node with
  data interface `ens19` and VPP address `10.80.0.21`:

```bash
vppctl create host-interface name ens19
vppctl set interface ip address host-ens19 10.80.0.21/24
vppctl set interface state host-ens19 up
vppctl lb conf ip4-src-address 10.80.0.21
```

A small oneshot service plus timer (as used in the Proxmox lab) can re-apply
these commands after a VPP restart. The Agent expects `/run/vpp/api.sock` and,
for VPP traffic metrics, `/run/vpp/cli.sock`.

### FRR and routing

- Install FRR 10.x with `zebra`, `bgpd` and `mgmtd` enabled, a BGP session to
  the route reflector/peer and `redistribute static` so the Agent's VIP routes
  are advertised. `vtysh` must be available at `/usr/bin/vtysh` (or configure
  `routing.vtyshPath`).
- The Agent writes VIP routes through FRR and withdraws them when a VIP is
  deleted or all backends are unhealthy. It expects the FRR vty sockets under
  `/run/frr/` (typically owned by `frr:frrvty`, mode `0660`).
- GRE4/NAT/L3DSR backend prerequisites are the same as for Kubernetes; see
  [Backend Server Setup](./backend-setup.md). For GRE4 backends, load `ip_gre`
  and configure backend GRE tunnels to every LB node.

### Socket permissions and startup order

The systemd Agent unit runs as `arcalb` with only `CAP_DAC_OVERRIDE` and
`CAP_NET_RAW` (plus `NoNewPrivileges=true` and a read-only system filesystem).
`CAP_DAC_OVERRIDE` lets the service open root/vpp/frr-owned VPP and FRR sockets
without running as root; `CAP_NET_RAW` is needed for ICMP ping health checks.
The unit orders itself after `network-online.target`, `vpp.service` and
`frr.service` and allows writes only to `/run/vpp`, `/run/frr` and
`/var/lib/arca-lb`.

Startup order:

1. External storage (etcd/MySQL/PostgreSQL) becomes ready.
2. Controller starts, applies storage migrations and listens on `:9443`.
3. VPP and FRR start on each LB node and recreate their sockets.
4. Agent starts, enrolls over mTLS, receives a full snapshot, applies VIPs to
   VPP and announces routes through FRR once health checks pass.

If the Controller is unavailable when an Agent starts, the Agent keeps existing
VPP/FRR state untouched and retries with jittered exponential backoff. If a
node reboots and loses VPP/FRR state, the Agent waits for the next full snapshot
and health-check result before announcing routes.

## Install the Controller

```bash
tar -xzf arcalb-controller-v0.20.0-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh --no-start
sudoedit /etc/arca-lb/controller.yaml
sudo systemctl enable --now arcalb-controller
```

The package installs an example `/etc/arca-lb/controller.yaml`. Edit it for the
external storage and certificates. A minimal etcd configuration:

```yaml
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator
storage:
  type: etcd
  etcd:
    endpoints:
      - https://etcd1.example.test:2379
      - https://etcd2.example.test:2379
      - https://etcd3.example.test:2379
    keyPrefix: /arca-lb/controller/v1
    tls: true
    certFile: /etc/arca-lb/controller/etcd-client.crt
    keyFile: /etc/arca-lb/controller/etcd-client.key
    caFile: /etc/arca-lb/controller/etcd-ca.crt
    dialTimeout: 5s
    requestTimeout: 5s
log:
  level: info
  format: json
```

For MySQL/PostgreSQL, select `storage.type` and set `host`, `port`, `user`,
`passwordFile`, `database`, TLS mode and optional pool/watch settings as shown
in `deploy/config/controller-v2.yaml`.

Check the service and logs:

```bash
systemctl status arcalb-controller
journalctl -u arcalb-controller -n 50
ss -ltnp | grep 9443
```

## Install the Agent

On each bare-metal or VM LB node:

```bash
tar -xzf arcalb-agent-v0.20.0-linux-amd64.tar.gz -C /tmp/arcalb-agent
sudo /tmp/arcalb-agent/install.sh --no-start
sudoedit /etc/arca-lb/agent.yaml
sudo systemctl enable --now arcalb-agent
```

Set at least:

```yaml
agent:
  id: lb01
  source: controller
controller:
  endpoint: controller.example.test:9443
  certFile: /etc/arca-lb/agent/client.crt
  keyFile: /etc/arca-lb/agent/client.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: baremetal-site
  clusterRef: default
  nodeName: lb01
  version: "0.20.0"
dataplane:
  type: vpp
  vpp:
    socket_path: /run/vpp/api.sock
    encap_type: L3DSR
    dscp: 10
    service_type: CLUSTERIP
routing:
  enabled: true
  type: frr
  vtyshPath: /usr/bin/vtysh
```

`controller.targetRef`, `controller.clusterRef` and `controller.nodeName` must
match a configured `DeploymentTarget`, `LBCluster` and member node. The package
replaces the example `controller.version` with the package version. The Agent
does not open Kubernetes credentials or a local database in `source:
controller` mode.

## Manage targets, clusters and VirtualIPs with arcalbctl

`arcalbctl` uses mTLS and the `ManagementService` API. Put global flags before
the subcommand:

```bash
export CTL='arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt'
```

Register a bare-metal and a VM target and one cluster per target:

```bash
$CTL target upsert --name baremetal-site --type BareMetal --region lab
$CTL target upsert --name vm-site --type VM --region lab

$CTL cluster upsert --name bm-default --target baremetal-site \
  --nodes lb01,lb02 --allowed-namespaces default --vip-ranges 10.90.0.0/24
$CTL cluster upsert --name vm-edge --target vm-site \
  --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24
```

Create, inspect, update and delete a GRE4 VirtualIP:

```bash
$CTL vip upsert --namespace default --name web --cluster vm-edge \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 5 \
  --hc-timeout 3 --hc-rise 2 --hc-fall 2

$CTL vip list --cluster vm-edge
$CTL snapshot get --cluster vm-edge

$CTL vip upsert --namespace default --name web --cluster vm-edge \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1

$CTL vip delete --namespace default --name web
$CTL cluster delete --name vm-edge   # rejected while a VIP still references it
```

Inspect enrollment and the latest apply/heartbeat report:

```bash
$CTL agent list
$CTL report get --uuid <agent-uuid>
```

The same placement rules as Kubernetes apply: a VIP namespace must be in
`allowedNamespaces`, its address must be in `vipRanges`, a node may belong to
at most one LBCluster, and two clusters cannot own the same VIP address. Invalid
requests return `InvalidArgument`; deleting an in-use cluster returns
`FailedPrecondition`.

## Reboot, outage, upgrade and rollback

- **OS reboot:** systemd starts external storage, Controller, VPP/FRR and then
  the Agent. The Agent has no local configuration database, requests a full
  snapshot on startup and reprograms VPP/FRR. Health-checked VIPs wait for
  healthy backends before routes are announced.
- **Controller outage:** running Agents retain VPP/FRR state and continue local
  health checks and forwarding. On reconnection they reconcile to the current
  revision (delta when history matches, otherwise a full snapshot).
- **Upgrade:** extract the new package and run `sudo ./install.sh` (or
  `--no-start` followed by `systemctl restart`). Existing configuration and
  certificates are preserved; the service restarts with the new binary and
  version. Active-active Controllers can be upgraded one replica at a time.
- **Rollback:** extract the previous package archive and run its `install.sh`.
  The same configuration format and storage schema remain compatible within
  the supported v0.22/v0.23 skew window. Restart the service and verify
  `controller.version`/`agent.version` and the Agent report revision. The Agent
  reconnects and reconciles against the Controller; no local data migration is
  needed because it is stateless. See [Compatibility, Version Skew and Upgrade Policy](./compatibility.md).
- **Certificate rotation and node retirement:** replace the Agent certificate
  with a new certificate using the same identity and restart the Agent; the
  Controller keeps the UUID and revokes the previous fingerprint. Retire a node
  permanently with `arcalbctl agent revoke --uuid <uuid> --reason retired`. See
  [Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md).
- **Restore and reconciliation:** back up external storage with its native
  tools, restore into a separate environment, and run `arcalbctl restore
  reconcile` before resuming distribution. A running Agent ahead of the restored
  revision is blocked from receiving a stale snapshot until reconciliation
  advances the revision with a forced full snapshot. See
  [Backup, Restore and Reconciliation](./backup-restore.md).
- **Tenant target authorization:** configure `authorization.targetPolicies` to
  restrict management/REST identities to deployment targets in addition to
  LBCluster namespace/VIP-range checks.

Check installed versions:

```bash
cat /usr/local/lib/arca-lb/controller.version
cat /usr/local/lib/arca-lb/agent.version
arcalb-agent --help >/dev/null  # binary is installed
systemctl show arcalb-controller -p ActiveState -p ExecMainStartTimestamp
```

## Verification

Automated tests cover:

- `BareMetal` and `VM` target registration, placement validation, VirtualIP
  create/update/delete through the management RPCs, Agent snapshots/deltas and
  ACK/report updates without Kubernetes;
- per-node mTLS identity binding, rejection of duplicate registrations and
  explicit-UUID cross-cluster enrollment, cross-cluster stream/report reads and
  status writes, and cluster-scoped deltas with no messages for other clusters;
- `arcalbctl` argument parsing (including IPv6 backends), package assembly and
  shell syntax;
- target-level authorization for management and REST identities, Agent
  certificate rotation/revocation/retirement, and restore reconciliation with
  stale-snapshot protection (`v023_test.go` and the Proxmox v0.23 tests).

The Proxmox lab acceptance run uses two VMs outside Kubernetes (`arcalb-lb03`/
`arcalb-lb04`, k3s agent stopped) with real VPP 25.10, FRR 10.7, GRE4 backends
and client traffic, plus the physical Proxmox host (`pve01`) for the
bare-metal package/systemd/control-plane path. Results and exact commands are
recorded in [E2E Verification Environment](./e2e-lab.md).

## Limitations

- Packages target Linux amd64; VPP and FRR are installed and configured
  separately as host prerequisites.
- The physical bare-metal lab host is a shared Proxmox VE host, so its full OS
  reboot is not performed in the shared lab; full reboot recovery is verified on
  the dedicated VM LB nodes. The same systemd units and stateless Agent startup
  path are used on both.
- Package upgrades within the supported v0.22/v0.23 skew are tested; mixed
  DaemonSet/systemd staged upgrades and rollback are covered by
  `staged-upgrade-tests.sh` and [Compatibility, Version Skew and Upgrade Policy](./compatibility.md).
- The physical bare-metal host is a shared lab host; full OS reboot recovery
  remains verified on dedicated VM nodes.
