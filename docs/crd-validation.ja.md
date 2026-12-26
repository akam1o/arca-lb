# CRD バージョンと検証責務の評価 (v0.12.0)

[English](./crd-validation.md) | [日本語](./crd-validation.ja.md)

このドキュメントは v0.12.0 における VirtualIP CRD の `v1alpha1` から
`v1beta1` への移行評価と、CRD OpenAPI/CEL と任意の Admission Webhook の
検証責務の分担を記載します。

## 現状

- API group/version: `arca.io/v1alpha1`（storage/served version）。
- CRD: `config/crd/bases/arca.io_virtualips.yaml` と
  `deploy/helm/arca-lb/crds/arca.io_virtualips.yaml`。
- 構造化 OpenAPI schema と CEL `x-kubernetes-validations` で、フィールド単位・
  フィールド間の検証（アドレスファミリと encap の整合、health check の
  timeout < interval、HTTP/TCP 必須ブロック、backend アドレス重複、数値範囲、
  長さ/パターン上限）を実施。
- 任意の validating webhook（`--enable-webhooks`、`internal/operator/webhook` の
  Go 検証）は同梱 manifest / Helm chart では既定無効。

## v1beta1 移行の判断

**v0.12.0/v1.0.0 の判断:** `v1alpha1` を served/storage version のまま維持し、
今回のリリースでは `v1beta1` を導入しません。v1.0.0 以降、または破壊的 schema
変更が必要になった時点で再評価します。

理由:

1. VirtualIP schema は既に CRD OpenAPI/CEL で構造的に検証されており、検証強化の
   ためのバージョンアップは不要。
2. `v1beta1` を追加する場合は `v1alpha1` オブジェクトとの conversion（None または
   Webhook）、conversion webhook の serving/証明書、storage-version migration 手順が
   必要となり、v1.0.0 前にその運用負荷を増やす正当化がない。
3. 既存 manifest、Octavia driver（`arca.io/v1alpha1`）、ラボツールは `v1alpha1` を
   前提としており、互換性の変動を避けられる。

必要時の移行手順:

1. 同一または変換可能な schema の `v1beta1` types、deepcopy/CRD を追加。
2. `v1alpha1` と `v1beta1` を両方 serve。wire-compatible なら `strategy: None`、
   非互換なら TLS 証明書付き conversion webhook を追加。
3. 既存オブジェクトを read/write または storage-version migration Job で移行し、
   `kubectl get virtualips.v1alpha1.arca.io` / `v1beta1` の両方で確認。
4. 文書化した非推奨期間後に `v1alpha1` を非推奨化。

## 検証責務マトリクス

| 関心事 | CRD OpenAPI / CEL | Admission Webhook | Operator / Agent |
| --- | --- | --- | --- |
| 必須・enum・範囲・長さ・パターン | あり（schema） | 早期エラーとして同等検証 | なし |
| アドレスファミリと encapType の整合 | あり（CEL） | あり | 防御的チェック |
| backend 重複禁止・最大数 | あり（CEL/schema） | あり | 防御的 |
| health check 必須ブロック・timeout < interval | あり（CEL） | あり | 防御的 |
| LBCluster 間の namespace 横断 VIP アドレス競合 | CEL では不可 | あり（`LBCluster`/`VirtualIP` の live 検証） | 共通 `internal/lbcluster` 配置ポリシー |
| LBCluster ノード重複・namespace/VIP 範囲・clusterRef 不変 | `clusterRef` は CEL で不変 | あり（ノード/VIP の live 参照） | LBClusterReconciler、Agent フィルタ、finalizer |
| 旧 Agent 混在時のマルチクラスタ有効化 | なし | inactive クラスタ向け VIP を拒否 | Agent capability Lease ゲート |
| クラスタ容量・rollout 安全性 | なし | なし | Rollout Lease、Agent reconcile |
| Agent/VPP 状態・Conditions | なし | なし | status updater、Operator 集約 |
| Octavia 固有マッピング（flavor、member port） | なし | なし | Octavia provider driver |

指針:

- 自己完結するフィールド検証は CRD（OpenAPI/CEL）に置き、webhook 無効時でも不正な
  オブジェクトを拒否できるようにします。
- Admission Webhook はクラスタ状態の参照や分かりやすいエラーメッセージが必要な
  意味的検証に使用し、任意・冪等に保ちます。
- 状態を持つ reconcile ロジックを admission に重複させず、status/データプレーン状態の
  source of truth は Operator/Agent とします。
- フィールド追加時は CRD CEL、Go validation（`internal/virtualip/validation`）、
  webhook テスト、Octavia driver validation を同時に更新します。

## 検証

- `api/v1alpha1/crd_validation_test.go` と `internal/virtualip/validation` テストで
  受理/拒否 spec を検証。
- `make verify-generate` で生成 CRD/deepcopy と型定義の一致を確認。
- Helm chart の CRD コピーは `test/helm/chart-test.sh` で検証。
