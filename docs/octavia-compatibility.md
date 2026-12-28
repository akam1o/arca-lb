# Octavia Provider Driver Compatibility and Operations

[English](./octavia-compatibility.md) | [日本語](./octavia-compatibility.ja.md)

This document publishes the Octavia API compatibility matrix for the `arca`
provider driver, idempotency and status divergence behavior, Tempest
integration test setup, and installation/upgrade/rollback procedures. See
[OpenStack Octavia Integration](./octavia.md) for setup and
[Octavia Operations Guide](./octavia-operations.md) for route ERROR recovery.

## Compatibility matrix

| Octavia resource / field | Support | arca mapping | Notes |
| --- | --- | --- | --- |
| LoadBalancer (`vip_address`, `vip_subnet_id`, `flavor`) | Yes | Remembered LB context; VirtualIP created on Listener | `vip_address` required; invalid IP rejected |
| LoadBalancer `admin_state_up` | Yes | Clears/restores VirtualIP backends via annotations | Restores pool members on re-enable |
| LoadBalancer delete | Yes | Deletes all associated VirtualIPs | `cascade=False` rejected when listeners exist |
| Listener (`protocol`, `protocol_port`) | Yes | One VirtualIP per Listener | TCP/UDP/HTTP/HTTPS mapped; protocol/port validated |
| Listener `default_pool_id` | Yes | Pool annotation + backend restore | |
| Listener update (core fields) | Restricted | Core fields cannot change on an existing listener VIP with pool state | Rejects unsafe changes |
| Pool (`lb_algorithm`, `protocol`) | Partial | Backends list; algorithm metadata not enforced | L4 LB uses VPP flow hashing; algorithm option accepted for API compatibility |
| Pool `admin_state_up` | Yes | Drains/restores pool backends | |
| Member (`address`, `protocol_port`, `weight`, `monitor_address`, `monitor_port`, `admin_state_up`) | Yes | `backends[]` entries; weight metadata; monitor address/port | `protocol_port` must equal listener port; `weight=0` drains; backup members rejected |
| HealthMonitor (HTTP/HTTPS/TCP/PING/TLS-HELLO) | Yes | `spec.healthCheck` | UDP-CONNECT rejected; mixed member probe ports rejected; expected_codes ranges parsed |
| L7Policy / L7Rule | No | — | Rejected/unsupported (L4 only) |
| AvailabilityZone / Flavor metadata | Partial | `encap_type`, `dscp`, `cluster_ref` metadata | Unknown metadata/availability-zone metadata rejected |
| IPv6 VIP/backends | Yes for GRE6/NAT6 | VirtualIP address family validation | L3DSR/NAT4 require IPv4 |
| `provisioning_status` | Yes | `ACTIVE`/`ERROR`/`DELETED` status updates | Reflects VirtualIP readiness and operation results |
| `operating_status` | Yes | `ONLINE`/`DEGRADED`/`OFFLINE`/`ERROR`/`DRAINING` | Derived from Ready/Serving/RouteAdvertised/DataPlaneReady/health |

### Driver options

| Option | Default | Meaning |
| --- | --- | --- |
| `driver_arca.connection_mode` | `kubernetes` | `kubernetes` CRD mode or `controller` direct REST mode (v0.22.0+) |
| `driver_arca.kubernetes_config` | `""` (in-cluster) | Kubeconfig path (Kubernetes mode) |
| `driver_arca.controller_endpoint` | `""` | Controller REST endpoint (Controller mode) |
| `driver_arca.controller_ca_file` / `controller_cert_file` / `controller_key_file` | `""` | Controller mTLS files (Controller mode) |
| `driver_arca.controller_timeout` | `10` | Controller REST API request timeout (seconds) |
| `driver_arca.namespace` | `arca-lb-system` | Namespace for VirtualIP resources |
| `driver_arca.default_cluster_ref` | `default` | Default `LBCluster` when flavor omits `cluster_ref` |
| `driver_arca.default_encap_type` | `L3DSR` | Default encapType when flavor omits it |
| `driver_arca.default_dscp` | `10` | Default DSCP for L3DSR |
| `driver_arca.status_sync_interval` | `10` | Periodic status resync interval (seconds) |

## Idempotency

The driver is designed to be retried safely by Octavia/Octavia taskflow on
timeouts and conflicts:

- VirtualIP names are deterministic: `octavia-<sha256(lb_id:listener_id)[:40]>`.
- `listener_create` on a conflict (409) reads the existing VirtualIP, verifies
  LB/listener ownership annotations, and patches the desired spec/annotations
  instead of creating a duplicate.
- `update_virtualip` retries optimistic-concurrency conflicts up to
  `K8S_UPDATE_MAX_ATTEMPTS` (5), re-reading the object each attempt.
- Member/pool/health-monitor updates use idempotent annotation maps and
  deterministic backend lists; repeated create/update converges to the same
  VirtualIP state.
- Delete operations tolerate 404 and publish DELETED status updates.

Verified by unit tests (`octavia-driver/tests`, including
`test_idempotency_recovery.py`) and CI `Octavia Driver Test`.

## Provisioning/operating status consistency and divergence recovery

Status mapping (see [Octavia Operations Guide](./octavia-operations.md) for
troubleshooting):

| VirtualIP state | Octavia status |
| --- | --- |
| Ready=True, RouteAdvertised=True, all backends healthy | `ACTIVE` / `ONLINE` |
| Ready=True, some backends healthy | `ACTIVE` / `DEGRADED` |
| Ready=True, healthy backends but route not advertised | `ACTIVE` / `ERROR` |
| No backends / admin down | `ACTIVE` or `ERROR` as applicable / `OFFLINE` |
| Ready=False (except NoBackends) | `ERROR` / `ERROR` |
| Agent status expired / stale generation | Status update skipped or `DEGRADED` | 

Divergence scenarios and recovery:

1. **Kubernetes watch missed/restarted**: `VirtualIPStatusWatcher` does an
   initial list on start and periodic `status_sync_interval` resync, pushing
   current VirtualIP status back to Octavia; stale-generation conditions are
   ignored until the Agent/Operator catches up.
2. **Octavia status stuck after route failure**: fix FRR/vtysh/BGP, then wait
   for Agent safety reconcile or annotate the VirtualIP to trigger immediate
   reconcile; the driver pushes `ONLINE`/`DEGRADED` on the next status event.
3. **Orphaned VirtualIP after Octavia DB loss**: VirtualIPs carry
   `arca.io/octavia-loadbalancer-id` and listener/pool annotations; list with
   `kubectl get virtualips -l app.kubernetes.io/managed-by=octavia-arca-driver`
   and reconcile/delete explicitly. Re-running Octavia create operations is
   idempotent and adopts existing deterministic names.
4. **VirtualIP exists in Kubernetes but missing in Octavia**: re-create the
   Octavia resource with the same IDs (or clean up orphaned VirtualIPs after
   confirming no active Octavia object); conflict handling patches existing
   objects safely.
5. **Status update callback failures**: the watcher retries callbacks with
   backoff and exposes callback failure counters/health; periodic sync retries
   on the next interval.

## Tempest integration tests

A Tempest plugin test skeleton is provided under `octavia-driver/tempest/` for
OpenStack CI environments with `octavia-tempest-plugin` and the `arca` provider
registered. It covers loadbalancer/listener/pool/member/healthmonitor
lifecycle, idempotent retries, and status mapping (`ONLINE`/`DEGRADED`/`ERROR`/
`OFFLINE`).

```bash
cd octavia-driver
pip install .
# In an OpenStack Tempest environment with octavia-tempest-plugin installed:
tempest run --regex 'octavia_arca' --config-file /etc/tempest/tempest.conf
```

The test requires an OpenStack environment and is not executed in the Proxmox
Kubernetes-only lab; the driver unit tests are executed in CI. See
`octavia-driver/tempest/README.md` for prerequisites, test selection, and
cleanup behavior. The v0.23.0 P1 OpenStack Tempest run and IPv6/dual-stack lab
run remain deferred/unverified; the compatibility matrix marks these
combinations as not officially supported until a dedicated lab run is recorded.

## Installation, upgrade, and rollback

### Fresh installation

1. Install the driver package on Octavia API hosts: `pip install .` (or from
   the repository subdirectory).
2. Add the `arca` provider and `[driver_arca]` options to `/etc/octavia/octavia.conf`.
3. Create Kubernetes RBAC from `deploy/kubernetes/octavia-rbac.yaml` and a
   kubeconfig for the Octavia API service account.
4. Restart Octavia API and verify `openstack loadbalancer provider list`.

### Upgrade

1. Deploy/upgrade arca-lb Kubernetes components first (Helm or manifests),
   keeping CRD `arca.io/v1alpha1` compatible.
2. Upgrade the Python package on all Octavia API hosts to the same version.
3. Rolling restart Octavia API; verify provider list and existing load balancer
   status sync. VirtualIPs are not recreated because resource names and
   annotations are stable.
4. Verify a sample LB create/update/delete and status mapping.

### Rollback

1. Keep the previous Python wheel/package version available on Octavia hosts.
2. Stop Octavia API, reinstall the previous version, restart, and verify
   provider registration and existing VirtualIP status sync.
3. If a new driver version wrote annotations/fields not understood by the old
   driver, do not delete VirtualIPs; they remain valid Kubernetes objects and
   can be reconciled by the previous driver or manually. Roll back arca-lb
   Kubernetes components only after confirming CRD compatibility.
