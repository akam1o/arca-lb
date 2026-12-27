# systemd クイックスタート（v1.0.0）

[English](./quickstart-systemd.md) | [日本語](./quickstart-systemd.ja.md)

このクイックスタートは候補版 systemd パッケージを検証し、新規 Controller v2 +
systemd Agent 構成で成果物検証から初回 VIP 作成、通信確認、削除までを案内します。
専用 etcd と mTLS 証明書を使用します。PostgreSQL/MySQL と証明書ライフサイクルの
詳細は [ベアメタル・VM への展開](./bare-metal-vm.ja.md) と
[Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md) を参照してください。

## 前提条件

- 専用 etcd に到達できる Controller ホスト 1 台（例 `192.168.1.11`）、VPP 25.10 /
  FRR 10.x と到達可能な HTTP バックエンドを持つ LB ノード 2 台（例
  `192.168.1.47`、`192.168.1.48`）。
- `openssl`、`cosign`、`gh`、および Controller パッケージの `arcalbctl`。
- VIP を LB ノード経由でルーティングできるクライアント（BGP/ECMP または検証用経路）。

## 1. リリース成果物の検証

`VERSION` は正式版なら `v1.0.0`、リリース候補なら `v1.0.0-rc.1` を設定します。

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

Controller パッケージは `arcalb-controller-v2` と `arcalbctl`、Agent パッケージは
`arcalb-agent`、systemd unit、インストーラーを含みます。バイナリバンドル
`arcalb-${VERSION}-linux-amd64.tar.gz` は `arcalbctl` を含む単体バイナリを同梱します。

## 2. ストレージと証明書の準備

専用 etcd を起動します（Docker の例）。

```bash
docker run -d --name arcalb-etcd --restart unless-stopped -p 2379:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb \
  --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
```

CA、Controller サーバー証明書（ホスト SAN 付き）、Operator 管理クライアント証明書、
LB ノードごとの `subjectAltName=URI:spiffe://vm-site/<node>` を持つ Agent 証明書を
作成します（identity は `controller.authIdentity` と同じ）。秘密鍵は `0600`/`0640`
でホストの `root:arcalb` に配置します。証明書生成の完全な例は
[ベアメタル・VM への展開](./bare-metal-vm.ja.md#証明書生成) を参照してください。

## 3. Controller と Agent のインストール

Controller ホストで:

```bash
tar -xzf arcalb-controller-${VERSION}-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh --no-start
sudo install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator
# server.crt/server.key、ca.crt を /etc/arca-lb/controller/ に配置
# operator client.crt/client.key、ca.crt を /etc/arca-lb/operator/ に配置
```

`/etc/arca-lb/controller.yaml` に `grpc.listenAddress: ":9443"`、
`grpc.certFile/keyFile/clientCAFile`、`grpc.managementIdentities: [operator]`、
`rest.listenAddress: ":9444"`、`rest.allowedIdentities: [operator, rest-client]`、
専用 etcd の storage 設定（`storage.type: etcd`、
`storage.etcd.endpoints: ["http://etcd.example.test:2379"]`）を記載し、起動前に検証します。

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
sudo systemctl enable --now arcalb-controller
sudo systemctl status arcalb-controller --no-pager
```

各 LB ノードに Agent パッケージと `/etc/arca-lb/agent.yaml`（`agent.source:
controller`、`controller.endpoint`、証明書パス、`targetRef`、`clusterRef`、
`nodeName`、`dataplane.type: vpp`、`routing.type: frr`）を配置し、検証・起動します。

```bash
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
sudo systemctl enable --now arcalb-agent
```

Agent は target と LBCluster が作成されるまで登録を再試行します。手順 4 で作成するか、
Agent 起動前に作成してください。

## 4. Target・Cluster・初回 VirtualIP の作成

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

`vip list --status` が両 Agent の適用済み revision で `inSync: true` となり、
`doctor` が healthy になるまで待ちます。

## 5. 通信確認と VirtualIP 削除

クライアントから `10.82.0.102/32` を LB ノード経由でルーティングし HTTP を確認します。

```bash
curl -sf --max-time 3 http://10.82.0.102/healthz
curl -sf --max-time 3 http://10.82.0.102/
```

各 LB ノードで VPP/FRR を確認します。

```bash
sudo vppctl show lb vips verbose | grep 10.82.0.102
sudo vtysh -c "show ip route" | grep 10.82.0.102
```

削除とクリーンアップ確認:

```bash
$CTL vip delete --namespace default --name quickstart-vip
# VPP/FRR から 10.82.0.102 が消え、通信できないことを確認
$CTL vip list --status
```

診断には `arcalbctl doctor`、`arcalbctl config validate`、
`scripts/collect-diagnostics.sh --mode systemd --systemd-host root@controller
--systemd-host ubuntu@lb01 --systemd-host ubuntu@lb02` を使用します。
