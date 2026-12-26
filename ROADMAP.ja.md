# arca-lb 開発ロードマップ

[English](ROADMAP.md) | 日本語

arca-lb は、ベアメタルやプライベートクラウドで運用できる高性能な L4 ロードバランサーを目指します。VPP によるパケット処理、BGP / ECMP による水平分散、Kubernetes CRD による設定管理、OpenStack Octavia 連携を開発の柱とします。

**v1.0.0 までの最優先事項は、設定変更時の通信への影響と、障害からの復旧時間を実環境に近い構成で検証することです。**

このロードマップは `v0.7.2` に続くリリース計画案です。リリース日は未定です。チェック項目には既存機能の検証も含みます。実測結果やテスト、運用手順など、完了を確認できる根拠を残します。

## 全体計画

| バージョン | 優先度 | 目標 |
| --- | --- | --- |
| v0.8.0 | P0 | 現行の実行経路を整理し、回帰を検出できる環境を作る |
| v0.9.0 | P0 | 設定変更・障害時の通信影響と自動復旧を検証する |
| v0.10.0 | P1 | 運用者が障害を検知し、原因を特定できるようにする |
| v0.11.0 | P1 | 再現可能な測定結果に基づき、推奨構成と運用上限を示す |
| v0.12.0 | P1 | Kubernetes・OpenStack での導入と更新を標準化する |
| v1.0.0 | P0 | 本番運用に必要なリリース条件を満たす |
| v1.x 以降 | P2 | 利用者の需要と検証結果に応じて機能を拡張する |

P0 は最優先の作業とリリースの必須条件、P1 は本番運用に向けて進める作業、P2 は将来の候補です。

## 直近の作業（Issue 候補）

v0.8.0 で 1〜3、v0.9.0 で 4〜8、v0.10.0 で 9、v0.11.0 で 10 を進めます。4〜8 は共通の E2E 環境を使い、各試験で設定、観測結果、合否判定を記録します。規模は相対的な見積もりです。

| 順番 | 作業 | 優先度 | 規模 |
| --- | --- | --- | --- |
| 1 | 旧 Controller・VPP Syncer の呼び出し元と利用者を調査する | P0 | S |
| 2 | Dependabot の更新失敗を調査し、CI を安定させる | P0 | S |
| 3 | Kubernetes・VPP・FRR を組み合わせた E2E 環境を構築する | P0 | L |
| 4 | Backend 変更時の VIP 再作成の有無と既存接続への影響を検証する | P0 | M |
| 5 | Agent 再起動時の状態復元を検証する | P0 | M |
| 6 | VPP 再起動後の自動再同期を検証する | P0 | M |
| 7 | Backend 全障害・復旧時の BGP 経路撤回と再広報を検証する | P0 | M |
| 8 | 複数 LB ノードで ECMP のフェイルオーバーを検証する | P0 | L |
| 9 | Grafana ダッシュボードと Prometheus アラートルールを提供する | P1 | M |
| 10 | 再現可能な性能ベンチマークを整備する | P1 | L |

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
- [x] 長時間連続稼働でリソースリークや性能劣化を調べる。`test/e2e/proxmox/endurance-tests.sh` を追加し、継続通信付き 600 秒 soak を実施。結果・しきい値・リソース増加サマリーは [性能とスケーラビリティの検証](docs/performance.ja.md) に記載。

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

- [x] RBAC、コンテナの権限・Capabilities、VPP API ソケットへのアクセスを必要最小限にする。Operator/Agent RBAC の verb を削減（`config/rbac/role_test.go` で強制）、Agent を非 privileged・read-only rootfs・全 capability drop・RuntimeDefault seccomp・明示的な `/run/vpp` `/run/frr` `/var/lib/arca-lb` mount に変更し Proxmox ラボで検証。
- [x] NetworkPolicy の例、SBOM、署名済みコンテナイメージを提供する。`deploy/kubernetes/networkpolicy-examples.yaml` と Helm 任意ポリシー、リリースワークフローでの CycloneDX SBOM 生成と keyless Cosign 署名を追加し、検証コマンドを [セキュリティ強化](docs/security.ja.md) に記載。
- [x] `SECURITY.md` に脆弱性の報告窓口と対応手順を記載する。

**完了条件：** サポート対象の構成と機能範囲を明示し、対象環境で導入・更新・ロールバックを再現できる。

## v1.0.0：リリース条件

- [ ] API の後方互換性と非推奨化の方針を公開している。
- [ ] 主要な障害復旧試験が合格し、本番相当環境での長期稼働実績を記録している。
- [ ] ベンチマーク結果、推奨構成、検証済みの運用上限を公開している。
- [ ] 重大な未対応の脆弱性がない。
- [ ] 監視、アラート、障害復旧の手順を検証している。
- [ ] インストール、アップグレード、ロールバックの試験に合格している。
- [ ] Kubernetes・VPP・FRR・Octavia の対応バージョンを明記している。
- [ ] CI とリリース試験に合格し、主要な日英ドキュメントを更新している。

## v1.x 以降の候補

利用者の需要、既存機能との重複、VPP の対応可否を確認してから採否を決めます。

| 優先度 | 候補 |
| --- | --- |
| 高 | Kubernetes Service `LoadBalancer`、Gateway API（TCPRoute / UDPRoute）、IPAM、BFD |
| 中 | Backend の重み付け、セッション維持の拡張、Multi-VRF、トポロジーを考慮した経路制御、Terraform Provider |
| 低 | Web ダッシュボード、複数クラスタの統合管理 |

v1.0.0 までは L4 の信頼性と運用性に開発を集中し、L7 プロキシ、TLS 終端、独自 Web UI は対象外とします。
