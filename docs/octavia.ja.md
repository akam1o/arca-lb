# OpenStack Octavia 連携

[English](./octavia.md) | [日本語](./octavia.ja.md)

本ドキュメントでは、arca-lb を OpenStack Octavia のプロバイダードライバーとして統合する方法を説明します。

運用時の状態確認、`RouteAdvertised` / route ERROR の切り分け、復旧手順は [Octavia 運用ガイド](./octavia-operations.ja.md) を、API 互換性一覧・冪等性・アップグレード手順は [Octavia Provider Driver 互換性と運用](./octavia-compatibility.ja.md) を参照してください。

## 概要

arca-lb は Octavia プロバイダードライバーを提供し、OpenStack のロードバランサー API 操作を VirtualIP 操作に変換します。接続モードは 2 つあります。

- `connection_mode = kubernetes`（既定）: Kubernetes API 経由で VirtualIP カスタムリソースを操作します。
- `connection_mode = controller`（v0.22.0 以降）: Kubernetes を介さず、認証付き Controller REST API を直接呼び出します。

これにより、OpenStack ユーザーは標準の Octavia API を通じて、高性能な VPP ベースの L3DSR ロードバランサーをプロビジョニングできます。

### アーキテクチャ

Kubernetes モード（既定）:

```
OpenStack テナント (API / Horizon / CLI)
         │
         ▼
┌─────────────────────────────┐
│   Octavia API               │
│   ├─ amphora driver         │
│   └─ arca driver  ◄────────│── octavia-arca-driver (Python)
└─────────┬───────────────────┘
          │ Kubernetes API (VirtualIP CRD)
          ▼
┌─────────────────────────────┐
│   Kubernetes API Server     │
│   VirtualIP CRD             │
└──────┬──────────────┬───────┘
       │              │
       ▼              ▼
   Operator        Agent (DaemonSet)
   (ステータス)     (VPP + FRR)
```

Controller モード（`connection_mode = controller`、v0.22.0 以降）:

```
OpenStack テナント (API / Horizon / CLI)
         │
         ▼
┌─────────────────────────────┐
│   Octavia API               │
│   └─ arca driver  ◄────────│── octavia-arca-driver (Python)
└─────────┬───────────────────┘
          │ HTTPS + mTLS（Controller REST API）
          ▼
┌─────────────────────────────┐
│   arca-lb-controller-v2     │
│   REST API + ストレージ      │
└──────┬──────────────┬───────┘
       │              │
       ▼              ▼
   etcd / SQL     Agent（VM・BareMetal・Kubernetes）
                   (VPP + FRR)
```

REST API、認証、所有元、再試行の詳細は [認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md) を参照してください。

### コンセプトマッピング

| Octavia | arca-lb VirtualIP | 備考 |
|---------|-------------------|------|
| Loadbalancer | VIP アドレス | 1 つの LB に複数の VirtualIP（Listener ごとに 1 つ） |
| Listener | VirtualIP リソース | port + protocol が VirtualIP を定義 |
| Pool | backends[] | バックエンドリストにマッピング |
| Member | backends[].address + monitorAddress + weight | 個別のバックエンドエントリ。`monitor_address` はヘルスチェック用の `monitorAddress` にマッピングされます。 |
| HealthMonitor | healthCheck | HTTP、HTTPS、TCP、PING、TLS-HELLO に対応します。UDP-CONNECT は拒否します。 |
| L7Policy/Rule | *（非対応）* | arca-lb は L4 ロードバランサー |

正の member weight（1〜100）は、値が不均等でも Octavia API 互換性のため受け付け、VirtualIP backend spec に保持します。Octavia が `weight` を省略した場合は、Octavia やアプライアンス LB と同じデフォルトの `1` を使います。ただし現在の VPP LB plugin 経路では metadata のみで、非 draining backend は weight なしで programming されるため、実トラフィック分散は重み付きになりません。Octavia の `weight=0` は draining として扱い、active backend set から除外します。

## 前提条件

- Octavia がデプロイされた OpenStack（Zed 以降推奨）
- 次のいずれか
  - Kubernetes モード: arca-lb の Operator と Agent が稼働する Kubernetes クラスター
  - Controller モード: REST を有効にした `arcalb-controller-v2`、外部 etcd/SQL ストレージ、登録済み Agent（Kubernetes 不要）
- Octavia API ホストから Kubernetes API サーバー（Kubernetes モード）または Controller REST ポート（Controller モード）へのネットワーク接続
- Python 3.9+

## インストール

### 1. ドライバーパッケージのインストール

GitHub Release に添付されたバージョン付き wheel をインストールします
（リリースのチェックサムマニフェストと署名の検証は
[セキュリティ強化](./security.ja.md) を参照）。

```bash
pip install octavia_arca_driver-1.0.0-py3-none-any.whl
```

ソースチェックアウトからビルドしてインストールする場合：

```bash
cd octavia-driver/
pip install .
```

または、リポジトリから直接インストール：

```bash
pip install git+https://github.com/akam1o/arca-lb.git#subdirectory=octavia-driver
```

### 2. Octavia の設定

`/etc/octavia/octavia.conf` に arca ドライバーを追加します：

```ini
[api_settings]
enabled_provider_drivers = amphora:The Octavia Amphora driver., arca:ArcaLB VPP-based L3DSR LB driver.
default_provider_driver = amphora

[driver_arca]
# 接続モード: kubernetes（既定）または controller（v0.22.0 以降）。
connection_mode = kubernetes

# Kubernetes モード: kubeconfig ファイルのパス。空の場合はクラスター内設定を使用。
kubernetes_config = /etc/octavia/kubeconfig

# Kubernetes モード: VirtualIP リソースが作成される Kubernetes 名前空間。
# Controller モード: REST 名前空間（LBCluster が許可する namespace を指定）。
namespace = arca-lb-system

# Controller モード: 認証付き Controller REST API（相互 TLS）。
controller_endpoint = https://controller.example.test:9444
controller_ca_file = /etc/octavia/controller-ca.crt
controller_cert_file = /etc/octavia/octavia-driver.crt
controller_key_file = /etc/octavia/octavia-driver.key
controller_timeout = 10

# デフォルトのカプセル化タイプ (GRE4, GRE6, L3DSR, NAT4, NAT6)。
default_encap_type = L3DSR

# DSCP ベース L3DSR モードのデフォルト DSCP 値 (1-63)。
default_dscp = 10

# VirtualIP 配置先のデフォルト LBCluster 名（flavor の cluster_ref が優先）。
default_cluster_ref = default

# VirtualIP ステータスを Octavia に同期する間隔（秒）。
status_sync_interval = 10
```

標準的な Kubernetes 構成では、Octavia が作成する `VirtualIP` リソースと
arca-lb コンポーネントを同じ `arca-lb-system` namespace に置きます。
Octavia 管理リソースを意図的に分離したい場合は、`driver_arca.namespace` を
上書きできます。

Controller モードでは `connection_mode = controller` を設定し、4 つの
`controller_*` 設定を行い、対象 `LBCluster` が許可する REST `namespace`
（例: `default`）を選びます。ドライバーの証明書識別子は Controller の
`rest.allowedIdentities` で許可されている必要があり、VirtualIP の所有元は
`rest:<identity>`（例: `rest:octavia-driver`）になります。設定とセキュリティ
モデルの詳細は [認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md)
を参照してください。

### 3. Kubernetes アクセスの設定（Kubernetes モードのみ）

適切な RBAC 権限を持つ kubeconfig を作成します：

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: arca-lb-system
  labels:
    app.kubernetes.io/part-of: arca-lb
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
rules:
  - apiGroups: ["arca.io"]
    resources: ["virtualips"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: octavia-arca-driver
  namespace: arca-lb-system
subjects:
  - kind: ServiceAccount
    name: octavia-arca-driver
    namespace: arca-lb-system
roleRef:
  kind: Role
  name: octavia-arca-driver
  apiGroup: rbac.authorization.k8s.io
```

```bash
kubectl apply -f octavia-rbac.yaml
```

Controller モードでは kubeconfig や Kubernetes RBAC は不要です。代わりに
Controller のクライアント CA と Octavia API サービスが読めるドライバーの
クライアント証明書・鍵を配置し、ドライバー識別子を Controller 設定の
`rest.allowedIdentities` に追加します。

### 4. Octavia API の再起動

```bash
systemctl restart octavia-api
```

### 5. ドライバーの確認

```bash
openstack loadbalancer provider list
```

期待される出力：

```
+---------+---------------------------------------------+
| name    | description                                 |
+---------+---------------------------------------------+
| amphora | The Octavia Amphora driver.                 |
| arca    | ArcaLB VPP-based L3DSR LB driver.           |
+---------+---------------------------------------------+
```

## 使用方法

### ロードバランサーの作成

```bash
# arca プロバイダーでロードバランサーを作成
openstack loadbalancer create \
  --name web-lb \
  --provider arca \
  --vip-address 203.0.113.10 \
  --vip-subnet-id <subnet-id>

# リスナーの作成
openstack loadbalancer listener create \
  --name web-listener \
  --protocol TCP \
  --protocol-port 80 \
  web-lb

# プールの作成
openstack loadbalancer pool create \
  --name web-pool \
  --protocol TCP \
  --lb-algorithm SOURCE_IP \
  --listener web-listener

# メンバーの追加
openstack loadbalancer member create \
  --name backend-1 \
  --address 10.0.1.1 \
  --protocol-port 80 \
  --weight 1 \
  web-pool

openstack loadbalancer member create \
  --name backend-2 \
  --address 10.0.1.2 \
  --protocol-port 80 \
  --weight 1 \
  web-pool

# ヘルスモニターの作成
openstack loadbalancer healthmonitor create \
  --name web-hm \
  --type HTTP \
  --delay 10 \
  --timeout 5 \
  --max-retries 3 \
  --max-retries-down 2 \
  --http-method GET \
  --url-path /healthz \
  --expected-codes 200 \
  web-pool
```

### VirtualIP の確認

Kubernetes モード:

```bash
kubectl get virtualips -n arca-lb-system
```

期待される出力：

```
NAME                       ADDRESS        PORT   PROTOCOL   HEALTHY   TOTAL   AGE
octavia-xxxxxxxx-yyyyyyyy  203.0.113.10   80     TCP        2         2       30s
```

Controller モードでは、許可されたクライアント証明書で Controller REST API を
照会します。

```bash
curl --cacert /etc/octavia/controller-ca.crt \
  --cert /etc/octavia/octavia-driver.crt \
  --key /etc/octavia/octavia-driver.key \
  https://controller.example.test:9444/api/v1/vips/default/octavia-xxxxxxxx-yyyyyyyy/status
```

レスポンスには保存済みアノテーション、`owner`（`rest:octavia-driver`）、Agent
レポートの鮮度、集約された `Ready` / `Serving` / `RouteAdvertised` /
`DataPlaneReady` Condition が含まれます。詳細は
[認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md) を
参照してください。

### フレーバーによるカプセル化設定

Octavia フレーバーを作成してカプセル化タイプをカスタマイズできます：

```bash
# フレーバープロファイルの作成
openstack loadbalancer flavorprofile create \
  --name arca-gre4 \
  --provider arca \
  --flavor-data '{"encap_type": "GRE4"}'

# フレーバーの作成
openstack loadbalancer flavor create \
  --name gre4-lb \
  --flavorprofile arca-gre4

# フレーバーを使用してロードバランサーを作成
openstack loadbalancer create \
  --name gre-lb \
  --provider arca \
  --flavor gre4-lb \
  --vip-address 203.0.113.20 \
  --vip-subnet-id <subnet-id>
```

利用可能なフレーバーメタデータ：

| キー | 値 | デフォルト | 説明 |
|------|------|-----------|------|
| `encap_type` | GRE4, GRE6, L3DSR, NAT4, NAT6 | L3DSR | 戻りトラフィックのカプセル化タイプ |
| `dscp` | 1-63 | 10 | DSCP ベース L3DSR 用の DSCP マーキング値 |
| `cluster_ref` | 既存の `LBCluster` 名 | `driver_arca.default_cluster_ref`（`default`） | 作成する VirtualIP を所有する LBCluster |

Octavia が作成する `VirtualIP` には `spec.clusterRef` が入ります。フィールドのない既存 VIP は `default` のままです。このフィールドは不変で、既存リスナーの `cluster_ref` 変更は拒否されます。移行は移行元リスナー/VIP を削除し、VPP/FRR のクリーンアップを確認してから移行先クラスタで再作成します。[複数 LB クラスタの一元管理](./multi-cluster.ja.md) を参照してください。

## 制限事項

- **L4 のみ**: L7 ポリシーとルールは非対応です。arca-lb はレイヤー 4 ロードバランサーです。
- **負荷分散アルゴリズム**: VPP は内部的に Maglev コンシステントハッシュを使用します。`lb_algorithm` パラメータは受け付けますが、基盤のアルゴリズムは常に Maglev です（`SOURCE_IP` と機能的に類似）。
- **Member weight**: 正の Octavia member `weight`（1〜100）は不均等な値でも互換性のため受け付け、VirtualIP backend spec に保存します。省略時は `1` を使います。ただし現在の VPP LB plugin 経路では非 draining backend を weight なしで programming するため、実トラフィックの分散比率には影響しません。Octavia の `weight=0` は draining として扱い、active backend から除外します。
- **Backup member**: Octavia member の `backup=True` は非対応です。driver は backup member を active backend として扱わず、拒否します。
- **フェイルオーバー**: 手動フェイルオーバーは非対応です。arca-lb は BGP ECMP による自動フェイルオーバーに依存します。
- **Floating IP**: VIP アドレスは arca-lb の BGP アナウンスメントで管理され、Neutron の Floating IP ではありません。
- **TERMINATED_HTTPS**: LB レベルでの TLS 終端は非対応です。バックエンド側の TLS による TCP パススルーを使用してください。
- **UDP-CONNECT health monitor**: 非対応です。TCP probe に暗黙変換せず、driver が拒否します。

## トラブルシューティング

### ドライバーがプロバイダーリストに表示されない

1. パッケージがインストールされているか確認: `pip show octavia-arca-driver`
2. エントリーポイントを確認: `pip show -f octavia-arca-driver | grep entry`
3. `octavia.conf` の `enabled_provider_drivers` に `arca` が含まれているか確認
4. Octavia API ログを確認: `journalctl -u octavia-api`

### VirtualIP が作成されない

1. Octavia API ログで arca ドライバーのエラーを確認
2. Kubernetes モードでは Kubernetes 接続（`kubectl --kubeconfig /etc/octavia/kubeconfig get virtualips -n arca-lb-system`）とサービスアカウントの RBAC 権限を確認
3. Controller モードでは REST エンドポイントへの mTLS 接続、証明書識別子が `rest.allowedIdentities` にあること、選択した `namespace` / `clusterRef` / VIP アドレスが LBCluster の配置ルールを満たすことを確認
4. Controller モードでは所有元保護も確認: 別の REST 識別子や gRPC 管理で作成された VirtualIP は上書きできません（`403` / `PermissionDenied`）

### VirtualIP が作成されたがプログラムされない

1. Kubernetes モードでは arca-lb Agent ログ（`kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent`）を確認。Controller モードでは LB ノードの systemd Agent ログを確認
2. ステータスを確認: Kubernetes モードは `kubectl describe virtualip -n arca-lb-system <name>`、Controller モードは Controller REST の `/status` エンドポイント
3. VPP ステータスを確認: `vppctl show lb vip verbose`

FRR 経路広報や Octavia `operating_status=ERROR` の切り分けは [Octavia 運用ガイド](./octavia-operations.ja.md) を参照してください。

### ステータスが Octavia に同期されない

1. `octavia.conf` の `status_sync_interval` を確認
2. Kubernetes モードでは VirtualIP に `Ready` Condition が設定されているか、Controller モードでは REST ステータスが fresh な Agent レポート付きで `status.ready=true` を返すか確認
3. ドライバーログでステータス更新エラーを確認。Controller モードでは Agent 適用後に `metadata.generation` と `status.observedGeneration` が収束しているか確認
