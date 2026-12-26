# Octavia Tempest Integration Tests (arca provider)

This directory contains a Tempest plugin test skeleton for the `arca` Octavia
provider driver. It is intended for an OpenStack Tempest environment with
`octavia-tempest-plugin` installed and the `arca` provider registered in
Octavia.

## Prerequisites

- OpenStack (Zed or later recommended) with Octavia API and the `arca`
  provider installed and enabled.
- `octavia-tempest-plugin` and Tempest installed in the test environment.
- `octavia-driver` installed (`pip install .`) on the Octavia API hosts; the
  Tempest test itself only needs the `openstacksdk`/Tempest clients and an
  `arca`-capable cloud in `tempest.conf`.
- The arca-lb Kubernetes Operator/Agent running and reachable by Octavia.

## Run

```bash
cd octavia-driver
pip install .
# from an OpenStack Tempest environment:
tempest run --regex 'octavia_arca' --config-file /etc/tempest/tempest.conf
```

Or copy `test_octavia_arca.py` into your Tempest plugin test path and run the
specific test class. The test is intentionally not part of the Go/Proxmox lab
CI because it requires an OpenStack control plane.

## Coverage

- Load balancer with `provider=arca`, listener, pool, member, health monitor
  lifecycle (create/update/delete).
- Idempotent retry behavior (repeated listener/pool/member updates converge).
- Status mapping: `ONLINE` with healthy members, `DEGRADED` with partial
  health, `OFFLINE` with no members, `ERROR` on invalid/route failure states.
- Cleanup deletes load balancer with cascade delete.

## Limitations

- L7Policy/L7Rule are unsupported (L4 only).
- Member weights are stored as metadata and do not change live traffic
  distribution in the current VPP LB plugin path.
- Backup members are rejected.
- Mixed member monitor/protocol ports are rejected by the driver.
