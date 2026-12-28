# Controller、ストレージインターフェース、専用 etcd

[English](./controller-v2.md) | [日本語](./controller-v2.ja.md)

このドキュメントは v0.16.0 の Controller 基盤について説明します。共通ストレージ API、専用 arca-lb etcd バックエンド、DeploymentTarget と AgentRegistration、Operator による CRD インポート、mTLS の双方向 gRPC Agent ストリームを扱います。

v0.16 の Controller は旧 v1 Controller（`cmd/arcalb-controller` / `internal/controller/{api,config,grpc,auth}`）と別に実装しています。新しいバイナリは `arcalb-controller-v2` で、旧 v1 のワイヤー互換性は凍結したままです。

## アーキテクチャ

```
Operator / 管理クライアント ── mTLS ManagementService ──┐
                                                       ▼
                                          arca-lb-controller-v2
                                             │              │
                                Storage API │              │ AgentService（双方向 gRPC）
                                             ▼              ▼
                               専用 etcd                Agent（mTLS 識別子 + UUID）
                               /arca-lb/controller/v1
```

- Controller は配置検証、リビジョン付き設定、Agent 登録・認証、スナップショット配信、ACK/NACK、ハートビート状態を管理します。
- ストレージは `internal/controller/store.Store` 経由でのみアクセスします。etcd 実装（`internal/controller/store/etcd`）は専用 arca-lb etcd クラスタとキープレフィックスを使い、Kubernetes 内部の etcd にはアクセスしません。
- v1.0.0 では新規導入にステートレス Agent（`agent.source: controller`）による Controller モードを推奨しており、既存の単一クラスタ向けには Kubernetes Direct の CRD watch（`agent.source: kubernetes`）も引き続きサポートしています。詳細は [ステートレス Controller ストリーム Agent](./stateless-agent.ja.md) を参照してください。

## ストレージ API

`internal/controller/store` は target、LB cluster、VirtualIP、Agent 登録、レポートと、原子的な `Commit(ChangeSet)`・リビジョン watch を定義します。

- `GetRevision` / `List*` はバックエンド障害時にエラーを返します。空リストは読み取り成功時のみ返すため、etcd の読み取り失敗を全 VIP の意図的な削除と誤認しません。
- `Commit` は変更と次のリビジョンを 1 つの etcd トランザクションで書き込みます。同一内容の書き込みは no-op でリビジョンを進めません。
- 設定変更（target、LB cluster、VirtualIP）はリビジョンを進めて watcher に通知します。Agent 登録・レポート更新は設定リビジョンを進めません。
- `ImportSnapshot` は所有元のスナップショットを原子的にインポートします。別所有元のリソースは上書き・削除せず、繰り返しインポートしてもリビジョンは増えません。
- `Commit` は `ExpectedRevision` による compare-and-swap と `IdempotencyKey` による冪等性に対応します。同じキーと同じ変更の再送は元のリビジョンを `Idempotent=true` で返し、同じキーで異なる変更は `ErrConflict` で失敗します。不正なバッチは変更を適用する前に拒否します。
- 設定リビジョンごとに `ChangeRecord` を履歴に保存します。`ListChanges` はページ分割されたリビジョン順の履歴を返し、`ChangesSince` は全ページを取得します。`PruneChanges` は古い履歴を削除し、削除済み範囲の要求は `ErrHistoryLost` を返すため、呼び出し側は全量スナップショットで再構築できます。
- etcd の既定プレフィックスは `/arca-lb/controller/v1` で、旧 v1 の `/arca-lb` レイアウトとは分離しています。

テスト用に同じ API を実装したインメモリバックエンド（`internal/controller/store/memory`）があります。

## PostgreSQL・MySQL（v0.17.0）

`internal/controller/store/sqlstore` は database/sql を通じて MySQL と PostgreSQL で同じ Store 契約を実装し、`internal/controller/store/sqlstore/migrations/` に方言別の埋め込みマイグレーションを持ちます。

- 設定行、リビジョン行、変更履歴行、冪等性行、Agent/状態行を 1 つの SQL トランザクションで確定します。失敗や CAS 競合は全変更をロールバックするため、失敗した変更はリビジョンを進めず Agent にも届きません。
- リビジョン行の `SELECT ... FOR UPDATE` で同時書き込みを直列化し、競合する compare-and-swap の片方だけが成功します。
- スキーママイグレーションは `schema_migrations` に記録され、冪等です。再実行しても設定・リビジョン・履歴を保持します。複数の Controller レプリカが同じ新規データベースへ同時に起動した場合は、dialect ごとの advisory lock でマイグレーションを直列化します。
- Watch はリビジョン順の履歴をポーリングして全リビジョンを通知します。watcher が遅れている間に履歴が削除された場合は `ErrHistoryLost` を通知し、Controller は全量スナップショットを送って復旧します。
- `storage.type` は `etcd`、`mysql`、`postgres` を受け付け、SQL バックエンドは構造化接続設定または明示 `dsn`、パスワードファイル、接続プール、`watchPollInterval` に対応します。

`internal/controller/store/testsuite` の共通適合テストを memory、etcd、MySQL、PostgreSQL で実行します。冪等インポート/所有元保持、CAS 競合、失敗バッチの原子性、冪等再送/キー再利用拒否、履歴ページ分割とリビジョン順通知、履歴欠落検知と全量フォールバック、冪等なスキーママイグレーションを検証します。実バックエンド統合テストは `-tags=integration` と `ETCD_ENDPOINTS`、`MYSQL_DSN`、`POSTGRES_DSN` で実行します。

## DeploymentTarget と AgentRegistration

- `DeploymentTarget` は `name`、`type`（`Kubernetes`、`BareMetal`、`VM`）、`region`、`owner` を保持します。
- `LBCluster` は `targetRef`、`nodes`、`allowedNamespaces`、`vipRanges`、`active`、`owner` を保持します。CRD の `LBCluster.spec.targetRef` は任意かつ不変で、省略時は Operator が設定した既定の Kubernetes target（`--controller-target-name`、既定 `kubernetes`、`--controller-target-type`、既定 `kubernetes`、`--controller-target-region`、既定空）に割り当てます。
- `AgentRegistration` は不変の `agentUUID` を `targetRef`、`clusterRef`、`nodeName`、mTLS の `authIdentity`、バージョン、capability に結び付けます。
- インポート時は既存の `VirtualIP.spec.clusterRef` を保持し、未設定値は `default` に割り当てます。明示的な `default` LBCluster CRD がない旧環境では、Operator が他クラスタに属さない Kubernetes ノードから暗黙の `default` クラスタを生成します。

## Operator による CRD インポート

Operator を `--controller-endpoint` 付きで起動すると、`LBCluster` と `VirtualIP` CRD を監視し、完全かつ prune 付きの `ManagementService.ImportSnapshot`（`source=kubernetes`）を送信します：

```text
--controller-endpoint=controller.example.test:9443
--controller-cert-file=/etc/arca-lb/operator/client.crt
--controller-key-file=/etc/arca-lb/operator/client.key
--controller-ca-file=/etc/arca-lb/operator/ca.crt
--controller-target-name=kubernetes
--controller-target-type=kubernetes
--controller-target-region=tokyo
```

Operator は mTLS を使用し、`grpc.managementIdentities` に列挙された識別子で認証する必要があります。インポートは CRD 変更時と定期的（既定 30 秒）に実行されます。同じ CRD を再適用してもリビジョンは進みません。

## Agent gRPC プロトコル

protobuf 定義は `api/proto/controller/v1/controller.proto`、生成パッケージは `pkg/controllerapi/v1` です。

### 登録（Enroll）

`AgentService.Enroll` はクライアント証明書を認証し、URI SAN（優先）、DNS SAN、CN の順で識別子を取得します。次を検証します。

- target が存在する
- LB cluster が存在し、その target に属し、node を含む
- UUID 登録が既にある場合、同じ mTLS 識別子に結び付いている

登録は不変の Agent UUID を返し、証明書識別子に結び付けます。別の証明書が同じ UUID を提示すると `PermissionDenied` で拒否します。

### 双方向ストリーム

`AgentService.Stream` は Agent 起点です。最初のメッセージは Agent UUID と最終適用リビジョンを含む `AgentHello` です。

1. Controller はクライアント証明書識別子を登録済み `authIdentity` と照合し、target/cluster/node 所属を検証します。
2. 登録クラスタのポリシーと、`clusterRef` が一致する VirtualIP だけを含む初期全量 `ConfigSnapshot` を送信します。
3. コミットされた設定変更はそのクラスタ向けの新しい全量スナップショットを送信します。スナップショット読み取りに失敗した場合は再試行可能な `ControllerError` を送り、空スナップショットは送りません。全 VIP の意図的な削除では空スナップショットを送ります。
4. Agent はリビジョンと `APPLIED` または `FAILED`、エラー理由を含む `ApplyResult` を送ります。Controller はリビジョン別結果を保存して `ApplyAck` を返し、未知または未送信のリビジョンは拒否します。
5. Agent は適用リビジョンを含む `AgentHeartbeat` を送ります。Controller は現在リビジョンと再同期要否を含む `HeartbeatAck` を返します。
6. Agent レポートは UUID ごとに保存され、ストリームは自分のレポートだけを更新できます。Agent 証明書は `ManagementService` を呼べず、各ストリームは自クラスタの設定だけを受信します。

## 設定

`deploy/config/controller-v2.yaml` を参照してください。主な設定：

| 設定 | 説明 |
| --- | --- |
| `grpc.listenAddress` | gRPC 待ち受けアドレス（既定 `:9443`） |
| `grpc.certFile` / `grpc.keyFile` | Controller サーバ証明書・鍵 |
| `grpc.clientCAFile` | Agent/Operator クライアント証明書を検証する CA |
| `grpc.managementIdentities` | `ManagementService` を呼べる mTLS 識別子 |
| `rest.listenAddress` | HTTPS REST 待ち受けアドレス。空で無効（例 `:9444`） |
| `rest.allowedIdentities` | REST を許可するクライアント証明書識別子の任意リスト |
| `authorization.targetPolicies` | 識別子ごとの展開先 target 認可リスト（任意） |
| `metrics.listenAddress` | 任意の Prometheus メトリクス待ち受けアドレス。空で無効（例 `127.0.0.1:9100`） |
| `metrics.path` | メトリクス HTTP パス（既定 `/metrics`、`/` で始まる必要あり） |
| `storage.type` | `etcd`、`mysql`、`postgres` |
| `storage.etcd.endpoints` | 専用 arca-lb etcd エンドポイント |
| `storage.etcd.keyPrefix` | 既定 `/arca-lb/controller/v1` |
| `storage.etcd.tls` / 証明書 | etcd クライアント TLS |
| `storage.mysql.*` / `storage.postgres.*` | SQL 接続設定または `dsn`、パスワードファイル、TLS/SSL、プール、`watchPollInterval` |

任意のメトリクスリスナーはプロセス/Go メトリクス、ストレージコミット時間・エラー・可用性、配信レイテンシ、Agent ごとの NACK、最終同期/ハートビート時刻、受理した Agent 適用結果（applied/NACK）を公開します。loopback または管理用アドレスに bind し、保護された経路からのみ scrape してください。メトリクス名は [Observability and Operations](./observability.ja.md)、測定したストレージ書き込み・配信レイテンシは [v0.24 Controller 回帰結果](./performance.ja.md#v0240-controller-回帰テスト) を参照してください。

起動：

```bash
./bin/arcalb-controller-v2 --config deploy/config/controller-v2.yaml
```

## 検証

自動テストで以下を確認しています。

- ストレージの冪等インポート、所有元保持、リビジョン付き watch、読み取り失敗と意図的な空 VIP 集合の区別
- 実 etcd 統合テスト（`-tags=integration`、`ETCD_ENDPOINTS`）での再起動後の永続化と、Controller 再起動後の同一配置再構築
- 登録、初期全量スナップショット、リビジョン別 ACK/NACK、ハートビートと再同期指示
- ノードなりすまし、別クラスタ向け ManagementService アクセス、他 Agent の status 書き込み拒否
- Operator インポートで `targetRef` 未設定を設定済み Kubernetes target に割り当てつつ、`clusterRef`・所有元・active 状態を保持し、旧 VIP 用の暗黙 `default` クラスタも生成

専用 etcd、MySQL、PostgreSQL に対する実バックエンド統合テストは次のように実行します：

```bash
docker run -d --rm --name arcalb-etcd-test -p 23790:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd \
  --name test --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
ETCD_ENDPOINTS=http://127.0.0.1:23790 \
MYSQL_DSN='root:root@tcp(127.0.0.1:13306)/arcalb_test?parseTime=true' \
POSTGRES_DSN='postgres://arcalb:arcalb@127.0.0.1:15432/arcalb_test?sslmode=disable' \
  go test -tags=integration -count=1 \
  ./internal/controller/store/etcd/... ./internal/controller/store/mysql/... \
  ./internal/controller/store/postgres/... ./internal/controller/v2/server/...
```

同じ共通テスト（`internal/controller/store/testsuite`）を 3 つの実バックエンドすべてで実行し、競合する CAS の片方だけが成功すること、失敗バッチが適用されないこと、履歴のページ分割/順序、履歴欠落時の全量フォールバック、スキーママイグレーションの冪等性を確認します。MySQL/PostgreSQL の再接続テストでは設定と履歴が再接続後も保持されることも確認します。

## 制限事項

- v0.18 でステートレスな Controller ストリーム Agent ソース（`agent.source: controller`）を追加しました。段階移行のため CRD watch ソースも利用できます。[ステートレス Controller ストリーム Agent](./stateless-agent.ja.md) を参照してください。
- v0.19 で Active-Active Controller、セッション epoch、差分同期を追加しました。[Controller 高可用性と差分同期](./controller-availability.ja.md) を参照してください。
- v0.20 で管理 RPC（`UpsertLBCluster`、`DeleteLBCluster`、`ListLBClusters`、`UpsertVirtualIP`、`DeleteVirtualIP`、`ListVirtualIPs`）、`arcalbctl`、systemd パッケージを追加しました。[ベアメタル・VM への展開](./bare-metal-vm.ja.md) を参照してください。
- v0.21 で複数 Kubernetes クラスタの横断管理、Agent のみの Helm 導入、Status 鮮度、削除反映を追加しました。[複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。
- v0.22 で認証付き Controller REST API（`rest.listenAddress`）と Kubernetes 不要の Octavia Controller モードを追加しました。[認証付き Controller REST API と Octavia 直接連携](./controller-rest.ja.md) を参照してください。
- v0.23 で target 単位の認可、Agent 証明書更新・失効・廃止、リストア照合と古いスナップショット防止、バージョン/CRD 互換性方針を追加しました。[互換性、バージョンスキュー、アップグレード方針](./compatibility.ja.md)、[バックアップ、リストア、照合](./backup-restore.ja.md)、[Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md) を参照してください。
- v0.24 で任意の Controller Prometheus メトリクスと etcd/PostgreSQL/MySQL の 10 分 Controller 回帰テストを追加しました。[性能・スケーラビリティ検証](./performance.ja.md) と [E2E 検証環境](./e2e-lab.ja.md) を参照してください。
- 専用 etcd のバックアップ・リストアと証明書ローテーション手順は v0.23 で拡充します。
