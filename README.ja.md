# arca-lb

[English](README.md) | 日本語

**arca-lb** は、VPP (Vector Packet Processing) と FRR/BGP を用いた、ベアメタル・VM・Kubernetes 向けの Layer 4 ロードバランサーです。ワイヤーレートのパケット処理と ECMP による水平スケーリングを備え、Kubernetes CRD、mTLS 認証付き Controller REST API、`arcalbctl`、OpenStack Octavia から一元管理できます。

## Arca インフラストラクチャスタックでの位置づけ

arca-lb は、セルフホストクラウド、Kubernetes/OpenStack 環境、エッジクラスタ、検証ラボ、小規模サービス事業者向けのオープンソース基盤スタック **Arca** の一要素です。

関連プロジェクト:

- **arca-router**: VPP/FRR ベースのソフトウェアルーター
- **arca-dns**: DNSSEC 対応のエニーキャスト DNS 基盤
- **arca-storage**: CSI/Cinder/Manila 連携を備えたソフトウェア定義ストレージ

## 設計上の狙い

プライベートクラウドやエッジ環境の運用では、特定ベンダーに依存せず、再現・検証・自動化できるネットワーク基盤が求められます。arca-lb は、VPP による L4 ロードバランシングを提供しつつ、設定配信、ヘルスチェック、経路広報、障害復旧の振る舞いを明示的かつ監査可能に保つことを目指しています。

## リリース成果物

- **Controller イメージ**: `ghcr.io/akam1o/arca-lb-controller`
- **Operator イメージ**: `ghcr.io/akam1o/arca-lb-operator`
- **Agent イメージ**: `ghcr.io/akam1o/arca-lb-agent`
- **Helm Chart (OCI)**: `oci://ghcr.io/akam1o/charts/arca-lb`
- **パッケージ・バイナリ**: systemd 向け Controller/Agent パッケージ、単体バイナリ（`arcalbctl` など）、OpenStack Octavia 向け Python wheel/sdist を [GitHub Releases](https://github.com/akam1o/arca-lb/releases) で配布しています。いずれも Cosign 署名、CycloneDX SBOM、署名付き SHA-256 チェックサムが付属します。

## 主な機能

- **高性能データプレーン**: VPP L4 LB プラグインによるワイヤーレート転送（`L3DSR`、`GRE4`/`GRE6`、`NAT4`/`NAT6`）。
- **自動 BGP/ECMP 経路制御**: FRRouting（`mgmtd`）と連携し、VIP の経路広報と取り下げを自動制御。
- **柔軟なヘルスチェック**: VIP ごとに HTTP/HTTPS、TCP、Ping、TLS hello プローブを設定可能。
- **中央 Controller v2 とステートレス Agent（推奨構成）**: 専用 etcd・PostgreSQL・MySQL を共有する Active-Active 構成の Controller から、mTLS gRPC ストリームで差分同期・epoch 管理付きの設定配信を実行。ステートレス Agent は適用済み設定をメモリ上のみに保持し、コントロールプレーン障害時も転送を継続。
- **ベアメタル・VM・Kubernetes 対応**: Agent は Kubernetes DaemonSet としても、Kubernetes を持たない Linux ホスト上の systemd サービスとしても稼働可能。1 つの中央 Controller から複数 LB クラスタおよび複数 Kubernetes クラスタを横断管理。
- **多様な管理インターフェース**: 宣言的な Kubernetes CRD（`VirtualIP`、`LBCluster`）、mTLS 認証付き Controller REST API、`arcalbctl` CLI、OpenStack Octavia プロバイダードライバー（Kubernetes CRD モード / Controller REST 直接連携モード）。
- **Kubernetes Direct モード**: 単一 Kubernetes クラスタ向けに、中央 Controller なしで Operator + DaemonSet Agent のみで運用する構成にも対応。
- **セキュリティとライフサイクル管理**: 最小権限 RBAC、非特権コンテナ、target 単位の認可ポリシー、Agent 証明書の登録・更新・失効、ストレージのバックアップ/リストア照合。
- **可観測性と運用支援**: OpenTelemetry トレース/メトリクス、Prometheus エンドポイント、アラートルールと復旧手順書、`arcalbctl config validate` / `doctor` / `vip list --status`、診断バンドル、検証済みの計画停止手順。
- **安定互換ライン v1.0.x**: 機能凍結した SemVer 互換ラインとして、更新/切り戻し経路と 12 か月のセキュリティ保守を提供（詳細は [SECURITY.md](SECURITY.md) と [互換性・サポート対応表](docs/compatibility.ja.md) を参照）。

## アーキテクチャ

### 推奨構成：Controller モード（ベアメタル・VM・Kubernetes）

```mermaid
flowchart TB
    subgraph Mgmt["管理インターフェース"]
        K8s["Kubernetes CRD<br/>(VirtualIP / LBCluster) + Operator"]
        REST["Controller REST API (mTLS)"]
        Octavia["OpenStack Octavia ドライバー"]
        CLI["arcalbctl CLI"]
    end

    K8s <--> Ctrl["Controller v2 (Active-Active)"]
    REST <--> Ctrl
    Octavia <--> Ctrl
    CLI <--> Ctrl

    Ctrl <--> Store[("共有ストレージ<br/>etcd / PostgreSQL / MySQL")]
    Ctrl <-->|"gRPC / mTLS<br/>(スナップショット + 差分同期)"| AgentK8s["ステートレス Agent<br/>(Kubernetes DaemonSet)"]
    Ctrl <-->|"gRPC / mTLS<br/>(スナップショット + 差分同期)"| AgentSys["ステートレス Agent<br/>(ベアメタル / VM systemd)"]

    AgentK8s --> DP1["ローカル VPP DataPlane & FRR/BGP"]
    AgentSys --> DP2["ローカル VPP DataPlane & FRR/BGP"]
```

**Kubernetes Direct モード**では、Operator が `VirtualIP` CRD をリコンサイルし、DaemonSet の Agent が Informer で Kubernetes API を直接監視しながらローカル `bbolt` に状態を保持します。両構成の詳細は [アーキテクチャ](docs/architecture.ja.md) を参照してください。

### VirtualIP Custom Resource の例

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
  healthCheck:
    type: http
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
```

## クイックスタート

本番導入や評価環境では、公開済みリリース成果物を用いる v1.0.0 のクイックスタートから開始してください。

- **Kubernetes（Helm OCI）**: [Kubernetes クイックスタート](docs/quickstart-kubernetes.ja.md) — 成果物検証、`oci://ghcr.io/akam1o/charts/arca-lb` からの Helm 導入、初回 VIP 作成、通信確認、削除まで。
- **ベアメタル / VM（systemd）**: [systemd クイックスタート](docs/quickstart-systemd.ja.md) — 成果物検証、Controller v2 + etcd + systemd Agent の構築、mTLS 証明書作成、初回 VIP 作成、通信確認、削除まで。

### ソースからのビルド（開発向け）

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make deps
make build
```

ビルドしたバイナリは `bin/` 配下（`arcalb-controller-v2`、`arcalb-agent`、`arcalb-operator`、`arcalbctl`）に出力されます。ローカル Kubernetes（`kind`）やラボ環境での構築手順は [インストールガイド](docs/installation.ja.md) および [開発環境セットアップ](docs/development.ja.md) を参照してください。

## プロジェクト構造

```
arca-lb/
├── api/
│   ├── v1alpha1/           # VirtualIP / LBCluster CRD 型定義 (kubebuilder)
│   ├── proto/              # gRPC Protobuf 定義 (Controller v2 および旧 v1)
│   └── openapi/            # OpenAPI 仕様
├── cmd/
│   ├── arcalb-controller-v2/ # 中央 Controller v2 バイナリ
│   ├── arcalb-agent/       # Agent バイナリ (Controller ストリーム / K8s Direct)
│   ├── operator/           # Kubernetes Operator バイナリ
│   ├── arcalbctl/          # 運用・診断 CLI
│   └── arcalb-controller/  # 旧 v1 Controller (v1.0.0 では非配布)
├── config/                 # Kubernetes マニフェスト (CRD, RBAC, manager, agent, samples)
├── deploy/                 # Helm chart, Dockerfile, systemd ユニット, 設定例, 可観測性設定
├── internal/
│   ├── controller/         # Controller v2 ストレージ、gRPC、REST API、リコンサイル
│   ├── operator/           # Operator リコンサイラーと任意 Webhook
│   ├── agent/              # Agent 設定、VPP DataPlane、FRR ルーティング、ヘルスチェック
│   ├── lbcluster/          # LBCluster 配置・メンバーシップ制御
│   ├── virtualip/          # 共通 VirtualIP バリデーションとモデル
│   └── common/             # 共通ユーティリティ・テレメトリ
├── octavia-driver/         # OpenStack Octavia プロバイダードライバー (Python)
├── scripts/                # パッケージビルド、リリース検証、診断バンドル収集スクリプト
├── docs/                   # ドキュメント (英語・日本語)
└── test/                   # 統合テスト・E2E ラボテスト群
```

## 必要要件

- **Go**: 1.27.5+（開発環境）
- **VPP**: 25.10（Agent 実行環境、`govpp v0.13.0` の binapi と一致）
- **FRRouting**: 10.x（`mgmtd` 付き、BGP 経路制御を使わない場合は任意）
- **Controller ストレージ**（Controller モード時）: etcd 3.5.x、PostgreSQL 16、または MySQL 8.0
- **Kubernetes**: 1.28+ および Helm 3.19+（任意。Operator / DaemonSet 構成時に必要）
- **Docker**: 20.10+（任意。コンテナイメージビルド時）

## Makefile ターゲット

```bash
make help             # 使用可能なターゲットを表示
make deps             # Go モジュール依存関係をダウンロード
make build            # Controller v2, Operator, Agent, arcalbctl をビルド
make test             # レース検出・カバレッジ付きでユニットテストを実行
make lint             # golangci-lint v2 を実行
make manifests        # CRD マニフェストを生成 (controller-gen)
make generate         # DeepCopy メソッドを生成 (controller-gen)
make verify-generate  # 生成済み CRD / DeepCopy の差分チェック
make proto            # Protocol Buffers / gRPC コードを生成
make packages         # ベアメタル・VM 向け systemd パッケージをビルド (linux/amd64)
make docker           # Operator と Agent の Docker イメージをビルド
make clean            # ビルド成果物を削除
```

## ドキュメント

詳細な手順や設計は `docs/` 配下にまとめています（全トピック日英両対応）。リリース計画は [ROADMAP.ja.md](ROADMAP.ja.md)、脆弱性報告や保守期限は [SECURITY.md](SECURITY.md) を参照してください。

### 導入・クイックスタート
- [Kubernetes クイックスタート](docs/quickstart-kubernetes.ja.md) — v1.0.0 成果物検証、Helm OCI 導入、初回 VIP、通信確認、削除
- [systemd クイックスタート](docs/quickstart-systemd.ja.md) — v1.0.0 成果物検証、systemd パッケージ、Controller/Agent 構築、初回 VIP、削除
- [インストールガイド](docs/installation.ja.md) — 各デプロイ方式の概要、Helm OCI、systemd パッケージ、マニフェスト、アップグレード
- [設定ガイド](docs/configuration.ja.md) — Controller v2、Agent、Operator、CRD の設定リファレンス
- [バックエンドサーバー設定ガイド](docs/backend-setup.ja.md) — L3DSR、GRE4、ループバック VIP、MTU などのバックエンド設定
- [ベアメタル・VM への展開](docs/bare-metal-vm.ja.md) — systemd パッケージ、外部ストレージ、ノード認可、Kubernetes なしの管理

### アーキテクチャ・連携
- [アーキテクチャ](docs/architecture.ja.md) — Controller モードおよび Kubernetes Direct モードの構成と設計
- [API リファレンス](docs/api.ja.md) — `VirtualIP` / `LBCluster` CRD、Controller REST API、gRPC API の概要
- [Controller、ストレージインターフェース、専用 etcd](docs/controller-v2.ja.md) — Controller v2 のストレージバックエンド（etcd/PostgreSQL/MySQL）、mTLS Agent ストリーム、CRD インポート
- [ステートレス Controller ストリーム Agent](docs/stateless-agent.ja.md) — ステートレス Agent の動作、ロールバック、移行、障害時の振る舞い
- [Controller 高可用性と差分同期](docs/controller-availability.ja.md) — Active-Active 構成、セッション epoch、差分同期、フェイルオーバー
- [認証付き Controller REST API と Octavia 直接連携](docs/controller-rest.ja.md) — mTLS REST API、所有元と冪等性、Kubernetes 不要の Octavia 連携
- [複数 LB クラスタの一元管理](docs/multi-cluster.ja.md) — `LBCluster` の所属・配置、有効化ゲート、移行、Octavia からの配置指定
- [複数 Kubernetes クラスタの横断管理](docs/multi-k8s.ja.md) — 中央 Controller から複数 Kubernetes クラスタの Agent-only Helm 導入を管理
- [OpenStack Octavia 連携](docs/octavia.ja.md) — Octavia プロバイダードライバーの導入（Kubernetes CRD モード / Controller REST モード）
- [Octavia 運用ガイド](docs/octavia-operations.ja.md) — 状態確認、リコンサイル、route ERROR 復旧手順
- [Octavia 互換性と運用](docs/octavia-compatibility.ja.md) — API 対応表、冪等性、復旧、Tempest、アップグレード
- [マルチテナント分離ポリシー](docs/tenant-isolation.ja.md) — テナント RBAC、アドレスプール、データプレーン境界
- [IPv6 と Dual Stack の対応範囲](docs/ipv6-dual-stack.ja.md) — IPv6 / Dual Stack の対応範囲と制約

### 運用・セキュリティ・リリース
- [可観測性と運用手順](docs/observability.ja.md) — メトリクス、アラート、ダッシュボード、復旧手順、診断
- [CLI 診断・設定検証・計画停止](docs/planned-shutdown.ja.md) — `arcalbctl config validate`、`doctor`、診断バンドル、計画保守
- [バックアップ、リストア、照合](docs/backup-restore.ja.md) — ストレージのバックアップ/リストア、古いスナップショット防止、照合手順
- [Agent 登録、証明書更新、失効、ノード廃止](docs/agent-certificates.ja.md) — 証明書ライフサイクルと target 単位認可
- [セキュリティ強化](docs/security.ja.md) — RBAC、コンテナ強化、NetworkPolicy、SBOM、署名済みイメージ、成果物検証
- [トラブルシューティング](docs/troubleshooting.ja.md) — Controller、Operator、Agent、VPP、FRR、バックエンドのよくある問題と対処
- [互換性、バージョンスキュー、サポート対応表](docs/compatibility.ja.md) — v1.0 対応範囲、SemVer、更新経路、廃止予告方針
- [v1.0.0 リリースノートと検証記録](docs/release-notes-v1.0.0.ja.md) — リリース概要、互換性、既知の制約、紐付いた試験記録
- [旧コンポーネント](docs/legacy-components.ja.md) — 旧 v1 コンポーネントの配布・サポート状況と廃止手順

### 開発・検証
- [開発環境セットアップ](docs/development.ja.md) — ローカル開発環境、ビルド/テスト手順、リリースフロー
- [コントリビューションガイド](docs/contributing.ja.md) — Issue 報告、PR フロー、コーディング規約
- [Agent 更新フロー](docs/agent-update-flow.ja.md) — 設定変更からリコンサイラー、VPP `ApplyVIP` までの処理追跡
- [E2E 検証環境](docs/e2e-lab.ja.md) — `kind` および Proxmox の VPP/FRR ラボ検証スイート
- [高可用性と障害復旧の検証](docs/ha-recovery.ja.md) — 障害シナリオ、実測値、制約
- [データプレーン分断と経路除外](docs/data-plane-partitions.ja.md) — 観測点、自動/手動除外、BFD の検知範囲
- [性能とスケーラビリティの検証](docs/performance.ja.md) — 負荷試験手順、実測値、ボトルネック、検証済み範囲
- [CRD 検証の評価](docs/crd-validation.ja.md) — `v1alpha1` / `v1beta1` 移行判断と CEL/Webhook の責務

## コントリビュート

コントリビューション歓迎です。手順は [docs/contributing.ja.md](docs/contributing.ja.md) を参照してください。

## お問い合わせ

質問や不具合報告は [GitHub Issues](https://github.com/akam1o/arca-lb/issues) を利用してください。セキュリティ脆弱性の報告は [SECURITY.md](SECURITY.md) または [GitHub Security Advisories](https://github.com/akam1o/arca-lb/security/advisories) を利用してください。

## ライセンス

Apache License 2.0
