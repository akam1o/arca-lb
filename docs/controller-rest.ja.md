# 認証付き Controller REST API と Octavia 直接連携（v0.22.0）

[English](./controller-rest.md) | [日本語](./controller-rest.ja.md)

v0.22.0 では、中央 Controller に認証付き HTTPS REST API を追加し、Octavia
プロバイダードライバーに Controller モードを追加しました。OpenStack Octavia
と REST クライアントは、Kubernetes や Operator を介さずに VirtualIP の作成・
更新・削除・状態照会を行えます。

## アーキテクチャ

```text
Octavia API ── octavia-arca-driver ──┐
                                     │ HTTPS + mTLS（クライアント証明書）
REST クライアント ── curl など ──────┤
                                     ▼
                         arca-lb-controller-v2
                            │              │
               Storage API  │              │ AgentService（mTLS gRPC）
                            ▼              ▼
                       etcd / SQL       ステートレス Agent
                                        （VM・BareMetal・Kubernetes）
```

- REST API は `arcalb-controller-v2` が既存の `ManagementService` /
  `AgentService` gRPC と並べて提供します。
- REST リクエストは、配置検証・所有元検査・リビジョン・冪等性を gRPC 管理
  および Operator の `ImportSnapshot` と共有します。
- Octavia ドライバーは `connection_mode = controller` で Kubernetes CRD
  操作ではなく REST API を利用します。既存の Kubernetes モードが既定です
  （`connection_mode = kubernetes`）。

## 認証と所有元

REST リスナーは Controller の gRPC サーバ証明書・鍵・クライアント CA
（`grpc.certFile`、`grpc.keyFile`、`grpc.clientCAFile`）を再利用し、すべての
接続で相互 TLS を必須とします。

クライアント識別子は gRPC サービスと同じ順序で検証済み証明書から取得します
（URI SAN、DNS SAN、Common Name の順）。

```yaml
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator

rest:
  # 空にすると REST サーバを無効化します。
  listenAddress: ":9444"
  # 任意のクライアント証明書識別子の許可リスト。空の場合は
  # grpc.clientCAFile で署名された任意の証明書を許可します。
  allowedIdentities:
    - octavia-driver
    - rest-client
```

REST で管理される VirtualIP の所有元は、認証済み識別子から
`rest:<identity>`（例: `rest:octavia-driver`）として導出されます。REST
識別子には `authorization.targetPolicies` も適用されます。ポリシーが設定
されている場合、識別子は許可された展開先 target の VIP のみ作成・更新・
削除・一覧できます（[Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md)
を参照）。クライアント
は別の所有元を指定できません。別所有元からの更新・削除は `403` で拒否され、
既定の `management` 所有元を使う gRPC 管理リクエストも REST/Octavia 所有の
VirtualIP を変更できません。Operator インポートは `kubernetes` 所有元を保持し、
別所有元のリソースを上書きせず競合を返します。

Operator・Octavia・REST には同じ配置ルールが適用されます。

- `clusterRef` の LBCluster が存在すること
- 設定されている場合、namespace が `allowedNamespaces` に含まれること
- 設定されている場合、VIP アドレスが `vipRanges` に含まれること
- VIP アドレスが別クラスタと競合しないこと
- `spec.clusterRef` が作成後に不変であること
- LBCluster のノード重複が Controller で拒否されること

## エンドポイント

すべてのエンドポイントは相互 TLS の HTTPS で提供されます。

| メソッド | パス | 説明 |
| --- | --- | --- |
| `GET` | `/healthz` | 生存確認 |
| `GET` | `/readyz` | ストレージ準備確認 |
| `GET` | `/api/v1/revision` | 現在の Controller 設定リビジョン |
| `GET` | `/api/v1/vips` | VirtualIP 一覧（任意で `?cluster_ref=NAME`） |
| `POST` | `/api/v1/vips` | VirtualIP 作成（冪等な再試行に対応） |
| `GET` | `/api/v1/vips/{namespace}/{name}` | VirtualIP 取得 |
| `PUT` | `/api/v1/vips/{namespace}/{name}` | VirtualIP 置換 |
| `DELETE` | `/api/v1/vips/{namespace}/{name}` | VirtualIP 削除（冪等） |
| `GET` | `/api/v1/vips/{namespace}/{name}/status` | Agent 状態の集約結果を照会 |

### リクエスト形式

`POST` と `PUT` は Octavia ドライバーが使う Kubernetes 互換の VirtualIP 形式を
受け付けます。`apiVersion` と `kind` は任意です。未知の JSON フィールドは拒否
します。

```json
{
  "apiVersion": "arca.io/v1alpha1",
  "kind": "VirtualIP",
  "metadata": {
    "name": "web",
    "namespace": "default",
    "resourceVersion": "12",
    "annotations": {
      "arca.io/octavia-listener-id": "22222222-2222-4222-8222-222222222222"
    }
  },
  "spec": {
    "clusterRef": "vm-edge",
    "address": "10.82.0.102",
    "port": 80,
    "protocol": "TCP",
    "encapType": "GRE4",
    "backends": [
      {"address": "10.80.0.11", "weight": 1},
      {"address": "10.80.0.12", "weight": 1}
    ],
    "healthCheck": {
      "type": "http",
      "intervalSeconds": 2,
      "timeoutSeconds": 1,
      "riseCount": 1,
      "fallCount": 2,
      "http": {"port": 80, "path": "/healthz", "method": "GET", "expectedCodes": [200]}
    }
  }
}
```

- `metadata.annotations` は Controller ストアに保存され、REST と gRPC の
  一覧・取得で返されます。Octavia ドライバーはリスナー・プール・メンバー・
  ヘルスモニターの対応付けに利用します。
- `PUT` で `metadata.annotations` を省略すると既存アノテーションを保持し、
  マップを指定すると保存済みアノテーションを置換します。
- `metadata.resourceVersion`（または `If-Match` ヘッダー）で楽観的排他制御を
  有効にできます。古い値は `409` を返します。

### レスポンス形式

```json
{
  "apiVersion": "arca.io/v1alpha1",
  "kind": "VirtualIP",
  "metadata": {
    "name": "web",
    "namespace": "default",
    "generation": 7,
    "resourceVersion": "12",
    "annotations": {"arca.io/octavia-listener-id": "..."}
  },
  "owner": "rest:octavia-driver",
  "revision": 12,
  "spec": {"...": "..."},
  "status": {
    "observedGeneration": 7,
    "healthyBackends": 2,
    "totalBackends": 2,
    "ready": true,
    "backends": [{"address": "10.80.0.11", "healthy": true}],
    "agents": [
      {
        "agentUuid": "...",
        "targetRef": "vm-site",
        "nodeName": "lb03",
        "revision": 12,
        "status": "APPLY_STATUS_APPLIED",
        "fresh": true,
        "lastSyncTime": "2026-12-27T04:50:00Z",
        "statusAgeSeconds": 0
      }
    ],
    "conditions": [
      {"type": "Ready", "status": "True", "reason": "Configured", "observedGeneration": 7},
      {"type": "Serving", "status": "True", "reason": "Synced", "observedGeneration": 7},
      {"type": "RouteAdvertised", "status": "True", "reason": "Synced", "observedGeneration": 7},
      {"type": "DataPlaneReady", "status": "True", "reason": "Synced", "observedGeneration": 7}
    ]
  }
}
```

`metadata.generation` はこの VirtualIP または所属 LBCluster に影響した最新の
設定リビジョンです。`status.observedGeneration` はクラスタの Agent が現在の
設定を報告して初めてその値に到達します。変更が保留中の間は `status.ready` が
`false` で `observedGeneration` が `generation` より遅れるため、Octavia の状態
監視は Agent が収束するまで一時的なプロビジョニングエラーをスキップします。
古い Agent レポートは `Unknown` / `AgentStatusExpired` の同期 Condition となり、
ドライバーは degraded な operating status に対応付けます。適用失敗は
`ApplyFailed` になります。

### 冪等性と再試行

- `POST /api/v1/vips` は任意の `Idempotency-Key` ヘッダーを受け付けます。
  同じキー・所有元・名前・spec・アノテーションの再送は元のリビジョンで `200`
  を返します。異なる変更でキーを再利用すると `409` になります。
- 同じ名前・所有元・spec・アノテーションでの作成再試行も冪等です（`200`）。
  同じ名前で設定が異なる場合は `409`、別所有元の場合は `403` になります。
- 古い `resourceVersion`/`If-Match` を伴う `PUT` は `409` を返します。事前条件
  なしの場合は、所有元と配置を再検証しながら compare-and-swap 競合を再試行
  します。
- `DELETE` は存在する場合も削除済みの場合も `204` を返します。別所有元の VIP
  の削除は `403` です。

### エラー対応

| HTTP ステータス | 意味 |
| --- | --- |
| `200` | 読み取り・更新・冪等再送の成功 |
| `201` | VirtualIP 作成成功 |
| `204` | VirtualIP 削除成功（または既に存在しない） |
| `400` | 不正な JSON/spec または配置検証失敗 |
| `401` | クライアント証明書なし・不正 |
| `403` | `rest.allowedIdentities` にない識別子、または別所有元の変更 |
| `404` | VirtualIP が存在しない |
| `409` | 設定重複、古いリビジョン、冪等キー再利用 |
| `413` | リクエストボディが 1 MiB 超過 |

## curl の例

```bash
curl --cacert /etc/arca-lb/rest/ca.crt \
  --cert /etc/arca-lb/rest/rest-client.crt \
  --key /etc/arca-lb/rest/rest-client.key \
  -H 'Content-Type: application/json' \
  -H 'Idempotency-Key: create-web-1' \
  --data-binary @web-vip.json \
  https://controller.example.test:9444/api/v1/vips

curl --cacert /etc/arca-lb/rest/ca.crt \
  --cert /etc/arca-lb/rest/rest-client.crt \
  --key /etc/arca-lb/rest/rest-client.key \
  https://controller.example.test:9444/api/v1/vips/default/web/status
```

## Controller モードの Octavia ドライバー

ドライバーが Kubernetes ではなく Controller REST API を呼び出すように設定
します。

```ini
[driver_arca]
connection_mode = controller
controller_endpoint = https://controller.example.test:9444
controller_ca_file = /etc/octavia/controller-ca.crt
controller_cert_file = /etc/octavia/octavia-driver.crt
controller_key_file = /etc/octavia/octavia-driver.key
controller_timeout = 10

namespace = default
default_encap_type = GRE4
default_dscp = 10
default_cluster_ref = vm-edge
status_sync_interval = 10
```

ドライバーの証明書識別子（例: `octavia-driver`）は `rest.allowedIdentities` に
含める必要があります（リストが空の場合は CA 署名済み証明書を許可します）。
作成される VirtualIP の所有元は `rest:octavia-driver` です。ドライバーは
Octavia のロードバランサー ID とリスナー ID から決定的な VirtualIP 名を生成し、
作成再試行では決定的な `Idempotency-Key` を送信し、Octavia の operating status
更新のために Controller REST の状態をポーリングします。

ドライバーの対応付けの詳細は [OpenStack Octavia 連携](./octavia.ja.md)、
状態の切り分けは [Octavia 運用ガイド](./octavia-operations.ja.md) を参照して
ください。

## 検証

自動テストで以下を確認します。

- REST の mTLS 認証、許可識別子の強制、CRUD、状態照会、アノテーション、
  作成/削除の冪等再試行、冪等キー再利用拒否、古い `resourceVersion` 競合
- REST 識別子・gRPC 管理・Operator `ImportSnapshot` の別所有元更新/削除拒否、
  および不変 `clusterRef` と配置拒否の共通化
- Octavia ドライバーの Controller モードクライアントと状態監視テスト

Proxmox 受け入れ試験（`test/e2e/proxmox/rest-octavia-tests.sh`）は
Kubernetes なしで実行します。Controller パッケージを外部 etcd と 2 台の VM
Agent で起動し、REST の CRUD・所有元・再試行・状態を確認した後、実際の
Octavia ドライバーを Controller REST API に対して実行し、VPP/FRR/BGP と
GRE4 通信を両バックエンドで検証します。作成再試行、メンバー/ヘルスモニター
更新、別所有元拒否、削除クリーンアップも確認します。
[E2E 検証環境](./e2e-lab.ja.md) を参照してください。
