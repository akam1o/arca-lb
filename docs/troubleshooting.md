# arca-lb Troubleshooting

[English](./troubleshooting.md) | [日本語](./troubleshooting.ja.md)

This document covers common arca-lb issues across Controller mode, Kubernetes Direct mode, VPP, FRR, and backends, and how to resolve them.

## Controller v2 and CLI Diagnostics

In Controller mode (systemd or Kubernetes), start with the built-in diagnostic commands:

```bash
# Validate Controller and Agent YAML configs before starting/restarting
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml

# Check Controller reachability, storage, certificates, and Agent sync status
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  doctor

# Inspect aggregated VIP status and per-Agent sync state
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  vip list --status
```

To collect a diagnostic bundle for bug reports or incident triage (supports Kubernetes, systemd, or mixed deployments), run `scripts/collect-diagnostics.sh` from the repository; see [CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md).

### Controller v2 or Agent stream issues

1. **Agent fails to enroll or stream disconnects with `Unauthenticated` / `PermissionDenied`**
   - Verify the Agent client certificate is signed by `grpc.clientCAFile` and has not been revoked.
   - Confirm the certificate SAN/SPIFFE identity matches the registered `AgentRegistration` and any `authorization.targetPolicies`.
   - See [Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md).

2. **Controller reports storage errors or VIP updates fail**
   - Verify connectivity and TLS credentials to the dedicated etcd, PostgreSQL, or MySQL backend.
   - Check Controller logs (`journalctl -u arcalb-controller -f` on systemd or `kubectl logs` on Kubernetes).
   - If recovering from a backup, follow [Backup, Restore and Reconciliation](./backup-restore.md).

3. **Agent reports `NACK` or stale status**
   - Inspect `arcalbctl vip list --status` and Agent `/status` (`curl http://127.0.0.1:9090/status`) to identify the failing revision and error message.
   - A stateless Agent keeps the last good configuration in memory when a new revision fails; fix the invalid VPP/FRR or VIP condition so the next reconciliation succeeds.

## Operator Issues (v2)

### Operator does not start

**Symptoms**: Operator Pod is in CrashLoopBackOff.

**Causes and fixes**:

1. **CRD not installed**
   - Install CRDs: `kubectl apply -f config/crd/bases/`
   - Verify: `kubectl get crd virtualips.arca.io`

2. **RBAC misconfiguration**
   - Apply RBAC: `kubectl apply -f config/rbac/`
   - Check ServiceAccount permissions.

3. **Image not found**
   - Verify image name and tag in the Deployment.
   - Pull manually: `docker pull <image>`

### VirtualIP status not updating

**Symptoms**: VirtualIP shows no status or stale status.

**Causes and fixes**:

1. **Operator not running**
   - Check Pod status: `kubectl get pods -l app.kubernetes.io/name=arca-lb-operator`
   - Review logs: `kubectl logs -l app.kubernetes.io/name=arca-lb-operator`

2. **RBAC issue**
   - Operator needs `update` on `virtualips/status`.
   - Check `config/rbac/role.yaml`.

3. **Finalizer stuck**
   - Inspect metadata: `kubectl get vip <name> -o yaml`
   - Remove finalizer if needed: `kubectl edit vip <name>`

4. **Agent status observations expired or not pruned**
   - Check `agent.statusTTL` in the Agent config (default `2m`, capped to `1h`) and `--agent-status-ttl` on the Operator (default `0` uses `2m`).
   - Check `--agent-status-prune-interval` on the Operator (default `0` uses half of the effective TTL, or the TTL when `<= 2s`).
   - Confirm the Agent can update `virtualips/status` and that its node-local clock is reasonable.

### Admission validation failing

**Symptoms**: `kubectl apply` returns admission error.

**Causes and fixes**:

1. **Invalid field values**
   - Check error message for specific field.
   - See [API Reference](./api.md) for valid values.

2. **Optional webhook not registered**
   - CRD schema validation is always applied with the CRD.
   - If `--enable-webhooks` is enabled, verify the webhook config exists and certificates are valid.

## Agent Issues

### Agent does not start

**Symptoms**: Agent Pod is in CrashLoopBackOff or fails to start.

**Causes and fixes**:

1. **Config file not found or invalid**
   - Verify ConfigMap mount at `/etc/arca-lb/agent.yaml`.
   - Config parsing is strict: unknown fields, duplicate YAML keys, and multiple YAML documents fail startup.
   - `dataplane.type` and `routing.type` are required (there is no implicit `noop` default); use `vpp`/`frr` or explicitly set `noop`.
   - Check the error for invalid `dataplane.vpp.*` values (for example `encap_type`, `service_type`, `dscp`, `new_flows_table_length`, `connect_timeout`, `reconnect_interval`, `state_verification_interval`, `rolling_recreate_drain`) or invalid environment overrides (`ARCA_AGENT_STATUS_TTL`, `ARCA_OTLP_INSECURE`, `ARCA_ROLLOUT_ENABLED`).

2. **Kubernetes API connection failure**
   - Verify RBAC for the Agent ServiceAccount.
   - Check kubeconfig/in-cluster auth.

3. **VPP connection error**
   - Verify VPP is running: `systemctl status vpp`
   - Confirm VPP socket path: `/run/vpp/api.sock`
   - Check socket mount in the DaemonSet spec.
   - Check `dataplane.vpp.connect_timeout` and `reconnect_interval`; the Agent retries the initial VPP connection until `connect_timeout`.

4. **Permission issue**
   - Agent needs read/write access to `/run/vpp/api.sock` and `/run/frr` (when FRR routing is enabled).
   - The hardened Agent runs non-privileged (`privileged: false`, all capabilities dropped); verify socket file ownership/group permissions and hostPath mounts rather than enabling `privileged: true`.

### VIP not applied to VPP

**Symptoms**: VirtualIP is created in Kubernetes but not applied to VPP.

**Causes and fixes**:

1. **Watcher not receiving events**
   - Check Agent logs for watch errors.
   - Verify `kubernetes.namespace` config.
   - Verify `kubernetes.resyncInterval` config.

2. **Reconciler errors**
   - Check Agent logs for reconciliation errors.
   - Look for DataPlane/Router errors.

3. **VPP LB plugin issues**
   - Verify the VPP LB plugin is enabled.
   - Inspect VPP config: `vppctl show lb vip`

### Health checks failing

**Symptoms**: Backend health checks report failures.

**Causes and fixes**:

1. **Network connectivity**
   - Verify connectivity from Agent to backends.
   - Check firewall rules.

2. **Health check configuration**
   - Confirm health check settings in the VirtualIP CR (port, path, expected codes).
   - Review VirtualIP status: `kubectl get vip <name> -o yaml`

3. **Timeout settings**
   - Ensure timeouts are not too short.
   - Adjust `healthCheck.timeoutSeconds` in the VirtualIP spec.

### FRR BGP announcements not working

**Symptoms**: VIP routes are not announced via BGP.

**Causes and fixes**:

1. **FRR not running**
   - Confirm FRR is running: `systemctl status frr`
   - Ensure `routing.type: frr` in Agent config.

2. **vtysh not found**
   - Verify `routing.vtyshPath` in Agent config.
   - Default: `/usr/bin/vtysh`
   - Confirm `routing.enabled: true` and `routing.type: frr`; otherwise the Agent uses the noop router.

3. **BGP peer configuration**
   - Verify BGP peers are configured correctly.
   - Check: `vtysh -c "show bgp summary"`

## Metrics Issues

### Cannot scrape Prometheus metrics

**Symptoms**: Cannot access the `/metrics` endpoint.

**Causes and fixes**:

1. **Metrics disabled**
   - Ensure `metrics.enabled: true` in Agent config.

2. **Port issues**
   - Verify the metrics port (default: `127.0.0.1:9090` for the Agent).
   - The bundled manifests keep metrics on loopback and do not enable
     unauthenticated Prometheus auto-scrape annotations. Use an authenticated
     proxy or a NetworkPolicy-restricted scrape path before exposing metrics.

3. **Metrics server not running**
   - Check Agent logs for metrics server errors.

4. **VPP CLI-derived metrics missing**
   - Verify `metrics.vppCliSocket` (default `/run/vpp/cli.sock`) exists and VPP is running.
   - Check `arca_lb_vpp_stats_poll_failures_total` and Agent logs for polling errors.
   - Per-VIP traffic and interface drop metrics are skipped when the CLI socket is unavailable; other metrics and traffic serving continue.

See [Observability and Operations](./observability.md) for the full metric list, alerts, and recovery runbooks.

## Viewing Logs

### Controller v2 logs (systemd)

```bash
journalctl -u arcalb-controller -f
```

### Operator logs

```bash
# Stream operator logs
kubectl logs -f -l app.kubernetes.io/name=arca-lb-operator
```

To increase Operator log verbosity, pass `--zap-log-level=debug` in the Operator container `args` (Deployment spec or Helm values).

### Agent logs (v2)

```bash
# Stream agent logs (Kubernetes)
kubectl logs -f -l app.kubernetes.io/name=arca-lb-agent

# Stream agent logs (systemd)
journalctl -u arcalb-agent -f

# Standalone agent
sudo ./bin/arcalb-agent --config deploy/config/agent.example.yaml
```

### VPP logs

```bash
# With systemd
journalctl -u vpp -f

# Direct log file
tail -f /var/log/vpp/vpp.log

# Check VPP state
vppctl show lb vip verbose
vppctl show lb as
```

### FRR logs

```bash
# With systemd
journalctl -u frr -f

# Direct log file
tail -f /var/log/frr/frr.log
```

## Debugging with kubectl

```bash
# List all VIPs with status
kubectl get vip -o wide

# Inspect specific VIP
kubectl get vip web-vip -o yaml

# Watch for changes
kubectl get vip -w

# Describe for events
kubectl describe vip web-vip

# Check Agent pods
kubectl get pods -l app.kubernetes.io/name=arca-lb-agent -o wide

# Check Operator pods
kubectl get pods -l app.kubernetes.io/name=arca-lb-operator
```

## VPP LB API compatibility (VPP 25.10)

`go.fd.io/govpp v0.13.0` binapi is generated from VPP 25.10. Pin VPP to
`25.10-release` (for example with `apt-mark hold vpp vpp-plugin-core
libvppinfra`) and avoid unattended upgrades to newer VPP releases.

Known VPP LB API behaviors handled by the Agent:

- `lb_add_del_vip` expects IPv4 prefix lengths in the ip46 form (`96 + 32 = 128`)
  and compares its enum fields in host byte order. Using another VPP version or
  an older Agent can create an `ip6-gre6 ::/32` VIP or return `-97`
  (`INVALID_ADDRESS_FAMILY`).
- `lb_vip_dump` reports `lb_vip_type` in the `encap` field, truncates the
  protocol field to 0, byte-swaps NAT service fields, and reports a truncated
  flow-table length. The Agent normalizes these fields during state
  verification; otherwise the 30-second verification loop would delete and
  recreate a healthy VIP.
- Deleted VIPs remain visible in `lb_vip_dump` until VPP runs garbage
  collection (CLI commands trigger it; the binary API does not). The Agent
  tries to add a VIP before adopting an existing one so a delete+recreate does
  not resurrect a removed VIP. `show lb vips verbose` may still list `removed`
  entries; check only active entries and `used` backends.

The Agent detects a broken VPP connection on its next reconcile, reconnects,
clears cached VPP state, and triggers a full VirtualIP resync. Recovery time is
bounded by `agent.reconcileInterval` (30s default) unless a health transition
triggers an earlier reconcile. Individual VPP API calls are bounded by
`dataplane.vpp.api_timeout` (5s default); a timeout does not reconnect by
itself, but the operation retries on the next reconcile. Make sure node-local
VPP interface/`lb conf` settings persist across a VPP restart (the Proxmox lab
uses `arcalb-vpp-config.timer`).

## FRR reports "mgmtd is not running"

The Agent image includes FRR client tools (`vtysh`) that expect a host FRR
version with `mgmtd`. Ubuntu's default FRR 8.4 package does not provide it and
`vtysh` fails with `mgmtd is not running`. Install FRR 10.x from
`deb.frrouting.org` on every LB node, enable `zebra`/`bgpd` (and `mgmtd` if
present in `/etc/frr/daemons`), and verify `/run/frr/mgmtd.vty` exists before
starting the Agent.

## Backend replies come from the real server IP instead of the VIP

Check the encapsulation type and backend data plane:

- **GRE4**: create a GRE tunnel on each backend for every LB node's VPP
  data-plane IP, keep the VIP on `lo`, and ensure `ip_gre` is loaded.
- **L3DSR**: the LB rewrites the destination to the real IP and sets DSCP. The
  backend must rewrite the destination back to the VIP based on DSCP; otherwise
  the TCP stack replies from the real IP and the client rejects the response.
- **NAT4**: configure `lb conf ip4-src-address <LB data IP>` and enable the
  return-path feature with `lb set interface nat4 in <interface>` on the
  backend-facing interface.

Health checks probe the backend `address` by default; use
`backends[].monitorAddress` if the service is reachable only through another
address.

## FAQ

### Q: VirtualIP stays in "Not Ready" state

**A**: Check the following:

1. Agent is running and watching the correct namespace.
2. VPP connection is healthy (Agent logs).
3. Backends are healthy (check VIP status).
4. Check Operator logs for reconciliation errors.

### Q: Traffic does not flow after creating a VIP

**A**: Check the following:

1. VIP is configured in VPP: `vppctl show lb vip`
2. Backends are added: `vppctl show lb as`
3. BGP routes are announced (if using FRR): `vtysh -c "show ip route"`
4. Backends are healthy and running.
5. Backend server is configured correctly (see [Backend Setup](./backend-setup.md)).
