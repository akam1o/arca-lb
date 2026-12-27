# arca-lb 開発ロードマップ

[English](ROADMAP.md) | 日本語

arca-lb は、ベアメタルやプライベートクラウドで運用できる高性能な L4 ロードバランサーを目指します。VPP によるパケット処理、BGP / ECMP による水平分散、Kubernetes CRD による設定管理、OpenStack Octavia 連携を開発の柱とします。

**v1.0.0 まで実装済みです。利用者が公開資料と配布物だけで導入・診断・更新・切り戻しを完了できるようにします。**

v1.5 までは各構成で 10 分（600 秒）の負荷試験を行い、長時間の耐久試験と運用上限の測定は v1.5 の機能実装後にまとめて行います。

以下は計画案です。リリース日は未定で、数値目標は検証前の合格基準案です。必須の検証構成は IPv4 GRE4・VPP・FRR、各 LB クラスタ 2 台です。

## v1.0.0 の管理・展開方針

- **Controller：** 設定検証、競合検出、配置決定、Agent 認証、設定配布、状態集約を担います。管理環境ごとに専用 etcd・PostgreSQL・MySQL から 1 つを選び、全レプリカで共有します。配布する設定の正本、所有元、Agent 登録情報、Revision はここに保存し、接続とキャッシュは再構築します。
- **管理インターフェース：** Kubernetes は任意です。Operator は CRD の変更を Controller に同期し、適用結果を Status に反映します。Octavia Driver と REST API も同じ検証を通し、作成元以外からの変更・削除を拒否します。
- **Agent：** Kubernetes では DaemonSet、ベアメタル・VM では systemd で動作します。接続先と認証情報は外部から供給し、適用設定・Revision・Backend の正常性はメモリだけに保持します。管理回線断中も稼働中の Agent が VPP・FRR とヘルスチェックを制御します。

### v1.0.0 の目標構成

```mermaid
flowchart TB
    subgraph K["Kubernetes 連携（任意）"]
        R["VirtualIP / LBCluster"] <--> O[Operator]
    end
    O <--> C["Controller HA"]
    D["Octavia Driver"] <--> C
    E["REST API"] <--> C
    C <--> S["Storage Interface"]
    S <--> DB[("専用 etcd / PostgreSQL / MySQL から 1 つ")]
    A["Agent · Kubernetes"] <-->|gRPC / mTLS| C
    B["Agent · ベアメタル / VM"] <-->|gRPC / mTLS| C
    A --> V1["ローカル VPP / FRR"]
    B --> V2["ローカル VPP / FRR"]
```

### 複数 Kubernetes の配置モデル（v1.0.0 案）

中央の Controller が全展開先を管理します。外部 Kubernetes には Agent のみを配置でき、ベアメタル・VM だけで構成する場合は管理側も Kubernetes なしで運用できます。

```mermaid
flowchart TB
    T["DeploymentTarget: tokyo-k8s"] --> P["LBCluster: tokyo-public"]
    T --> I["LBCluster: tokyo-internal"]
    O["DeploymentTarget: osaka-k8s"] --> Q["LBCluster: osaka-public"]
    P --> A["Agent: lb01 · Tokyo"]
    I --> B["Agent: lb03 · Tokyo"]
    Q --> C["Agent: lb01 · Osaka"]
    V["VirtualIP: web"] -.->|spec.clusterRef| P
```

矢印は所属関係、点線は VIP の配置指定を表します。各 `LBCluster` は `spec.targetRef` で 1 つの展開先を参照します。運用上は `展開先/LBクラスタ/ノード名` で表示し、認証と状態管理には不変の Agent UUID を使います。

### v1.0.0 で目指す設定配布の流れ

```mermaid
sequenceDiagram
    participant A as Agent
    participant C as Controller
    participant S as Storage
    participant O as Operator / Octavia / REST
    O->>C: 設定変更要求
    C->>C: 所有元、競合、配置を検証
    C->>S: 設定と変更履歴を一括で確定
    S-->>C: 確定済み Revision
    A->>C: mTLS で接続し設定を購読
    C->>A: 全量設定と Revision
    alt VPP・FRR への適用に成功
        A->>C: ACK と Revision
    else 失敗
        A->>C: NACK と Revision、失敗理由
    end
    C->>O: 適用結果を集約して報告
    Note over A,C: 同一プロセスでの再接続。再起動時は全量同期
    A->>C: 最終適用 Revision を通知
    C->>A: 基準が一致し履歴があれば差分、それ以外は全量
```

## 全体計画

| バージョン | 優先度 | 目標 |
| --- | --- | --- |
| RC 準備 | P0 | Octavia パッケージのバージョン変換を修正し、v1.0 のサポート方針を決める |
| v1.0.0-rc.1 | P0 | 機能を凍結し、配布物で導入・更新・切り戻しと 10 分間の負荷試験を行う |
| v1.0.0-rc.2（必要時） | P0 | リリースを妨げる不具合を修正し、修正版で再検証する |
| v1.0.0 | P0 | 本番運用に必要なリリース条件を満たす |
| v1.0.1（必要時） | P0 | 正式公開後に判明した不具合を後方互換性を保って修正する |
| v1.1.0 以降 | P2 | IPAM・アドレス自動割り当てを最初の機能拡張候補とする |

P0 は最優先の作業とリリースの必須条件、P1 は本番運用に向けて進める作業、P2 は将来の候補です。

## RC 準備：タグ作成前の必須作業

- [x] [ビルドと配布物検証](.github/workflows/build.yml) で [Octavia のバージョン変換](scripts/octavia-version.sh) を共通化。`v1.0.0-rc.1` と `v1.0.0-rc1` はどちらも Python では `1.0.0rc1` とし、Git と Helm のタグ表記は維持。
- [x] RC・alpha・beta のドット有無と正式版の[回帰試験](scripts/octavia-version-test.sh)を追加。ローカルで `uv build` が生成した RC の wheel・sdist 名と [検証スクリプト](scripts/release-verify.sh) の期待値が一致し、空の配布ディレクトリでは検証が失敗することを確認。
- [x] [セキュリティ方針](SECURITY.md) で v1.0.x の修正提供期間、v0.27.x の移行期間、バックポート対象、EOL を決める。**承認済み：** v1.0.0 リリース日（2026-12-27）から v1.0.x を 12 か月（2027-12-27 まで）、v0.27.x を 90 日間（2027-03-27 まで）。既に公表した v0.26.x の期限（2027-03-27 まで）を維持し、v0.25.x 以前を EOL とする。
- [x] [対応表](docs/compatibility.ja.md) と日英のリリースノート案に、SemVer と後方互換性の方針、`arca.io/v1alpha1` の維持、更新経路、既知の制限を記載する。正式サポートは検証済みの展開方式・DB・規模の組み合わせに限定する。SemVer/後方互換性方針、`v1alpha1` 維持、更新/切り戻し経路、既知の制約を追加し、[英語](docs/release-notes-v1.0.0.md) と [日本語](docs/release-notes-v1.0.0.ja.md) のリリースノートを作成しました。

## v1.0.0-rc.1：機能凍結と配布物でのリリース判定

- [x] GitHub Release がプレリリースとして公開され、全必須成果物が揃っていることを確認する。署名・チェックサム・SBOM を検証し、OCI の Helm Chart と RC タグのイメージを取得する。`v1.0.0-rc.1` がプレリリースとして公開され必須成果物 27 点が揃っていること、チェックサムマニフェスト、SBOM JSON、Octavia wheel `1.0.0rc1`、OCI chart `1.0.0-rc.1`、イメージマニフェスト、CI Cosign 検証を確認しました。
- [x] 公開手順と配布物だけで Kubernetes の Controller モード・Direct モード、複数クラスタ、Kubernetes を使わないベアメタル・VM の systemd 構成を新規導入し、VIP の作成・疎通・削除まで試す。v1.0.0-rc.1 成果物で systemd Quick Start、ベアメタル/VM 導入、Controller マルチクラスタ Agent のみ Helm、Kubernetes なし REST/Octavia、CI の Direct モード kind Quick Start を確認しました。
- [x] v0.27.0 → v1.0.0-rc.1 の段階更新と v0.27.0 への切り戻しを行い、Helm と systemd の混在構成で VIP、所有元、経路、通信を確認する。`staged-upgrade-tests.sh` が Controller、systemd Agent、DaemonSet Agent を N/N-1 内で更新し、通信を維持して v0.27.0 へ切り戻し。`baremetal-vm-tests.sh` がパッケージ更新/切り戻しと OS 再起動復旧を確認しました。
- [x] etcd・PostgreSQL・MySQL でそれぞれ [10 分間の負荷試験](test/e2e/proxmox/endurance-tests.sh) を行い、予期しない再起動・収束失敗ゼロを確認する。3 バックエンドとも 600 秒、固定 VIP 100 + 切替 VIP 1、各 120 変更で PASS。予期しない再起動・NACK・コミットエラー・収束失敗・誤配送 0（コミット avg/p95：etcd 11.1/16.2 ms、PostgreSQL 10.3/12.2 ms、MySQL 12.8/18.0 ms）。
- [x] Controller 片系・全停止、DB 障害、WAN 分断、バックアップ復元、Agent・VPP・FRR 再起動、Backend 全障害と復旧、Operator 切替、証明書更新・失効を再試験する。`v025-recovery-tests.sh` が etcd/PostgreSQL/MySQL の全障害・DB 停止・WAN 分断・リストア/再起動を接続失敗 0 で PASS。`backup-restore-tests.sh`、`v023-security-tests.sh`、`v026-planned-shutdown-tests.sh`、`failure-tests.sh`、`ha-operator-tests.sh`、Kubernetes drain 試験も PASS。
- [x] 末尾のリリース条件ごとに配布物のバージョン、環境、合否、試験記録を紐付ける。全条件の合格後に対応表・保守期限・リリースノートを確定し、正式版の署名と成果物を再検証して公開する。条件・配布物バージョン・環境・結果を [v1.0.0 リリースノートと検証記録](docs/release-notes-v1.0.0.ja.md) と [E2E ラボ](docs/e2e-lab.ja.md) に紐付け、サポート対応表・保守期限・日英リリースノートを確定。正式版成果物の検証は `v1.0.0` リリースワークフローで公開前に実施します。

### v1.0.0-rc.2（必要時）

修正をリリース阻害要因に限定し、修正版の配布物で失敗した試験、変更箇所に関係する回帰試験、10 分間の負荷試験を再実行します。必須条件をすべて満たした場合は追加の RC を省略します。

## 並行して進める検証（P1）

v0.23.0 からの保留項目です。専用ラボで合格するまで該当構成の正式サポートを保留し、IPv4 GRE4 のリリース判定とは分けます。

- [ ] 実 OpenStack で [Octavia](docs/octavia-compatibility.ja.md) の Tempest を実行し、作成・更新・削除と状態再同期を検証する。
- [ ] [IPv6 / Dual Stack](docs/ipv6-dual-stack.ja.md) の疎通、経路撤回・再広報をアドレスファミリー別に検証する。

## 実装履歴（v0.16.0〜v0.27.0）

## v0.27.0：互換性・セキュリティ・配布準備

- [x] [互換性方針](docs/compatibility.ja.md) に REST、gRPC、CRD、設定、Helm values の互換性保証と廃止予告、v0.25.x から v1.0.0 までの更新経路と混在可能期間を明記する。旧 Controller などの[旧コンポーネント](docs/legacy-components.ja.md) の配布・サポート範囲も整理する。v0.27.0 の互換性・バージョンスキュー・廃止予告方針（v0.25.x → v0.26.x → v0.27.x → v1.0.0 の 1 マイナーずつ更新、N/N-1 のみ、REST/gRPC/CRD/設定/Helm 保証）を追加し、旧 v1 Controller、REST v1、gRPC ConfigSync、旧 Agent パッケージは v0.27.0 で配布・サポートしないことを明記しました。
- [x] `v1alpha1` の既存リソースを保持したまま `v1beta1` へ移行できるか評価する。新規導入には Controller モードを推奨し、Helm の既定値変更は既存の Kubernetes Direct 環境で更新・切り戻しを検証してから判断する。どちらの変更も v1.0.0 の必須条件にはしない。v1.0.0 では `arca.io/v1alpha1` を唯一の served/storage CRD のまま維持し、現時点では `v1beta1` へ移行しない方針、新規導入では Controller モードを推奨しつつ、Kubernetes Direct の更新・切り戻し互換性のため Helm 既定値（`operator.enabled: true`、`agent.source: kubernetes`）は変更しない方針を文書化しました。
- [x] [SECURITY.md](SECURITY.md) の対象バージョンを更新し、修正提供期間、バックポート、EOL、報告窓口を公開する。依存関係とイメージの脆弱性、RBAC、ソケット権限、証明書更新・失効を再確認する。対象バージョン（v0.27.x 現行、v0.26.x 90 日メンテナンス期間、v0.25.x 以前 EOL）、バックポート規則、EOL、GitHub Security Advisories 窓口を更新し、govulncheck/Trivy、RBAC、ソケット権限、証明書更新・失効と target 認可を再確認しました。
- [x] Operator・Controller・Agent イメージの署名と SBOM、各バイナリ（`arcalbctl` 含む）と systemd パッケージの署名・チェックサムを検証する。Helm Chart の OCI 公開と Octavia のバージョン付き Python パッケージを整備する。Controller イメージのビルド・SBOM・署名・アーカイブを追加し、バイナリ/systemd パッケージ/イメージアーカイブ/chart/Octavia パッケージを対象とする署名済みチェックサムマニフェスト、Helm chart の `oci://ghcr.io/akam1o/charts` 公開、バージョン付き Octavia wheel/sdist（`0.27.0`）を整備しました。
- [x] タグ作成から成果物添付までの順序、失敗時の再実行、RC のプレリリース扱いを検証する。必須成果物が欠けた状態で正式公開しない。リリースワークフローを draft 作成 → `--clobber` で成果物添付 → 必須成果物/SBOM/イメージ署名/OCI chart/Octavia パッケージ検証とチェックサムマニフェスト署名 → 公開の順に変更し、RC はプレリリース、必須成果物欠落時は `scripts/release-verify.sh` で正式公開をブロックすることを検証しました。
- [x] 日英の README に導入・運用・API・開発の目的別索引を設ける。既存リンクを維持し、Kubernetes と systemd それぞれの Quick Start で初回 VIP の作成、疎通確認、削除まで案内する。日英 README に目的別索引を追加し、成果物の署名/チェックサム検証から初回 VIP 作成、通信確認、削除までの Kubernetes/systemd Quick Start を追加しました。
- [x] **完了条件：** 初めて導入する利用者が、公開手順と候補版の配布物だけで署名検証から VIP の削除まで再現できる。候補パッケージのチェックサム、設定検証、パッケージ済み Helm chart、Octavia wheel を検証し、systemd Quick Start（パッケージ導入、etcd、mTLS Controller/Agent、target/cluster、初回 VIP、doctor、status、通信、削除、VPP/FRR クリーンアップ）をラボで実行しました。CI 用の `kind-quickstart.sh` とリリース検証ゲート・ワークフロー順序の検証も追加しました。

## v0.26.0：CLI・設定検証・計画停止

- [x] **最初の Issue：** [arcalbctl](cmd/arcalbctl/main.go) に `config validate` を追加する。Controller・Agent と同じ設定読み込み処理を使い、未知のキー、必須項目の欠落、不正値を起動前に検出する。エラー時は対象項目を示し、秘密情報を出力せず非ゼロで終了する。strict ローダーを使う `arcalbctl config validate --controller-config/--agent-config` を追加し、フィールドパス（`agent.unknownField`、`storage.type` 等）、`[REDACTED]` マスク、エラー時非ゼロを単体・ラボ試験で確認しました。
- [x] 既存の `agent list`、`report`、`vip list` を活用し、`doctor` で Controller 接続、証明書、Agent の同期状況を診断する。VIP ごとの期待・適用 Revision、NACK 理由を追跡できるようにし、[診断情報収集](scripts/collect-diagnostics.sh) を systemd 環境にも広げる。`arcalbctl doctor`（証明書・接続・agent-sync・virtual-ips）、`arcalbctl vip list --status`（desired/applied revision、inSync、NACK 理由、Agent 別状態）、Kubernetes/systemd/混在の診断収集（マスク設定、unit、journal、status、metrics、VPP/FRR、config validate、doctor）を追加しました。
- [x] Controller・Agent の正常停止、Kubernetes のノード退避、systemd 再起動、OS 停止を試す。証明書更新と DB の計画保守も含め、経路を維持・撤回する条件、既存接続と新規接続への影響、復旧順を記録する。Controller 正常停止で Agent ストリームを即終了するよう改善（0〜1 秒）。`v026-planned-shutdown-tests.sh` は config validate/doctor/vip status、Controller/Agent 正常停止・再起動、systemd 再起動、証明書更新、etcd 計画保守、lb04 OS 再起動、systemd 診断バンドルを既存/新規接続失敗 0 件で PASS。`v026-kubernetes-drain-tests.sh` はノード drain（DaemonSet 保持、失敗 0）、Agent Pod 正常再起動（6 秒、失敗 0）、Kubernetes 診断バンドルを PASS。[CLI 診断・設定検証・計画停止](docs/planned-shutdown.ja.md) に記載。
- [x] **完了条件：** Kubernetes と systemd の両方で、運用者が手順書に沿って設定不備と同期障害を識別し、計画停止からの復旧後に経路と通信を確認できる。設定検証エラー、doctor チェック名、status revision/NACK、診断バンドル、停止時動作、復旧順を文書化し、両展開方式で検証しました。

## v0.25.0：負荷中の復旧とサポート範囲

- [x] v0.24.0 の代表構成で Controller 片系・全停止、DB 停止、WAN 分断を個別に再現する。事前に通信断・再収束の許容時間を決め、既存接続と新規接続を分けて判定する。`v025-recovery-tests.sh` は 100 VIP の etcd/PostgreSQL/MySQL 構成で Controller/WAN 15 秒・DB 30 秒の復旧上限、DB 停止 35 秒・WAN 分断 45 秒保持を設定し、`recovery_traffic_probe.py` で既存 keep-alive 接続と新規接続を別々に計測して全シナリオ失敗 0 件でした。
- [x] [バックアップ復元](docs/backup-restore.ja.md) と Agent 再起動を組み合わせる。古い設定の配布と同期前の新規広報を防ぎ、復旧後に削除済み VIP が復活しないことを確認する。3 バックエンドすべてでバックアップ revision 109 に対する古い revision 110 を阻止し、`forceSnapshot=true` で revision 111 へ照合。削除 VIP は復旧後も VPP/FRR に残らず、VPP/FRR をクリアして再起動した lb04 は同期前に VIP/経路 0 件で、2〜5 秒で revision 113 に同期しました。
- [x] 配布遅延、NACK、Agent の最終同期時刻、DB 障害を監視し、担当者がアラートから対象ノードを特定して復旧を確認できる手順を試す。Controller/Agent の配信、NACK、最終同期/ハートビート/revision、ストレージ可用性メトリクス、アラートルール、手順を追加。`controller_alert_eval.py` が全シナリオで影響ノード（Agent 切断、DB 停止中の両 Controller、WAN 分断中の lb04、リストア阻止時の lb03/lb04 NACK）を特定し、復旧後に条件が解消することを確認しました。
- [x] **完了条件：** [対応表](docs/compatibility.ja.md) に展開方式・DB・規模ごとの合否と試験記録を掲載し、API・CRD・設定の互換性範囲を確定する。未検証の組み合わせは正式サポートから除外する。[サポート対応表](docs/compatibility.ja.md) に展開方式・ストレージ・規模別の検証記録を追加し、OpenStack Tempest、IPv6/デュアルスタック、VIP 500/1000、Kubernetes Agent のみ + SQL ストレージ、他ストレージ版、REST/Octavia の 100 VIP 規模、N-2 スキューを正式サポート外と明記しました。

## v0.24.0：Controller 経由の 10 分間の回帰試験

[v0.14.0 の 200 VIP 試験](docs/performance.ja.md) は Controller 導入前の結果です。現行の配布経路では固定した代表構成でリリース間の変化を追います。

- [x] **最初の Issue：** [耐久試験](test/e2e/proxmox/endurance-tests.sh) の `kubectl` 依存を分離し、Controller 2 台と systemd Agent 2 台で 600 秒の通信・定期更新を実行する。Revision 確定、各 Agent の ACK、実通信への反映を別々に計測し、計測不能は失敗とする。旧 kubectl 連続稼働試験は `legacy-kubernetes-endurance-tests.sh` に移動し、新スクリプトは `pve01` の Controller A/B、`lb03`/`lb04` の systemd Agent、クライアントドライバーで REST コミット、各 Agent ACK、実通信変化を同一クロックで計測し、測定欠落、NACK、再起動、誤配送で失敗します。Controller Prometheus メトリクスはストレージコミット時間・エラーと Agent 適用結果を公開します。
- [x] etcd・PostgreSQL・MySQL で同じ代表構成を各 10 分間試し、配布遅延、NACK、DB 書き込み時間、各プロセスの CPU・RSS を記録する。3 バックエンドとも 600 秒、100 固定 VIP と 1 切替 VIP、120 回変更で PASS：コミット avg/p95 は etcd 11.8/15.0 ms、PostgreSQL 10.2/13.3 ms、MySQL 12.4/15.7 ms、NACK とコミットエラー 0、適用 ACK 240、Controller CPU 0.007 コア以下、ピーク RSS 38.8 MB 以下、Agent CPU 0.013 コア以下、ピーク RSS 53.6 MB 以下。新規 MySQL への 2 Controller 同時起動でマイグレーション競合が見つかり、advisory lock による直列化と同時起動統合テストで修正しました。
- [x] **完了条件：** 予期しない再起動、収束失敗、残存経路、誤配信が各 0 件であることを確認し、試験条件と結果を公開する。全実行で予期しない再起動、定常・遷移中の通信失敗、誤配送、経路欠落、切替 VIP/経路の残存は 0 件で、条件と結果を [性能・スケーラビリティ検証](docs/performance.ja.md) と [E2E 検証環境](docs/e2e-lab.ja.md) に公開しました。

## v0.16.0：Controller 基盤・Storage Interface・etcd

- [x] [旧 v1 Controller](docs/legacy-components.ja.md) と区別し、共通のストレージ API と arca-lb 専用 etcd を実装する。Kubernetes 内部の etcd は直接操作しない。確定済みの変更だけを配布し、読み取り失敗と明示的な全削除を区別する。`internal/controller/store`（原子的リビジョン付き `Commit`、watch、冪等 `ImportSnapshot`）、`/arca-lb/controller/v1` の専用 etcd バックエンド、インメモリテストバックエンドを追加。読み取り失敗はエラーとなり空スナップショットにならず、全 VIP の明示的な削除では空スナップショットを送信。[Controller、ストレージインターフェース、専用 etcd](docs/controller-v2.ja.md) を参照。
- [x] `DeploymentTarget`（種類・リージョン）と `AgentRegistration`（UUID・展開先・認証識別子）を Controller で管理する。Operator から既存 CRD を冪等に取り込み、`targetRef` 未指定時は元の Kubernetes に対応付け、`clusterRef` と所有元を保持する。Controller は target、LB cluster、VIP、登録、レポートを保存。Operator の `ControllerImportReconciler` は CRD 変更時と定期実行でインポートし、`LBCluster.spec.targetRef` 未指定を設定済み Kubernetes target に割り当て、`clusterRef` と所有元を保持。再インポートでリビジョンは進まない。
- [x] Protocol Buffers で Agent 起点の双方向 gRPC ストリームを定義する。mTLS の認証情報と登録済みノード・所属クラスタを照合し、設定取得と状態報告の範囲を制限する。`api/proto/controller/v1/controller.proto` / `pkg/controllerapi/v1` に `ManagementService` と `AgentService.Enroll/Stream` を追加。登録は不変 UUID を mTLS identity に結び付け、各ストリームは自クラスタのスナップショットだけを受信し、ACK/NACK/Heartbeat はリビジョン別。Agent 証明書は management API を呼べず、他 Agent のレポートを更新できない。
- [x] **完了条件：** テスト用クライアントで登録、初回の全量配布、Revision 付き ACK/NACK、Heartbeat を確認する。他ノードへのなりすましを拒否し、Controller 再起動後に同じ配置から設定を再構築できる。Go mTLS テストクライアントで登録、スナップショット分離、ACK/NACK、Heartbeat/再同期、なりすまし・別クラスタアクセス拒否を確認。実 etcd 統合テストで Controller 再起動後の同一配置再構築と再起動後のリビジョン配信を確認。

## v0.17.0：PostgreSQL・MySQL と共通テスト

- [x] SQL 実装では設定更新と変更履歴を同一トランザクションで確定する。全バックエンドで楽観的排他制御（CAS）、冪等性、Revision 順の変更通知、ページ分割、履歴欠落時の全量再同期の仕様を揃える。`sqlstore` と MySQL/PostgreSQL 用埋め込みマイグレーションを追加し、`ExpectedRevision` CAS、`IdempotencyKey` の再送/キー再利用拒否、失敗バッチの原子的ロールバック、`ListChanges` のリビジョン順ページ分割、`ChangesSince`、`PruneChanges` と `ErrHistoryLost` による全量フォールバック、履歴欠落時の Controller watch 再同期を実装。[Controller、ストレージインターフェース、専用 etcd](docs/controller-v2.ja.md) を参照。
- [x] **完了条件：** 3 種すべてで同じ試験を実行し、競合更新の片方だけが成功すること、失敗した変更が配布されないこと、再接続・スキーマ移行後に同じ設定へ収束することを確認する。共通 `internal/controller/store/testsuite` を実 etcd、MySQL 8.4、PostgreSQL 16（および memory）で実行し、CAS 競合、失敗バッチ未適用、失敗/競合コミットが Agent ストリームに届かないこと、履歴ページ分割/順序、履歴欠落フォールバック、冪等マイグレーション、MySQL/PostgreSQL/etcd の再接続永続化を確認。

## v0.18.0：ステートレス Agent への移行

- [x] Agent UUID を mTLS 証明書の識別子に紐付け、登録済みの展開先と LB クラスタへの所属を照合する。ノード名が同じでも別の展開先の設定を取得できず、状態報告も混在しないことを確認する。Controller の登録は UUID を証明書識別子に結び付け、同一識別子の登録を再利用。ステートレス Agent 設定は UUID/証明書識別子を使用。異なる target 上の同名ノードが別スナップショット/UUID/レポートになり、別 target の UUID なりすましが拒否されることをサーバテストで確認。
- [x] ノードごとに設定取得元を 1 つに限定して段階移行する。Agent の CRD 監視、Status 直接更新、capability Lease を Controller 経由の配布・状態報告・機能通知に置き換える。移行中の二重適用や `LBCluster` の誤った無効化を防ぐ。`agent.source: kubernetes|controller` を追加。Controller ソースは Kubernetes クライアント、status updater、Lease、watcher を開かず、Enrollment/Hello で capability を交渉。Operator の LBCluster controller は移行中、capability Lease に加えて `controller-source` capability を持つ Controller の AgentRegistration も受け入れる。
- [x] ローカル DB を廃止し、VPP・FRR への適用成功後に ACK する。失敗時は理由付きで NACK し、部分適用からメモリ上の直前の正常状態へ戻す。Agent 起動時は必ず全量同期する。Controller ソースは bbolt DB を開かず、直前の正常スナップショットをメモリに保持し、検証・適用・ロールバックの後にリビジョン付き ACK/NACK を送信し、起動時に全量スナップショットを要求。
- [x] **完了条件：** DB・Kubernetes API 資格情報なしで稼働する。Controller 不通時に Agent だけが再起動した場合は既存の VPP・FRR 状態を確認し、一括削除せず待機する。ノード再起動で設定を失った場合は全量取得・正常性確認まで新規広報を抑止する。Controller 不通時のステートレス起動がデータプレーン/ルーターを変更せず状態を保持すること、ヘルスチェック付き VIP がプローブ成功まで経路を広報しないこと、再起動/全量同期経路が空のメモリ状態から開始することをテストで確認。[ステートレス Controller ストリーム Agent](docs/stateless-agent.ja.md) を参照。

## v0.19.0：Controller の高可用性と差分同期

- [x] 1 拠点の WAN 分断を再現する。分断だけでは経路を撤回せず、Backend 全障害時には現地で撤回する。他拠点の更新継続と回線復旧後の自動再同期を検証する。Controller 停止中もステートレス Agent は VPP/FRR と広報経路を維持し、ローカルヘルスチェック障害時は Applier が現地で経路撤回。Active-Active レプリカは他拠点への配信を継続し、再接続時に現在リビジョンへ照合。
- [x] Controller 2 台を Active-Active で動かす。接続先が変わっても Revision を照合し、旧セッションの状態報告や重複配信で適用状態が巻き戻らないようにする。共有ストレージ watch が各リビジョンをストリームのレプリカへ 1 回配信。共有ストレージの単調セッション epoch がレプリカ間で古いセッション/リビジョンのレポートを拒否。レプリカ B のコミットがレプリカ A のストリームへ届くこと、ストリーム B 適用後に古いストリーム A のレポートを拒否することをテストで確認。
- [x] 指数バックオフとジッターで再接続し、基準 Revision が一致すれば差分を配布する。履歴が失われた場合や不一致時は全量同期する。`ConfigDelta` protobuf と Agent 差分適用を追加。Controller は基準が一致する場合に変更履歴からクラスタ単位の差分を送信し、起動時・不一致・履歴欠落・target/LBCluster ポリシー変更・履歴読み取り失敗時は全量スナップショットを送信。Agent 再接続はジッター付き指数バックオフを使用。
- [x] **完了条件：** Controller 片系・全停止、ストレージ停止、Kubernetes API 切断を個別に試験する。ストレージ停止中は変更の確定を止め、稼働中の Agent で転送を継続する。復旧後の設定・状態の収束、他クラスタへの誤配信ゼロを確認し、再接続・収束時間を記録する。単一 Controller 停止後の差分再接続（テストバックオフ 10-30ms で 1 秒未満）、Active-Active 継続、ストレージ障害時のコミット失敗・ハートビート不変・復旧後差分収束、Kubernetes API 不要なステートレス Agent、古いセッション拒否、同名ノード・別 target 分離をテストで確認。[Controller 高可用性と差分同期](docs/controller-availability.ja.md) を参照。

## v0.20.0：ベアメタル・VM への展開

- [x] `DeploymentTarget` の `BareMetal` と `VM` に Agent を登録し、Kubernetes と共通の `VirtualIP` 定義で配置を検証する。管理 RPC（`UpsertLBCluster`/`DeleteLBCluster`/`ListLBClusters`、`UpsertVirtualIP`/`DeleteVirtualIP`/`ListVirtualIPs`）と `arcalbctl` を追加し、両 target 種別で共通配置検証を使うサーバ/ラボテストを追加。
- [x] Controller と Agent のパッケージ、systemd unit、接続設定例を配布する。外部 DB、証明書、VPP・FRR の前提条件、ソケット権限、起動順を明記し、Kubernetes なしで導入する。`make packages` とリリースワークフローが unit・インストーラ・設定例を含む `arcalb-controller`/`arcalb-agent` アーカイブを生成。[ベアメタル・VM への展開](docs/bare-metal-vm.ja.md) を参照。
- [x] ノードごとに認証し、所属先の設定取得と自ノードの状態報告だけを許可する。別クラスタの設定取得や状態書き換えを管理側で拒否する。1 つの mTLS 識別子を 1 登録/配置に限定（明示 UUID の他クラスタ登録を拒否）、ストリームをクラスタ単位に限定、他クラスタのみの revision はメッセージを送信せず、Agent 証明書は `ManagementService` や他ノードのストリーム/レポートを利用不可。
- [x] **完了条件：** Kubernetes ワーカーに参加していない物理ホストと VM の両方で、導入、VIP の作成・更新・削除、OS 再起動後の自動復旧、パッケージ更新・切り戻しを再現する。`baremetal-vm-tests.sh` で物理 `pve01` のパッケージ/systemd/CRUD/更新・切り戻し、Kubernetes 外の外部 etcd、`lb03`/`lb04` の VPP 25.10/FRR 10.7 systemd Agent による実 GRE4 通信、OS 再起動復旧（新 boot ID、数秒で VIP 適用・通信復旧）、設定・UUID・revision を保持するパッケージ更新・切り戻しを確認。共有 Proxmox ホスト `pve01` の OS 再起動は実施せず、[E2E 検証環境](docs/e2e-lab.ja.md) を参照。

## v0.21.0：複数 Kubernetes クラスタの横断管理

- [x] 外部 Kubernetes ごとに `DeploymentTarget` を登録し、Helm で Agent のみを導入する。1 展開先に複数の LB クラスタを配置し、別の展開先にも同名ノードを用意して、設定・経路・Status の分離を検証する。Helm チャートは `operator.enabled=false`、`agent.source=controller`、`--skip-crds`、ノード固有証明書、クラスタ自動解決に対応。ノード重複検証を target 単位にし、ラボで 2 k3s クラスタ・3 LBCluster・同名ノード再利用を確認。
- [x] 管理回線の切断中は最終同期時刻と状態の鮮度を表示する。再接続時は最新の設定と照合し、切断中に削除された VIP の経路と VPP 設定も取り除く。レポートに `lastSyncUnixNano`・`fresh`・`statusAgeSeconds`、Controller に `statusFreshness`、Agent `/status` に connected/最終同期/鮮度を追加し、差分・全量スナップショットによる削除反映を実装。[複数 Kubernetes クラスタの横断管理](docs/multi-k8s.ja.md) を参照。
- [x] **完了条件：** 1 つの管理プレーンから独立した 2 つの外部 Kubernetes を管理する。片方の管理回線を切断しても既存通信と他方の設定更新が継続し、再接続後に手動操作なしで収束することを実証する。`multi-k8s-tests.sh` で `tokyo-k8s`/`osaka-k8s` の Agent のみの Helm 導入、クラスタ B 遮断中のクラスタ A 更新 1 秒、B 転送継続と Status stale 0–5 秒、再接続後の障害中削除 VIP 除去 0–1 秒（合計収束 5 秒）を確認。

## v0.22.0：OpenStack 連携と REST API

- [x] Octavia Driver と認証付き REST API から Controller に直接接続し、Kubernetes なしで VIP の作成・更新・削除、適用状態の照会、失敗時の再試行を試す。mTLS HTTPS REST API（`rest.listenAddress`、`rest.allowedIdentities`）と CRUD/状態/リビジョン API、ストア/proto のアノテーション、識別子由来の所有元（`rest:<identity>`）、`Idempotency-Key`/CAS 再試行、Controller REST クライアントと状態監視を使う Octavia ドライバーの `connection_mode = controller` を追加。[認証付き Controller REST API と Octavia 直接連携](docs/controller-rest.ja.md) を参照。
- [x] **完了条件：** Operator・Octavia・REST の各経路で同じ配置制約を適用し、別の作成元による上書き・削除と再試行による重複作成を防ぐ。Operator `ImportSnapshot`、gRPC 管理、REST、Octavia が配置検証と所有元強制を共有し、別所有元の変更を拒否、REST の再試行・重複作成は重複させず冪等または競合となる。`rest-octavia-tests.sh` が Kubernetes なしで Controller `v0.22.0-rc1`、外部 etcd、2 台の systemd VPP/FRR Agent に対して PASS し、実 GRE4 通信、Octavia ドライバーの更新・再試行・削除、REST/gRPC の別所有元検査を確認。

## v0.23.0：認証・認可、災害復旧、互換性とアップグレード

- [x] 各バックエンドのバックアップを別環境に復元する。配布再開前に所有元・登録情報・Revision と稼働中の設定の差異を照合し、古い設定の誤配布を防ぐ。復旧時間と失われ得る更新範囲を記録する。`ReconcileRestore` / `arcalbctl restore reconcile`、`forceSnapshot`/`minimumRevision` リビジョンフェンス、リストア済み Controller より進んだ Agent への古いスナップショット阻止、無効登録の整理、所有元/墓標保持を追加。`backup-restore-tests.sh` で etcd、MySQL、PostgreSQL を別環境へ復元し、古いスナップショットを阻止して照合後リビジョンへ etcd 4 秒、MySQL 8 秒、PostgreSQL 5 秒で復旧、失われた更新範囲 `(4,5]` を記録。[バックアップ、リストア、照合](docs/backup-restore.ja.md) を参照。

- [x] 展開先単位の認可と `LBCluster` の namespace・VIP 範囲制限を組み合わせ、他テナントの展開先への配置や Agent 登録の変更を拒否する。管理/REST 識別子向け `authorization.targetPolicies` を追加し、一覧の許可 target フィルタ、target・cluster・VIP・snapshot・Agent 登録/レポート・失効への検査を適用。`v023-security-tests.sh` で gRPC/REST のテナント分離を確認。
- [x] 全展開方式で Agent の登録、証明書の更新・失効、ノード廃止を検証する。失効後の再接続、他クラスタへのなりすまし、権限外の設定参照・状態更新が拒否されることを確認する。リーフ証明書フィンガープリント、旧フィンガープリント失効を伴う自動更新、失効墓標（`RevokeAgentRegistration` / `arcalbctl agent revoke`）、既存ストリーム拒否を追加。単体テストと `v023-security-tests.sh` で Kubernetes/VM/BareMetal 経路の更新・旧証明書拒否・廃止を確認。
- [x] Operator・Controller・Agent の対応バージョン、更新順、混在可能な期間を定め、DaemonSet と systemd が混在する構成でも段階的な更新と切り戻しを試す。N/N-1 対応と 7 日間スキュー期間を [互換性、バージョンスキュー、アップグレード方針](docs/compatibility.ja.md) に明記。`staged-upgrade-tests.sh` で Controller、systemd Agent、Helm DaemonSet Agent を v0.22.0 から v0.23.0-rc1 へ段階更新し、通信を維持して切り戻し。

- [x] [CRD 方針](docs/crd-validation.ja.md) に沿って `v1alpha1` を維持し、既存 manifest、既定値、Status、Helm values の互換性と廃止予告期間を明文化する。v0.23.0 でも served/storage `v1alpha1` を維持し、互換性と 2 マイナーリリースの廃止予告方針を文書化、`chart-test.sh` で旧 v0.12.0 Helm values のレンダリングを確認。
- [x] v0.12.0 から各版へ順次 Helm 更新し、各段階で直前版への切り戻しを試す。CRD と既存 VIP の保持、通信影響、経路の過不足を記録する。`helm-upgrade-tests.sh` で既存 CRD/VIP 上に v0.12.0 を導入し、各リリースを v0.23.0-rc1 まで順次更新、各段階で直前リリースへ切り戻し（次段階用に再適用）、通信プローブ、CRD/VIP/LBCluster UID、VPP/FRR 経路、通信継続を確認（最大プローブギャップ 1420–1428 ms、準備完了後の欠落・古い経路なし）。

## 実装履歴（v0.8.0〜v0.15.0）

## v0.8.0：開発基盤の整理

- [x] [現行 Agent](cmd/arcalb-agent/main.go) から [Reconciler](internal/agent/reconciler/v2_reconciler.go)、[VPP の ApplyVIP](internal/agent/dataplane/vpp.go) までの更新処理を整理する。[Agent 更新フロー](docs/agent-update-flow.ja.md) に記載。
- [x] 旧 Controller、REST API v1、[旧 VPP Syncer](internal/agent/vpp/sync.go) の利用状況を確認し、互換性の維持範囲と廃止手順を決める。[旧コンポーネント](docs/legacy-components.ja.md) に記載。
- [x] 設定項目・環境変数を棚卸しし、日英ドキュメントを実装に合わせる。[設定ガイド](docs/configuration.ja.md) と [トラブルシューティング](docs/troubleshooting.ja.md) を参照。
- [x] Dependabot の更新失敗を解消し、依存関係の更新 PR を整理する。Go toolchain/依存関係、Docker ベースイメージ、GitHub Actions のバージョン、Python lockfile/lint ルールを更新して検証。
- [x] Go・Python のテストと静的解析、Go のレース検出、カバレッジ計測を CI で継続実行する。CI で `make vet`、`make lint`、`make test`（race + coverage）、Octavia driver の lint/type/tests + coverage upload、govulncheck を実行。
- [x] 現行の Operator・Agent を対象に統合テストと E2E 環境を整備し、実行手順を公開する。[E2E 検証環境](docs/e2e-lab.ja.md) に kind E2E（`test/e2e/kind-e2e.sh`）と Proxmox VPP/FRR/GRE4 ラボ（`test/e2e/proxmox/`）を記載。
- [x] コンテナイメージの脆弱性スキャンとリリース作業を自動化する。CI で Operator/Agent イメージを Trivy でスキャンし、`v*` タグ push で `.github/workflows/release.yml` が GitHub Release を作成、それを契機にイメージのビルド・push と成果物添付を実行。

**完了条件：** 新規開発者が手順に沿って環境を再現でき、VIP の作成・更新・削除に関する回帰を CI で検出できる。

## v0.9.0：高可用性と障害復旧

各試験で既存 TCP 接続と新規接続を分けて観測し、通信断時間、復旧時間、パケット損失、手動操作の要否を記録します。以下は検証する期待動作です。

| 障害シナリオ | 確認する動作 |
| --- | --- |
| Agent 再起動 | 既存通信を維持し、再起動後に設定を再同期する |
| Operator 停止・Kubernetes API 切断 | 最後に正常だった設定で通信を継続し、復旧後に変更を反映する |
| VPP 再起動 | VIP と Backend の設定を自動復元する |
| FRR 再起動 | 広報条件を満たす経路を再広報する |
| Backend 部分障害 | 正常な Backend に新規接続を振り分ける |
| Backend 全障害・復旧 | 設定したポリシーに従って経路を撤回・再広報する |
| LB ノード障害 | ECMP の経路が収束し、残存ノードで新規接続を受け付ける |
| ローカル DB 破損 | Kubernetes 上の設定から安全に復旧できる |

- [x] 同一設定の再適用、Backend の追加・削除、VIP 属性変更を分けて検証し、再作成が必要な条件を明記する。[高可用性と障害復旧の検証](docs/ha-recovery.ja.md) に記載。
- [x] 接続のドレインとローリングアップグレードが既存接続に与える影響を測る。[高可用性と障害復旧の検証](docs/ha-recovery.ja.md) に記載。
- [x] ヘルスチェック結果が頻繁に変わる状況で、経路の広報・撤回頻度を確認する。`test/e2e/proxmox/failure-tests.sh`（テスト 9）で計測: 2 秒 probe・rise/fall 1 で 約 43-44 秒間に 4 サイクル切り替え、撤回 4 回・再広報 4 回。詳細は [高可用性と障害復旧の検証](docs/ha-recovery.ja.md)。
- [x] プロセス停止、ネットワーク分断、VPP API タイムアウト、ディスク枯渇を再現する。プロセス停止・データプレーンのみのネットワーク分断・ノード単位の Kubernetes API 切断・VPP API タイムアウトは `test/e2e/proxmox/failure-tests.sh`、ローカル DB 破損・ディスク枯渇・Operator 停止・Kubernetes API サーバ停止は `test/e2e/proxmox/chaos-tests.sh` で自動化。結果と制約は [高可用性と障害復旧の検証](docs/ha-recovery.ja.md) に記載。

**完了条件：** 主要な障害試験を自動化し、シナリオごとの許容値、実測値、既知の制約、手動復旧が必要な条件を公開する。現状と実測値: [高可用性と障害復旧の検証](docs/ha-recovery.ja.md)。

## v0.10.0：可観測性と運用手順

- [x] VIP のトラフィック、Backend の正常性・応答時間、VPP のパケットドロップ、BGP 広報状態を監視する。v2 Agent の metrics endpoint に `arca_lb_vip_packets_total`、`arca_lb_vip_backend_flows`、`arca_lb_backend_up`、ヘルスチェックレイテンシ、`arca_lb_vpp_interface_drops_total`、`arca_lb_vip_route_advertised` を実装し、`test/e2e/proxmox/observability-tests.sh` で検証。[可観測性と運用手順](docs/observability.ja.md) に記載。
- [x] 設定の反映時間、失敗回数、期待状態と実状態の不一致を可視化し、メトリクスの系列数を管理する。`arca_lb_config_propagation_seconds`、`arca_lb_failures_total`、desired/applied generation、`arca_lb_vip_config_mismatch` を追加し、ラベル/カーディナリティ方針を [可観測性と運用手順](docs/observability.ja.md) に記載。
- [x] VirtualIP の Status・Conditions と Kubernetes Events から障害箇所を特定できるようにする。`ConfigInSync` Condition、Agent/Operator の Condition 変化 Event、切り分け手順を [可観測性と運用手順](docs/observability.ja.md) に追加。
- [x] Grafana ダッシュボード、PrometheusRule、アラートごとの復旧手順を提供する。`deploy/observability/grafana-dashboard.json`、`deploy/observability/prometheus-rules.yaml`、アラート別復旧手順を [可観測性と運用手順](docs/observability.ja.md) に追加。
- [x] 診断情報の収集方法を整備し、`kubectl` プラグインの必要性を評価する。`scripts/collect-diagnostics.sh` を追加し、kubectl のみの収集手順とプラグイン不要の評価を [可観測性と運用手順](docs/observability.ja.md) に記載。

**完了条件：** v0.9.0 で検証した代表的な障害を再現し、運用者がアラートと手順書から原因を特定して復旧を確認できる。

## v0.11.0：性能とスケーラビリティ

以下は負荷試験の候補規模です。サポート上限は実測後に決めます。

| 試験項目 | 小規模 | 中規模 | 大規模 |
| --- | ---: | ---: | ---: |
| VIP 数 | 100 | 1,000 | 10,000 |
| Backend 総数 | 1,000 | 10,000 | 100,000 |
| LB ノード数 | 2 | 8 | 32 |

- [x] スループット、PPS、CPS、同時接続数、レイテンシ（p50 / p95 / p99）を測定する。ラボ実測: 64 B で 21,033 req/s、1 KiB で 18,358 req/s / 19.99 MB/s、64 KiB で 15,754 req/s / 0.96 GB/s、50 並列で新規接続 6,408/s、p50/p95/p99 2/2/3 ms。手順と生結果は [性能とスケーラビリティの検証](docs/performance.ja.md) に記載。
- [x] パケットサイズ、CPU コア数、NUMA、HugePages、DPDK の設定による差を比較する。64 B / 1 KiB / 64 KiB と LB vCPU 1/2/4 を測定（2 vCPU 超の改善なし。VPP 単一 main thread・AF_PACKET・backend 律速）。ラボは NUMA 1 ノード・DPDK プラグインなしのため、NUMA/HugePages/DPDK の制約と本番向け指針を [性能とスケーラビリティの検証](docs/performance.ja.md) に記載。
- [x] VIP 作成から通信開始までの時間と、大量更新後の収束時間を測定する。単一 VIP 作成から初回通信まで約 1 秒。100 VIP/200 backend で作成 20 秒・更新 30 秒・削除 21 秒、200 VIP は 73 秒で収束したが Agent restart を観測、500-1,000 VIP は 2 vCPU/4 GiB ラボで timeout/OOM（詳細は [性能とスケーラビリティの検証](docs/performance.ja.md)）。
- [x] ヘルスチェックと Agent の CPU・メモリ使用量、goroutine 数、Kubernetes API への負荷を測定する。100 VIP 実行で Agent 0.07 cores、RSS 55-64 MB、goroutine 238-243、API 119.5 req/s 全体 / virtualips 79.2 req/s。client-go 既定 QPS 5/Burst 10 のスロットリングを確認し `kubernetes.qps`/`burst`（既定 50/100）を追加、1,000 VIP では OOM を確認。詳細は [性能とスケーラビリティの検証](docs/performance.ja.md)。
- [x] 長時間連続稼働でリソースリークや性能劣化を調べる。`test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh` を追加し、継続通信付き 600 秒 soak を実施。結果・しきい値・リソース増加サマリーは [性能とスケーラビリティの検証](docs/performance.ja.md) に記載。

**完了条件：** 測定環境、実行手順、結果、ボトルネックを公開し、規模別の推奨構成と検証済みの運用範囲を示す。

## v0.12.0：Kubernetes・OpenStack 連携とセキュリティ

### Kubernetes

- [x] Helm Chart と Operator の高可用性構成を検証する。`deploy/helm/arca-lb/`（HA Operator replicas=2、leader election、PDB、anti-affinity、強化 Agent、任意 NetworkPolicy）を追加し `test/helm/chart-test.sh`/CI で検証。HA Operator フェイルオーバーを Proxmox ラボの `test/e2e/proxmox/ha-operator-tests.sh` で検証（約 15 秒で切替、通信継続）。
- [x] CRD の `v1beta1` 移行可否と、CEL・Admission Webhook による入力検証の範囲を決める。v0.12/v1.0 では `v1alpha1` を維持する判断。移行手順と CEL/webhook/Operator の責務マトリクスを [CRD 検証の評価](docs/crd-validation.ja.md) に記載。
- [x] マルチテナントの分離方針を決め、IPv6・Dual Stack の対応範囲を確認する。namespace RBAC・VIP アドレスプール分離・共有 VPP/FRR の制約を [マルチテナント分離ポリシー](docs/tenant-isolation.ja.md)、IPv6/dual-stack の対応範囲を [IPv6 と Dual Stack の対応範囲](docs/ipv6-dual-stack.ja.md) に記載（IPv4 はラボ検証済み、IPv6 は API/validation/FRR 対応・E2E は IPv6 ラボが必要）。

### OpenStack Octavia

- [x] Octavia API の互換性一覧を作成し、Provider Driver の冪等性を検証する。互換性一覧と挙動を [Octavia 互換性と運用](docs/octavia-compatibility.ja.md) に記載。冪等な競合リトライと status 復旧を `octavia-driver/tests/test_idempotency_recovery.py` と CI の driver テストで検証。
- [x] Provisioning Status・Operating Status の整合性と、Kubernetes との状態不一致からの復旧を検証する。status マッピング、古い generation の扱い、定期同期、callback リトライ、孤立 VirtualIP の復旧手順を [Octavia 互換性と運用](docs/octavia-compatibility.ja.md) に記載し driver テストで検証。
- [x] Tempest による統合テストと、導入・アップグレード手順を整備する。`octavia-driver/tempest/` に Tempest プラグイン smoke test の骨子と実行前提/対象を追加。導入・アップグレード・ロールバック手順を [Octavia 互換性と運用](docs/octavia-compatibility.ja.md) に記載。Tempest は OpenStack 環境が必要なため Kubernetes のみのラボでは未実行。

### セキュリティ

- [x] RBAC、コンテナの権限・Capabilities、VPP API ソケットへのアクセスを必要最小限にする。Operator/Agent RBAC の verb を削減（`config/rbac/role_test.go` で強制）、Agent を非 privileged・read-only rootfs・最小限の `DAC_OVERRIDE`（FRR vty ソケット）と `NET_RAW`（ping ヘルスチェック）以外の全 capability drop・RuntimeDefault seccomp・明示的な `/run/vpp` `/run/frr` `/var/lib/arca-lb` mount に変更し Proxmox ラボで検証。
- [x] NetworkPolicy の例、SBOM、署名済みコンテナイメージを提供する。`deploy/kubernetes/networkpolicy-examples.yaml` と Helm 任意ポリシー、リリースワークフローでの CycloneDX SBOM 生成と keyless Cosign 署名を追加し、検証コマンドを [セキュリティ強化](docs/security.ja.md) に記載。
- [x] `SECURITY.md` に脆弱性の報告窓口と対応手順を記載する。

**完了条件：** サポート対象の構成と機能範囲を明示し、対象環境で導入・更新・ロールバックを再現できる。

## v0.13.0：データプレーン分断への対応

[障害試験 10](docs/ha-recovery.ja.md) では、LB1 宛ての通信をクライアント側で遮断しても BGP 経路が残りました。まず、どこから障害を観測できるかを切り分けます。

- [x] `failure-tests.sh` に別の観測点を追加し、単一クライアントの分断と LB 全体の転送障害を区別する。各経路の疎通、BGP path、新規接続失敗期間を記録する。一時 GRE4 vantage VIP（`10.80.0.105`）を client と peer/backend02 から到達可能にし、テスト 10 で client/監視のみの分断（経路・BGP・39 秒/38 秒の失敗期間・撤回なし）、テスト 11-12 でノード全体の転送/VPP 障害を記録。[データプレーン分断と経路除外](docs/data-plane-partitions.ja.md) に記載。
- [x] 外形監視とノード側の転送状態を照合し、自動撤回の条件、復旧判定、手動除外手順を決める。BFD が検知できる区間も確認する。自動撤回/復旧条件、BGP レベルの手動除外手順、BFD の検知範囲評価を [データプレーン分断と経路除外](docs/data-plane-partitions.ja.md) に記載。
- [x] LB1 の転送障害では LB1 のみを除外し、LB2 で新規接続が成功することを確認する。復旧後は再広報し、単一クライアント障害や監視断だけでは経路を撤回しないことを回帰試験にする。テスト 10 は client のみ/監視のみの分断を 35 秒（reconcile 間隔超）保持して撤回なしを確認、テスト 11 は手動 BGP 除外で LB1 のみ撤回・LB2 が処理、テスト 12 は VPP 障害で LB1 のみ自動撤回（BGP 撤回まで 25 秒、新規接続失敗 26 秒、復旧合計 56 秒）し VPP 復帰後に再広報することを確認。

## v0.14.0：大量更新と復旧時間

[v0.11.0 の計測](docs/performance.ja.md) では 200 VIP で Agent が再起動し、500 VIP で status 更新が遅延、1,000 VIP で OOM が発生しました。

- [x] 同じラボで 100 / 200 VIP を再測定し、再起動理由、ピーク RSS、API 書き込み数、収束時間を記録する。100 VIP 作成 36 秒 / status 書き込み 922 回。200 VIP 3 サイクル: 作成 64-72 秒、更新 16-33 秒、削除 42-43 秒、ピーク RSS 71.5-85.7 MB、restart 0、API status 書き込み数を [性能とスケーラビリティの検証](docs/performance.ja.md) に記録。
- [x] 重複する status 更新を削減し、正常な観測が TTL 切れにならないことを確認する。再起動時の古い経路の撤回時間も測る。Agent は TTL/2 以内の等価な status 書き込みと重複 HealthCheckReady 書き込みをスキップ。100 VIP を 130 秒アイドルしても `ConfigInSync=True` と観測鮮度を維持。`restart-recovery-tests.sh` で 50/200 VIP の stale クリーンアップを 10 秒/11 秒で計測（残存経路/VPP VIP 0）。
- [x] LB 1 台あたり 2 vCPU / 4 GiB、200 VIP・各 2 Backend で作成・更新・削除を 3 周し、予期しない再起動ゼロ、各操作 120 秒以内の収束を目指す。500 / 1,000 VIP は別途構成別に測定し、合格した規模だけを公開上限とする。3 周すべて予期しない restart 0、最大収束 72 秒（<120 秒）で合格。500 VIP 作成は 240 秒で未収束、1,000 VIP は 512 MiB で OOMKilled。このラボ構成の公開サポート範囲は 100 / 200 VIP（200 / 400 backend）。

## v0.15.0：複数 LB クラスタの一元管理

例：同じ Operator で外部向け `public` と内部向け `internal` を管理し、VIP ごとに配置先を指定します。まず同一 Kubernetes 内で検証し、各ノードと各 VIP の所属先は 1 つの LB クラスタに限定します。

- [x] v0.13.0 と並行して API を設計する。案は `LBCluster` CRD で対象ノードと許可する namespace・VIP 範囲を定義し、`VirtualIP.spec.clusterRef` で参照する。未登録の参照、権限外の配置、ノードの重複所属、VIP アドレスの競合を拒否する。クラスタスコープの `LBCluster` CRD、不変の `VirtualIP.spec.clusterRef`、共通配置ポリシー、任意の admission webhook、Operator の `Ready=False` 理由（`UnknownCluster`、`NamespaceNotAllowed`、`AddressOutOfRange`、`NodeOverlap`、`AddressConflict`、`ClusterInactive`）を追加。[複数 LB クラスタの一元管理](docs/multi-cluster.ja.md) を参照。
- [x] 既存の参照なし VIP は従来のノード群を表す `default` に限定する。全 Agent の更新完了まで複数クラスタを有効化できないようにし、旧 Agent への誤配信を防ぐ。暗黙の `default` が未所属ノードを旧 VIP 用に所有し、v0.15 Agent は `arcalb-agent-<node>` capability Lease を公開。非 default クラスタは全 Agent Pod の新しい Lease が揃うまで `Active=False`（`AgentsNotUpgraded`）。
- [x] Agent の VPP 設定・FRR 広報・ヘルスチェックと Operator の Status 集約を所属先に限定する。クラスタ別に Ready ノード数、VIP 数、障害を確認できるようにし、Octavia からの配置先指定と既定動作を定める。Agent は `LBCluster` を監視して VIP をフィルタし、他クラスタの保持状態を撤回・削除。Operator は `agentStatuses` をクラスタノードに限定し、`LBCluster.status` に Ready ノード数、VIP/障害数、ノード状態を表示。Octavia は `default_cluster_ref`（既定 `default`）と flavor メタデータ `cluster_ref` を追加。
- [x] 使用中のクラスタ削除と VIP の直接の所属変更を拒否する。移行時は旧経路の撤回と VPP 設定の削除を確認してから新しい配置先で広報する手順を検証する。`clusterRef` は CRD CEL と webhook で不変。使用中 `LBCluster` の削除は webhook で拒否し finalizer でブロック（VIP は通信継続）。`multi-cluster-tests.sh` で移行元の VPP/FRR 撤回後に移行先で広報することを確認。
- [x] **完了条件：** 2 クラスタ × 2 台で VIP を同時に作成・更新・削除し、対象外ノードの VPP 設定・BGP 広報が 0 件であることを確認する。片方の全ノード停止・復旧中も他方の通信、経路、Status が正常であることを E2E で確認する。Proxmox ラボで `default`（lb01/lb02）と `internal`（lb03/lb04）を使用。各クラスタ 10 VIP の同時作成・更新・削除で対象外 VPP/FRR 状態 0 件、両クラスタの通信・経路正常、不正配置拒否、internal 両ノード停止中および復旧後も default の通信・経路・Status 正常を確認。

## v1.0.0：リリース条件

- [x] 必須配布物が揃い、署名・チェックサム・SBOM の検証手順、日英の Quick Start、セキュリティサポート期間を公開している。署名済み Operator/Controller/Agent イメージと SBOM、署名済みチェックサムマニフェスト、Helm OCI chart、バージョン付き Octavia パッケージ、[セキュリティ強化](docs/security.ja.md) の検証手順、日英 Quick Start、[SECURITY.md](SECURITY.md) の保守期間（v1.0.x は 2027-12-27 まで、v0.27.x は 2027-03-27 まで）を公開しました。
- [x] 3 種のバックエンドで共通試験と復元試験に合格し、Kubernetes なしでの管理と、ローカル DB を持たない Agent の切断・再起動・全量同期を検証している。etcd/PostgreSQL/MySQL の共通テスト、`backup-restore-tests.sh`、`v025-recovery-tests.sh`、`baremetal-vm-tests.sh`、`multi-k8s-tests.sh`、`rest-octavia-tests.sh`、`v026-planned-shutdown-tests.sh` が v1.0.0-rc.1 で PASS。
- [x] 複数の展開先に同名ノードを置き、単一展開先内の複数 LB クラスタと展開先間の両方で設定・状態の分離と WAN 分断からの復旧を実証している。`multi-k8s-tests.sh` が v1.0.0-rc.1 で 2 クラスタ、3 LBCluster、再利用ノード名、分離、Status 鮮度、管理分断復旧を確認。
- [x] Controller の切替・全停止・復旧を試験し、Agent が Kubernetes API に直接接続せずに転送と経路制御を継続し、復旧後に最新の設定へ収束することを確認している。`v025-recovery-tests.sh` が 3 バックエンドの Controller 片系/全停止、DB 停止、WAN 分断、リストアを確認。`multi-k8s-tests.sh` とステートレス Agent 試験が Kubernetes API なしの転送維持と復旧収束を確認。
- [x] 同一・外部 Kubernetes、ベアメタル、VM で導入・更新・復旧に合格し、横断管理時の認可、管理回線断中の転送継続、再接続後の同期を検証している。`baremetal-vm-tests.sh`、`multi-k8s-tests.sh`、`staged-upgrade-tests.sh`、`v023-security-tests.sh`、kind Quick Start CI が v1.0.0-rc.1 で PASS。
- [x] 単一クラスタからの移行、複数 LB クラスタ間の分離、旧版へ戻す前の `default` への集約手順を検証している。`multi-cluster-tests.sh` と `multi-k8s-tests.sh` が分離と移行・クリーンアップを確認。旧 v1 コンポーネントは v1.0.0 で非配布とし、Controller v2 への移行を文書化。
- [x] API の後方互換性と非推奨化の方針を公開している。SemVer/後方互換性、API/CRD/設定互換性、`v1alpha1` 維持、更新/切り戻し経路、廃止予告期間、既知の制約を [互換性](docs/compatibility.ja.md) に公開。
- [x] 主要な障害復旧試験と代表構成での 10 分間の負荷試験に合格している。v1.0.0-rc.1 で etcd/PostgreSQL/MySQL の 600 秒耐久試験、v0.25 復旧/リストア、バックアップ復元、セキュリティ、計画停止、障害、HA Operator 試験が PASS。
- [x] 試験構成、負荷条件、測定結果を公開し、長期安定性と運用上限は未検証と明記している。条件・結果を [E2E ラボ](docs/e2e-lab.ja.md)、[性能](docs/performance.ja.md)、[v1.0.0 リリースノート](docs/release-notes-v1.0.0.ja.md) に公開し、72 時間安定性と VIP 500/1,000 規模を未検証として明記。
- [x] 重大な未対応の脆弱性がない。`govulncheck ./...` は脆弱性なし、CI Trivy スキャンは v1.0.0-rc.1 の Operator/Controller/Agent イメージで修正可能な CRITICAL/HIGH なし、未解決の重大勧告なし。
- [x] 監視、アラート、障害復旧の手順を検証している。`v025-recovery-tests.sh` が配信/NACK/最終同期/DB 可用性メトリクス、アラートルール、影響ノード特定を確認。監視テストと手順は [可観測性](docs/observability.ja.md) に文書化。
- [x] インストール、アップグレード、ロールバックの試験に合格している。`baremetal-vm-tests.sh`、`staged-upgrade-tests.sh`、`multi-k8s-tests.sh`、kind Quick Start CI、Helm chart 試験が v1.0.0-rc.1 で PASS。
- [x] Kubernetes・VPP・FRR・Octavia の対応バージョンを明記している。検証済みバージョン（Kubernetes 1.28+、ラボ k3s v1.37.4、VPP 25.10、FRR 10.7、OpenStack Octavia Zed+ 互換範囲・Tempest は P1 保留）を [互換性](docs/compatibility.ja.md)、[インストール](docs/installation.ja.md)、Quick Start に記載。
- [x] CI とリリース試験に合格し、主要な日英ドキュメントを更新している。PR #161 と v1.0.0-rc.1 タグワークフローが PASS（lint、vet、race テスト、codegen、protobuf、govulncheck、Trivy、Helm chart、Octavia 186 テスト、kind E2E/Quick Start）。日英ドキュメント、Quick Start、リリースノート、セキュリティ/互換性方針を更新。

## v1.x 以降の候補

利用者の需要、既存機能との重複、VPP の対応可否を確認してから採否を決めます。

| バージョン案 | 候補 |
| --- | --- |
| v1.1 | IPAM・アドレスプールからの自動割り当て |
| v1.2 | 任意の Local Operator が各 Kubernetes の `LoadBalancer` Service、EndpointSlice、Gateway API（TCPRoute / UDPRoute）を監視し、Controller に同期する。配置決定と競合検出は Controller が担う |
| v1.3 | LB クラスタ間の自動フェイルオーバー |
| v1.4 | Multi-VRF・テナント分離の強化 |
| v1.5 | マルチリージョンの経路制御・Anycast |
| v1.x（時期未定） | 大規模・広域環境向けに中央と Regional Controller を併用する構成（P1）、完全分離が必要な環境向けに Kubernetes ごとに独立した管理プレーンを置く構成（P2）を評価する |
| 時期未定 | BFD、Backend の重み付け、セッション維持の拡張、トポロジーを考慮した経路制御、Terraform Provider、Web ダッシュボード |

## v1.5 の機能実装後：最終負荷試験

- [ ] 3 種のストレージで 100 / 200 / 500 / 1,000 VIP と段階的に規模を増やし、各 VIP に Backend 2 台を設定する。作成・更新・削除を 3 周し、構成別の収束時間と運用上限を測る。
- [ ] 合格した最大規模の代表構成で 72 時間、通信と定期更新を継続する。予期しない再起動・収束失敗ゼロを確認し、RSS、FD、goroutine、p99 の推移と推奨構成を公開する。

v1.0.0 までは L4 の信頼性と運用性に開発を集中し、L7 プロキシ、TLS 終端、独自 Web UI は対象外とします。
