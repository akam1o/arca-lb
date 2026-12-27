# E2E 検証環境

[English](./e2e-lab.md) | 日本語

このドキュメントでは、現行 v2 Operator + Agent 経路の E2E 検証環境を説明します。

1. **kind E2E**（CI 向け）: Agent を noop データプレーンで動かし、Kubernetes
   の制御ループを検証します。VPP/FRR なしで VirtualIP の作成・更新・削除の
   回帰を CI で検出します。
2. **Proxmox ラボ**（実データプレーン）: Kubernetes + VPP + FRR + GRE4
   バックエンド + クライアント VM を使い、VPP LB の programming、FRR/BGP
   経路広報、実トラフィック転送、2 台の LB ノードでの ECMP を検証します。

## 1. kind E2E（CI）

`test/e2e/kind-e2e.sh` は kind クラスタを作成し、Operator/Agent イメージを
ビルド・ロードして noop データプレーンでデプロイし、次を検証します。

- VirtualIP 作成と `Ready` / `DataPlaneReady` / `Serving` /
  `RouteAdvertised` コンディション（2/2 backend healthy）
- backend 更新（2 → 1）と `observedGeneration` の更新
- VirtualIP 削除と API サーバーからの削除確認

必要なもの: Docker、kind、kubectl。

```bash
# ローカル実行（デフォルトは linux/amd64。Apple Silicon のローカル kind では
# IMAGE_PLATFORM=linux/arm64 を指定）
./test/e2e/kind-e2e.sh

# クラスタを残して調査する場合
KEEP_CLUSTER=1 ./test/e2e/kind-e2e.sh
```

同じスクリプトを CI の `e2e-kind` ジョブで実行します。

## 2. Proxmox ラボ

ラボは Proxmox VE ホスト `192.168.1.11`（`pve01`）上にあります。スクリプトは
[`test/e2e/proxmox/`](../test/e2e/proxmox/) にあります。

### 構成

| VMID | 名前 | 管理 IP | データプレーン IP | 役割 |
| ---: | --- | --- | --- | --- |
| 130 | `arcalb-cp` | `192.168.1.41` | — | k3s server（taint 済み control plane） |
| 131 | `arcalb-lb01` | `192.168.1.42` | VPP `10.80.0.21`、Linux health `10.80.0.31` | k3s agent、VPP 25.10、FRR 10.7 |
| 132 | `arcalb-lb02` | `192.168.1.43` | VPP `10.80.0.22`、Linux health `10.80.0.32` | k3s agent、VPP 25.10、FRR 10.7 |
| 133 | `arcalb-backend01` | `192.168.1.44` | `10.80.0.11` | HTTP backend、`lo` に VIP、LB への GRE トンネル |
| 134 | `arcalb-backend02` | `192.168.1.45` | `10.80.0.12` | HTTP backend、`lo` に VIP、LB への GRE トンネル |
| 135 | `arcalb-client` | `192.168.1.46` | `10.80.0.10` | curl クライアント、FRR BGP peer、ECMP 経路 |
| 136 | `arcalb-lb03`（任意） | `192.168.1.47` | VPP `10.80.0.23`、Linux health `10.80.0.33` | v0.15 マルチクラスタノード（`ENABLE_MULTI_CLUSTER=1`） |
| 137 | `arcalb-lb04`（任意） | `192.168.1.48` | VPP `10.80.0.24`、Linux health `10.80.0.34` | v0.15 マルチクラスタノード（`ENABLE_MULTI_CLUSTER=1`） |

全 VM はストレージ `zfs01` 上の Ubuntu 24.04 cloud-init テンプレート（VMID
`9004`）からクローンします。データプレーン NIC（`ens19`）は隔離ブリッジ
`vmbr120` に接続し、管理/Kubernetes 通信は `vmbr0` を使います。

LB ノードの Linux `ens19` アドレス（`.31`/`.32`）は VPP host-interface の
アドレス（`.21`/`.22`）と意図的に分けています。ヘルスチェックと管理通信は
Linux アドレスを使い、VIP へのクライアント通信は VPP host-interface に
ルーティングします。これにより Linux と VPP の ARP 重複を避けます。

### 前提

- `192.168.1.11`（Proxmox VE ホスト）への root SSH アクセス。テンプレート
  `9004` が `zfs01` にあり、SSH 公開鍵 `/root/akamio.pub` が存在すること。
- ワークステーションから `ubuntu` ユーザーで `192.168.1.41`–`192.168.1.46`
  へ SSH できること。
- ワークステーションに `docker` と `kubectl` があること。
- VM から k3s、VPP（fd.io packagecloud）、FRR（deb.frrouting.org）を取得できる
  インターネット接続があること。

### VM 作成

Proxmox ホスト上で実行します。

```bash
ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/create-lab.sh
```

v0.15.0 の 2 クラスタ（各 2 ノード）検証用ラボは、作成とプロビジョニング時に
`ENABLE_MULTI_CLUSTER=1` を指定します：

```bash
ENABLE_MULTI_CLUSTER=1 ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/create-lab.sh
ENABLE_MULTI_CLUSTER=1 ./test/e2e/proxmox/provision.sh
```

これにより `lb03`/`lb04`、`10.82.0.0/24` 向け backend の GRE トンネルとループバック、
client の BGP ピア `192.168.1.47`/`.48` が追加されます。

`create-lab.sh` は冪等です。必要なら `vmbr120` を作成し、存在しない VMID
130–135 のみクローンします。

### Kubernetes・VPP・FRR・バックエンドの構築

ワークステーションから実行します。

```bash
./test/e2e/proxmox/provision.sh
```

このスクリプトは次を行います。

1. `arcalb-cp` に k3s server を導入し、`arcalb-lb01`/`arcalb-lb02` を参加させます。
2. VPP `25.10-release`（`go.fd.io/govpp v0.13.0` の binapi と一致）を導入して
   パッケージを固定し、FRR 10.7（Agent イメージ内の FRR ツールと互換な
   `mgmtd` 付き）を導入します。VPP host-interface、`lb conf ip4-src-address`、
   FRR BGP セッションを設定します。
3. クライアントに FRR BGP peer と `10.80.0.100/32`・`10.80.0.102/32` の ECMP
   経路を設定します。
4. バックエンドに loopback VIP（`10.80.0.100`、`10.80.0.102`）、両 LB ノードへの
   GRE トンネル、ポート 80 の HTTP サーバー（`/healthz` は `ok`、`/` は
   バックエンドのホスト名を返す）を設定します。
5. `arcalb-operator`/`arcalb-agent` イメージを Linux control-plane VM 上で
   ネイティブにビルドし（必要なら Docker を導入。macOS での遅いクロスビルドを
   回避）、両 LB ノードへロードします（既存イメージは `BUILD_IMAGES=0`）。
   CRD、RBAC、Operator、Agent DaemonSet をデプロイしてロールアウトを待ちます。

### ライフサイクル・通信スモークテスト

control plane から kubeconfig を取得します。

```bash
ssh ubuntu@192.168.1.41 'sudo cat /etc/rancher/k3s/k3s.yaml' \
  | sed 's|https://127.0.0.1:6443|https://192.168.1.41:6443|' \
  > /tmp/arcalb-kubeconfig
export KUBECONFIG=/tmp/arcalb-kubeconfig

./test/e2e/proxmox/smoke-test.sh
```

`smoke-test.sh` は GRE4 VIP `10.80.0.102` について次を検証します。

- VirtualIP の Status コンディションと backend 数
- 両 LB ノードの VPP 上の active VIP と backend 数
- クライアント上の FRR static route と BGP 広報
- クライアントからの GRE4 通信と両 LB ノードへの ECMP 分散
- backend 更新（`10.80.0.12` の削除・復元）と VPP の active backend 数
- 削除後の Kubernetes オブジェクト、active VPP VIP、FRR 経路、BGP 経路、
  通信の消滅

### 高可用性・障害テストの実行

```bash
./test/e2e/proxmox/failure-tests.sh
```

`failure-tests.sh` は v0.9.0〜v0.13.0 のシナリオ（同一設定再適用と backend 追加/削除で
VIP と既存 keep-alive 接続を維持、VIP 属性変更の drain/再作成、Agent Pod 強制終了、
VPP 再起動後の自動再接続/再同期、FRR 再起動後の経路再広報、全 backend 障害時の
BGP 撤回/復旧、LB ノード障害と ECMP フェイルオーバー、ヘルスチェック flapping 時の
経路遷移計測、第 2 観測点を使ったクライアント/監視分断とノード全体のデータプレーン分断、
ノード単位の Kubernetes API 切断）を自動化します。
実測値・制約は [高可用性と障害復旧の検証](./ha-recovery.ja.md) と
[データプレーン分断と経路除外](./data-plane-partitions.ja.md) に記載しています。

ローカル DB 破損、Agent store ファイルシステムのディスク枯渇、Operator 停止、
Kubernetes API サーバ停止は次で実行します。

```bash
./test/e2e/proxmox/chaos-tests.sh
```

v0.10.0 の可観測性検証（Agent メトリクス、VIP 別トラフィック/フロー、VPP
インターフェースドロップ、ConfigInSync、Condition Event、診断バンドル）は
次で実行します。

```bash
./test/e2e/proxmox/observability-tests.sh
```

v0.11.0 の性能・スケーラビリティ検証（一括 VIP 収束、Agent リソース使用量、
Kubernetes API リクエストレート、通信スループット/レイテンシ、パケットサイズ、
CPU コア比較、長時間連続稼働）は次で実行します。

```bash
RUN_BULK=0 RUN_TRAFFIC=1 ./test/e2e/proxmox/performance-tests.sh
RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=200 BULK_CYCLES=3 ./test/e2e/proxmox/performance-tests.sh
./test/e2e/proxmox/restart-recovery-tests.sh
./test/e2e/proxmox/set-lb-cores.sh 1
DURATION_SECONDS=600 ./test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh
```

手順・実測値・ボトルネック・検証済み範囲は
[性能とスケーラビリティの検証](./performance.ja.md) を参照してください。

v0.15.0 のマルチ LB クラスタ配置・分離・障害復旧検証（`ENABLE_MULTI_CLUSTER=1` が必要）は
次で実行します。

```bash
./test/e2e/proxmox/multi-cluster-tests.sh
```

`default`（lb01/lb02）と `internal`（lb03/lb04）の `LBCluster` を作成し、VIP の同時作成・
更新・削除、非所属ノードの VPP/BGP 状態 0 件、配置拒否、`clusterRef` 不変、移行時の撤回/
クリーンアップ、使用中クラスタ削除保護、internal 全停止・復旧中の default 通信/status
維持を確認します。詳細は [複数 LB クラスタの一元管理](./multi-cluster.ja.md) を参照してください。

v0.20.0 の Kubernetes なしベアメタル/VM 展開検証（`ENABLE_MULTI_CLUSTER=1` が必要。
VPP の sysctl が 1024 × 2 MiB HugePages を確保するため lb03/lb04 は 4 GiB RAM。
`create-lab.sh` も 4 GiB で作成するよう更新済み）:

```bash
VERSION=v0.20.0-rc1 make packages
VERSION=v0.20.0 make packages
OLD_VERSION=v0.20.0-rc1 NEW_VERSION=v0.20.0 \
  ./test/e2e/proxmox/baremetal-vm-tests.sh
```

スクリプトは `arcalb-cp` の Docker で外部 etcd（Kubernetes 外）を起動し、物理
`pve01` ホストに Controller とベアメタル Agent パッケージを導入、`lb03`/`lb04`
の `k3s-agent` を停止して systemd の VPP/FRR Agent パッケージを実行します。
`arcalbctl` で `BareMetal`/`VM` の target・cluster・VIP を管理し、ノード認可
（Agent 証明書の `ManagementService` 呼び出しが `PermissionDenied`、他クラスタの
VPP に VIP が現れないこと）、両 Backend への GRE4 通信、両 VM の OS 再起動、
Agent/Controller パッケージの更新・切り戻しを確認します。終了時はテストサービスを
停止し `k3s-agent` を復元します（`KEEP_LAB=1` で保持）。詳細は
[ベアメタル・VM への展開](./bare-metal-vm.ja.md) を参照してください。

v0.21.0 の独立した 2 Kubernetes クラスタ横断管理（`ENABLE_MULTI_CLUSTER=1`、
`VERSION=v0.21.0` のパッケージ、ワークステーションの Helm/kubectl、`arcalb-cp`
の Docker が必要）:

```bash
VERSION=v0.21.0 make packages
HELM_BIN=/path/to/helm ./test/e2e/proxmox/multi-k8s-tests.sh
```

スクリプトは `arcalb-cp` で Agent イメージをビルドし、`lb03`/`lb04` に独立した
k3s クラスタ（Kubernetes ノード名 `arcalb-lb01`/`arcalb-lb02`）を作成、`pve01`
の中央 Controller パッケージと `arcalb-cp` の外部 etcd を起動し、両クラスタに
Agent のみを Helm で導入します。1 target 上の複数 LBCluster、別 target の同名
ノード再利用、管理回線遮断中の Status 鮮度、クラスタ B 遮断中のクラスタ A 更新、
再接続後の削除反映を検証します。終了時はクラスタ A の CRD ソース構成を復元し
`lb03`/`lb04` を再参加させます（`KEEP_LAB=1` で保持）。詳細は
[複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。

v0.22.0 の Kubernetes なしの OpenStack Octavia / 認証付き REST API 受け入れ
試験（`ENABLE_MULTI_CLUSTER=1` ラボ、`VERSION=v0.22.0-rc1` のパッケージ、
`arcalb-cp` の Docker、ローカルの `octavia-driver/.venv` が必要）:

```bash
VERSION=v0.22.0-rc1 make packages
./test/e2e/proxmox/rest-octavia-tests.sh
```

スクリプトは `pve01` で gRPC `:9443` と REST `:9444` を mTLS で提供する
Controller パッケージ、`arcalb-cp` の外部 etcd、Kubernetes 外の `lb03`/`lb04`
で VPP/FRR Agent を起動します。REST の CRUD、許可識別子、所有元分離、作成/
削除の冪等再試行、古いリビジョン競合、配置拒否、Agent 状態照会を確認します。
続いて実際の Octavia プロバイダードライバーを `connection_mode = controller`
で Controller REST API に対して実行し（SSH トンネル経由）、両バックエンドへの
GRE4 通信、リスナー作成再試行で重複しないこと、REST/gRPC 管理からの別所有元
削除拒否、メンバー weight・メンバー構成・ヘルスモニター更新、VIP 削除後の
VPP/FRR/BGP クリーンアップを検証します。終了時は `KEEP_LAB=1` でない限り
`lb03`/`lb04` の `k3s-agent` を復元します。詳細は
[認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md) を
参照してください。

v0.23.0 のセキュリティ、バックアップ/リストア、アップグレード受け入れ試験
（`ENABLE_MULTI_CLUSTER=1` ラボ、`VERSION=v0.23.0-rc1` パッケージ、段階更新用に
ダウンロードした v0.22.0 パッケージ、`arcalb-cp` の Docker、ワークステーション
の Helm/kubectl、`arcalb-cp` の `mysql:8.0.32`/`postgres:16-alpine`/etcd イメージ
が必要）:

```bash
VERSION=v0.23.0-rc1 make packages
./test/e2e/proxmox/v023-security-tests.sh
./test/e2e/proxmox/backup-restore-tests.sh
HELM_BIN=/path/to/helm ./test/e2e/proxmox/staged-upgrade-tests.sh
HELM_BIN=/path/to/helm ./test/e2e/proxmox/helm-upgrade-tests.sh
```

- `v023-security-tests.sh` は gRPC/REST のテナント target 認可、同じ識別子での
  証明書更新、旧証明書拒否、Agent 失効/ノード廃止、再接続拒否を確認します。
- `backup-restore-tests.sh` は etcd、MySQL、PostgreSQL を別環境へバックアップ/
  リストアし、リストア済みリビジョンより進んだ稼働中 Agent で古いスナップショット
  防止を確認、`arcalbctl restore reconcile` を実行し、所有元/UUID 保持と復旧時間を
  記録します。
- `staged-upgrade-tests.sh` は `lb03`/`lb04` の systemd Agent とクラスタ A の Helm
  Agent-only DaemonSet を混在させ、Controller と Agent を v0.22.0 から
  v0.23.0-rc1 へ段階更新し、通信を維持して切り戻します。
- `helm-upgrade-tests.sh` は既存 CRD/VIP 上に v0.12.0 を導入し、各リリースを
  順次 v0.23.0-rc1 まで更新し、各段階で直前リリースへ切り戻しながら通信プローブ、
  CRD/VIP 保持、経路を確認します。

v0.24.0 の Controller 10 分回帰テスト（`ENABLE_MULTI_CLUSTER=1` ラボ、
`VERSION=v0.24.0-rc1` パッケージ、`arcalb-cp` の Docker に etcd/PostgreSQL/MySQL
イメージ、ラボへの SSH アクセスが必要。Kubernetes や `kubectl` には依存しません）:

```bash
VERSION=v0.24.0-rc1 make packages
DURATION_SECONDS=600 VIP_COUNT=100 CHANGE_INTERVAL=5 STORAGE_BACKEND=all \
  RESULTS_DIR=/tmp/arcalb-v024 ./test/e2e/proxmox/endurance-tests.sh
```

スクリプトは `pve01` で Controller A を systemd の `arcalb-controller` サービス
（`:9443` gRPC、`:9444` REST、metrics `127.0.0.1:19100`）として、Controller B を
別プロセス（`:9543` gRPC、REST 無効、metrics `127.0.0.1:19101`）として起動し、
1 つの外部 etcd/MySQL/PostgreSQL バックエンドを共有します。`lb03`/`lb04` の
systemd Agent はそれぞれ別の Controller に接続し、実 VPP/FRR と GRE4 通信を
動かします。代表構成として 100 個の固定 VIP（`10.90.0.1`-`10.90.0.100`）と
1 個の切替 VIP（`10.82.0.102`）を作成し、切替 VIP のバックエンドを 1 個と
2 個の間で 5 秒ごとに 600 秒切り替えます。クライアント VM は送信元ポートを
毎回新しくして通信をプローブし（以前のバックエンドへの VPP LB フローテーブル
親和性を除外）、ドライバーは REST コミット、認証付き status API からの各 Agent
ACK、実測した通信変化を同一クロックで記録します。アナライザーは測定欠落、NACK、
再起動、定常通信失敗、誤配送、VIP/経路の欠落や古い状態で失敗します。
`KEEP_LAB=1` でない限り終了時に `lb03`/`lb04` の `k3s-agent` と元のラボ構成を
復元します。旧 kubectl 連続稼働試験は `legacy-kubernetes-endurance-tests.sh` に
移動しました。条件と結果は
[性能・スケーラビリティ検証](./performance.ja.md#v0240-controller-回帰テスト)
を参照してください。

v0.25.0 の負荷中の復旧、監視、リストア/再起動受け入れ試験（同じマルチクラスタ
ラボ、`VERSION=v0.25.0-rc1` パッケージ、`arcalb-cp` の Docker が必要。
`kubectl` 不要）:

```bash
VERSION=v0.25.0-rc1 make packages
VIP_COUNT=100 STORAGE_BACKEND=all RESULTS_DIR=/tmp/arcalb-v025 \
  ./test/e2e/proxmox/v025-recovery-tests.sh
```

スクリプトは各ストレージバックエンドで v0.24 の代表構成（100 固定 VIP + 1 切替
VIP、Active-Active Controller 2 台、実 VPP/FRR の systemd Agent 2 台）を使い、
Controller A/B 片系停止、Controller 全停止、DB 停止、lb04 と Controller 間の WAN
分断、Agent 再起動を伴うバックアップ/リストアを実行します。各シナリオで
`recovery_traffic_probe.py` が既存 keep-alive 接続と新規接続を別々に計測し
（失敗 0 件必須）、`controller_alert_eval.py` が v0.25 のアラート条件を評価して
影響 Controller/Agent ノードを特定できること、復旧後にアラートが解消することを
確認します。既定の収束上限は 15 秒、DB 停止は 35 秒、WAN 分断は 45 秒保持し、
30 秒のアラート継続時間を検証します。リストア段階では古いスナップショット阻止、
`restore reconcile`、Agent ごとの NACK アラート、削除 VIP の除去、再起動した
Agent が同期前に VIP/経路を広報しないこと、復旧後に削除 VIP が復活しないことを
確認します。`KEEP_LAB=1` でない限り元の k3s ラボを復元します。対応表と結果は
[互換性、バージョンスキュー、サポート対応表](./compatibility.ja.md#サポート対応表と検証結果)
を参照してください。

v0.26.0 の CLI 診断・計画停止受け入れ試験（systemd と Kubernetes。
`VERSION=v0.26.0-rc1` パッケージ、ローカル `make build` による `bin/arcalbctl`、
Kubernetes 段階では既存クラスタ A が必要）:

```bash
VERSION=v0.26.0-rc1 make packages
make build
RESULTS_DIR=/tmp/arcalb-v026-planned ./test/e2e/proxmox/v026-planned-shutdown-tests.sh
RESULTS_DIR=/tmp/arcalb-v026-k8s ./test/e2e/proxmox/v026-kubernetes-drain-tests.sh
```

- `v026-planned-shutdown-tests.sh` は実際の設定と不正な Controller/Agent 設定の
  検証（フィールド特定・秘密値マスク）、`vip list --status`・`doctor`、Controller/
  Agent 正常停止・再起動、systemd 再起動、証明書更新、etcd 計画保守、通信を lb03
  に固定した lb04 OS 再起動、systemd 診断バンドルを既存/新規接続プローブ付きで
  検証します。
- `v026-kubernetes-drain-tests.sh` は `arcalb-lb01` を drain し、DaemonSet Agent が
  VPP/FRR と通信を維持すること、Agent Pod の正常再起動、Kubernetes 診断バンドルを
  検証します。[CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。

v0.27.0 の候補成果物 Quick Start 受け入れ試験（systemd ラボと kind）:

```bash
VERSION=v0.27.0-rc1 make packages
make build
RESULTS_DIR=/tmp/arcalb-v027-quickstart ./test/e2e/proxmox/v027-quickstart-tests.sh
./test/e2e/kind-quickstart.sh
```

- `v027-quickstart-tests.sh` は候補パッケージのチェックサム、設定検証、パッケージ
  済み Helm chart、Octavia wheel を検証し、systemd Quick Start（パッケージ導入、
  etcd、mTLS Controller/Agent、target/cluster、初回 VIP 作成、`doctor`、
  `vip list --status`、通信、削除、VPP/FRR クリーンアップ）を実行します。
- `kind-quickstart.sh` は候補イメージとパッケージ済み Helm chart をビルドし、
  chart から導入して noop データプレーンで初回 VirtualIP を作成、Ready/Serving/
  RouteAdvertised を待って削除します。
[Kubernetes クイックスタート](./quickstart-kubernetes.ja.md) と
[systemd クイックスタート](./quickstart-systemd.ja.md) を参照してください。

v1.0.0-rc.1 のリリース成果物検証（公開 RC パッケージと段階更新/切り戻し用の
v0.27.0 パッケージ、Kubernetes/マルチクラスタ試験用のクラスタ A kubeconfig と
ワークステーションの Helm/kubectl）:

```bash
export VERSION=v1.0.0-rc.1
RESULTS_DIR=/tmp/arcalb-v100-tests/quickstart-systemd ./test/e2e/proxmox/v027-quickstart-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/security ./test/e2e/proxmox/v023-security-tests.sh
./test/e2e/proxmox/rest-octavia-tests.sh
OLD_VERSION=v0.27.0 NEW_VERSION=$VERSION ./test/e2e/proxmox/baremetal-vm-tests.sh
OLD_VERSION=v0.27.0 NEW_VERSION=$VERSION IMAGE_TAG=$VERSION \
  ./test/e2e/proxmox/staged-upgrade-tests.sh
VERSION=$VERSION IMAGE_TAG=$VERSION-lab ./test/e2e/proxmox/multi-k8s-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/planned-shutdown ./test/e2e/proxmox/v026-planned-shutdown-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/k8s-drain ./test/e2e/proxmox/v026-kubernetes-drain-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/endurance ./test/e2e/proxmox/endurance-tests.sh
RESULTS_DIR=/tmp/arcalb-v100-tests/recovery ./test/e2e/proxmox/v025-recovery-tests.sh
./test/e2e/proxmox/backup-restore-tests.sh
KUBECONFIG=/tmp/arcalb-kubeconfig ./test/e2e/proxmox/failure-tests.sh
KUBECONFIG=/tmp/arcalb-kubeconfig ./test/e2e/proxmox/ha-operator-tests.sh
```

各スクリプトは同じラボを使用し、終了時に元の k3s/CRD ソース状態へ復元します。
v1.0.0-rc.1 の受け入れ記録は
[v1.0.0 リリースノートと検証記録](./release-notes-v1.0.0.ja.md#リリース検証記録)
にまとめています。

v0.12.0 の HA Operator フェイルオーバー（leader Lease の切替、VIP 通信継続、
status reconcile）と Helm chart 検証は次で実行します。

```bash
./test/e2e/proxmox/ha-operator-tests.sh
./test/helm/chart-test.sh
```

Helm の導入/アップグレード/ロールバックは [インストールガイド](./installation.ja.md)、
強化 Agent の検証は [セキュリティ強化](./security.ja.md) を参照してください。

### ラボのデータプレーン補足

- **GRE4 VIP**（`10.80.0.102`）を通信検証に使用します。VPP がクライアント
  パケットをバックエンドの GRE トンネルへカプセル化し、バックエンドが
  デカプセル化して `lo` の VIP に配送し、VIP を送信元 IP として応答します。
- **L3DSR VIP**（`10.80.0.100`）は制御プレーン検証用に残しています。L3DSR
  ではバックエンドが DSCP マーキングを VIP に戻す処理（stateless rewrite や
  TPROXY など）を実装する必要があります。実 IP にバインドした単純な HTTP
  サーバーは実 IP を送信元に応答するため、クライアントに拒否されます。
  [バックエンドサーバー設定](./backend-setup.ja.md) を参照してください。
- **NAT4** はさらに `lb conf ip4-src-address` と `lb set interface nat4 in
  <interface>` の戻り経路機能が必要です。単一インターフェースでは戻り経路
  機能がクライアントの受信パケットも見るため、ラボでは GRE4 を使います。
- ラボでは VPP を `25.10-release` に固定しています（`govpp v0.13.0` の
  binapi が VPP 25.10 向けに生成されているため）。Agent は既知の VPP LB API
  の癖も吸収します（[トラブルシューティング](./troubleshooting.ja.md) 参照）。
- `arcalb-vpp-config.timer` が VPP host-interface と `lb conf` を 5 秒ごとに
  再適用するため、VPP 再起動後も設定が復元されます。Agent は VPP 再起動後に
  自動再接続し、キャッシュを破棄して全 VirtualIP を再同期します。

### 検証結果（v0.8.0 ラボ実行時）

- k3s `v1.37.4+k3s1`、VPP `25.10-release`、FRR `10.7.1`
- 両 LB ノードで VirtualIP の作成・更新・削除が成功
- GRE4 VIP `10.80.0.102:80`: 24/24 リクエスト成功、両バックエンドを使用、
  両 LB ノードの VPP フローカウンタが増加（ECMP）
- 両 LB ノードに FRR static route（`10.80.0.102/32 Null0`）が存在し、クライアント
  BGP peer へ広報された。削除時は VPP・FRR・BGP のすべてから撤回された
- `web-vip` L3DSR 制御プレーン VIP が VPP に 2 backend で programming され、
  FRR/BGP で広報された
- `failure-tests.sh` の障害・復旧・データプレーン分断 13 シナリオがすべて成功しました。詳細は
  [高可用性と障害復旧の検証](./ha-recovery.ja.md) を参照してください

- v0.15.0 の `multi-cluster-tests.sh` が 2 クラスタ × 2 ノード（`default`: lb01/lb02、`internal`: lb03/lb04）で PASS。同時 CRUD の分離、対象外 VPP/BGP 状態 0 件、配置拒否、`clusterRef` 不変、移行クリーンアップ、使用中クラスタ削除保護、internal 全停止・復旧中の default 継続を確認。[複数 LB クラスタの一元管理](./multi-cluster.ja.md) を参照。
- v0.20.0 の `baremetal-vm-tests.sh` が PASS。物理 `pve01` で Controller `v0.20.0-rc1` → `v0.20.0` → 切り戻し、`arcalb-cp` の Docker で外部 etcd（Kubernetes なし）、`lb03`/`lb04`（`k3s-agent` 停止）で VPP 25.10 / FRR 10.7 の systemd Agent を検証:
  - `BareMetal`（`pve01`、noop データプレーン）の VIP 作成・更新・削除 revision 5–7 は 0–1 秒で適用。VM（`lb03`/`lb04`）の VIP 作成・更新・削除 revision 8–12 は 0–2 秒で適用され、VPP/FRR/BGP 状態の追加・撤回は 0–1 秒、GRE4 HTTP 通信は両 Backend に到達。
  - Agent 証明書は `ManagementService` で `PermissionDenied`、ベアメタル VIP は VM の VPP に存在しないことを確認。
  - OS 再起動: `lb03` は 9 秒、`lb04` は 8 秒で新しい boot ID で復帰。両 Agent は revision 12 を 1 秒で適用し、VPP は 3–4 秒で VIP を復元、FRR 経路とクライアント HTTP も復旧。
  - Agent パッケージ `v0.20.0-rc1 → v0.20.0 → v0.20.0-rc1` と Controller パッケージ更新・切り戻しで、設定・UUID・revision 12・通信を保持し、登録バージョンがパッケージバージョンに更新されることを確認。物理 `pve01` の Agent 更新・切り戻しも PASS。
  - 共有 Proxmox ホスト `pve01` の OS 再起動は実施せず、物理ホストではパッケージ/systemd/コントロールプレーン経路を、VPP/FRR を含む OS 再起動復旧は専用 VM LB ノードで確認。
- v0.21.0 の `multi-k8s-tests.sh` が PASS。独立した 2 つの k3s クラスタ（`tokyo-k8s`: `arcalb-cp`/lb01/lb02、`osaka-k8s`: lb03/lb04、ノード名 `arcalb-lb01`/`arcalb-lb02`）、`pve01` の中央 Controller、`arcalb-cp` の外部 etcd（Docker）で検証:
  - Agent のみの Helm リリース（`operator.enabled=false`、source `controller`）が targetRef + ノード名から 3 つの LBCluster を自動解決し、revision 8 を 0–1 秒で適用。ノードごとの VPP/BGP 状態はクラスタ・target 間で分離され、tokyo/osaka VIP への GRE4 通信も成功。
  - `lb03`/`lb04` → `pve01:9443` を遮断すると Agent `/status` は即座に `connected=false`、4–5 秒で `status_fresh=false`、Controller レポートは 0–3 秒で stale、クラスタ B の転送は継続。クラスタ A の VIP 更新は 1 秒で適用され通信継続、osaka VIP 削除は保留され旧 VIP が転送継続。
  - 回線復旧後、osaka の両 Agent が 0–1 秒で revision 10 に収束しレポートが fresh、VPP/FRR/BGP 状態を 0–1 秒で削除、削除 VIP への通信が失敗、`lastSyncUnixNano` が進み、再接続収束は合計 5 秒。

- v0.22.0 の `rest-octavia-tests.sh` が Kubernetes なしで PASS。Controller
  `v0.22.0-rc1`、`arcalb-cp` の外部 etcd、`lb03`/`lb04` の systemd VPP/FRR
  Agent（`k3s-agent` 停止）で検証:
  - mTLS REST は未許可識別子を `403` で拒否し、アノテーション付き VIP を
    owner `rest:rest-client` で作成（`201`）。同じ `Idempotency-Key` の再送は
    冪等（`200`、リビジョン不変）、重複/キー再利用は `409`、配置違反は `400`、
    別所有元の更新・削除は `403`。所有元による更新適用、古い `resourceVersion`
    は `409`、両 Agent fresh で status ready、削除は冪等（`204` の後 `404`）。
  - 実際の Octavia プロバイダードライバーが Controller モードで REST 経由で
    GRE4 VIP を作成（owner `rest:octavia-driver`）。lb03/lb04 の VPP/FRR と
    クライアント BGP は 0–1 秒で収束し、HTTP 通信は両バックエンドに到達。
    リスナー作成再試行でも VIP は 1 つのまま、REST と gRPC 管理の別所有元
    削除は `403` / `PermissionDenied`、別クラスタとのアドレス競合も拒否。
  - メンバー weight（`5`）、メンバー削除/復元、ヘルスモニター間隔の更新は
    通信を維持して収束（各更新後のクライアント HTTP 待ち 0 秒）。メンバー
    削除で残存バックエンドのみへ通信が移り、復元で両バックエンドへ戻った。
    ドライバー削除で Controller VIP と VPP/FRR/BGP 状態が 0–1 秒で除去され、
    クライアント通信は 2 秒以内に失敗。

- v0.23.0 のセキュリティ・復旧試験が PASS:
  - `v023-security-tests.sh`: tenant-a は gRPC/REST とも `vm-site` に制限され
    （cluster/VIP/Agent 変更と他テナント参照を `PermissionDenied`/`403` で拒否）、
    lb03 の証明書更新で UUID を保持しフィンガープリントを更新、旧証明書を拒否、
    lb04 失効後の再接続を拒否、残存 Agent は正常継続。
  - `backup-restore-tests.sh`: etcd、MySQL、PostgreSQL のバックアップを別環境へ
    リストアし、稼働中 Agent がリビジョン 5、リストア済み Controller が
    リビジョン 4 の状態で古いリビジョン 4 スナップショットを阻止・報告。
    `restore reconcile` でリビジョン 6（`forceSnapshot=true`）へ進み、復旧時間は
    リストア済み Controller 起動から Agent リビジョン 6 適用まで etcd 4 秒、
    MySQL 8 秒、PostgreSQL 5 秒。失われた更新範囲は `(4,5]`。REST 所有元
    （`rest:rest-client`）、アノテーション、Agent UUID、別所有元拒否を保持。
  - `staged-upgrade-tests.sh`: lb03/lb04 の systemd Agent とクラスタ A の Helm
    DaemonSet Agent を混在させ、v0.22.0 から v0.23.0-rc1 へ 4 段階（Controller、
    lb03、DaemonSet、lb04）で更新し、k8s/VM の GRE4 通信を維持、その後
    v0.22.0 へ切り戻しても通信を維持。
  - `helm-upgrade-tests.sh`: 既存 CRD/VIP（VirtualIP UID
    `4727669a-e569-4248-aed8-51abb68d9c13`、default LBCluster、`web-vip-gre4`）を
    保持したまま、v0.12.0 から v0.13.0 … v0.22.0 を経て v0.23.0-rc1 まで順次
    Helm 更新し、各段階で直前リリースへ切り戻し（次段階用に再適用）を実施。
    全段階で CRD、VIP/LBCluster UID、lb01/lb02 の VPP エントリ、FRR 経路を保持。
    0.2 秒間隔の通信プローブは各更新/切り戻しで 0–4 サンプル失敗、最大ギャップ
    1420–1428 ms で、準備完了後に欠落・古い経路はなかった。

- v0.24.0 の Controller 回帰試験が 3 つのストレージバックエンドすべてで PASS:
  - `endurance-tests.sh` は各バックエンドで 600 秒間、`pve01` の Controller A/B と
    `lb03`/`lb04` の systemd Agent を、外部 etcd v3.5.17、PostgreSQL 16、MySQL
    8.0.32 のいずれかを共有させて実行しました。各実行で 100 個の固定 VIP と
    `10.82.0.102` の切替 VIP を作成し、5 秒ごとの backend 変更を 120 回完了、
    HTTP プローブは etcd 5,695、PostgreSQL 5,979、MySQL 5,996 リクエストでした。
  - コミット avg/p95 は etcd 11.8/15.0 ms、PostgreSQL 10.2/13.3 ms、MySQL
    12.4/15.7 ms。各 Agent ACK avg/p95 は etcd 5.4/7.6 と 5.0/6.7 ms、
    PostgreSQL 45.6/47.3 と 103.5/107.0 ms、MySQL 78.2/86.0 と 73.2/76.4 ms。
    実通信変化 avg/p95 はそれぞれ 606/1088、623/1063、613/1053 ms でした。
  - ストレージコミットレイテンシ avg/p95 は etcd 4.1/10 ms、PostgreSQL
    4.7/10 ms、MySQL 6.5/10 ms で、コミットエラー 0、NACK 0、適用 ACK は各
    バックエンド 240 でした。Controller CPU は 0.007 コア以下、ピーク RSS は
    38.8 MB 以下、Agent CPU は 0.013 コア以下、ピーク RSS は 53.6 MB 以下でした。
  - 全実行で予期しない再起動、測定欠落、定常通信失敗、遷移中失敗、誤配送、経路
    欠落、切替 VIP/経路の残存は 0 件で、元のラボ k3s クラスタと VIP を復元しました。
    新しい MySQL への 2 Controller 同時起動でマイグレーション競合が見つかり、
    advisory lock による直列化と同時起動統合テストで修正しました。

- v0.25.0 の負荷中の復旧・監視・リストア/再起動試験が 3 バックエンドすべてで PASS:
  - `v025-recovery-tests.sh` は 100 VIP の代表構成で Controller A/B 片系停止、
    Controller 全停止、35 秒の DB 停止、lb04 を隔離する 45 秒の WAN 分断、
    Agent 再起動を伴うバックアップ/リストアを実行しました。全収束時間は事前設定の
    Controller/WAN 15 秒・DB 30 秒上限内で、既存接続・新規接続プローブはすべて
    失敗 0 件でした。
  - アラート評価は全シナリオで影響ノードを特定しました。Agent 切断、DB 停止中の
    両 Controller、WAN 分断中の lb04 のみ、リストア阻止再接続時の lb03/lb04 NACK
    を検出し、記載した手順で復旧後に解消しました。
  - 稼働中 Agent revision 110 より古いバックアップ revision 109 のリストアで
    古いスナップショットを阻止し、`forceSnapshot=true` で revision 111 へ照合。
    VPP/FRR をクリアして再起動した lb04 は同期前に VIP/経路を 0 件しか広報せず、
    復旧後に削除 VIP は VPP/FRR から消えたままでした。詳細条件と実測値は
    [性能とスケーラビリティの検証](./performance.ja.md#v0250-負荷中の復旧監視リストア再起動)
    を参照してください。

- v0.26.0 の CLI 診断・計画停止試験が PASS:
  - `v026-planned-shutdown-tests.sh` は `config validate`（フィールド特定、秘密値
    マスク、エラー時非ゼロ）、`vip list --status`（101 VIP が desired=applied で
    inSync）、`doctor`（healthy/異常ノード特定）、Controller 正常停止/再起動
    （停止 0〜1 秒、既存/新規プローブ失敗 0、復旧 3〜4 秒）、Agent 正常停止/再起動
    （失敗 0、復旧 2 秒）、systemd 再起動（失敗 0、復旧 2 秒）、Agent 証明書更新
    （UUID 保持、fingerprint 変更、失敗 0）、etcd 計画保守（失敗 0、復旧 17 秒）、
    lb04 OS 再起動（boot 19 秒、service/Agent 6 秒、復旧 26 秒、失敗 0）、systemd
    診断バンドルを PASS しました。
  - `v026-kubernetes-drain-tests.sh` は `arcalb-lb01` を 14 秒で drain し
    DaemonSet Agent を保持、既存/新規プローブ失敗 0。Agent Pod 正常再起動は 6 秒で
    復旧し失敗 0。Kubernetes 診断バンドルの内容も確認しました。詳細は
    [CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。

- v0.27.0 の候補成果物 Quick Start 受け入れ試験が PASS:
  - `v027-quickstart-tests.sh` は候補パッケージのチェックサム、設定検証、
    パッケージ済み Helm chart、Octavia wheel を検証し、候補 systemd
    Controller/Agent パッケージを導入、初回 VirtualIP を作成して
    `doctor`/`vip list --status` と通信を確認し、VIP 削除後に VPP/FRR と通信の
    クリーンアップを確認しました。
  - `kind-quickstart.sh` は CI でパッケージ済み Helm chart の導入、初回 VirtualIP
    の Condition と削除を検証します。v0.27.0 の RC/正式リリースワークフローでは
    さらに署名、SBOM、チェックサム、Helm OCI 公開、Octavia パッケージを公開前に
    検証します。

- v1.0.0-rc.1 のリリース成果物検証が PASS（公開 RC パッケージと `v1.0.0-rc.1` タグ）:
  - GitHub プレリリース `v1.0.0-rc.1` に必須成果物 27 点を公開。チェックサム
    マニフェスト、SBOM JSON、Octavia wheel `1.0.0rc1`、OCI chart `1.0.0-rc.1`、
    イメージマニフェスト、CI Cosign 検証が PASS。
  - systemd Quick Start（`v027-quickstart-tests.sh`）で候補パッケージの
    チェックサム、設定検証、chart/Octavia 成果物、初回 VIP、通信、削除と
    VPP/FRR クリーンアップを確認。
  - `baremetal-vm-tests.sh` でベアメタル/VM 導入、CRUD、通信、OS 再起動復旧、
    v0.27.0 ↔ v1.0.0-rc.1 パッケージ更新/切り戻しを確認。
  - `multi-k8s-tests.sh` で 2 Kubernetes クラスタ、3 LBCluster、Controller
    モードの Agent のみ Helm 導入、管理断中の Status 鮮度、再接続後の収束
    （削除 VIP の除去 13 秒）を確認。
  - `staged-upgrade-tests.sh` で v0.27.0 → v1.0.0-rc.1 の Controller、
    systemd Agent、DaemonSet Agent の段階更新と v0.27.0 への切り戻しを
    通信維持で確認（Helm/systemd 混在）。
  - `rest-octavia-tests.sh` で Kubernetes なしの REST 所有元/冪等性と Octavia
    ドライバーの作成・更新・通信・削除を確認。
  - `endurance-tests.sh` が etcd、PostgreSQL、MySQL で 600 秒 PASS（固定 VIP 100 +
    切替 VIP 1、各 120 変更、予期しない再起動・NACK・コミットエラー・収束失敗・
    誤配送 0。コミット avg/p95：etcd 11.1/16.2 ms、PostgreSQL 10.3/12.2 ms、
    MySQL 12.8/18.0 ms）。
  - `v025-recovery-tests.sh` が etcd/PostgreSQL/MySQL の Controller 片系/全停止、
    DB 停止、WAN 分断、リストア + Agent 再起動の全シナリオで既存/新規接続失敗 0、
    古い VIP 残存 0 を確認。
  - `backup-restore-tests.sh` が etcd/MySQL/PostgreSQL のリストア照合と古い
    スナップショット防止を PASS。`v023-security-tests.sh` が target 認可、証明書
    更新・失効、ノード廃止を PASS。`v026-planned-shutdown-tests.sh` が計画停止、
    DB 保守、OS 再起動、診断を通信失敗 0 で PASS。
  - `failure-tests.sh` が 13 件の障害・分断・API 切断試験を PASS。
    `ha-operator-tests.sh` が Operator リーダー切替（19 秒）と通信継続を PASS。
    `v026-kubernetes-drain-tests.sh` がノード drain と Agent Pod 正常再起動を
    通信失敗 0 で PASS。

### ラボ削除

```bash
ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/destroy-lab.sh
# vmbr120 も削除する場合:
REMOVE_BRIDGE=1 ssh root@192.168.1.11 'bash -s' < test/e2e/proxmox/destroy-lab.sh
```

## ファイル一覧

| パス | 用途 |
| --- | --- |
| `test/e2e/kind-e2e.sh` | Operator + Agent の kind E2E（noop データプレーン） |
| `test/e2e/proxmox/create-lab.sh` | Proxmox VM と隔離ブリッジの作成 |
| `test/e2e/proxmox/provision.sh` | k3s、VPP、FRR、バックエンド、クライアント、arca-lb の構築 |
| `test/e2e/proxmox/smoke-test.sh` | VirtualIP ライフサイクル、VPP/FRR/BGP、通信、ECMP の検証 |
| `test/e2e/proxmox/failure-tests.sh` | 高可用性/障害テスト（drain/再作成、再起動、フェイルオーバー、経路撤回、flapping、クライアント/監視分断、データプレーン分断、API 切断） |
| `test/e2e/proxmox/chaos-tests.sh` | Agent ローカル DB 破損、ディスク枯渇、Operator 停止、Kubernetes API サーバ停止の検証 |
| `test/e2e/proxmox/observability-tests.sh` | v0.10.0 メトリクス、Conditions/Events、診断バンドルの検証 |
| `test/e2e/proxmox/performance-tests.sh` | v0.11.0 通信・一括 VIP スケーラビリティ試験 |
| `test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh` | 旧 v0.11.0 kubectl ベース長時間連続稼働試験 |
| `test/e2e/proxmox/endurance-tests.sh` | v0.24.0 10 分 Controller 回帰テスト（etcd/PostgreSQL/MySQL、kubectl 不要） |
| `test/e2e/proxmox/controller_regression_driver.py` | v0.24.0 クライアント側 REST 変更・通信プローブドライバー |
| `test/e2e/proxmox/analyze_controller_regression.py` | v0.24.0 回帰サマリー検証（測定欠落で失敗） |
| `test/e2e/proxmox/v025-recovery-tests.sh` | v0.25.0 Controller/DB/WAN 障害、監視、リストア/再起動復旧試験 |
| `test/e2e/proxmox/recovery_traffic_probe.py` | v0.25.0 既存接続・新規接続の通信プローブ |
| `test/e2e/proxmox/controller_alert_eval.py` | v0.25.0 影響 Controller/Agent ノードを特定するアラート条件評価 |
| `test/e2e/proxmox/v026-planned-shutdown-tests.sh` | v0.26.0 config validate、doctor、systemd 計画停止/再起動、証明書更新、DB 保守、OS 再起動検証 |
| `test/e2e/proxmox/v026-kubernetes-drain-tests.sh` | v0.26.0 Kubernetes ノード drain、Agent Pod 正常再起動、診断バンドル検証 |
| `test/e2e/proxmox/v027-quickstart-tests.sh` | v0.27.0 候補成果物チェックサム/chart/Octavia と systemd Quick Start の初回 VIP 通信・削除検証 |
| `test/e2e/kind-quickstart.sh` | v0.27.0 kind での候補 chart 導入・初回 VirtualIP・削除 Quick Start 検証 |
| `test/e2e/proxmox/set-lb-cores.sh` | LB VM の vCPU コア数変更用スクリプト |
| `test/e2e/proxmox/perf-server/` | 固定長応答用の軽量 Go HTTP サーバー |
| `test/e2e/proxmox/ha-operator-tests.sh` | HA Operator leader フェイルオーバーと status 復旧テスト |
| `test/e2e/proxmox/restart-recovery-tests.sh` | v0.14.0 Agent 再起動時の古い経路/VPP クリーンアップ時間計測 |
| `test/e2e/proxmox/multi-cluster-tests.sh` | v0.15.0 複数 LB クラスタの配置・分離・移行・障害復旧検証 |
| `test/e2e/proxmox/baremetal-vm-tests.sh` | v0.20.0 ベアメタル/VM の systemd パッケージ、CRUD、認可、再起動、更新・切り戻し検証 |
| `test/e2e/proxmox/multi-k8s-tests.sh` | v0.21.0 2 Kubernetes クラスタ、Agent のみの Helm、Status 鮮度、障害復旧収束検証 |
| `test/e2e/proxmox/rest-octavia-tests.sh` | v0.22.0 認証付き REST API と Kubernetes 不要の Octavia Controller モード検証 |
| `test/e2e/proxmox/octavia-controller-acceptance.py` | `rest-octavia-tests.sh` が使う Octavia ドライバー受け入れヘルパー |
| `test/e2e/proxmox/v023-security-tests.sh` | v0.23.0 target 認可、証明書更新/失効、ノード廃止検証 |
| `test/e2e/proxmox/backup-restore-tests.sh` | v0.23.0 etcd/MySQL/PostgreSQL バックアップ/リストア照合と古いスナップショット防止検証 |
| `test/e2e/proxmox/staged-upgrade-tests.sh` | v0.23.0 DaemonSet/systemd 混在段階更新・切り戻し検証 |
| `test/e2e/proxmox/helm-upgrade-tests.sh` | v0.23.0 v0.12.0 からの順次 Helm 更新、各段階切り戻し、通信プローブ検証 |
| `test/helm/chart-test.sh` | Helm chart の lint/render/HA/セキュリティ検証 |
| `test/e2e/proxmox/conn_probe.py` | 障害テスト用 keep-alive 接続プローブ |
| `test/e2e/proxmox/destroy-lab.sh` | ラボ VM の削除 |
