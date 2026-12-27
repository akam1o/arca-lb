# ベアメタル・VM への展開（v0.20.0）

[English](./bare-metal-vm.md) | [日本語](./bare-metal-vm.ja.md)

v0.20.0 では、Controller（`arcalb-controller-v2`）とステートレスな
Controller ストリーム Agent を、Kubernetes なしで Linux ホストや VM 上の
systemd で運用できます。`BareMetal` / `VM` の `DeploymentTarget` でも、
Kubernetes と同じ `LBCluster` 配置ポリシーと `VirtualIP` 定義を使用します。
namespace、VIP の CIDR 範囲、ノード所属、クラスタ間のアドレス重複は
Controller が検証します。

## コンポーネントとパッケージ

| アーカイブ | 内容 |
| --- | --- |
| `arcalb-controller-<version>-linux-amd64.tar.gz` | `arcalb-controller-v2`、`arcalbctl`、`arcalb-controller.service`、`controller.yaml.example`、`install.sh` |
| `arcalb-agent-<version>-linux-amd64.tar.gz` | `arcalb-agent`、`arcalb-agent.service`、`agent.yaml.example`、`install.sh` |

ローカルでパッケージをビルドします。

```bash
make packages VERSION=v0.20.0
# dist/packages/arcalb-controller-v0.20.0-linux-amd64.tar.gz (+ .sha256)
# dist/packages/arcalb-agent-v0.20.0-linux-amd64.tar.gz (+ .sha256)
```

リリースワークフローは両パッケージと SHA-256 ファイルを GitHub Release に
添付します。各パッケージは自己完結しており、`/usr/local`、
`/etc/arca-lb`、`/etc/systemd/system`、`/usr/local/share/doc/arca-lb` に
導入されます。

インストーラは冪等な更新に対応します。バイナリと unit を置き換え、
非特権の `arcalb` システムユーザーを作成し、既存の
`/etc/arca-lb/{controller,agent}.yaml` は保持し、導入バージョンを
`/usr/local/lib/arca-lb/{controller,agent}.version` に記録します。
初回起動前に設定を編集したい場合は `--no-start` を指定します。

## 前提条件

### OS とアカウント

- systemd を備えた Linux amd64。インストーラは root（`sudo`）で実行します。
- Controller と Agent は `arcalb` システムユーザーで動作します。
  Controller ソースでは Kubernetes の kubeconfig、API 認証情報、CRD、
  Operator、ローカル bbolt データベースを使用しません。
- Controller は外部ストレージへのアウトバウンド接続と、mTLS gRPC ポート
  （既定 `:9443`）へのインバウンド接続を必要とします。Agent は Controller
  エンドポイントへのアウトバウンド接続と、ローカルの VPP/FRR ソケットへの
  アクセスを必要とします。

### 外部ストレージ

Controller は専用の外部ストレージを必要とし、Kubernetes の etcd は使用しません。

- **etcd**（HA 向け推奨）: arca-lb 専用の etcd クラスタ。可能なら TLS を
  有効にします。`storage.type: etcd`、`storage.etcd.endpoints`、キープレフィックス
  （既定 `/arca-lb/controller/v1`）、TLS 証明書パスを設定します。ラボでは
  単一ノードでも動きますが、本番では 3 メンバー以上を推奨します。
- **MySQL 8.x** または **PostgreSQL 13+**: `storage.type` を `mysql` /
  `postgres` にし、host/port/user/database と `passwordFile` または保護された
  パスワードを設定します。TLS（`tlsMode` / `sslMode`）を推奨します。
  Controller は起動時に冪等なスキーママイグレーションを実行します。

Active-Active の Controller は 1 つのストレージを共有します。設定リビジョン、
変更履歴、Agent セッション、レポートがストレージに保存されるため、どの
Controller レプリカでも任意の Agent を処理できます。詳細は
[Controller 高可用性と差分同期](./controller-availability.ja.md) を参照してください。

### 証明書と mTLS 認証

すべての gRPC クライアントは相互 TLS で認証されます。Controller には次が必要です。

- `grpc.certFile` / `grpc.keyFile`: Agent と `arcalbctl` が
  `controller.endpoint` に指定するホスト名または IP に一致する SAN を持つ
  サーバー証明書。
- `grpc.clientCAFile`: 管理クライアントと Agent クライアント証明書を検証する
  CA バンドル。
- `grpc.managementIdentities`: `ManagementService` を呼べる証明書識別子
  （URI SAN 優先、次に DNS SAN、CN）。`arcalbctl` のクライアント識別子
  （例: `operator`）を登録します。

各 Agent には同じクライアント CA で署名されたクライアント証明書が必要です。
ノードごとに一意な識別子を使用します（例: URI SAN
`spiffe://bare-metal-site/lb01`、または一意な DNS SAN/CN）。識別子は
不変の Agent UUID と配置に結び付けられます。

- 1 つの証明書識別子が持てる登録は 1 つ（target・cluster・node）だけです。
  別の UUID や別のクラスタ/ノードを指定すると拒否されます。
- ノードは他のノードのストリームを開けず、他の UUID の状態を報告できず、
  `ManagementService` も呼べません。
- ストリームには所属クラスタのスナップショットと差分だけが届きます。
  他クラスタだけを変更したコミットは、Agent の既知リビジョンだけを進め、
  クラスタをまたぐメッセージは送信しません。

証明書は `/etc/arca-lb/controller/` または `/etc/arca-lb/agent/` に置き、
所有者を `root:arcalb`、証明書は `0640`、秘密鍵は `arcalb` サービスユーザーが
読める `0600`/`0640` にします。配置例:

```text
/etc/arca-lb/controller/ca.crt
/etc/arca-lb/controller/server.crt
/etc/arca-lb/controller/server.key
/etc/arca-lb/controller/etcd-client.crt   # etcd TLS 有効時のみ
/etc/arca-lb/controller/etcd-client.key
/etc/arca-lb/controller/etcd-ca.crt
/etc/arca-lb/operator/client.crt          # arcalbctl 用の管理クライアント
/etc/arca-lb/operator/client.key
/etc/arca-lb/agent/ca.crt                 # grpc.clientCAFile と同じ CA
/etc/arca-lb/agent/client.crt             # ノードごとに一意な識別子
/etc/arca-lb/agent/client.key
```

`arcalbctl` のクライアント証明書は `grpc.managementIdentities` に載った
識別子を提示する必要があります。

### VPP

- 各 LB ノードに VPP 25.10（`go.fd.io/govpp v0.13.0` の binapi に一致）を
  インストールします。`vpp.service` は Agent より先に起動する必要があります。
- Kubernetes Agent と同様に VPP のホストインターフェース、IP アドレス、
  `lb conf ip4-src-address` を設定します。例えばデータ用インターフェースが
  `ens19`、VPP アドレスが `10.80.0.21` の場合:

```bash
vppctl create host-interface name ens19
vppctl set interface ip address host-ens19 10.80.0.21/24
vppctl set interface state host-ens19 up
vppctl lb conf ip4-src-address 10.80.0.21
```

Proxmox ラボのように、oneshot サービスとタイマーで VPP 再起動後にも
再適用できます。Agent は `/run/vpp/api.sock` と、VPP トラフィックメトリクス用の
`/run/vpp/cli.sock` を使用します。

### FRR とルーティング

- FRR 10.x を `zebra`、`bgpd`、`mgmtd` 有効でインストールし、ルート
  リフレクター/ピアへの BGP セッションと `redistribute static` を設定して
  Agent が広報する VIP 経路を伝播させます。`vtysh` は `/usr/bin/vtysh`
  にあるか `routing.vtyshPath` を設定します。
- Agent は VIP 経路を FRR 経由で追加し、VIP 削除や全 Backend 障害時に撤回します。
  FRR の vty ソケットは `/run/frr/` 配下（通常 `frr:frrvty`、`0660`）を想定します。
- GRE4/NAT/L3DSR の Backend 前提は Kubernetes と同じです。
  [Backend サーバー設定](./backend-setup.ja.md) を参照してください。GRE4 では
  `ip_gre` をロードし、全 LB ノードへの GRE トンネルを Backend に設定します。

### ソケット権限と起動順

systemd の Agent unit は `arcalb` ユーザーで動作し、`CAP_DAC_OVERRIDE` と
`CAP_NET_RAW` だけを付与します（`NoNewPrivileges=true`、システムファイルは
読み取り専用）。`CAP_DAC_OVERRIDE` により root/vpp/frr 所有の VPP・FRR
ソケットを root にならずに開けます。`CAP_NET_RAW` は ICMP ping ヘルスチェック用
です。unit は `network-online.target`、`vpp.service`、`frr.service` の後に
起動し、書き込み先は `/run/vpp`、`/run/frr`、`/var/lib/arca-lb` に限定します。

起動順:

1. 外部ストレージ（etcd/MySQL/PostgreSQL）が利用可能になる。
2. Controller が起動し、ストレージマイグレーションを適用して `:9443` で待ち受ける。
3. 各 LB ノードで VPP と FRR が起動し、ソケットを作成する。
4. Agent が起動し、mTLS で登録して全量スナップショットを受信し、VIP を VPP に
   適用し、ヘルスチェック成功後に FRR 経由で経路を広報する。

Agent 起動時に Controller が不通でも、Agent は既存の VPP/FRR 状態を変更せず、
ジッター付き指数バックオフで再試行します。ノード再起動で VPP/FRR 状態を
失った場合、Agent は次の全量スナップショットとヘルスチェック結果を待ってから
経路を広報します。

## Controller の導入

```bash
tar -xzf arcalb-controller-v0.20.0-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh --no-start
sudoedit /etc/arca-lb/controller.yaml
sudo systemctl enable --now arcalb-controller
```

パッケージは例の `/etc/arca-lb/controller.yaml` を導入します。外部ストレージと
証明書に合わせて編集します。etcd の最小設定例:

```yaml
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator
storage:
  type: etcd
  etcd:
    endpoints:
      - https://etcd1.example.test:2379
      - https://etcd2.example.test:2379
      - https://etcd3.example.test:2379
    keyPrefix: /arca-lb/controller/v1
    tls: true
    certFile: /etc/arca-lb/controller/etcd-client.crt
    keyFile: /etc/arca-lb/controller/etcd-client.key
    caFile: /etc/arca-lb/controller/etcd-ca.crt
    dialTimeout: 5s
    requestTimeout: 5s
log:
  level: info
  format: json
```

MySQL/PostgreSQL では `storage.type` を選択し、`deploy/config/controller-v2.yaml`
の例に従って `host`、`port`、`user`、`passwordFile`、`database`、TLS モード、
接続プール/watch 設定を指定します。

サービスとログを確認します。

```bash
systemctl status arcalb-controller
journalctl -u arcalb-controller -n 50
ss -ltnp | grep 9443
```

## Agent の導入

各ベアメタル/VM LB ノードで:

```bash
tar -xzf arcalb-agent-v0.20.0-linux-amd64.tar.gz -C /tmp/arcalb-agent
sudo /tmp/arcalb-agent/install.sh --no-start
sudoedit /etc/arca-lb/agent.yaml
sudo systemctl enable --now arcalb-agent
```

最低限次のように設定します。

```yaml
agent:
  id: lb01
  source: controller
controller:
  endpoint: controller.example.test:9443
  certFile: /etc/arca-lb/agent/client.crt
  keyFile: /etc/arca-lb/agent/client.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: baremetal-site
  clusterRef: default
  nodeName: lb01
  version: "0.20.0"
dataplane:
  type: vpp
  vpp:
    socket_path: /run/vpp/api.sock
    encap_type: L3DSR
    dscp: 10
    service_type: CLUSTERIP
routing:
  enabled: true
  type: frr
  vtyshPath: /usr/bin/vtysh
```

`controller.targetRef`、`controller.clusterRef`、`controller.nodeName` は
設定済みの `DeploymentTarget`、`LBCluster`、メンバーノードに一致する必要が
あります。パッケージは例の `controller.version` をパッケージバージョンに
置き換えます。`source: controller` モードの Agent は Kubernetes 認証情報や
ローカルデータベースを開きません。

## arcalbctl による target・cluster・VirtualIP の管理

`arcalbctl` は mTLS と `ManagementService` API を使用します。グローバル
フラグはサブコマンドより前に指定します。

```bash
export CTL='arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt'
```

ベアメタルと VM の target、および target ごとのクラスタを登録します。

```bash
$CTL target upsert --name baremetal-site --type BareMetal --region lab
$CTL target upsert --name vm-site --type VM --region lab

$CTL cluster upsert --name bm-default --target baremetal-site \
  --nodes lb01,lb02 --allowed-namespaces default --vip-ranges 10.90.0.0/24
$CTL cluster upsert --name vm-edge --target vm-site \
  --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24
```

GRE4 VirtualIP の作成・確認・更新・削除:

```bash
$CTL vip upsert --namespace default --name web --cluster vm-edge \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 5 \
  --hc-timeout 3 --hc-rise 2 --hc-fall 2

$CTL vip list --cluster vm-edge
$CTL snapshot get --cluster vm-edge

$CTL vip upsert --namespace default --name web --cluster vm-edge \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1

$CTL vip delete --namespace default --name web
$CTL cluster delete --name vm-edge   # VIP が参照中は拒否される
```

登録と最新の適用/ハートビートレポートを確認します。

```bash
$CTL agent list
$CTL report get --uuid <agent-uuid>
```

Kubernetes と同じ配置制約が適用されます。VIP の namespace は
`allowedNamespaces` に含まれ、アドレスは `vipRanges` に含まれ、ノードは最大
1 つの LBCluster に所属し、2 つのクラスタが同じ VIP アドレスを所有できません。
不正なリクエストは `InvalidArgument`、VIP 参照中のクラスタ削除は
`FailedPrecondition` を返します。

## 再起動、障害、更新、切り戻し

- **OS 再起動:** systemd が外部ストレージ、Controller、VPP/FRR、Agent の順に
  起動します。Agent はローカル設定 DB を持たないため、起動時に全量スナップショットを
  取得して VPP/FRR を再設定します。ヘルスチェック付き VIP は正常 Backend が
  揃うまで経路広報を待ちます。
- **Controller 障害:** 稼働中の Agent は VPP/FRR 状態を保持し、ローカルの
  ヘルスチェックと転送を継続します。再接続時は現在リビジョンへ照合します
  （履歴が一致すれば差分、それ以外は全量スナップショット）。
- **更新:** 新しいパッケージを展開して `sudo ./install.sh`（または
  `--no-start` 後に `systemctl restart`）を実行します。既存設定と証明書は
  保持され、新しいバイナリとバージョンでサービスが再起動します。
  Active-Active Controller は 1 レプリカずつ更新できます。
- **切り戻し:** 以前のパッケージアーカイブを展開し、その `install.sh` を
  実行します。対応する v0.22/v0.23 スキュー期間内では設定形式とストレージ
  スキーマの互換性が保たれます。サービスを再起動し、
  `controller.version`/`agent.version` と Agent レポートのリビジョンを確認
  します。Agent はステートレスなのでローカルデータ移行は不要で、再接続して
  Controller の設定へ収束します。[互換性、バージョンスキュー、アップグレード方針](./compatibility.ja.md)
  を参照してください。
- **証明書更新とノード廃止:** 同じ識別子の新しい証明書に置き換えて Agent を
  再起動すると、Controller は UUID を維持し旧フィンガープリントを失効させ
  ます。恒久廃止は `arcalbctl agent revoke --uuid <uuid> --reason retired` で
  行います。[Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md)
  を参照してください。
- **リストアと照合:** 外部ストレージをネイティブツールでバックアップし、別
  環境へリストアした後、配布再開前に `arcalbctl restore reconcile` を実行
  します。リストア済みリビジョンより進んだ稼働中 Agent には古いスナップ
  ショットを送らず、照合が強制全量スナップショット付きでリビジョンを進める
  まで待機させます。[バックアップ、リストア、照合](./backup-restore.ja.md) を
  参照してください。
- **テナント target 認可:** `authorization.targetPolicies` で管理/REST 識別子を
  LBCluster の namespace/VIP 範囲に加えて展開先 target 単位で制限できます。

導入バージョンの確認:

```bash
cat /usr/local/lib/arca-lb/controller.version
cat /usr/local/lib/arca-lb/agent.version
systemctl show arcalb-controller -p ActiveState -p ExecMainStartTimestamp
```

## 検証

自動テストでは次を確認します。

- Kubernetes なしでの `BareMetal` / `VM` target 登録、配置検証、管理 RPC による
  VirtualIP の作成・更新・削除、Agent のスナップショット/差分と ACK/レポート更新。
- ノード単位の mTLS 識別子バインド、重複登録と明示 UUID による他クラスタ登録の
  拒否、他クラスタのストリーム/レポート参照と状態書き込みの拒否、他クラスタへ
  メッセージを送らないクラスタ単位の差分。
- `arcalbctl` の引数解析（IPv6 Backend を含む）、パッケージ組み立て、シェル構文。
- 管理/REST 識別子の target 単位認可、Agent 証明書の更新・失効・ノード廃止、
  古いスナップショット防止付きリストア照合（`v023_test.go` と Proxmox v0.23
  テスト）。

Proxmox ラボの完了確認では、Kubernetes 外の 2 VM（`arcalb-lb03`/`arcalb-lb04`、
k3s agent 停止）で実 VPP 25.10、FRR 10.7、GRE4 Backend、クライアント通信を
使用し、物理 Proxmox ホスト（`pve01`）でベアメタルのパッケージ/systemd/
コントロールプレーン経路を確認します。結果と実行コマンドは
[E2E 検証環境](./e2e-lab.ja.md) に記録します。

## 制限事項

- パッケージは Linux amd64 向けです。VPP と FRR はホスト前提として別途
  インストール・設定します。
- 物理ベアメタルのラボホストは共有の Proxmox VE ホストのため、共有ラボでは
  ホスト自体の OS 再起動は実施しません。OS 再起動からの復旧は専用 VM の LB
  ノードで確認します。systemd unit とステートレス Agent の起動経路は両方で
  共通です。
- 対応する v0.22/v0.23 スキュー内のパッケージ更新を検証します。DaemonSet と
  systemd が混在する段階的更新と切り戻しは `staged-upgrade-tests.sh` と
  [互換性、バージョンスキュー、アップグレード方針](./compatibility.ja.md) で
  扱います。
- 物理ベアメタルホストは共有ラボホストのため、OS 再起動からの完全復旧は
  引き続き専用 VM ノードで検証します。
