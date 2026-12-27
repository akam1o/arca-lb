# IPv6 and Dual-Stack Support (v0.12.0)

[English](./ipv6-dual-stack.md) | [日本語](./ipv6-dual-stack.ja.md)

This document defines the supported IPv6 and dual-stack scope of arca-lb.

## Support matrix

| Feature | IPv4 | IPv6 | Status / notes |
| --- | --- | --- | --- |
| VirtualIP `spec.address` | Yes | Yes | CRD accepts IPv4/IPv6; address-family checks in CEL and Go validation |
| Backend addresses | Yes | Yes | Must match encap family rules: GRE4/L3DSR/NAT4 require IPv4 backends; GRE6/NAT6 require IPv6 backends |
| `encapType` | GRE4, L3DSR, NAT4 | GRE6, NAT6 | L3DSR/NAT4 are IPv4-only by validation |
| Health checks (HTTP/HTTPS/TCP/Ping/TLS-HELLO) | Verified | API/validation supported | Lab E2E is IPv4-only; IPv6 probe paths need target-environment validation |
| FRR static route | `ip route <vip>/32 Null0` | `ipv6 route <vip>/128 Null0` | Agent routing implements both |
| VPP LB data plane | Verified in Proxmox lab | API/validation present | VPP 25.10 supports IPv6 VIP/backend APIs; not E2E verified in the current IPv4 lab |
| Octavia driver | Yes | Yes for GRE6/NAT6 | Driver validates address family and rejects incompatible encap/member combinations |
| Dual-stack single VIP | N/A | N/A | Not supported: one VirtualIP has one address family |

## Dual-stack deployment model

A dual-stack service is represented by **two VirtualIP resources** (one IPv4 and
one IPv6) with the same port/protocol, for example:

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip-v4
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: 10.0.1.1
---
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip-v6
spec:
  address: 2001:db8::10
  port: 80
  protocol: TCP
  encapType: GRE6
  backends:
    - address: 2001:db8:1::1
```

Both VIPs share the same Agent/FRR process; routes are installed as `/32` or
`/128` static routes respectively. Backends must have corresponding IPv4/IPv6
loopback addresses and GRE6 tunnels configured.

## Validation and limitations

- CRD CEL rules reject IPv6 VIPs with GRE4/L3DSR/NAT4 and IPv4 VIPs with
  GRE6/NAT6; backend address families are checked against `encapType`.
- `monitorAddress` is not family-restricted separately; keep it consistent with
  the backend/target family.
- Kubernetes dual-stack service CIDRs are not required by arca-lb (the Agent
  connects to the Kubernetes API; watch/status traffic uses the cluster IP
  family).
- Proxmox lab verification is IPv4-only. Before production IPv6 use, run the
  E2E smoke test on an IPv6-enabled lab (GRE6/NAT6 backend tunnels, IPv6
  loopback VIPs, IPv6 client route) and confirm FRR `ipv6 route` and VPP LB
  IPv6 flows. The v0.23.0 P1 IPv6/dual-stack connectivity and route-withdrawal
  lab run is deferred; IPv6 data-plane combinations remain unverified and are
  not officially supported until that run is recorded.
- Octavia IPv6 support follows the same rules: GRE6/NAT6 require IPv6 VIP and
  member addresses; L3DSR/NAT4 require IPv4.
