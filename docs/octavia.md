# OpenStack Octavia Integration

[English](./octavia.md) | [日本語](./octavia.ja.md)

This document explains how to integrate arca-lb with OpenStack Octavia as a provider driver.

For operational checks, `RouteAdvertised` / route ERROR troubleshooting, and recovery procedures, see the [Octavia Operations Guide](./octavia-operations.md). For the API compatibility matrix, idempotency, and upgrade procedures, see [Octavia Provider Driver Compatibility and Operations](./octavia-compatibility.md).

## Overview

arca-lb provides an Octavia provider driver that translates OpenStack load balancer API operations into VirtualIP operations. It supports two connection modes:

- `connection_mode = kubernetes` (default): operate VirtualIP custom resources through the Kubernetes API.
- `connection_mode = controller` (v0.22.0+): call the authenticated Controller REST API directly without Kubernetes.

This enables OpenStack users to provision high-performance VPP-based L3DSR load balancers through the standard Octavia API.

### Architecture

Kubernetes mode (default):

```
OpenStack Tenant (API / Horizon / CLI)
         │
         ▼
┌─────────────────────────────┐
│   Octavia API               │
│   ├─ amphora driver         │
│   └─ arca driver  ◄────────│── octavia-arca-driver (Python)
└─────────┬───────────────────┘
          │ Kubernetes API (VirtualIP CRD)
          ▼
┌─────────────────────────────┐
│   Kubernetes API Server     │
│   VirtualIP CRD             │
└──────┬──────────────┬───────┘
       │              │
       ▼              ▼
   Operator        Agent (DaemonSet)
   (Status)        (VPP + FRR)
```

Controller mode (`connection_mode = controller`, v0.22.0+):

```
OpenStack Tenant (API / Horizon / CLI)
         │
         ▼
┌─────────────────────────────┐
│   Octavia API               │
│   └─ arca driver  ◄────────│── octavia-arca-driver (Python)
└─────────┬───────────────────┘
          │ HTTPS + mTLS (Controller REST API)
          ▼
┌─────────────────────────────┐
│   arca-lb-controller-v2     │
│   REST API + storage        │
└──────┬──────────────┬───────┘
       │              │
       ▼              ▼
   etcd / SQL     Agents (VM / BareMetal / Kubernetes)
                   (VPP + FRR)
```

See [Authenticated Controller REST API and Direct Octavia Integration](./controller-rest.md) for the REST API, authentication, ownership and retry semantics.

### Concept Mapping

| Octavia | arca-lb VirtualIP | Notes |
|---------|-------------------|-------|
| Loadbalancer | VIP address | One LB can have multiple VirtualIPs (one per listener) |
| Listener | VirtualIP resource | port + protocol define a VirtualIP |
| Pool | backends[] | Maps to the backend list |
| Member | backends[].address + monitorAddress + weight | Individual backend entry. `monitor_address` maps to `monitorAddress` for health checks. |
| HealthMonitor | healthCheck | HTTP, HTTPS, TCP, PING, and TLS-HELLO are supported. UDP-CONNECT is rejected. |
| L7Policy/Rule | *(not supported)* | arca-lb is an L4 load balancer |

Positive member weights in the 1-100 range, including unequal values, are accepted for Octavia API compatibility and preserved in the VirtualIP backend spec. When Octavia omits `weight`, the driver uses the Octavia/appliance-compatible default of `1`. Weights are metadata only in the current VPP LB plugin path: all non-draining backends are programmed without weight and live traffic distribution is not weighted. Octavia `weight=0` is treated as draining and kept out of the active backend set.

## Prerequisites

- OpenStack with Octavia deployed (Zed or later recommended)
- One of:
  - Kubernetes mode: Kubernetes cluster with arca-lb Operator and Agent running
  - Controller mode: `arcalb-controller-v2` with REST enabled, external etcd/SQL storage and registered Agents (Kubernetes not required)
- Network connectivity from the Octavia API host to the Kubernetes API server (Kubernetes mode) or Controller REST port (Controller mode)
- Python 3.9+

## Installation

### 1. Install the driver package

Install the versioned wheel attached to the GitHub Release (verify the release
checksum manifest and signature as described in [Security Hardening](./security.md)):

```bash
pip install octavia_arca_driver-1.0.0-py3-none-any.whl
```

Or build and install from a source checkout:

```bash
cd octavia-driver/
pip install .
```

Or install directly from the repository:

```bash
pip install git+https://github.com/akam1o/arca-lb.git#subdirectory=octavia-driver
```

### 2. Configure Octavia

Add the arca driver to `/etc/octavia/octavia.conf`:

```ini
[api_settings]
enabled_provider_drivers = amphora:The Octavia Amphora driver., arca:ArcaLB VPP-based L3DSR LB driver.
default_provider_driver = amphora

[driver_arca]
# Connection mode: kubernetes (default) or controller (v0.22.0+).
connection_mode = kubernetes

# Kubernetes mode: path to kubeconfig file. Leave empty for in-cluster config.
kubernetes_config = /etc/octavia/kubeconfig

# Kubernetes mode: namespace where VirtualIP resources are created.
# Controller mode: REST namespace (use a namespace allowed by the LBCluster).
namespace = arca-lb-system

# Controller mode: authenticated Controller REST API (mutual TLS).
controller_endpoint = https://controller.example.test:9444
controller_ca_file = /etc/octavia/controller-ca.crt
controller_cert_file = /etc/octavia/octavia-driver.crt
controller_key_file = /etc/octavia/octavia-driver.key
controller_timeout = 10

# Default encapsulation type (GRE4, GRE6, L3DSR, NAT4, NAT6).
default_encap_type = L3DSR

# Default DSCP value for DSCP-based L3DSR mode (1-63).
default_dscp = 10

# Default LBCluster name for VirtualIP placement (flavor cluster_ref overrides).
default_cluster_ref = default

# Interval in seconds for syncing VirtualIP status back to Octavia.
status_sync_interval = 10
```

The standard Kubernetes setup keeps Octavia-created `VirtualIP` resources and
arca-lb components in the same `arca-lb-system` namespace. You can override
`driver_arca.namespace` when you intentionally want to isolate Octavia-managed
resources.

For Controller mode, set `connection_mode = controller`, configure the four
`controller_*` settings, and choose a REST `namespace` that the target
`LBCluster` allows (for example `default`). The driver certificate identity
must be allowed by `rest.allowedIdentities` on the Controller, and the
VirtualIP owner becomes `rest:<identity>` (for example
`rest:octavia-driver`). See
[Authenticated Controller REST API and Direct Octavia Integration](./controller-rest.md)
for the full configuration and security model.

### 3. Set up Kubernetes access (Kubernetes mode only)

Create a kubeconfig with appropriate RBAC permissions:

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: arca-lb-system
  labels:
    app.kubernetes.io/part-of: arca-lb
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
rules:
  - apiGroups: ["arca.io"]
    resources: ["virtualips"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
subjects:
  - kind: ServiceAccount
    name: octavia-arca-driver
    namespace: arca-lb-system
roleRef:
  kind: Role
  name: octavia-arca-driver
  apiGroup: rbac.authorization.k8s.io
```

```bash
kubectl apply -f octavia-rbac.yaml
```

Controller mode does not need a kubeconfig or Kubernetes RBAC; instead install
the Controller client CA and an Octavia driver client certificate/key readable
by the Octavia API service, and add the driver identity to
`rest.allowedIdentities` in the Controller configuration.

### 4. Restart Octavia API

```bash
systemctl restart octavia-api
```

### 5. Verify the driver is loaded

```bash
openstack loadbalancer provider list
```

Expected output:

```
+---------+---------------------------------------------+
| name    | description                                 |
+---------+---------------------------------------------+
| amphora | The Octavia Amphora driver.                 |
| arca    | ArcaLB VPP-based L3DSR LB driver.           |
+---------+---------------------------------------------+
```

## Usage

### Create a load balancer

```bash
# Create a loadbalancer with the arca provider
openstack loadbalancer create \
  --name web-lb \
  --provider arca \
  --vip-address 203.0.113.10 \
  --vip-subnet-id <subnet-id>

# Create a listener
openstack loadbalancer listener create \
  --name web-listener \
  --protocol TCP \
  --protocol-port 80 \
  web-lb

# Create a pool
openstack loadbalancer pool create \
  --name web-pool \
  --protocol TCP \
  --lb-algorithm SOURCE_IP \
  --listener web-listener

# Add members
openstack loadbalancer member create \
  --name backend-1 \
  --address 10.0.1.1 \
  --protocol-port 80 \
  --weight 1 \
  web-pool

openstack loadbalancer member create \
  --name backend-2 \
  --address 10.0.1.2 \
  --protocol-port 80 \
  --weight 1 \
  web-pool

# Create a health monitor
openstack loadbalancer healthmonitor create \
  --name web-hm \
  --type HTTP \
  --delay 10 \
  --timeout 5 \
  --max-retries 3 \
  --max-retries-down 2 \
  --http-method GET \
  --url-path /healthz \
  --expected-codes 200 \
  web-pool
```

### Verify the VirtualIP was created

In Kubernetes mode:

```bash
kubectl get virtualips -n arca-lb-system
```

Expected output:

```
NAME                       ADDRESS        PORT   PROTOCOL   HEALTHY   TOTAL   AGE
octavia-xxxxxxxx-yyyyyyyy  203.0.113.10   80     TCP        2         2       30s
```

In Controller mode, query the Controller REST API with an allowed client
certificate:

```bash
curl --cacert /etc/octavia/controller-ca.crt \
  --cert /etc/octavia/octavia-driver.crt \
  --key /etc/octavia/octavia-driver.key \
  https://controller.example.test:9444/api/v1/vips/default/octavia-xxxxxxxx-yyyyyyyy/status
```

The response includes the stored annotations, `owner` (`rest:octavia-driver`),
Agent report freshness and aggregated `Ready` / `Serving` /
`RouteAdvertised` / `DataPlaneReady` conditions. See
[Authenticated Controller REST API and Direct Octavia Integration](./controller-rest.md).

### Using flavors for encapsulation settings

Create an Octavia flavor to customize encapsulation type:

```bash
# Create a flavor profile
openstack loadbalancer flavorprofile create \
  --name arca-gre4 \
  --provider arca \
  --flavor-data '{"encap_type": "GRE4"}'

# Create a flavor
openstack loadbalancer flavor create \
  --name gre4-lb \
  --flavorprofile arca-gre4

# Use the flavor when creating a loadbalancer
openstack loadbalancer create \
  --name gre-lb \
  --provider arca \
  --flavor gre4-lb \
  --vip-address 203.0.113.20 \
  --vip-subnet-id <subnet-id>
```

Available flavor metadata:

| Key | Values | Default | Description |
|-----|--------|---------|-------------|
| `encap_type` | GRE4, GRE6, L3DSR, NAT4, NAT6 | L3DSR | Encapsulation type for return traffic |
| `dscp` | 1-63 | 10 | DSCP marking value for DSCP-based L3DSR |
| `cluster_ref` | existing `LBCluster` name | `driver_arca.default_cluster_ref` (`default`) | LBCluster that owns the created VirtualIP |

Octavia-created `VirtualIP` resources include `spec.clusterRef`. Existing VIPs
without the field remain in `default`. The field is immutable; changing
`cluster_ref` on an existing listener is rejected. Migrate by deleting the
source listener/VIP, confirming VPP/FRR cleanup, then recreating it in the
destination cluster. See [Multiple LB Clusters](./multi-cluster.md).

## Limitations

- **L4 only**: L7 policies and rules are not supported. arca-lb is a Layer 4 load balancer.
- **Load balancing algorithm**: VPP uses Maglev consistent hashing internally. The `lb_algorithm` parameter is accepted but the underlying algorithm is always Maglev (functionally similar to `SOURCE_IP`).
- **Member weight**: Positive Octavia member `weight` values (1-100), including unequal weights, are accepted and stored in the VirtualIP backend spec for compatibility. Omitted weights default to `1`. They do not affect live traffic distribution yet: the current VPP LB plugin path programs all non-draining backends without weight. Octavia `weight=0` is interpreted as draining and excluded from active backends.
- **Backup members**: Octavia member `backup=True` is not supported. The driver rejects backup members instead of treating them as active backends.
- **Failover**: Manual failover is not supported. arca-lb relies on BGP ECMP for automatic failover across LB nodes.
- **Floating IP**: VIP addresses are managed by arca-lb's BGP announcements, not by Neutron floating IPs.
- **TERMINATED_HTTPS**: TLS termination is not supported at the LB level. Use TCP passthrough with backend-side TLS.
- **UDP-CONNECT health monitors**: Not supported. The driver rejects this type instead of silently mapping it to a TCP probe.

## Troubleshooting

### Driver not listed in providers

1. Verify the package is installed: `pip show octavia-arca-driver`
2. Check entry points: `pip show -f octavia-arca-driver | grep entry`
3. Verify `octavia.conf` has `arca` in `enabled_provider_drivers`
4. Check Octavia API logs: `journalctl -u octavia-api`

### VirtualIP not created

1. Check the Octavia API logs for errors from the arca driver
2. In Kubernetes mode, verify Kubernetes connectivity (`kubectl --kubeconfig /etc/octavia/kubeconfig get virtualips -n arca-lb-system`) and the service account RBAC permissions
3. In Controller mode, verify the REST endpoint is reachable over mTLS, the certificate identity is in `rest.allowedIdentities`, and the chosen `namespace` / `clusterRef` / VIP address satisfy the LBCluster placement rules
4. In Controller mode, confirm owner protection: a VirtualIP created by another REST identity or by gRPC management cannot be overwritten (`403` / `PermissionDenied`)

### VirtualIP created but not programmed

1. In Kubernetes mode, check arca-lb Agent logs (`kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent`); in Controller mode check the systemd Agent logs on the LB nodes
2. Check status: `kubectl describe virtualip -n arca-lb-system <name>` (Kubernetes mode) or the Controller REST `/status` endpoint (Controller mode)
3. Check VPP status: `vppctl show lb vip verbose`

For FRR route advertisement issues and Octavia `operating_status=ERROR` troubleshooting, see the [Octavia Operations Guide](./octavia-operations.md).

### Status not syncing to Octavia

1. Verify `status_sync_interval` in `octavia.conf`
2. Check that the VirtualIP has the `Ready` condition set (Kubernetes mode) or that the REST status reports `status.ready=true` with fresh Agent reports (Controller mode)
3. Review the driver logs for status update errors; in Controller mode verify `metadata.generation` and `status.observedGeneration` converge after Agent apply
