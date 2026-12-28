# octavia-arca-driver

Octavia provider driver for [ArcaLB](https://github.com/akam1o/arca-lb) — a high-performance VPP-based L3DSR load balancer.

This driver enables OpenStack users to provision arca-lb load balancers through the standard Octavia API. It supports Kubernetes CRD mode (`connection_mode = kubernetes`, default) and direct Controller REST mode (`connection_mode = controller`) without Kubernetes.

## Quick Start

Install the versioned wheel attached to the GitHub Release (or build from
source with `pip install .`):

```bash
pip install octavia_arca_driver-1.0.0-py3-none-any.whl
```

Add to `/etc/octavia/octavia.conf`:

```ini
[api_settings]
enabled_provider_drivers = amphora:The Octavia Amphora driver., arca:ArcaLB VPP-based L3DSR LB driver.

[driver_arca]
# Kubernetes mode (default):
connection_mode = kubernetes
kubernetes_config = /etc/octavia/kubeconfig
namespace = arca-lb-system

# Or direct Controller mode without Kubernetes:
# connection_mode = controller
# controller_endpoint = https://controller.example.test:9444
# controller_ca_file = /etc/octavia/controller-ca.crt
# controller_cert_file = /etc/octavia/octavia-driver.crt
# controller_key_file = /etc/octavia/octavia-driver.key
# namespace = default
# default_cluster_ref = vm-edge
```

Restart Octavia API and verify:

```bash
openstack loadbalancer provider list
```

See [docs/octavia.md](../docs/octavia.md) for setup documentation,
[docs/controller-rest.md](../docs/controller-rest.md) for the direct Controller
REST API and Octavia Controller mode,
[docs/octavia-operations.md](../docs/octavia-operations.md) for operational
checks and route ERROR recovery,
[docs/octavia-compatibility.md](../docs/octavia-compatibility.md) for API
compatibility and upgrade guidance, and
[tempest/README.md](./tempest/README.md) for Tempest integration tests.

## Concept Mapping

| Octavia | arca-lb VirtualIP |
|---------|-------------------|
| Loadbalancer | VIP address |
| Listener | VirtualIP (port + protocol) |
| Pool + Members | backends[] |
| HealthMonitor | healthCheck |

Positive member `weight` values in the 1-100 range, including unequal values, are accepted for Octavia API compatibility and stored in the VirtualIP backend spec. Omitted weights default to `1`. The current VPP LB plugin path treats those weights as metadata only and does not apply them to live traffic distribution. Octavia `weight=0` is handled as draining and is not programmed as an active backend.

Octavia backup members are not supported. The driver rejects members with `backup=True` instead of treating them as active backends.

## Development

```bash
pip install -e ".[dev]"
python -m pytest tests/
```

## License

Apache-2.0
