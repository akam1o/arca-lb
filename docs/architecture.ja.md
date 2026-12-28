# arca-lb アーキテクチャ

[English](./architecture.md) | [日本語](./architecture.ja.md)

このドキュメントでは、arca-lb のアーキテクチャと設計原則を説明します。

## 概要

arca-lb は、VPP (Vector Packet Processing) と FRR/BGP を用いた、ベアメタル・VM・Kubernetes 向けの Layer 4 ロードバランサーです。コントロールプレーンの構成は次の 2 通りに対応しています。

1. **Controller モード（新規導入の推奨構成）**: 共有ストレージ（専用 etcd・PostgreSQL・MySQL）をバックエンドとする Active-Active 構成の中央 Controller（`arcalb-controller-v2`）が、設定の検証・配置決定・所有元管理を担います。Kubernetes（DaemonSet）やベアメタル・VM（`systemd`）上のステートレス Agent へは、mTLS gRPC ストリームでスナップショットおよび差分を配信します。管理インターフェースとして、Operator 経由の Kubernetes CRD、mTLS Controller REST API、`arcalbctl`、OpenStack Octavia プロバイダードライバーを利用できます。
2. **Kubernetes Direct モード**: 単一 Kubernetes クラスタ向けの構成です。Operator が `VirtualIP` / `LBCluster` CRD をリコンサイルし、DaemonSet の Agent が Informer で Kubernetes API を直接監視しながらローカル `bbolt` に状態をキャッシュします。

## システムアーキテクチャ

### Controller モード（推奨）

```mermaid
flowchart TB
    subgraph Mgmt["管理インターフェース"]
        K8s["Kubernetes API<br/>(VirtualIP / LBCluster CRD) + Operator"]
        REST["Controller REST API (mTLS)"]
        Octavia["OpenStack Octavia ドライバー"]
        CLI["arcalbctl CLI"]
    end

    K8s <--> Ctrl["Controller v2 (Active-Active)<br/>検証・配置・所有元管理・状態集約"]
    REST <--> Ctrl
    Octavia <--> Ctrl
    CLI <--> Ctrl

    Ctrl <--> Store[("共有ストレージ<br/>etcd / PostgreSQL / MySQL")]
    Ctrl <-->|"gRPC / mTLS<br/>(Enroll / Snapshot / Delta / ACK・NACK)"| AgentSys["ステートレス Agent (systemd)"]
    Ctrl <-->|"gRPC / mTLS<br/>(Enroll / Snapshot / Delta / ACK・NACK)"| AgentK8s["ステートレス Agent (K8s DaemonSet)"]

    AgentSys --> DP1["VIP 別 Reconciler / HealthCheck Engine<br/>VPP DataPlane / FRR Router"]
    AgentK8s --> DP2["VIP 別 Reconciler / HealthCheck Engine<br/>VPP DataPlane / FRR Router"]
```

### Kubernetes Direct モード

```
┌─────────────────────────────────────────┐
│           kubectl / GitOps              │
│   (VirtualIP / LBCluster CRD 適用)      │
└────────────┬────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────┐
│      Kubernetes API Server              │
│  - VirtualIP / LBCluster CRD            │
│  - CRD admission バリデーション          │
└──────┬──────────────────────┬───────────┘
       │                      │
       ▼                      ▼
┌──────────────────┐ ┌───────────────────────────┐
│     Operator     │ │   Agent (各 LB ノード)    │
│ ┌──────────────┐ │ │ ┌───────────────────────┐ │
│ │ VirtualIP /  │ │ │ │ K8s Watcher           │ │
│ │ LBCluster    │ │ │ │ (Informer + Event)    │ │
│ │ Reconciler   │ │ │ └───────────┬───────────┘ │
│ └──────────────┘ │ │             ▼             │
│ ┌──────────────┐ │ │ ┌───────────────────────┐ │
│ │ 任意の       │ │ │ │ VIP 別 Reconciler     │ │
│ │ Webhook      │ │ │ │ (VIP ごとの goroutine)│ │
│ └──────────────┘ │ │ └──┬─────────┬──────┬───┘ │
└──────────────────┘ │    ▼         ▼      ▼     │
                     │ ┌──────┐ ┌──────┐ ┌─────┐ │
                     │ │ Data │ │Router│ │ HC  │ │
                     │ │Plane │ │(FRR) │ │Engine│ │
                     │ └──┬───┘ └──────┘ └─────┘ │
                     │    │                      │
                     │ ┌──┴───────────────┐      │
                     │ │ bbolt ローカルストア│     │
                     │ └──────────────────┘      │
                     │ ┌──────────────────┐      │
                     │ │ OTel + Prometheus│      │
                     │ └──────────────────┘      │
                     └────────────┬──────────────┘
                                  │
                                  ▼
                     ┌────────────────────────────┐
                     │ VPP (Vector Packet Processing) │
                     │ - L4 Load Balancer Plugin  │
                     │ - Maglev Hashing           │
                     └────────────────────────────┘
```

## コンポーネント詳細

### Controller v2 (`arcalb-controller-v2`)

Controller モードでは、1 台以上の Active-Active Controller レプリカが単一の共有ストレージ（専用 etcd 3.5.x、PostgreSQL 16、または MySQL 8.0）を参照します。

1. **権威ある設定管理と所有元制御**: `VirtualIP`、`LBCluster`、`DeploymentTarget` を検証し、VIP の競合検出、管理ソース（Kubernetes Operator、REST API、Octavia、CLI）間の単一所有者ルール、単調増加リビジョンの発行を担います。
2. **Agent 登録と mTLS gRPC ストリーム**: 不変の Agent UUID と SPIFFE/SAN 識別子で Agent を認証し、target 単位の認可ポリシーを適用したうえで、セッション epoch 付きのスナップショットおよび差分を配信します。
3. **ステータス集約**: 各 Agent からの ACK/NACK とバックエンドヘルス結果を集約し、Operator・REST API・Octavia ドライバー・`arcalbctl` へ返します。
4. **認証付き REST API**: Kubernetes を使わずに VIP を管理するための mTLS HTTPS API を提供します。

詳細は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md)、[Controller 高可用性と差分同期](./controller-availability.ja.md)、[認証付き Controller REST API](./controller-rest.ja.md) を参照してください。

### Operator (`arcalb-operator`)

Operator は Kubernetes クラスタ内に Deployment として配置します（既定では 2 レプリカ・Leader Election 有効の高可用構成）。

1. **VirtualIPReconciler**: `VirtualIP` CRD を監視し、`LBCluster` 配置の検証、Finalizer 管理、`.status`（`observedGeneration`、`healthyBackends`、`conditions`）の更新を行います。Controller v2 に接続する構成（`--controller-endpoint`）では、CRD の変更を Controller へ同期し、集約ステータスを CRD へ書き戻します。
2. **LBClusterReconciler**: `LBCluster` CRD を監視し、ノード所属とアドレス範囲の検証、使用中クラスタの削除保護、Agent Ready 状態の追跡、非 default クラスタの有効化ゲートを担います。
3. **CRD admission バリデーション**: OpenAPI/CEL ルールにより、IP 形式・ポート範囲・プロトコル・DSCP・バックエンド重み・ヘルスチェック・不変の `clusterRef` を admission 時に検証します。リソース横断の検証向けに任意の Webhook 実装も備えています。

### Agent (`arcalb-agent`)

各 LB ノードに 1 インスタンスを配置します（Kubernetes DaemonSet またはベアメタル・VM の `systemd` サービス）。

1. **設定取得元（Configuration Source）**:
   - **Controller ストリーム（`agent.source: controller`、ステートレス）**: mTLS gRPC で Controller v2 に接続し、スナップショット/差分をメモリ上で適用して ACK/NACK を返します。新しいリビジョンの適用に失敗した場合は直前の正常スナップショットへロールバックします。ローカル DB（`bbolt`）や Kubernetes API 接続は不要です。
   - **Kubernetes Direct（`agent.source: kubernetes`）**: `client-go` の Informer で `VirtualIP` / `LBCluster` CRD を監視し、クラスタ所属でフィルタしたうえで、Kubernetes API 障害時のフォールバック用にローカル `bbolt` へキャッシュします。
2. **VIP 別 Reconciler**: VIP ごとに goroutine を生成し、望ましい状態との差分を計算して DataPlane と Router を同期します。
3. **DataPlane（インターフェース）**: VPP 制御を抽象化します（本番用 `VPPDataPlane`、テスト用 `NoopDataPlane`）。
4. **Router（インターフェース）**: FRR/BGP 経路管理を抽象化します（本番用 `FRRRouter`、テスト用 `NoopRouter`）。
5. **HealthCheck Engine**: VIP ごとに HTTP/HTTPS、TCP、Ping、TLS hello のプローブを実行し、状態遷移時にコールバックで Reconcile を起動します。
6. **メトリクス・テレメトリ**: Prometheus メトリクス（`/metrics`）、状態確認エンドポイント（`/status`）、OpenTelemetry（OTLP）のトレースとメトリクスを提供します。

詳細は [ステートレス Controller ストリーム Agent](./stateless-agent.ja.md) と [Agent 更新フロー](./agent-update-flow.ja.md) を参照してください。

### CLI (`arcalbctl`)

`arcalbctl` は Controller モード向けの運用・診断 CLI です。
- `arcalbctl config validate`: 展開前に Controller / Agent の YAML 設定を検証します。
- `arcalbctl doctor`: Controller、ストレージ、証明書、Agent 同期の健全性を点検します。
- `arcalbctl vip` / `cluster` / `target` / `agent`: mTLS 経由でリソースの参照・操作を行います。

## データフロー

### VIP 作成フロー（Controller モード）

```
1. Operator / REST API / Octavia / arcalbctl → Controller v2
   VirtualIP の作成・更新リクエストを送信

2. Controller v2 → 検証 & ストレージ (etcd / PostgreSQL / MySQL)
   spec 検証、所有元・競合チェック、新リビジョンの永続化

3. Controller v2 → ステートレス Agent (mTLS gRPC ストリーム)
   対象 LBCluster に所属する Agent へ差分（または全量スナップショット）を配信

4. Agent → VIP 別 Reconciler → DataPlane (VPP) & Router (FRR)
   EnsureVIP() + SyncBackends() + AnnounceRoute()

5. Agent → HealthCheck Engine
   VIP のバックエンドに対するプローブを開始

6. Agent → Controller v2
   ACK/NACK とバックエンドヘルス状態を報告
```

### ヘルスチェックフロー

```
1. HealthCheck Engine → Prober
   設定間隔ごとに Probe() を実行

2. Prober → Backend Server
   HTTP/HTTPS、TCP、Ping、または TLS hello リクエストを送信

3. Prober → HealthCheck Engine
   V2ProbeResult（成功/失敗）を返却

4. HealthCheck Engine → State Tracker
   rise/fall カウンターを更新

5. HealthCheck Engine → Reconciler（コールバック）
   OnHealthChange(vipName) を通知

6. Reconciler → DataPlane (VPP)
   SyncBackends() で不健全なバックエンドを追加・除外

7. Reconciler → Router (FRR)
   健全なバックエンドが 0 件なら WithdrawRoute() を実行
```

### VIP 削除フロー

```
1. 管理クライアント → Controller v2（Direct モードでは Kubernetes API）
   VirtualIP を削除

2. Controller v2 / Informer → Agent
   削除差分 / Delete イベントを配信

3. Agent → HealthCheck Engine
   StopVIP()

4. Agent → VIP 別 Reconciler
   OnVIPDelete(vip)

5. Reconciler → DataPlane (VPP)
   DeleteVIP()

6. Reconciler → Router (FRR)
   WithdrawRoute()
```

## 設計原則

1. **宣言的設定と単一所有元**: VIP の望ましい状態を CRD・REST API・Octavia・CLI から宣言的に定義します。Controller モードではリソースごとに所有元を記録し、異なる管理経路からの意図しない上書きを防ぎます。
2. **ステートレスなデータプレーンノード**: Controller モードの LB ノードは永続 DB を持ちません。ノード交換や再構築時はクライアント証明書で再登録し、Controller のスナップショットから収束します。
3. **イベント駆動のリコンサイル**: 設定変更やヘルスチェックの状態遷移を契機に、VIP 単位で差分同期を即座に実行します。
4. **コントロールプレーン障害時の継続性**: Controller や Kubernetes API が停止しても、稼働中の Agent はパケット転送・ヘルスチェック・FRR 経路制御を継続します。Graceful Shutdown により、Agent 再起動時も VPP 設定を維持します。
5. **プラガブルインターフェース**: `DataPlane`、`Router`、`Storage` を Go のインターフェースとして分離し、VPP/FRR なしのユニットテストや CI 検証を可能にしています。
6. **可観測性**: OpenTelemetry（OTLP）、Prometheus エンドポイント、構造化ログ（`log/slog`）、`arcalbctl` による診断機能を備えています。

## 技術スタック

- **言語**: Go 1.27 モジュール言語バージョン（ビルド・テストは Go toolchain 1.27.5）
- **Controller v2**: gRPC（`google.golang.org/grpc`）、HTTPS REST（`gin`）、ストレージドライバー（`etcd/client/v3`、PostgreSQL `lib/pq`、MySQL `go-sql-driver/mysql`）
- **Operator**: `sigs.k8s.io/controller-runtime`、CRD OpenAPI/CEL バリデーション＋任意の Admission Webhook
- **Agent**: `go.fd.io/govpp v0.13.0`（VPP 25.10 binapi）、FRR 10.x（`vtysh` 経由）、`client-go` Informers＋`go.etcd.io/bbolt`（Kubernetes Direct モードのみ）
- **可観測性**: Prometheus `client_golang` + OpenTelemetry

## スケーラビリティ

- **Controller v2**: 共有の etcd / PostgreSQL / MySQL に対して Active-Active で水平スケールでき、セッション epoch によりフェイルオーバー時の古い書き込みを防ぎます。
- **Operator**: Leader Election と PodDisruptionBudget を備えた HA Deployment（`replicas: 2`）。
- **Agent**: LB ノードごとに 1 インスタンスを配置し、BGP ECMP で水平スケールします。VIP 別 Reconciler goroutine とワーカープール型のヘルスチェックで並列処理します。

## セキュリティ

- **Controller モード**: Agent gRPC ストリーム、管理 REST/gRPC API、ストレージ接続に mTLS を適用し、SPIFFE/SAN 識別子バインディング、証明書更新・失効、target 単位の認可ポリシーを提供します。
- **Kubernetes**: 最小権限 RBAC、CRD OpenAPI/CEL バリデーション、非特権コンテナ強化（`privileged: false`、読み取り専用ルート FS、全 capability drop）、任意の NetworkPolicy。
- **サプライチェーン**: 全リリース成果物に対する Cosign 署名、CycloneDX SBOM、署名付き SHA-256 チェックサム。

詳細は [セキュリティ強化](./security.ja.md) および [Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md) を参照してください。

## 次のステップ

- [Kubernetes クイックスタート](./quickstart-kubernetes.ja.md) または [systemd クイックスタート](./quickstart-systemd.ja.md) で v1.0.0 を導入する
- [設定ガイド](./configuration.ja.md) で Controller・Agent・Operator の設定を確認する
- [開発環境セットアップ](./development.ja.md) でローカルビルドとテストを開始する
