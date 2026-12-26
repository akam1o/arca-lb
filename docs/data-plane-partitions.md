# Data-Plane Partitions and Path Exclusion (v0.13.0)

[English](./data-plane-partitions.md) | [日本語](./data-plane-partitions.ja.md)

This document records the v0.13.0 investigation of data-plane partitions:
where the failure is visible, the automatic withdrawal and recovery criteria,
manual exclusion, BFD coverage, and lab measurements. See
[High Availability and Recovery Verification](./ha-recovery.md) for the
earlier failure scenarios.

## Where a partition is visible

A single client losing connectivity to one LB node does **not** prove that the
node is failing for everyone. v0.13.0 adds a second vantage point to
`test/e2e/proxmox/failure-tests.sh`: a temporary GRE4 VIP (`10.80.0.105`) is
served by LB1/LB2 with backend `10.80.0.11`, and both the client VM and the
peer/backend02 VM (`192.168.1.45`) reach it through LB1 or LB2. The script
records:

- per-path reachability (`client-via-lb1`, `peer-via-lb1`, and the LB2 paths);
- BGP paths on the client (`show ip bgp <vip>`);
- FRR static route presence on LB1;
- duration of new-connection failures (seconds from failure to recovery or
  manual exclusion).

This distinguishes:

| Observation | Meaning |
| --- | --- |
| Client path via LB1 fails; peer path via LB1 still works; BGP path stays | Client isolation / local link or policy issue; not a node-wide failure |
| Peer (monitoring) path via LB1 fails; client path still works; BGP path stays | Monitoring vantage or path issue; not a node-wide failure |
| Both client and peer paths via LB1 fail; BGP/API still up | Node-wide forwarding failure that BGP/BFD on the underlay may not see |
| Both paths fail and VPP API times out/connection is lost | Node-local VPP failure; Agent can detect and withdraw automatically |
| LB2 path remains and new connections succeed | Surviving path works; only LB1 should be excluded |

## Automatic withdrawal and recovery criteria

### What the Agent withdraws automatically

The Agent withdraws a VIP address route through the existing reconciler when
it cannot verify/apply the local data-plane state (for example VPP API timeout
or lost VPP connection), or when all backends for the VIP are unhealthy. The
withdrawal is bounded by `agent.reconcileInterval` plus
`dataplane.vpp.api_timeout` (defaults 30s + 5s). Recovery requires:

1. VPP API/connection is available again and the desired VIP/backend state is
   verified/applied;
2. at least one backend is healthy (`Serving=True`);
3. the route coordinator re-advertises the address (immediately on successful
   reconcile or on the next safety-net reconcile).

Node-wide VPP failure (process paused/stopped) therefore withdraws only that
node's BGP path automatically; the surviving LB node keeps advertising and
serving new connections.

### What is not withdrawn automatically

A **forwarding-only** failure where the VPP API, FRR/BGP, and local VIP state
remain healthy (for example packet drops on the client-facing path, host
forwarding blackhole, or a broken data-plane path while control plane works)
is not detected by the Agent. In v0.13.0 there is no node-local forwarding
probe or BFD integration; the route stays advertised and traffic to the failed
node can black-hole until an operator or external system acts. This is why
isolated client/monitoring failures must **not** trigger withdrawal: they have
the same external symptom as a forwarding-only failure on one node, and
withdrawing on a single vantage point would remove a healthy node.

## Manual exclusion procedure

When external probes from multiple independent vantage points show that LB1's
forwarding is broken while its BGP/API is up:

1. Confirm LB2 is healthy and advertising the VIP (`show ip bgp <vip>` has the
   LB2 next hop; new connections through LB2 succeed).
2. Exclude LB1 at the BGP level so the Agent's safety-net reconcile does not
   immediately re-advertise the static route. For a node-wide failure, shut
   down LB1's BGP session to the upstream/client (this excludes all VIPs on
   LB1; use a prefix-list/route-map for a single VIP):

   ```bash
   vtysh -c "configure terminal" \
         -c "router bgp 65000" \
         -c "neighbor <upstream> shutdown" \
         -c "end"
   ```

   Withdrawing only the FRR static route (`no ip route <vip>/32 Null0 tag
   10000`) is transient because the Agent re-announces it on the next
   safety-net reconcile while the VIP is still serving; use it only as a
   break-glass action together with stopping the Agent or for immediate
   maintenance.
3. Verify the client BGP path via LB1 disappears while the LB2 path remains
   and new connections succeed through LB2. The local LB1 FRR route may remain
   present; it is simply no longer advertised.
4. Fix the forwarding failure on LB1, then restore BGP (`no neighbor
   <upstream> shutdown`). The BGP path returns without recreating the VIP; if
   you used a static-route withdrawal instead, wait for the Agent safety-net
   reconcile or annotate the VirtualIP to trigger it:

   ```bash
   kubectl annotate virtualip <name> -n <namespace> \
     arca.io/reconcile-at="$(date +%s)" --overwrite
   ```

5. Verify the LB1 BGP path returns and traffic through LB1 works.

For a node-wide VPP failure, do not manually withdraw unless automatic
withdrawal does not occur within the expected reconcile bound; fix VPP and
verify automatic re-advertisement.

## BFD coverage assessment

BFD is not implemented in v0.13.0; it remains a v1.x candidate. If BFD is
deployed on the BGP session between an LB node and its upstream router, it can
detect and quickly withdraw routes for failures of that BGP/underlay path
(router link/node failure, forwarding blackhole on the LB-router path). It does
**not** cover:

- a single client's path to the LB (client isolation or client-side filter);
- a failure on the return path from a backend to clients if the LB-router BGP
  path remains healthy;
- a VPP forwarding failure while the underlay/BGP session and BFD peer remain
  alive (the Agent's VPP API detection covers VPP process/API failure, not
  arbitrary packet drops).

External probes can detect end-to-end path failure, but require at least two
independent vantage points to distinguish client/monitoring isolation from a
node-wide forwarding failure. They must not be wired to withdraw a route on a
single vantage failure alone.

## Lab verification

`test/e2e/proxmox/failure-tests.sh` covers:

- **Test 10 (client/monitoring isolation):** blocks LB1 VPP MAC from the
  client only, then from the peer/monitor only; holds each for 35s (> the 30s
  reconcile interval) and verifies the peer/client path, BGP path via LB1, and
  FRR route remain present; records new-connection failure durations.
- **Test 11 (node-wide forwarding-only failure):** blocks LB1 VPP MAC from
  both vantage points while BGP/API remain up; verifies no automatic
  withdrawal, LB2 new connections succeed, manual BGP neighbor shutdown on
  LB1 excludes only LB1, and LB1 re-advertises after clearing the failure and
  restoring the BGP neighbor.
- **Test 12 (node-wide VPP failure):** pauses VPP on LB1; verifies both paths
  fail, the Agent automatically withdraws only LB1, LB2 serves new connections,
  and LB1 re-advertises after VPP resumes.

Measured results (2 vCPU LB VMs, 2026-12-26):

| Case | Paths / BGP | Route withdrawal | New-connection failure | Recovery |
| --- | --- | --- | --- | --- |
| Test 10: client-only isolation | client-via-LB1 failed; peer-via-LB1 OK; BGP path via LB1 present | none | 39 s (35 s hold + check) | client path restored ≤1 s |
| Test 10: monitoring-only isolation | peer-via-LB1 failed; client-via-LB1 OK; BGP path via LB1 present | none | 38 s (35 s hold + check) | peer path restored ≤1 s |
| Test 11: node-wide forwarding-only failure | both client/peer via LB1 failed; BGP path via LB1 present | none automatic (no BFD/local probe) | 40 s before manual exclusion | manual BGP neighbor shutdown withdrew LB1 path in ~1 s; LB2 new connections OK; after clearing failure + restoring BGP, LB1 BGP path returned in 3 s and traffic recovered |
| Test 12: node-wide VPP failure | both client/peer via LB1 failed | LB1 route withdrawn automatically (15 s detection; 25 s to BGP path withdrawn) | 26 s (new connections via LB2 succeeded) | VPP resume → LB1 route re-advertised in 29 s, total 56 s from failure to LB1 traffic |

Notes:

- The 35 s isolation hold exceeds the default 30 s reconcile interval and
  confirms neither client-only nor monitoring-only failure triggers withdrawal.
- In test 11 only LB1 was excluded (LB2 BGP path and new connections remained
  healthy); the Agent's local static route remained while BGP neighbor shutdown
  excluded LB1.
- In test 12 only LB1 was withdrawn automatically; LB2 kept its BGP path and
  served new connections; LB1 re-advertised after VPP resumed. Detection and
  recovery are bounded by `reconcileInterval` (30 s) + `api_timeout` (5 s).

## Regression guarantees

- A single client or monitoring vantage failure never withdraws a route
  (test 10 holds longer than the reconcile interval and asserts route/BGP
  presence).
- Only the failed LB node's path is withdrawn; the surviving node's BGP path
  and new connections remain healthy.
- Automatic recovery re-advertises the failed node after VPP recovery; manual
  exclusion recovers via the Agent safety-net reconcile after forwarding is
  restored.
