# Controller、ストレージインターフェース、専用 etcd（v0.16.0）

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
- v0.16 では既存の Operator/Agent の CRD watch 経路が引き続き本番サポート対象です。v0.18 で Agent を Controller 配信へ移行し、Agent のローカル DB を廃止します。

## ストレージ API

`internal/controller/store` は target、LB cluster、VirtualIP、Agent 登録、レポートと、原子的な `Commit(ChangeSet)`・リビジョン watch を定義します。

- `GetRevision` / `List*` はバックエンド障害時にエラーを返します。空リストは読み取り成功時のみ返すため、etcd の読み取り失敗を全 VIP の意図的な削除と誤認しません。
- `Commit` は変更と次のリビジョンを 1 つの etcd トランザクションで書き込みます。同一内容の書き込みは no-op でリビジョンを進めません。
- 設定変更（target、LB cluster、VirtualIP）はリビジョンを進めて watcher に通知します。Agent 登録・レポート更新は設定リビジョンを進めません。
- `ImportSnapshot` は所有元のスナップショットを原子的にインポートします。別所有元のリソースは上書き・削除せず、繰り返しインポートしてもリビジョンは増えません。
- etcd の既定プレフィックスは `/arca-lb/controller/v1` で、旧 v1 の `/arca-lb` レイアウトとは分離しています。

テスト用に同じ API を実装したインメモリバックエンド（`internal/controller/store/memory`）があります。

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
| `storage.type` | v0.16 では `etcd` |
| `storage.etcd.endpoints` | 専用 arca-lb etcd エンドポイント |
| `storage.etcd.keyPrefix` | 既定 `/arca-lb/controller/v1` |
| `storage.etcd.tls` / 証明書 | etcd クライアント TLS |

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

専用 etcd に対する実 etcd 統合テストは次のように実行します：

```bash
docker run -d --rm --name arcalb-etcd-test -p 23790:2379 \
  quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd \
  --name test --advertise-client-urls http://0.0.0.0:2379 \
  --listen-client-urls http://0.0.0.0:2379
ETCD_ENDPOINTS=http://127.0.0.1:23790 \
  go test -tags=integration -count=1 \
  ./internal/controller/store/etcd/... ./internal/controller/v2/server/...
```

## 制限事項

- PostgreSQL/MySQL バックエンドは v0.17 で予定しています。
- v0.16 では Agent は CRD watch とローカル bbolt store を引き続き使用します。v0.18 で Controller ストリームへ移行し、ローカル DB を廃止します。
- アクティブ・アクティブ Controller と差分同期は v0.19 で予定しています。
- 専用 etcd のバックアップ・リストアと証明書ローテーション手順は v0.23 で拡充します。
