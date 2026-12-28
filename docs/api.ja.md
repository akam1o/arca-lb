# arca-lb API リファレンス

[English](./api.md) | [日本語](./api.ja.md)

このドキュメントは arca-lb の API リファレンスです（`VirtualIP` / `LBCluster` CRD、Controller HTTPS REST API、Controller gRPC API）。

## VirtualIP CRD API (v2)

### リソース概要

| フィールド | 値 |
|----------|-----|
| API Group | `arca.io` |
| API Version | `v1alpha1` |
| Kind | `VirtualIP` |
| Short Name | `vip` |
| Scope | Namespaced |

### API バージョンとストレージ移行

現在の CRD は `arca.io/v1alpha1` のみを公開しており、このバージョンが
served version かつ Kubernetes storage version です。後継バージョンを
導入するまでは、`v1alpha1` を現在のストレージ契約として扱います。

beta または stable API を公開する前に、バージョン進化は次の方針に従います：

- サポート対象クラスタに `v1alpha1` object が残る可能性がある間は、
  `v1alpha1` を served のまま維持します。
- 次の API バージョンは `served: true` として追加し、storage version に
  する前に明示的な conversion test を追加します。
- schema または意味論の変更を lossless defaulting だけで扱えない場合は、
  conversion webhook を使用します。
- 既存フィールドの削除または rename は、deprecation period、conversion
  coverage、移行影響を説明する release note なしには行いません。
- `storage: true` を変更するのは、conversion path をデプロイし、storage
  migration 手順を文書化・検証した後に限定します。

### 用語

`VirtualIP` は Kubernetes リソース名としての正規名称です。この API では
`spec.address` が仮想 IP アドレス、backend の `address` が実サーバーの
アドレスを表します。`vip` kubectl short name、REST/legacy surface、
Octavia の `vip_address` は、同じ仮想 IP アドレスの概念を指します。
`monitorAddress` は別フィールドで、backend のヘルスチェック先としてのみ
使います。

### kubectl 使用例

```bash
# VIP の一覧表示
kubectl get vip
kubectl get vip -o wide

# VIP の作成
kubectl apply -f virtualip.yaml

# VIP ステータスの表示
kubectl get vip web-vip -o yaml

# VIP の削除
kubectl delete vip web-vip

# 変更の監視
kubectl get vip -w
```

### VirtualIP リソース

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip
  namespace: default
spec:
  address: "203.0.113.10"
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: "10.0.1.1"
      weight: 1
    - address: "10.0.1.2"
      weight: 1
  healthCheck:
    type: http
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
      method: GET
      expectedCodes: [200]
status:
  observedGeneration: 5
  healthyBackends: 2
  totalBackends: 2
  backends:
    - address: "10.0.1.1"
      healthy: true
      lastProbeTime: "2025-01-15T10:00:00Z"
    - address: "10.0.1.2"
      healthy: true
      lastProbeTime: "2025-01-15T10:00:00Z"
  conditions:
    - type: Ready
      status: "True"
      lastTransitionTime: "2025-01-15T09:00:00Z"
```

### Spec フィールド

#### VirtualIPSpec

| フィールド | 型 | 必須 | 説明 |
|----------|-----|------|------|
| `clusterRef` | string (DNS ラベル) | いいえ | 所属する `LBCluster` 名。省略時は `default`。作成後は変更不可。 |
| `address` | string (IP) | はい | 仮想 IP アドレス |
| `port` | int (1-65535) | はい | 仮想ポート番号 |
| `protocol` | string | はい | トランスポートプロトコル: `TCP` または `UDP` |
| `encapType` | string | いいえ | カプセル化タイプ: `GRE4`, `GRE6`, `L3DSR`, `NAT4`, `NAT6`。デフォルト: `L3DSR` |
| `dscp` | int (1-63) | いいえ | DSCP ベース L3DSR 用の任意 override。省略時は Agent の既定値を使用 |
| `backends` | []BackendSpec | いいえ | バックエンドサーバーのリスト |
| `healthCheck` | HealthCheckSpec | いいえ | ヘルスチェック設定 |

#### BackendSpec

| フィールド | 型 | 必須 | 説明 |
|----------|-----|------|------|
| `address` | string (IP) | はい | バックエンドサーバーの IP アドレス |
| `monitorAddress` | string (IP) | いいえ | ヘルスチェックだけに使う代替バックエンド IP アドレス。省略時は `address` を使います。 |
| `weight` | int (1-100) | いいえ | 希望するトラフィック重み。デフォルト: 1。正の不均等な weight も受け付けて backend spec に保存しますが、現在の VPP LB plugin 経路では metadata のみです。全 backend は weight なしで programming され、実トラフィック分散は重み付きになりません。 |

#### HealthCheckSpec

| フィールド | 型 | 必須 | 説明 |
|----------|-----|------|------|
| `type` | string | はい | プローブタイプ: `http`, `https`, `tcp`, `ping`, `tls-hello` |
| `intervalSeconds` | int (≥1) | いいえ | プローブ間隔。デフォルト: 5 |
| `timeoutSeconds` | int (≥1) | いいえ | 応答待ちの最大時間。デフォルト: 3 |
| `riseCount` | int (≥1) | いいえ | 健全と判定する連続成功回数。デフォルト: 3 |
| `fallCount` | int (≥1) | いいえ | 不健全と判定する連続失敗回数。デフォルト: 2 |
| `http` | HTTPHealthCheck | いいえ | HTTP/HTTPS 固有の設定 |
| `tcp` | TCPHealthCheck | いいえ | TCP/TLS-HELLO 固有の設定 |

注: ヘルスチェックの時間設定は、現在は秒単位の整数として保存・検証されます。現行 API/model では秒未満の interval/timeout は受け付けません。将来の API/model revision でミリ秒単位のヘルスチェック時間設定に対応する予定です。それまでは秒単位の値を指定してください。

#### HTTPHealthCheck

| フィールド | 型 | 必須 | 説明 |
|----------|-----|------|------|
| `port` | int (1-65535) | はい | ターゲットポート |
| `path` | string | いいえ | HTTP パス。デフォルト: `/` |
| `method` | string | いいえ | HTTP メソッド: `GET`, `HEAD`, `POST`。デフォルト: `GET` |
| `host` | string | いいえ | Host ヘッダーのオーバーライド |
| `headers` | map[string]string | いいえ | 追加の HTTP ヘッダー |
| `expectedCodes` | []int | いいえ | 成功を示す HTTP ステータスコード |
| `skipTLSVerify` | bool | いいえ | TLS 証明書検証のスキップ（HTTPS のみ） |

#### TCPHealthCheck

| フィールド | 型 | 必須 | 説明 |
|----------|-----|------|------|
| `port` | int (1-65535) | はい | TCP または TLS-HELLO 接続のターゲットポート |
| `send` | string | いいえ | TCP 接続後に送信するデータ。TLS-HELLO では無視されます。 |
| `expectedResponse` | string | いいえ | TCP 応答に期待する部分文字列。TLS-HELLO では無視されます。 |

### Status フィールド

#### VirtualIPStatus

| フィールド | 型 | 説明 |
|----------|-----|------|
| `observedGeneration` | int64 | Operator が観測した最新の generation |
| `healthyBackends` | int | 健全なバックエンドの数 |
| `totalBackends` | int | 設定されたバックエンドの総数 |
| `backends` | []BackendStatus | バックエンドごとのヘルスステータス |
| `conditions` | []Condition | 標準的な Kubernetes conditions（`Ready`、`HealthCheckReady`、`Serving`、`RouteAdvertised`、`DataPlaneReady`、`ConfigInSync`） |

Condition の変化は Operator から reason `<ConditionType>Changed` の Event として発行されます。アラートとの対応と復旧手順は [可観測性と運用手順](./observability.ja.md) を参照してください。

#### BackendStatus

| フィールド | 型 | 説明 |
|----------|-----|------|
| `address` | string | バックエンド IP アドレス |
| `healthy` | bool | バックエンドが健全かどうか |
| `lastProbeTime` | Time | 最新のプローブのタイムスタンプ |
| `message` | string | 人間が読めるメッセージ |

### 表示カラム

`kubectl get vip` 使用時：

| カラム | ソース |
|--------|--------|
| NAME | `metadata.name` |
| Address | `spec.address` |
| Port | `spec.port` |
| Protocol | `spec.protocol` |
| Healthy | `status.healthyBackends` |
| Total | `status.totalBackends` |
| Age | `metadata.creationTimestamp` |

## LBCluster CRD API (v2)

### リソース概要

| フィールド | 値 |
|----------|-----|
| API Group | `arca.io` |
| API Version | `v1alpha1` |
| Kind | `LBCluster` |
| Short Name | `lbc` |
| Scope | Cluster |

`LBCluster` は LB クラスタの所属ノード、許可 namespace、VIP 範囲を定義します。配置ルール、有効化ゲート、移行、Octavia からの配置指定は [複数 LB クラスタの一元管理](./multi-cluster.ja.md) を参照してください。

### LBCluster Spec フィールド

| フィールド | 型 | 必須 | 説明 |
|----------|----|------|------|
| `targetRef` | string (DNS ラベル) | いいえ | この LB クラスタを所有する DeploymentTarget。省略時は Operator の設定済み Kubernetes target に割り当て。作成後は変更不可。 |
| `nodes` | []string | はい | このクラスタに所属する Kubernetes ノード名。各ノードは最大 1 つの LBCluster に所属。 |
| `allowedNamespaces` | []string | いいえ | このクラスタに VIP を配置できる namespace。空はすべて許可。 |
| `vipRanges` | []string (CIDR) | いいえ | 許可する VIP の IPv4/IPv6 CIDR プレフィックス。空はすべて許可。 |

### LBCluster Status フィールド

| フィールド | 型 | 説明 |
|----------|----|------|
| `active` | bool | VIP を受け付け可能か（非 default は Agent capability ゲート待ち）。 |
| `totalNodes` / `readyNodes` | int | 設定ノード数と、Ready かつ新しいクラスタ対応 Agent Lease があるノード数。 |
| `vipCount` / `failedVIPCount` | int | 配置済み VIP 数と、配置不正または Ready 失敗の VIP 数。 |
| `nodeStatuses` | []LBClusterNodeStatus | ノードごとの Ready、Agent 登録/バージョン、最終確認時刻。 |
| `conditions` | []Condition | `Active`、`AllAgentsUpgraded`、`NodesReady`。 |

### 表示カラム

`kubectl get lbcluster` は `Active`、`Ready`、`Nodes`、`VIPs`、`Failed`、`Age` を表示します。

### LBCluster バリデーションルール

- `spec.targetRef` は指定時、有効な DNS ラベルで不変です。
- `spec.nodes` は非空・重複なしで、他の `LBCluster` とノードが重複してはいけません。
- `spec.allowedNamespaces` は有効な namespace 名で重複してはいけません。
- `spec.vipRanges` は有効な CIDR プレフィックスで重複してはいけません。
- `VirtualIP.spec.clusterRef` は不変で、存在して active なクラスタを参照し、namespace/範囲/競合ルールを満たす必要があります。

### VirtualIP バリデーションルール

CRD スキーマと任意の Admission Webhook が以下を検証します：

- `address` は有効な IP アドレスであること
- `port` は 1〜65535 の範囲であること
- `protocol` は `TCP` または `UDP` であること
- `encapType` は `GRE4`, `GRE6`, `L3DSR`, `NAT4`, `NAT6` のいずれかであること
- `dscp` は指定する場合 1〜63 の範囲であること
- バックエンドの `weight` は 1〜100 の範囲であること
- バックエンドの `address` は有効な IP アドレスであること
- ヘルスチェックの `type` は `http`, `https`, `tcp`, `ping`, `tls-hello` のいずれかであること
- ヘルスチェックの `type` が `http` または `https` の場合、`http` が必須であること
- ヘルスチェックの `type` が `tcp` または `tls-hello` の場合、`tcp` が必須であること
- ヘルスチェックの probe port は 1〜65535 の範囲であること
- ヘルスチェックの `timeoutSeconds` は `intervalSeconds` より小さいこと
- `clusterRef` は有効な DNS ラベルで、存在して active な `LBCluster` を参照し、namespace/範囲ポリシーを満たすこと。作成後は変更不可
- 同じ VIP アドレスを異なる LB クラスタに配置できない

### 使用例

#### L3DSR + HTTP ヘルスチェック

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 10.0.1.1
      weight: 1
    - address: 10.0.1.2
      weight: 1
    - address: 10.0.1.3
      weight: 50
  healthCheck:
    type: http
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
      method: GET
      expectedCodes: [200]
```

#### NAT4 + TCP ヘルスチェック

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: db-vip
spec:
  address: 203.0.113.20
  port: 3306
  protocol: TCP
  encapType: NAT4
  backends:
    - address: 10.0.2.1
      weight: 1
    - address: 10.0.2.2
      weight: 1
  healthCheck:
    type: tcp
    intervalSeconds: 10
    timeoutSeconds: 5
    riseCount: 2
    fallCount: 3
    tcp:
      port: 3306
```

#### TLS hello ヘルスチェック

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: tls-vip
spec:
  address: 203.0.113.25
  port: 443
  protocol: TCP
  encapType: NAT4
  backends:
    - address: 10.0.2.10
      weight: 1
  healthCheck:
    type: tls-hello
    intervalSeconds: 10
    timeoutSeconds: 5
    riseCount: 2
    fallCount: 3
    tcp:
      port: 443
```

#### GRE4 + Ping ヘルスチェック

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: dns-vip
spec:
  address: 203.0.113.30
  port: 53
  protocol: UDP
  encapType: GRE4
  backends:
    - address: 10.0.3.1
    - address: 10.0.3.2
  healthCheck:
    type: ping
    intervalSeconds: 3
    timeoutSeconds: 2
    riseCount: 2
    fallCount: 2
```

#### 最小構成（ヘルスチェックなし）

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: simple-vip
spec:
  address: 203.0.113.40
  port: 443
  protocol: TCP
  backends:
    - address: 10.0.4.1
    - address: 10.0.4.2
```

## Controller HTTPS REST API

中央 Controller（`arcalb-controller-v2`）は、Kubernetes なしで VirtualIP を管理する認証付き HTTPS REST API も提供します。Controller のクライアント CA による相互 TLS を使用し、クライアント証明書識別子からリソース所有元（`rest:<identity>`）を導出し、配置・所有元・リビジョン・冪等性を Operator インポートおよび gRPC 管理と共有します。

| メソッド | パス | 用途 |
| --- | --- | --- |
| `GET` | `/api/v1/revision` | 現在の設定リビジョン |
| `GET` | `/api/v1/vips` | VirtualIP 一覧（任意で `?cluster_ref=`） |
| `POST` | `/api/v1/vips` | 作成（`Idempotency-Key` 対応） |
| `GET` | `/api/v1/vips/{namespace}/{name}` | 取得 |
| `PUT` | `/api/v1/vips/{namespace}/{name}` | 更新（`resourceVersion`/`If-Match` 対応） |
| `DELETE` | `/api/v1/vips/{namespace}/{name}` | 削除（冪等） |
| `GET` | `/api/v1/vips/{namespace}/{name}/status` | Agent 状態の集約 |

リクエスト/レスポンス形式、状態 Condition、エラー対応、Octavia Controller モード、検証の詳細は [認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md) を参照してください。

## Controller gRPC API

Controller v2 は `api/proto/controller/v1/controller.proto` に定義された 2 つの mTLS gRPC サービスを提供します。

- **`ManagementService`**: Operator や `arcalbctl` が `DeploymentTarget`、`LBCluster`、`VirtualIP`、`AgentRegistration` を管理し、集約ステータスを取得するために使用します。
- **`AgentService`**: ステートレス Agent（`agent.source: controller`）が登録（Enroll）、双方向スナップショット/差分ストリーム、ACK/NACK 報告、ハートビート送信に使用します。

プロトコルの詳細は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md) および [Controller 高可用性と差分同期](./controller-availability.ja.md) を参照してください。
