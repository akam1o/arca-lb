# systemd Quick Start (v1.0.0)

[English](./quickstart-systemd.md) | [日本語](./quickstart-systemd.ja.md)

This quick start verifies the candidate systemd packages and takes a new
Controller v2 + systemd Agent deployment from artifact verification to first
VIP creation, traffic verification and deletion. It uses a dedicated etcd
backend and mTLS certificates. For PostgreSQL/MySQL and certificate lifecycle
details see [Bare Metal and VM Deployments](./bare-metal-vm.md) and
[Agent Enrollment, Certificate Rotation, Revocation and Retirement](./agent-certificates.md).

## Prerequisites

- One Controller host (example `192.168.1.11`) with dedicated etcd reachable
  from it; two LB nodes (example `192.168.1.47`, `192.168.1.48`) with VPP 25.10,
  FRR 10.x, and reachable HTTP backends.
- `openssl`, `cosign`, `gh`, and `arcalbctl` from the Controller package.
- A client that can route the VIP through the LB nodes (BGP/ECMP or a test
  route).

## 1. Verify release artifacts

Set `VERSION` to `v1.0.0`, or to `v1.0.0-rc.1` for a release candidate:

```bash
VERSION=v1.0.0
mkdir -p arcalb-release && cd arcalb-release
gh release download "$VERSION" \
  --pattern "arcalb-${VERSION}-checksums.txt*" \
  --pattern "arcalb-*-${VERSION}-linux-amd64.tar.gz*"
cosign verify-blob \
  --certificate "arcalb-${VERSION}-checksums.txt.pem" \
  --signature "arcalb-${VERSION}-checksums.txt.sig" \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "arcalb-${VERSION}-checksums.txt"
gh release download "$VERSION"
sha256sum -c "arcalb-${VERSION}-checksums.txt"
```

The Controller package contains `arcalb-controller-v2` and `arcalbctl`; the
Agent package contains `arcalb-agent`, systemd units and installers. The binary
bundle `arcalb-${VERSION}-linux-amd64.tar.gz` contains the standalone binaries
including `arcalbctl`.

## 2. Prepare storage and certificates

Start dedicated etcd (example using Docker):

```bash
docker run -d --name arcalb-etcd --restart unless-stopped -p 2379:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb \
  --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
```

Create a CA, Controller server certificate (with host SAN), Operator management
client certificate and one Agent certificate per LB node with
`subjectAltName=URI:spiffe://vm-site/<node>` (same identity used in
`controller.authIdentity`). Keep private keys mode `0600`/`0640` and owned by
`root:arcalb` on the hosts. A complete certificate-generation example is in
[Bare Metal and VM Deployments](./bare-metal-vm.md#certificate-generation).

## 3. Install Controller and Agents

On the Controller host:

```bash
tar -xzf arcalb-controller-${VERSION}-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh --no-start
sudo install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator
# install server.crt/server.key, ca.crt under /etc/arca-lb/controller/
# install operator client.crt/client.key and ca.crt under /etc/arca-lb/operator/
```

Write `/etc/arca-lb/controller.yaml` with `grpc.listenAddress: ":9443"`,
`grpc.certFile/keyFile/clientCAFile`, `grpc.managementIdentities: [operator]`,
`rest.listenAddress: ":9444"`, `rest.allowedIdentities: [operator, rest-client]`,
and the dedicated etcd storage block (`storage.type: etcd`,
`storage.etcd.endpoints: ["http://etcd.example.test:2379"]`). Validate before
starting:

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
sudo systemctl enable --now arcalb-controller
sudo systemctl status arcalb-controller --no-pager
```

On each LB node install the Agent package and `/etc/arca-lb/agent.yaml` with
`agent.source: controller`, `controller.endpoint: controller.example.test:9443`,
certificate paths, `targetRef`, `clusterRef`, `nodeName`, and `dataplane.type:
vpp` / `routing.type: frr`; validate and start:

```bash
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
sudo systemctl enable --now arcalb-agent
```

Agents retry enrollment until the target and LB cluster exist; create them in
step 4, or create them before starting the Agents.

## 4. Create target, cluster and first VirtualIP

```bash
CTL="arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt"
$CTL target upsert --name vm-site --type VM --region lab
$CTL cluster upsert --name vm-edge --target vm-site --nodes lb01,lb02 \
  --allowed-namespaces default --vip-ranges 10.82.0.0/24
$CTL vip upsert --namespace default --name quickstart-vip --cluster vm-edge \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.0.1.11:1,10.0.1.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 \
  --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200
$CTL doctor
$CTL vip list --status
```

Wait until `vip list --status` shows `inSync: true` with both Agents applied
and `doctor` is healthy.

## 5. Verify traffic and delete the VirtualIP

From the client, route `10.82.0.102/32` through the LB nodes and verify HTTP:

```bash
curl -sf --max-time 3 http://10.82.0.102/healthz
curl -sf --max-time 3 http://10.82.0.102/
```

Check VPP/FRR on each LB node:

```bash
sudo vppctl show lb vips verbose | grep 10.82.0.102
sudo vtysh -c "show ip route" | grep 10.82.0.102
```

Delete and verify cleanup:

```bash
$CTL vip delete --namespace default --name quickstart-vip
# verify VPP/FRR no longer contain 10.82.0.102 and traffic fails
$CTL vip list --status
```

For diagnostics use `arcalbctl doctor`, `arcalbctl config validate`, and
`scripts/collect-diagnostics.sh --mode systemd --systemd-host root@controller
--systemd-host ubuntu@lb01 --systemd-host ubuntu@lb02`.
