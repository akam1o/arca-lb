# arca-lb

**arca-lb** は、VPP (Vector Packet Processing) の Layer 4 Load Balancer プラグインを制御する、Kubernetes ネイティブなロードバランサー管理システムです。CRD による宣言的な設定、VPP によるワイヤーレート、ECMP による水平スケーリングを実現します。

## Docker イメージ

- Operator: `ghcr.io/akam1o/arca-lb-operator`
- Agent: `ghcr.io/akam1o/arca-lb-agent`

## 特徴

- **Kubernetes ネイティブ**: `VirtualIP` Custom Resource (CRD) による宣言的な VIP 管理
- **Operator パターン**: Kubernetes Operator によるバリデーション、ステータス管理、ライフサイクル制御
- **高性能データプレーン**: VPP の L4 LB プラグインによるワイヤーレートパケット処理
- **プラガブルインターフェース**: テスト容易性と拡張性のための DataPlane / Router インターフェース
- **柔軟なヘルスチェック**: VIP ごとの HTTP/HTTPS、TCP、Ping プローブ設定
- **自動経路広報**: FRR 連携による BGP 経路広報の自動制御
- **スケーラブル**: LB ノードごとに 1 Agent、DaemonSet または systemd で配置
- **ベアメタル・VM 対応**: Kubernetes なしの Linux ホスト向け systemd パッケージとステートレス Agent
- **複数 Kubernetes クラスタの横断管理**: 1 つの中央 Controller が、独立した複数 Kubernetes クラスタに Helm で導入した Agent を管理
- **可観測性**: OpenTelemetry トレース/メトリクス、Prometheus エンドポイント、構造化ログ
- **OpenStack Octavia 連携**: Octavia プロバイダードライバーによる OpenStack LBaaS API 統合（Kubernetes 不要の Controller REST モードを含む）
- **認証付き Controller REST API**: mTLS で VirtualIP 管理を中央 Controller に直接実行
- **セキュリティと復旧**: target 単位認可、Agent 証明書の更新・失効、バックエンドのバックアップ/リストア照合、バージョン/CRD 互換性方針
- **検証可能なリリース**: Operator/Controller/Agent イメージの署名と SBOM、バイナリ/systemd パッケージの署名済みチェックサムマニフェスト、Helm OCI chart、バージョン付き Octavia パッケージ、ドラフト検証後のリリース公開
- **v1.0.0**: 機能凍結した安定互換ライン、12 か月のセキュリティ保守、公開リリースノートと再現可能なクイックスタート
- **Controller 回帰・障害復旧検証**: Controller/Agent 同期メトリクス、etcd/PostgreSQL/MySQL での 10 分回帰テスト、Controller/DB/WAN 障害・リストア/再起動復旧試験とアラート/手順検証
- **運用診断・計画保守**: `arcalbctl config validate`、`doctor`、`vip list --status`、Kubernetes/systemd 診断バンドル、検証済みの正常停止・drain・再起動・証明書更新・OS 再起動動作

## アーキテクチャ

```
┌─────────────────────────────────────────┐
│           kubectl / GitOps              │
│   (VirtualIP CRD マニフェスト適用)       │
└────────────┬────────────────────────────┘
             │
             ▼
┌─────────────────────────────────────────┐
│      Kubernetes API Server              │
│  - VirtualIP CRD (arca.io/v1alpha1)     │
│  - CRD admission バリデーション          │
└──────┬──────────────────────┬───────────┘
       │                      │
       ▼                      ▼
┌──────────────┐   ┌──────────────────────┐
│   Operator   │   │  Agent (各 LB ノード) │
│  - Reconcile │   │  - K8s Informer      │
│  - Status    │   │  - VIP 別 Reconciler  │
│  - Validation│   │  - ヘルスチェック     │
└──────────────┘   │  - VPP DataPlane     │
                   │  - FRR Router        │
                   │  - bbolt ローカル保存  │
                   │  - OTel テレメトリ    │
                   └──────────────────────┘
```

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

## プロジェクト構造

```
arca-lb/
├── api/
│   └── v1alpha1/           # VirtualIP CRD 型定義 (kubebuilder)
├── cmd/
│   ├── operator/           # Operator (K8s コントローラー) バイナリ
│   └── arcalb-agent/       # Agent バイナリ
├── config/                 # K8s マニフェスト (生成 + 手書き)
│   ├── crd/                # CRD YAML (controller-gen 出力)
│   ├── rbac/               # RBAC ロール
│   ├── manager/            # Operator Deployment
│   ├── agent/              # Agent DaemonSet
│   └── samples/            # VirtualIP リソースの例
├── internal/
│   ├── operator/           # Operator リコンサイラー + 任意の Webhook
│   ├── agent/              # Agent 実装
│   │   ├── config/         # Agent 設定
│   │   ├── dataplane/      # DataPlane インターフェース (VPP, Noop)
│   │   ├── routing/        # Router インターフェース (FRR, Noop)
│   │   ├── store/          # bbolt ローカル永続化
│   │   ├── watcher/        # K8s Informer ベースの CRD ウォッチャー
│   │   ├── reconciler/     # VIP 別リコンサイラー
│   │   └── healthcheck/    # ヘルスチェックエンジン
│   └── pkg/otel/           # OpenTelemetry セットアップ
├── octavia-driver/         # OpenStack Octavia プロバイダードライバー (Python)
├── deploy/                 # デプロイメント設定
├── docs/                   # ドキュメント
└── test/                   # テスト
```

## 必要要件

- **Go**: 1.27.5+ (開発環境)
- **Kubernetes**: 1.28+ (実行環境)
- **VPP**: 25.10 (推奨, Agent 実行環境。`govpp v0.13.0` の binapi と一致)
- **FRRouting**: 10.x（`mgmtd` 付き、Agent 実行環境、オプション）
- **controller-gen**: CRD / DeepCopy コード生成用
- **Docker**: 20.10+ (オプション)

## クイックスタート

### 1. クローンとビルド

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make deps
make build
```

### 2. CRD のインストール

```bash
make manifests
kubectl apply -f config/crd/bases/
```

### 3. Operator のデプロイ

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
```

### 4. Agent のデプロイ (DaemonSet)

```bash
kubectl apply -f config/agent/
```

### 5. VirtualIP の作成

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
kubectl get vip
```

## Makefile ターゲット

```bash
make help          # 使用可能なターゲットを表示
make deps          # 依存関係をダウンロード
make build         # Operator と Agent のバイナリをビルド
make test          # テストを実行
make lint          # コード品質チェック
make manifests     # CRD マニフェスト生成 (controller-gen)
make generate      # DeepCopy メソッド生成 (controller-gen)
make proto         # Protocol Buffers コード生成 (v1)
make docker        # Operator と Agent イメージをビルド
make clean         # ビルド成果物を削除
```

## ドキュメント

詳細なドキュメントは `docs/` ディレクトリを参照してください。

### インストール・クイックスタート
- [インストールガイド](docs/installation.ja.md) - インストール手順とセットアップ
- [Kubernetes クイックスタート](docs/quickstart-kubernetes.ja.md) - v0.27 成果物検証、Helm OCI 導入、初回 VIP、通信確認、削除
- [systemd クイックスタート](docs/quickstart-systemd.ja.md) - v0.27 成果物検証、パッケージ導入、Controller/Agent、初回 VIP、通信確認、削除
- [設定ガイド](docs/configuration.ja.md) - Operator と Agent の設定方法
- [バックエンドサーバー設定ガイド](docs/backend-setup.ja.md) - バックエンドサーバーの設定方法
- [ベアメタル・VM への展開](docs/bare-metal-vm.ja.md) - systemd パッケージ、外部ストレージ、ノード認可、Kubernetes なしの管理

### 運用
- [CLI 診断・設定検証・計画停止](docs/planned-shutdown.ja.md) - config validate、doctor、診断バンドル、計画保守動作
- [可観測性と運用手順](docs/observability.ja.md) - メトリクス、アラート、ダッシュボード、復旧手順、診断
- [バックアップ、リストア、照合](docs/backup-restore.ja.md) - バックエンドのバックアップ/リストア、古いスナップショット防止、照合手順
- [Agent 登録、証明書更新、失効、ノード廃止](docs/agent-certificates.ja.md) - 証明書更新/失効、target 認可
- [互換性、バージョンスキュー、サポート対応表](docs/compatibility.ja.md) - v1.0 対応範囲、SemVer、更新経路、v1beta1 判断、廃止予告方針
- [v1.0.0 リリースノートと検証記録](docs/release-notes-v1.0.0.ja.md) - リリース概要、互換性、既知の制約、紐付いた試験記録
- [セキュリティ強化](docs/security.ja.md) - RBAC、コンテナ強化、NetworkPolicy、SBOM、署名済みイメージ、成果物検証
- [トラブルシューティング](docs/troubleshooting.ja.md) - よくある問題と解決方法
- [OpenStack Octavia 連携](docs/octavia.ja.md) - Octavia プロバイダードライバーのセットアップ
- [Octavia 運用ガイド](docs/octavia-operations.ja.md) - Octavia 連携の状態確認、route ERROR 復旧手順

### API・連携
- [API リファレンス](docs/api.ja.md) - CRD API リファレンスと REST API (v1)
- [Controller、ストレージインターフェース、専用 etcd](docs/controller-v2.ja.md) - Controller v2、専用 etcd、mTLS Agent ストリーム、CRD インポート
- [認証付き Controller REST API と Octavia 直接連携](docs/controller-rest.ja.md) - mTLS REST API、所有元/冪等性、Kubernetes 不要の Octavia Controller モード
- [複数 LB クラスタの一元管理](docs/multi-cluster.ja.md) - LBCluster の所属・配置、有効化ゲート、移行、Octavia からの配置指定
- [複数 Kubernetes クラスタの横断管理](docs/multi-k8s.ja.md) - 中央 Controller、Agent のみの Helm 導入、Status 鮮度、障害復旧収束
- [Octavia 互換性と運用](docs/octavia-compatibility.ja.md) - API 一覧、冪等性、復旧、Tempest、アップグレード
- [マルチテナント分離ポリシー](docs/tenant-isolation.ja.md) - テナント RBAC、アドレスプール、データプレーン境界

### 開発・検証
- [アーキテクチャ](docs/architecture.ja.md) - システムアーキテクチャと設計思想
- [開発環境セットアップ](docs/development.ja.md) - 開発環境のセットアップとワークフロー
- [コントリビューションガイド](docs/contributing.ja.md) - プロジェクトへの貢献方法
- [Agent 更新フロー](docs/agent-update-flow.ja.md) - Watcher → Reconciler → VPP ApplyVIP の追跡
- [ステートレス Controller ストリーム Agent](docs/stateless-agent.ja.md) - v0.18 ステートレス Agent ソース、ロールバック、移行、障害動作
- [Controller 高可用性と差分同期](docs/controller-availability.ja.md) - v0.19 Active-Active Controller、セッション epoch、差分同期、障害動作
- [旧コンポーネント](docs/legacy-components.ja.md) - v1 互換性、配布・サポート範囲、廃止手順
- [E2E 検証環境](docs/e2e-lab.ja.md) - kind と Proxmox の VPP/FRR ラボ
- [高可用性と障害復旧の検証](docs/ha-recovery.ja.md) - 障害シナリオ、実測値、制約
- [データプレーン分断と経路除外](docs/data-plane-partitions.ja.md) - 観測点、自動/手動除外、BFD の検知範囲
- [性能とスケーラビリティの検証](docs/performance.ja.md) - 負荷試験手順、実測値、ボトルネック、検証済み範囲
- [CRD 検証の評価](docs/crd-validation.ja.md) - v1beta1 移行判断と CEL/webhook の責務
- [IPv6 と Dual Stack の対応範囲](docs/ipv6-dual-stack.ja.md) - IPv6/dual-stack の対応範囲と制約

## コントリビュート

コントリビューション歓迎です！詳細は [docs/contributing.md](docs/contributing.md) を参照してください。

## お問い合わせ

お問い合わせは [GitHub Issues](https://github.com/akam1o/arca-lb/issues) で Issue を作成してください。セキュリティに関する報告は [GitHub Security Advisories](https://github.com/akam1o/arca-lb/security/advisories) を利用してください。

## ライセンス

Apache License 2.0
