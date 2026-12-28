# arca-lb Configuration Guide

[English](./configuration.md) | [日本語](./configuration.ja.md)

This document explains how to configure Controller v2, Agent, Operator, and CRD resources in arca-lb.

Before deploying or restarting Controller or Agent hosts, validate configuration files with:

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

## Controller v2 Configuration (`arcalb-controller-v2`)

`arcalb-controller-v2` reads its YAML configuration via `--config` (see `deploy/config/controller-v2.yaml` for a full example).

| Parameter | Description | Default |
|-----------|-------------|---------|
| `grpc.listenAddress` | mTLS gRPC listen address for Agents and `ManagementService` | `:9443` |
| `grpc.certFile` / `grpc.keyFile` | Server TLS certificate and private key | None (required) |
| `grpc.clientCAFile` | CA bundle verifying Agent and management client certificates | None (required) |
| `grpc.managementIdentities` | Client certificate identities permitted to call `ManagementService` | `[]` |
| `rest.listenAddress` | Authenticated mTLS HTTPS REST API listen address (empty disables REST) | `""` |
| `rest.allowedIdentities` | Client identities permitted to call the REST API (empty allows any CA-signed client) | `[]` |
| `metrics.listenAddress` / `metrics.path` | Optional Prometheus metrics endpoint (empty disables) | `""` / `/metrics` |
| `authorization.targetPolicies` | Optional per-target authorization rules mapping identities to allowed `DeploymentTarget` names (`*` for all) | `[]` |
| `storage.type` | Shared storage backend: `etcd` (dedicated arca-lb etcd), `postgres`, or `mysql` | `etcd` |
| `storage.etcd.*` | Dedicated etcd endpoints, `keyPrefix`, TLS client cert/key/CA, timeouts | — |
| `storage.postgres.*` | PostgreSQL host, port, user, `passwordFile`, database, `sslMode`, `watchPollInterval` | — |
| `storage.mysql.*` | MySQL host, port, user, `passwordFile`, database, `tlsMode`, `watchPollInterval` | — |
| `statusFreshness` | Maximum age before an Agent heartbeat is marked stale in status reports | `30s` |
| `log.level` / `log.format` | Log level (`debug`, `info`, `warn`, `error`) and format (`json`, `text`) | `info` / `json` |

See [Controller, Storage Interface and etcd](./controller-v2.md), [Authenticated Controller REST API](./controller-rest.md), and [Agent Certificates](./agent-certificates.md) for storage, mTLS, and authorization details.

## Agent Configuration (v2)

The Agent reads its configuration from a YAML file. The path is specified via the `--config` flag or the `ARCA_AGENT_CONFIG` environment variable (default: `/etc/arca-lb/agent.yaml`). Configuration parsing is strict: unknown fields, duplicate YAML keys, and multiple YAML documents are rejected.

`dataplane.type` and `routing.type` are **required** and have no implicit defaults. Use `vpp` and `frr` for production, or explicitly set `noop` for development. `dataplane.vpp` settings are applied when `dataplane.type` is `vpp`; if the block is omitted, the VPP defaults below are used.

The example below explicitly enables the production VPP data plane and FRR routing:

```yaml
agent:
  id: "agent-01"
  storePath: "/var/lib/arca-lb/agent.db"
  reconcileInterval: "30s"
  statusTTL: "2m"

kubernetes:
  kubeconfig: ""           # empty = in-cluster config
  namespace: ""            # empty = watch all namespaces
  resyncInterval: "30s"
  qps: 50                  # client-side API QPS for status/watch/rollout
  burst: 100               # client-side API burst

dataplane:
  type: "vpp"              # required: "vpp" or "noop"
  vpp:
    socket_path: "/run/vpp/api.sock"
    connect_timeout: "10s"
    api_timeout: "5s"
    reconnect_interval: "5s"
    encap_type: "L3DSR"
    dscp: 10
    service_type: "CLUSTERIP"
    new_flows_table_length: 65536
    fail_on_all_backends_down: false
    state_verification_interval: "30s"
    retained_vip_tuning_drift_policy: "rolling_recreate"
    retained_vip_tuning_drift_drain: "30s"
    rolling_recreate_drain: "30s"

routing:
  enabled: true
  type: "frr"              # required: "frr" or "noop"
  vtyshPath: "/usr/bin/vtysh"
  routeTag: 10000
  cmdTimeout: "10s"

rollout:
  enabled: true
  leaseNamespace: "arca-lb-system"
  leaseDuration: "2m"
  retryInterval: "1s"

healthCheck:
  workerCount: 4
  maxConcurrentChecks: 64
  defaultTimeout: "3s"

metrics:
  enabled: true
  address: "127.0.0.1:9090"
  path: "/metrics"

telemetry:
  otlpEndpoint: ""         # empty = disabled
  otlpInsecure: false      # true only for plaintext collectors

log:
  level: "info"            # "debug", "info", "warn", "error"
  format: "json"           # "json" or "text"
```

### Agent settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `agent.id` | Unique identifier for the Agent (validated as an agent ID; falls back to the hostname when empty) | Hostname |
| `agent.source` | Configuration source: `kubernetes` (CRD watch) or `controller` (stateless mTLS Controller stream) | `kubernetes` |
| `agent.storePath` | Path to the bbolt database file | `/var/lib/arca-lb/agent.db` |
| `agent.reconcileInterval` | Safety-net reconciliation and route verification interval (events trigger immediate reconciliation) | `30s` |
| `agent.statusTTL` | TTL for this Agent's status observations written to VirtualIP status; must be positive. Values above `1h` are capped to `1h` by the status updater. Unchanged observations refresh at half the TTL and redundant status writes are skipped. | `2m` |

### Controller source settings

When `agent.source` is `controller`, the Agent uses no Kubernetes API credentials and no local database. It enrolls with the Controller over mTLS and receives full snapshots, sends revision-specific ACK/NACK and heartbeats, and keeps only the last good configuration in memory.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `controller.endpoint` | Controller gRPC endpoint | None (required) |
| `controller.certFile` / `controller.keyFile` | Agent client certificate and key for mTLS | None (required) |
| `controller.caFile` | CA bundle verifying the Controller server | None (required) |
| `controller.agentUUID` | Optional immutable Agent UUID; empty uses identity-based idempotent enrollment | `""` |
| `controller.targetRef` | Registered DeploymentTarget name | None (required) |
| `controller.clusterRef` | Registered LBCluster name; may be empty to auto-resolve the unique `LBCluster` on `controller.targetRef` containing `controller.nodeName` | `""` |
| `controller.nodeName` | Registered node name; defaults to `agent.id` | `agent.id` |
| `controller.version` | Agent version sent during enrollment and hello | `0.18.0` |
| `controller.capabilities` | Capabilities negotiated with the Controller | `[controller-source, full-snapshot, ack-nack, stateless]` |
| `controller.heartbeatInterval` | Heartbeat interval; must be positive | `10s` |
| `controller.statusFreshness` | Maximum age for local `/status` freshness reporting; must be positive | `30s` |
| `controller.reconnectMin` / `controller.reconnectMax` | Exponential reconnect backoff bounds | `1s` / `30s` |

### Kubernetes settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `kubernetes.kubeconfig` | Path to kubeconfig file (empty = in-cluster) | `""` |
| `kubernetes.namespace` | Namespace to watch for VirtualIP resources (empty watches all namespaces) | `""` |
| `kubernetes.registrationNamespace` | Namespace for the per-node Agent capability Lease used by the multi-cluster activation gate | `POD_NAMESPACE` env, then `arca-lb-system` |
| `kubernetes.resyncInterval` | Informer resync interval | `30s` |
| `kubernetes.qps` | Client-side Kubernetes API QPS for status updates, watcher, and rollout leases (env `ARCA_KUBERNETES_QPS`) | `50` |
| `kubernetes.burst` | Client-side Kubernetes API burst for Agent clients (env `ARCA_KUBERNETES_BURST`) | `100` |

### DataPlane settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `dataplane.type` | Data plane backend (`vpp` or `noop`). Required. | None (required) |
| `dataplane.vpp.socket_path` | VPP API socket path (non-empty string) | `/run/vpp/api.sock` |
| `dataplane.vpp.connect_timeout` | Initial VPP connection timeout; must be positive | `10s` |
| `dataplane.vpp.api_timeout` | Per-request VPP API timeout; must be positive | `5s` |
| `dataplane.vpp.reconnect_interval` | Retry interval while connecting to VPP; must be positive | `5s` |
| `dataplane.vpp.encap_type` | Encapsulation type (`GRE4`, `GRE6`, `L3DSR`, `NAT4`, `NAT6`) | `L3DSR` |
| `dataplane.vpp.dscp` | Default DSCP for L3DSR VIPs (integer `1`-`63`; ignored for non-L3DSR) | `10` |
| `dataplane.vpp.service_type` | VPP LB service type (`CLUSTERIP` or `NODEPORT`) | `CLUSTERIP` |
| `dataplane.vpp.new_flows_table_length` | Flow table size for new connections; power-of-two integer up to `4294967295` | `65536` |
| `dataplane.vpp.fail_on_all_backends_down` | When true, applying/recreating a VIP with configured backends but no healthy backends fails | `false` |
| `dataplane.vpp.state_verification_interval` | How often cached VPP VIP/backend state is re-verified via `LbVipDump`/`LbAsDump`; must be positive | `30s` |
| `dataplane.vpp.retained_vip_tuning_drift_policy` | Handling for retained VIP tuning drift (`rolling_recreate` or `preserve`; empty is normalized to `rolling_recreate`) | `rolling_recreate` |
| `dataplane.vpp.retained_vip_tuning_drift_drain` | Drain time before recreating a retained VIP with tuning drift; must be positive when set | `30s` (effective) |
| `dataplane.vpp.rolling_recreate_drain` | Fallback drain duration used when `retained_vip_tuning_drift_drain` is not set; must be positive when set | Unset (effective fallback `30s`) |

Durations accept Go duration strings (for example `30s`, `2m`), integers (seconds), or floats (seconds). Unknown keys under `dataplane.vpp` are rejected.

### Routing settings

When `routing.enabled` is true and `routing.type` is `frr`, the Agent uses `vtysh` to manage static VIP routes. Otherwise it uses the noop router even if `routing.type` is `frr`. In Kubernetes deployments, FRR is expected to run on the node and expose its runtime socket directory at `/run/frr`; the Agent does not start FRR or configure BGP peers.

The bundled `config/agent/daemonset.yaml` is the FRR-required production manifest. If `routing.enabled: false` or `routing.type: noop` is needed for development or data-plane-only validation, deploy `config/agent-no-frr/` instead so the Pod does not wait on `vtysh` or mount `/run/frr`.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `routing.enabled` | Enable BGP route management (requires `routing.type: frr`) | `false` |
| `routing.type` | Router backend (`frr` or `noop`). Required. | None (required) |
| `routing.vtyshPath` | Path to `vtysh` command | `/usr/bin/vtysh` |
| `routing.routeTag` | Tag value for static routes | `10000` |
| `routing.cmdTimeout` | Timeout for vtysh commands; must be positive | `10s` |

### Rollout settings

When enabled, agents use Kubernetes `Lease` objects to serialize disruptive VIP changes, such as VIP address changes and retained VIP rolling recreates, across the cluster.

| Parameter | Description | Default |
|-----------|-------------|---------|
| `rollout.enabled` | Enable cluster-wide rollout serialization | `false` |
| `rollout.leaseNamespace` | Namespace used for rollout Lease objects | `POD_NAMESPACE` env, then `arca-lb-system` |
| `rollout.leaseDuration` | Lease duration before another agent may take over; must be positive | `2m` |
| `rollout.retryInterval` | Wait interval while another agent holds the Lease; must be positive | `1s` |

### HealthCheck settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `healthCheck.workerCount` | Number of health check worker goroutines; must be positive | `4` |
| `healthCheck.maxConcurrentChecks` | Max concurrent probe executions and internal job/result queue size; must be positive | `64` |
| `healthCheck.defaultTimeout` | Default probe timeout; must be positive | `3s` |

### Metrics settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `metrics.enabled` | Enable Prometheus metrics endpoint | `false` |
| `metrics.address` | Listen address for the metrics and health HTTP server | `127.0.0.1:9090` |
| `metrics.path` | HTTP path for the metrics endpoint (must start with `/` and must not be `/health`, `/livez`, or `/readyz` when metrics are enabled) | `/metrics` |
| `metrics.vppStatsInterval` | Poll interval for VPP CLI per-VIP traffic and interface drop metrics; must not be negative. `0` disables polling. | `10s` |
| `metrics.vppCliSocket` | VPP CLI unix socket used for traffic/interface metrics. If unavailable, only CLI-derived metrics are skipped. | `/run/vpp/cli.sock` |

The Agent HTTP server always serves `/health`, `/livez`, and `/readyz` on `metrics.address`; `/readyz` returns 503 until initial sync and stale cleanup complete. The bundled Agent manifests bind metrics and health endpoints to loopback and do not enable unauthenticated Prometheus auto-scrape annotations. Use a kube-rbac-proxy, a Service with NetworkPolicy, or another authenticated scrape path before exposing metrics outside the node-local loopback listener.

### Telemetry settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `telemetry.otlpEndpoint` | OTLP collector endpoint (empty = disabled) | `""` |
| `telemetry.otlpInsecure` | Disable TLS when exporting traces to a plaintext OTLP collector | `false` |

### Log settings

| Parameter | Description | Default |
|-----------|-------------|---------|
| `log.level` | Log level (`debug`, `info`, `warn`, `error`) | `info` |
| `log.format` | Log format (`json` or `text`) | `json` |

## Operator Configuration

The Operator is configured via command-line flags:

| Flag | Description | Default |
|------|-------------|---------|
| `--metrics-bind-address` | Address for the metrics endpoint | `127.0.0.1:8080` |
| `--health-probe-bind-address` | Address for the health probe endpoint | `:8081` |
| `--enable-webhooks` | Enable admission webhooks | `false` |
| `--leader-elect` | Enable leader election | `false` |
| `--agent-status-ttl` | Fallback maximum age for per-agent VirtualIP status observations without `ttlSeconds`; `0` uses the default (`2m`). Applied TTL is capped to `1h` by status aggregation. | `0` (uses `2m`) |
| `--agent-status-prune-interval` | How often to recheck VirtualIPs with current per-agent status; `0` uses half of `--agent-status-ttl` (or the TTL itself when `<= 2s`) | `0` |
| `--controller-endpoint` | Optional Controller v2 gRPC endpoint for CRD import; empty disables import | `""` |
| `--controller-cert-file` / `--controller-key-file` / `--controller-ca-file` | Client certificate, key and CA for Controller management mTLS | `""` |
| `--controller-target-name` | DeploymentTarget mapped for `LBCluster` objects without `spec.targetRef` | `kubernetes` |
| `--controller-target-type` | Imported target type (`kubernetes`, `baremetal`, `vm`) | `kubernetes` |
| `--controller-target-region` | Region recorded on the imported target | `""` |

The Operator also accepts controller-runtime zap logging flags (`--zap-devel`, `--zap-encoder`, `--zap-log-level`, `--zap-stacktrace-level`, `--zap-time-encoding`). The `config/manager/manager.yaml` manifest sets `--agent-status-ttl=2m` and `--agent-status-prune-interval=1m`.

## Controller Secret Files (Legacy v1)

> **Deprecated:** This section applies only to the legacy v1 Controller
> (`cmd/arcalb-controller`). The v2 Operator + Agent path does not use these
> settings. See [Legacy Components](./legacy-components.md).

The legacy controller can read sensitive values from files so Kubernetes
Secrets can be mounted without putting secret material directly in the YAML
config. Do not set the direct value and the matching file field at the same
time.

| Parameter | Description |
|-----------|-------------|
| `server.api_key_file` | File containing the REST API key |
| `grpc.api_key_file` | File containing the gRPC API key |
| `datastore.mysql.password_file` | File containing the MySQL password |

## VirtualIP CRD Configuration

VIPs are configured as Kubernetes Custom Resources:

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip
  namespace: default
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP             # TCP or UDP
  encapType: L3DSR           # GRE4, GRE6, L3DSR, NAT4, NAT6
  dscp: 10                   # optional DSCP override, 1-63 (for DSCP-based L3DSR)
  backends:
    - address: 10.0.1.1
      weight: 1              # 1-100
    - address: 10.0.1.2
      weight: 1
  healthCheck:
    type: http               # http, https, tcp, ping, tls-hello
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
      method: GET
      expectedCodes: [200]
```

### VirtualIP Spec fields

| Field | Description | Required |
|-------|-------------|----------|
| `clusterRef` | Owning `LBCluster` name; omitted maps to `default`; immutable | No |
| `address` | Virtual IP address | Yes |
| `port` | Virtual port (1-65535) | Yes |
| `protocol` | Transport protocol (TCP, UDP) | Yes |
| `encapType` | Encapsulation type (GRE4, GRE6, L3DSR, NAT4, NAT6) | No (default: L3DSR) |
| `dscp` | Optional DSCP override for DSCP-based L3DSR (1-63 when set; omitted uses the agent default) | No |
| `backends` | List of backend servers | No |
| `healthCheck` | Health check configuration | No |

### Backend Spec fields

| Field | Description | Required |
|-------|-------------|----------|
| `address` | Backend IP address | Yes |
| `weight` | Desired traffic weight (1-100). Default: 1. Positive unequal weights are accepted and stored in the backend spec, but the current VPP LB plugin path treats them as metadata only; all listed backends are programmed without weight and live traffic distribution is not weighted. | No |

### HealthCheck Spec fields

| Field | Description | Required |
|-------|-------------|----------|
| `type` | Probe type (http, https, tcp, ping, tls-hello) | Yes |
| `intervalSeconds` | Probe interval in seconds | No (default: 5) |
| `timeoutSeconds` | Probe timeout in seconds | No (default: 3) |
| `riseCount` | Consecutive successes to mark healthy | No (default: 3) |
| `fallCount` | Consecutive failures to mark unhealthy | No (default: 2) |
| `http` | HTTP/HTTPS probe settings | No |
| `tcp` | TCP probe settings | No |

Health check timing fields are currently second-granularity fields. Millisecond-granularity intervals and timeouts are planned for a future API/model revision; use whole-second values in the current version.

## LBCluster CRD Configuration

`LBCluster` is a cluster-scoped resource that defines LB cluster membership and placement policy:

```yaml
apiVersion: arca.io/v1alpha1
kind: LBCluster
metadata:
  name: internal
spec:
  nodes:
    - arcalb-lb03
    - arcalb-lb04
  allowedNamespaces:
    - default
  vipRanges:
    - 10.82.0.0/24
```

| Field | Description | Required |
|-------|-------------|----------|
| `nodes` | Kubernetes node names; unique across LBClusters | Yes |
| `allowedNamespaces` | Namespaces allowed to place VIPs in this cluster; empty allows all | No |
| `vipRanges` | Allowed VIP IPv4/IPv6 CIDR prefixes; empty allows all | No |

`VirtualIP.spec.clusterRef` selects the cluster; omitted VIPs belong to `default`.
Non-default clusters stay `Active=False` until every Agent publishes a fresh
cluster-capability Lease (`arcalb-agent-<node>` in `kubernetes.registrationNamespace`).
See [Multiple LB Clusters](./multi-cluster.md) for the activation gate, status
fields, migration and Octavia placement.

## Environment Variables

### Agent (v2)

Environment overrides are applied after reading the YAML file and before defaults and validation. Invalid booleans or durations fail startup.

| Environment variable | Overrides | Notes |
|----------------------|-----------|-------|
| `ARCA_AGENT_CONFIG` | Config file path | Read by `cmd/arcalb-agent` when `--config` is empty; `--config` takes precedence. Default `/etc/arca-lb/agent.yaml`. |
| `ARCA_AGENT_ID` | `agent.id` | |
| `ARCA_AGENT_SOURCE` | `agent.source` | `kubernetes` or `controller` |
| `ARCA_CONTROLLER_ENDPOINT` | `controller.endpoint` | |
| `ARCA_CONTROLLER_CERT_FILE` / `ARCA_CONTROLLER_KEY_FILE` / `ARCA_CONTROLLER_CA_FILE` | `controller.certFile` / `keyFile` / `caFile` | |
| `ARCA_CONTROLLER_AGENT_UUID` | `controller.agentUUID` | |
| `ARCA_CONTROLLER_TARGET_REF` | `controller.targetRef` | |
| `ARCA_CONTROLLER_CLUSTER_REF` | `controller.clusterRef` | |
| `ARCA_CONTROLLER_NODE_NAME` | `controller.nodeName` | |
| `ARCA_AGENT_STATUS_TTL` | `agent.statusTTL` | Go duration string |
| `ARCA_KUBECONFIG` | `kubernetes.kubeconfig` | |
| `ARCA_NAMESPACE` | `kubernetes.namespace` | |
| `ARCA_KUBERNETES_QPS` | `kubernetes.qps` | |
| `ARCA_KUBERNETES_BURST` | `kubernetes.burst` | |
| `ARCA_DATAPLANE_TYPE` | `dataplane.type` | |
| `ARCA_OTLP_ENDPOINT` | `telemetry.otlpEndpoint` | |
| `ARCA_OTLP_INSECURE` | `telemetry.otlpInsecure` | Boolean (`true`/`false`) |
| `ARCA_METRICS_ADDRESS` | `metrics.address` | |
| `ARCA_ROLLOUT_ENABLED` | `rollout.enabled` | Boolean (`true`/`false`) |
| `ARCA_ROLLOUT_LEASE_NAMESPACE` | `rollout.leaseNamespace` | |
| `POD_NAMESPACE` | Fallback for `rollout.leaseNamespace` and `kubernetes.registrationNamespace` | Used when the config fields are empty; then `arca-lb-system` |

```bash
# Specify config file path
./bin/arcalb-agent --config /path/to/agent.yaml

# Or via environment variable
export ARCA_AGENT_CONFIG=/path/to/agent.yaml
./bin/arcalb-agent

# Override individual settings
export ARCA_DATAPLANE_TYPE=vpp
export ARCA_ROLLOUT_ENABLED=true
```

### Legacy Agent (v1, deprecated)

These variables are read only by the legacy `internal/agent/config.LoadConfig`
path and are not used by the v2 Agent binary.

| Environment variable | Overrides |
|----------------------|-----------|
| `ARCA_AGENT_ID` | `agent.id` |
| `ARCA_CONTROLLER_ADDRESS` | `controller.address` |
| `ARCA_CONTROLLER_API_KEY` | `controller.api_key` |
| `ARCA_VPP_SOCKET` | `vpp.socket_path` |
| `ARCA_LOG_LEVEL` | `log.level` |
| `ARCA_LOG_FORMAT` | `log.format` |
| `ARCA_TLS_ENABLED` | `controller.tls.enabled` |
| `ARCA_TLS_CERT` | `controller.tls.cert_file` |
| `ARCA_TLS_KEY` | `controller.tls.key_file` |
| `ARCA_TLS_CA` | `controller.tls.ca_file` |

## Next Steps

- See the [API Reference](./api.md) for the VirtualIP CRD schema
- See [Controller, Storage Interface and Dedicated etcd](./controller-v2.md) for Controller v2 storage and mTLS setup
- See [Troubleshooting](./troubleshooting.md) for help resolving issues
