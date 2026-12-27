# arca-lb v1.0.0 リリースノート

[English](./release-notes-v1.0.0.md) | [日本語](./release-notes-v1.0.0.ja.md)

**状態：** v1.0.0-rc.1 はリリース候補検証ビルド、v1.0.0 は正式リリースです
（2026-12-27）。各リリース条件に紐付く試験記録は
[v1.0.0 リリース検証記録](./release-notes-v1.0.0.ja.md#リリース検証記録) を参照してください。

## ハイライト

- ベアメタル・VM・Kubernetes 向けの本番運用 L4 ロードバランサー：VPP
  データプレーン、FRR/BGP ECMP 経路、ヘルスチェック、L3DSR/NAT/GRE 転送。
- ステートレス Agent と mTLS Controller ストリーム。Active-Active Controller v2
  が etcd・PostgreSQL・MySQL の共有外部ストレージを使用し、Agent 側 DB を持ちません。
- Kubernetes Direct モード（Operator + DaemonSet Agent）と、新規導入で推奨する
  Controller モード（systemd またはリモート Kubernetes Agent、マルチクラスタ、
  Agent のみの Helm 導入を含む）。
- 認証付き Controller REST API と OpenStack Octavia プロバイダードライバー
  （Kubernetes CRD モードと Controller REST モード）、バージョン付き Python
  wheel/sdist。
- セキュリティと運用：最小権限 RBAC、コンテナ強化、Agent 証明書の更新・失効、
  target 認可、診断（`arcalbctl config validate`、`doctor`、`vip list --status`、
  診断バンドル）、メトリクス/アラート/手順書、計画停止手順。
- 検証可能なリリース：署名済み Operator/Controller/Agent イメージと SBOM、
  バイナリ・systemd パッケージ・イメージアーカイブ・Helm chart・Octavia パッケージを
  対象とする署名済み SHA-256 チェックサムマニフェスト、Helm OCI chart
  （`oci://ghcr.io/akam1o/charts/arca-lb`）、draft 検証後のリリース公開ゲート。

## 互換性と更新

- リリースタグは Semantic Versioning に従います（`v1.0.x` は安定互換ラインで、
  パッチリリースは後方互換な修正・セキュリティ更新）。
- `arca.io/v1alpha1` を v1.0.0 でも唯一の served/storage CRD バージョンとして
  維持します。`v1beta1` 移行は含みません。
- 対応更新経路：v0.27.x → v1.0.x（Controller → Operator → Agent → Octavia の
  ローリング更新、N/N-1 スキュー期間内）。v0.25.x・v0.26.x は先に v0.27.x を
  経由する必要があります。更新前にストレージをバックアップし、切り戻し用に
  前バージョンの配布物を保持してください。
- Helm chart 既定値は Kubernetes Direct の更新・切り戻し互換のため
  `operator.enabled: true`、`agent.source: kubernetes` を維持します。新規導入では
  Controller モードを推奨し、明示的に選択します。
- 対応バージョン、メンテナンス期間、バックポート規則、EOL は
  [SECURITY.md](../SECURITY.md) と [互換性](./compatibility.ja.md) を参照してください。
  v1.0.x は 2027-12-27 まで、v0.27.x は 2027-03-27 まで移行メンテナンス、
  v0.26.x は既公開の 2027-03-27 まで、v0.25.x 以前は EOL です。

## 破壊的変更と廃止予告

- v0.27.0 からの API・CRD・設定・Helm values の破壊的変更はありません。
- 旧 v1 Controller（`cmd/arcalb-controller`）、REST API v1、gRPC `ConfigSync`、
  旧 v1 Agent パッケージは v1.0.0 でも非配布・非サポートです。Controller v2
  （`arcalb-controller-v2`）と v2 Agent を使用してください。
  [旧コンポーネント](./legacy-components.ja.md) を参照してください。

## 既知の制約と未検証範囲

- OpenStack Octavia Tempest 実行と IPv6/デュアルスタックの疎通・経路撤回は P1
  項目で未検証・公式サポート外です。
- ラボ 2 vCPU / 4 GiB Agent 構成での VIP 500 / 1,000 は非対応で、長期（72 時間）
  安定性は未検証です（v1.5 以降に実施予定）。
- Kubernetes Agent のみの Helm + PostgreSQL/MySQL、Controller REST/Octavia の
  100 VIP 規模・SQL ストレージ、etcd 3.5.x・PostgreSQL 16・MySQL 8.0.32 以外の
  ストレージバージョンは公式サポート外です。
- 現行 VPP LB 経路では Backend の重みはメタデータのみで、Layer 7 機能は対象外です。

## 配布物と検証

リリース成果物、署名、SBOM、チェックサムマニフェスト、OCI Helm chart は
[セキュリティ強化](./security.ja.md)、
[Kubernetes クイックスタート](./quickstart-kubernetes.ja.md)、
[systemd クイックスタート](./quickstart-systemd.ja.md) を参照してください。
正式版は `v1.0.0` タグ、リリース候補は `v1.0.0-rc.1` タグを使用します。
Python パッケージバージョンは `v1.0.0-rc.1` を `1.0.0rc1` に正規化します。

## リリース検証記録

ロードマップのリリース条件は、配布物バージョン・環境・結果・試験記録に紐付けて
以下に記載します。

| リリース条件 | 配布物バージョン | 環境 | 結果 / 記録 |
| --- | --- | --- | --- |
| リリース成果物検証（プレリリース、署名、チェックサム、SBOM、OCI chart、RC イメージ） | v1.0.0-rc.1 | GitHub Release / GHCR | PASS：プレリリースに必須成果物 27 点を公開。チェックサムマニフェスト、SBOM JSON、Octavia wheel `1.0.0rc1`、OCI chart `1.0.0-rc.1`、イメージマニフェスト、CI Cosign 検証が PASS |
| クリーン導入（Kubernetes Direct/Controller モード、複数クラスタ、systemd ベアメタル/VM） | v1.0.0-rc.1 | Proxmox ラボ / CI kind | PASS：systemd Quick Start（`v027-quickstart-tests.sh`）、systemd ベアメタル/VM（`baremetal-vm-tests.sh`）、Controller マルチクラスタ Agent のみ Helm（`multi-k8s-tests.sh`）、Kubernetes なし REST/Octavia（`rest-octavia-tests.sh`）、RC CI の Direct モード kind chart Quick Start |
| 段階更新・切り戻し v0.27.0 → v1.0.0-rc.1 | v0.27.0, v1.0.0-rc.1 | Proxmox ラボ Helm/systemd 混在 | PASS：`staged-upgrade-tests.sh` が Controller・systemd Agent・DaemonSet Agent を N/N-1 内で更新し、通信を維持して v0.27.0 へ切り戻し。`baremetal-vm-tests.sh` がパッケージ更新/切り戻しと OS 再起動復旧を検証 |
| 10 分間負荷試験（etcd、PostgreSQL、MySQL） | v1.0.0-rc.1 | Proxmox ラボ | PASS：`endurance-tests.sh` 600 秒 × 3 バックエンド、固定 VIP 100 + 切替 VIP 1、各 120 変更。予期しない再起動・NACK・コミットエラー・収束失敗・誤配送 0（コミット avg/p95：etcd 11.1/16.2 ms、PostgreSQL 10.3/12.2 ms、MySQL 12.8/18.0 ms） |
| 復旧・セキュリティ再試験 | v1.0.0-rc.1 | Proxmox ラボ | PASS：`v025-recovery-tests.sh`（etcd/PostgreSQL/MySQL の Controller 片系/全停止、DB 停止、WAN 分断、リストア + Agent 再起動、既存/新規接続失敗 0）、`backup-restore-tests.sh`（3 バックエンド）、`v023-security-tests.sh`（認可、証明書更新・失効）、`v026-planned-shutdown-tests.sh`（計画停止、DB 保守、OS 再起動、診断）、`v026-kubernetes-drain-tests.sh`、`failure-tests.sh`（VPP/FRR/Backend 障害、分断、API 切断）、`ha-operator-tests.sh` |
| CI・単体・chart・Octavia 試験 | v1.0.0-rc.1 / main | GitHub Actions | PASS：PR #161 とタグワークフロー（lint、vet、race テスト、codegen、protobuf、govulncheck、Trivy、Helm chart、Octavia ruff/mypy/pytest 186、kind E2E と候補 Quick Start）。正式版の成果物再検証は公開前に v1.0.0 リリースワークフローで実施 |
