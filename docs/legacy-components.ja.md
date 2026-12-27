# 旧 v1 コンポーネントと廃止計画

[English](./legacy-components.md) | [日本語](./legacy-components.ja.md)

このドキュメントでは、リポジトリに残っている旧 v1 Controller、REST API v1、
gRPC 設定同期、旧 VPP Syncer のコードを棚卸しし、現在の v2 Operator + Agent
CRD 経路と区別したうえで、互換性の維持範囲と削除手順を具体的に定義します。
このレビューはドキュメントのみで、コードは変更しません。

## v0.27.0 / v1.0.0 の配布・サポート範囲

- 旧 v1 Controller（`cmd/arcalb-controller`）、REST API v1、gRPC `ConfigSync`、
  旧 v1 Agent パッケージは v0.27.0 / v1.0.0 のリリースパッケージ/コンテナイメージに
  **同梱せず**、新規・更新後の本番環境（v1.0.0 を含む）では**サポートしません**。
- リリースパッケージは `arcalb-controller-v2` + `arcalbctl`（Controller
  パッケージ）と v2 `arcalb-agent`（Agent パッケージ）を同梱します。イメージは
  Operator、Controller v2、Agent v2 のみです。
- 旧ソースは履歴用テストと移行参照のためにリポジトリへ残します。`make build` が
  テスト用にローカル `bin/arcalb-controller` を生成する場合がありますが、リリース
  成果物ではなく、新機能やセキュリティ修正の対象外です。
- 新規導入は Controller v2（推奨）または Kubernetes CRD/Operator 経路を使用して
  ください。旧 v1 環境は v1.0.0 サポートを宣言する前に、スナップショットインポート
  と Agent 移行で Controller v2 へ移行する必要があります。
- 以下の v0.9/v0.10 削除計画は履歴です。実際のソース削除は将来のメジャー
  バージョン判断と廃止予告が必要です。

## v0.16 Controller（旧 v1 と別の新実装）

v0.16 の Controller（`cmd/arcalb-controller-v2`、`internal/controller/v2/**`、`internal/controller/store/**`、`pkg/controllerapi/v1`）は、専用 arca-lb etcd バックエンドと mTLS Agent ストリームを備えた新しい実装です。下記の旧 v1 Controller とは分離しています。詳細は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md) を参照してください。

## 現在の v2 経路（サポート対象）

サポート対象のデプロイ経路は Kubernetes CRD/Operator/Agent スタックです：

- `cmd/operator/main.go` と `internal/operator/**`（VirtualIP controller と
  任意の admission webhook）
- `api/v1alpha1/**` と `config/crd/bases/**`
- `cmd/arcalb-agent/main.go`
- `internal/agent/watcher/**`（Informer ベースの VirtualIP 監視）
- `internal/agent/config/v2_config.go` と `internal/agent/config/yaml.go`
  （`LoadV2Config`。`yaml.go` は v1 設定と共有する strict YAML ヘルパー）
- `internal/agent/dataplane/**`（`DataPlane` interface、VPP/Noop 実装）
- `internal/agent/reconciler/v2_reconciler.go`（VIP ごとの v2 reconciler）
- `internal/agent/healthcheck/v2_engine.go`、`v2_prober.go`、
  `probe_target.go`、`tls_config.go`（v2 health engine と prober）
- `internal/agent/routing/**`（v2 FRR/Noop router）
- `internal/agent/rollout/**`（Lease ベースの rollout 直列化）
- `internal/agent/status/**`（VirtualIP status updater と集約）
- `internal/agent/store/**`（v2 Agent 状態の bbolt store）
- `internal/virtualip/validation/**`
- `internal/pkg/otel/**`
- `config/manager/manager.yaml`、`config/agent/daemonset.yaml`、
  `config/agent-no-frr/daemonset.yaml`、`config/rbac/**`
- `deploy/docker/Dockerfile.operator`、`deploy/docker/Dockerfile.agent`、
  `deploy/config/agent.example.yaml`
- `deploy/kubernetes/README.md`（v1 controller/gRPC manifest は削除済みで
  v2 ではデプロイしないことを明記）

## 旧 v1 の棚卸し

### Controller バイナリと設定

| パス | 内容 | 参照 / 呼び出し元 |
|------|------|------------------|
| `cmd/arcalb-controller/main.go` | 旧 v1 controller のエントリポイント。controller 設定を読み込み、etcd/MySQL datastore を開き、REST API v1 と gRPC ConfigSync サーバーを起動 | `Makefile` の `build` ターゲットでビルド（`CONTROLLER_BIN := bin/arcalb-controller`、`go build ./cmd/arcalb-controller`）。デフォルト設定は `deploy/config/controller.yaml` |
| `cmd/arcalb-controller/main_test.go` | controller の起動/停止テスト | 単体テストのみ |
| `deploy/config/controller.yaml` | 開発用デフォルト controller 設定（`server`、`datastore`、`grpc`、`log`） | `cmd/arcalb-controller` と `cmd/arcalb-controller/main_test.go` が読み込み |
| `internal/controller/config/**`（`config.go`、`yaml.go`、テスト） | controller 設定スキーマ、デフォルト、secret ファイル読み込み、検証、`ToDataStoreConfig` | `cmd/arcalb-controller`、`internal/controller/api`、`internal/controller/grpc`、`test/integration/controller_agent_test.go` が import |
| `internal/controller/api/**`（`server.go`、`vip_handlers.go`、`backend_handlers.go`、`errors.go`、テスト） | REST API v1 サーバー（`/healthz`、`/readyz`、`/api/v1/vips`、`/api/v1/backends`、`/api/v1/revision`） | `cmd/arcalb-controller` が import。`internal/controller/api/*_test.go` でテスト。`test/integration/e2e_test.go` が HTTP で呼び出し |
| `internal/controller/auth/**`（`api_key.go`、テスト） | REST/gRPC の API key 比較 | `internal/controller/api` と `internal/controller/grpc` が import |
| `internal/controller/grpc/**`（`server.go`、`auth.go`、`sync_service.go`、テスト） | gRPC `ConfigSync` サーバー（`GetConfig`、`WatchConfig`、`RegisterAgent`、`Heartbeat`） | `cmd/arcalb-controller` と `test/integration/controller_agent_test.go` が import。生成済み `pkg/grpc` を使用 |

### 旧プロトコル定義と生成コード

| パス | 内容 | 参照 / 呼び出し元 |
|------|------|------------------|
| `api/openapi/openapi.yaml` | Controller REST API v1 の OpenAPI 3.0.3 仕様 | Go からの呼び出しなし。ドキュメント/成果物のみ |
| `api/proto/config.proto`、`api/proto/sync.proto` | `arcalb.v1` `ConfigSync` の Protobuf 定義 | `Makefile` の `proto` ターゲットの入力（`PROTO_SRC := api/proto`、`PROTO_OUT := pkg/grpc`） |
| `pkg/grpc/*.pb.go`、`pkg/grpc/*_grpc.pb.go` | 生成済み Go protobuf/gRPC コード | `internal/controller/grpc` と旧 `internal/agent/grpc/client.go`（および各テスト）が import |

### 旧 Agent パッケージ

| パス | 内容 | 参照 / 呼び出し元 |
|------|------|------------------|
| `internal/agent/vpp/**`（`connection.go`、`lb.go`、`sync.go`、`sync_test.go`） | `internal/common/models` を使う旧 VPP `Connection`、`LBManager`、`Syncer` | `NewSyncer` は `internal/agent/vpp/sync_test.go` からのみ呼び出し。`vpp.Connection` は `internal/agent/shutdown/handler.go` が import（`internal/agent/vpp` を削除する前に解消すべき結合）。`connection.go`/`lb.go`/`sync.go` は旧 `internal/agent/config` を import |
| `internal/agent/grpc/**`（`client.go`、`auth.go`、テスト） | 旧 gRPC ConfigSync Agent クライアント | `internal/agent/shutdown/handler.go` と自身のテストのみが import。`pkg/grpc`、旧 `internal/agent/config`、`internal/common/models` を import |
| `internal/agent/reconciler/reconciler.go`、`reconciler_test.go` | 旧 v1 `Reconciler`（`VPPSyncer`、`HealthCheckManager` interface） | `internal/agent/shutdown/handler.go` とテストのみが import。`internal/agent/state`、旧 `internal/agent/config`、`internal/common/models` を import |
| `internal/agent/frr/**`（`manager.go`、`static_route.go`、`vtysh.go`） | v1 health state に紐づく旧 FRR `Manager` | `internal/agent/shutdown/handler.go` のみが import。旧 `internal/agent/config` と旧 `healthcheck` 型を import |
| `internal/agent/metrics/**`（`collectors.go`、`registry.go`、`server.go`） | 旧 v1 metrics サーバー/collector | `internal/agent/shutdown/handler.go` のみが import。旧 `internal/agent/config` と旧 `healthcheck` 型を import |
| `internal/agent/state/**`（`manager.go`、テスト） | 旧 v1 state manager | 旧 `internal/agent/reconciler/reconciler.go` とテストのみが import |
| `internal/agent/shutdown/handler.go` | v1 コンポーネント用の旧 graceful shutdown handler | 本番呼び出し元なし（`cmd/arcalb-agent` は独自の `shutdownAgent` closure を持つ）が、`go test ./...` でコンパイルされ、`internal/agent/vpp`、`internal/agent/grpc`、`internal/agent/frr`、`internal/agent/metrics`、旧 `internal/agent/reconciler`、旧 `healthcheck.Manager` を import |
| `internal/agent/config/config.go`、`config_test.go` | 旧 v1 Agent `Config`（`agent`、`controller`、`vpp`、`frr`、`health_check`、`log`、`metrics`）と `LoadConfig` | `cmd/arcalb-agent` は `LoadV2Config` を使うため呼び出しなし。旧 `internal/agent/vpp`、`grpc`、`frr`、`metrics`、`reconciler`、`healthcheck/manager.go` とテストが import。`internal/agent/config/yaml.go` は v2 と共有のため残す必要あり |
| `internal/agent/healthcheck/**` の旧ファイル（`manager.go`、`callback.go`、`state.go`、`worker.go`、`job.go`、`prober.go`、`http_prober.go`、`tcp_prober.go`、`ping_prober.go`、`tls_hello_prober.go` と各テスト） | `internal/common/models` を使う旧 v1 health check `Manager` と prober | `healthcheck.Manager` は `internal/agent/shutdown/handler.go` が import。旧 prober/state は旧 FRR/metrics/shutdown とテストで使用。v2 engine は `v2_engine.go`、`v2_prober.go`、`probe_target.go`、`tls_config.go` として同じパッケージを共有 |

### テストとビルド/ドキュメント参照

| パス | 内容 | 参照 / 呼び出し元 |
|------|------|------------------|
| `test/integration/controller_agent_test.go` | 旧 gRPC サーバーを etcd で起動する integration test（`//go:build integration`） | `internal/controller/config`、`internal/controller/grpc`、`internal/common/datastore`、`internal/common/models` を import |
| `test/integration/e2e_test.go` | `http://localhost:8080` の REST API v1（`/api/v1/vips`、`/api/v1/backends`、`/api/v1/revision`）を呼ぶ integration test（`//go:build integration`） | `internal/common/models` を使用。旧 controller が起動している前提 |
| `Makefile` | `build` が `bin/arcalb-controller` をビルド、`proto` が `api/proto` から `pkg/grpc` を生成 | ビルド/パッケージングのみ |
| `docs/configuration.md`、`docs/configuration.ja.md` | 「Controller Secret ファイル」節が旧 controller の `server.api_key_file`、`grpc.api_key_file`、`datastore.mysql.password_file` を記載 | 旧 v1 専用の節 |
| `docs/api.md`、`docs/api.ja.md` | 用語説明で「REST/legacy surface」に言及。それ以外は v2 CRD のドキュメント | 旧機能への言及のみ |
| `README.md`、`README.ja.md` | `make proto` を「(v1)」と記載、API Reference リンクが「REST API (v1)」を含む | 旧機能への言及のみ |
| `deploy/kubernetes/README.md` | v1 controller/gRPC manifest は削除済みでデプロイしない旨を記載 | v2 デプロイガイド |

### 旧専用と共有の区別

- **旧専用（v2 実行時の依存なし）:** `cmd/arcalb-controller`、
  `internal/controller/**`、`api/openapi/**`、`api/proto/**`、`pkg/grpc/**`、
  `deploy/config/controller.yaml`、`internal/agent/vpp/**`、
  `internal/agent/grpc/**`、`internal/agent/frr/**`、
  `internal/agent/metrics/**`、`internal/agent/state/**`、
  `internal/agent/shutdown/**`、旧 `internal/agent/config/config.go`、旧
  `internal/agent/reconciler/reconciler.go`、および上記の旧 `healthcheck`
  ファイル群。
- **v2 とコードを共有するパッケージ（丸ごと削除しない）:**
  `internal/agent/config`（`v2_config.go` と `yaml.go` を残す）、
  `internal/agent/reconciler`（`v2_reconciler.go` を残す）、
  `internal/agent/healthcheck`（v2 engine/prober と共有ヘルパーを残す）。
- **v2 専用の実行経路:** Operator と Agent の CRD watcher/reconciler、
  `internal/agent/dataplane`、`internal/agent/routing`、
  `internal/agent/rollout`、`internal/agent/status`、
  `internal/agent/store`、`internal/virtualip/validation`。

## shutdown パッケージの結合

`internal/agent/shutdown/handler.go` は v1 時代の graceful shutdown オーケスト
レーターの残骸です。v2 Agent には本番呼び出し元がありません（`cmd/arcalb-agent/main.go`
が `shutdownAgent` を直接実装）。しかしモジュール内にあるため `go test ./...` /
`go build ./...` でコンパイルされ、`Components` struct が
`*vpp.Connection`、`*grpc.Client`、`*reconciler.Reconciler`、
`*healthcheck.Manager`、`*frr.Manager`、`*metrics.Server` を保持しています。
特に `internal/agent/shutdown` が `internal/agent/vpp` を import しているため、
このファイルが存在する限り `internal/agent/vpp` を削除できません。

`internal/agent/vpp` を削除する前に、明示的な前提作業として次のいずれかを行います：

1. v2 Agent に再利用可能な shutdown ヘルパーが不要なら
   `internal/agent/shutdown/handler.go`（および空になるパッケージ）を削除する。
2. v2 の型（`dataplane.DataPlane`、`routing.Router`、`reconciler.Manager`、
   `healthcheck.Engine`、`rollout.Coordinator`）で書き直し、旧 import をすべて
   外す。

また `internal/agent/healthcheck` は v1 と v2 が同じパッケージに混在しています。
旧 `Manager`/prober を削除するときは v1 ファイルだけを削除し、
`v2_engine.go`、`v2_prober.go`、`probe_target.go`、`tls_config.go` を残す
必要があります（`validateProbeTarget`/`tcpProbeAddress` は両方から使われる
ため、v2 側へ分離するか v2 ファイルに残します）。`internal/agent/config/config.go`
は旧 `vpp`、`grpc`、`frr`、`metrics`、`reconciler`、`healthcheck/manager.go`
が import しなくなるまで削除できません。`yaml.go` は `v2_config.go` が必要と
するため残します。

## 互換性の約束

v0.8.x 系について：

- v2 Operator + Agent CRD 経路が新規デプロイの唯一のサポート経路であり、新機能
  を追加するのもこの経路だけです。
- 旧 v1 コードは v0.8.x のソース互換性のためにリポジトリとビルドに残しますが、
  **非推奨（deprecated）** です。重大なバグ修正とセキュリティ修正のみを行い、
  新機能、新しい REST/gRPC エンドポイント、スキーマ変更は予定しません。
- 旧 REST API v1（`/api/v1/*`）と gRPC `ConfigSync` のワイヤー動作は v0.8.x
  ではそのまま凍結します。以下の廃止手順が始まる v0.9 以降は互換性を保証し
  ません。
- 旧 controller の datastore（etcd/MySQL）から `VirtualIP` CRD へのデータ移行
  経路はありません。v1 を利用中のユーザーは VIP 定義を `VirtualIP` リソース
  として再作成し、Operator + Agent へ移行する必要があります。
- 旧コンポーネントの既存 integration test は削除ステップまでツリーに残し、
  `go test -tags=integration ./test/integration/...` が通る状態を維持します。

## 廃止と削除の計画

v1.0.0 より前に旧 v1 コードを削除することを目標とし、具体的な削除ターゲットを
v0.10.0 とします。

### v0.8.x — 非推奨化と凍結

1. このファイル、リリースノート、設定/API ドキュメントで旧コンポーネントの
   棚卸しと非推奨を明記する（Controller Secret ファイル節を旧 v1 と明記）。
2. 下流のパッケージングがまだ必要とする場合に限り、v0.8.x では `make build`
   が `arcalb-controller` を生成し続ける。リリースノートでこのバイナリが非推奨
   であり v0.9 で同梱を止めることを告知する。
3. `cmd/arcalb-controller`、`internal/controller/**`、`api/openapi/**`、
   `api/proto/**`、`pkg/grpc/**`、`internal/agent/vpp/**` など旧 Agent
   パッケージに新機能を追加せず、重大でないバグ修正も行わない。
4. 旧 integration test（`test/integration/*.go`）と単体テストは削除ステップ
   まで残し、安全網として維持する。
5. 移行方針を告知する：v1 datastore の状態は移行されないため、VIP は
   `VirtualIP` CRD として再作成する。

### v0.9.x — 配布停止、結合解消、ドキュメント/ビルドからの除去

1. リリース成果物から `bin/arcalb-controller` を外し、デフォルトの
   `make build` ターゲットからも外す（文書化された非推奨期間がまだ必要な場合
   のみソースを一時的に残す）。
2. `docs/configuration.md`/`.ja.md` から旧 controller 設定節を削除し、
   `README.md`/`.ja.md` と `docs/api.md`/`.ja.md` から「REST API (v1)」の
   記載を削除する。
3. 上記の `internal/agent/shutdown` の結合を解消し（パッケージ削除または v2
   向け書き直し）、旧 import をなくす。
4. v2 呼び出し元のない旧 Agent パッケージを削除する：
   `internal/agent/vpp/**`、`internal/agent/grpc/**`、`internal/agent/frr/**`、
   `internal/agent/metrics/**`、`internal/agent/state/**`、
   `internal/agent/config/config.go` + `config_test.go`、旧
   `internal/agent/reconciler/reconciler.go` + そのテスト、および旧
   `internal/agent/healthcheck` ファイル + そのテスト（v2 ファイルは残す）。
5. `api/openapi/**`、`api/proto/**`、`pkg/grpc/**`、`make proto` ターゲット、
   `deploy/config/controller.yaml` を削除する。
6. 旧 controller のソース/テストは v0.10.0 まで残すことを基本とするが、
   手順 1 でバイナリを先に外した場合もリリースには同梱しない。

### v0.10.0 — 削除ターゲット

1. `cmd/arcalb-controller/**` と `internal/controller/**`（API v1、gRPC
   サーバー、auth、config、テスト）を削除する。
2. 旧 integration test（`test/integration/e2e_test.go`、
   `test/integration/controller_agent_test.go`）を削除するか、v2
   Operator/Agent の integration テストに置き換える。`test/integration` が
   `internal/controller/**` や `pkg/grpc` を import しないことを確認する。
3. controller や proto 生成を参照する残りの Makefile 変数/ターゲット
   （`CONTROLLER_BIN`、controller ビルド行、`PROTO_SRC`、`PROTO_OUT`、
   `proto` ターゲット）を削除する。
4. ドキュメントとデプロイ manifest から残りの旧参照をすべて削除し、
   旧パッケージなしで `go build ./...` と `go test ./...` が通ることを確認
   する。
5. 旧 v1 Controller、REST API v1、gRPC ConfigSync、旧 VPP Syncer、旧 Agent
   パッケージが削除され、v2 CRD/Operator/Agent スタックが唯一のサポート
   インターフェースであることを最終告知する。
