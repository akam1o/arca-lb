# 性能とスケーラビリティの検証 (v0.11.0)

[English](./performance.md) | [日本語](./performance.ja.md)

このドキュメントは v0.11.0 の Proxmox ラボでの性能・スケーラビリティ実測、
試験手順、確認されたボトルネック、推奨構成、検証済みの運用範囲を記載します。
ラボ環境は [E2E 検証環境](./e2e-lab.ja.md)、障害動作は
[高可用性と障害復旧の検証](./ha-recovery.ja.md) を参照してください。

## 試験環境

| 項目 | 値 |
| --- | --- |
| ハイパーバイザー | Proxmox VE、AMD Ryzen 7 PRO 4750GE、16 vCPU、NUMA 1 ノード |
| ラボ VM | `arcalb-cp` (3 GiB)、`arcalb-lb01`/`arcalb-lb02` (4 GiB、既定 2 vCPU)、backend/client VM |
| Kubernetes | k3s `v1.37.4+k3s1`（server 1 + agent 2） |
| データプレーン | VPP `25.10-release`、AF_PACKET `host-ens19`、main thread 1、DPDK プラグインなし |
| ルーティング | FRR `10.7.1` |
| HugePages | LB VM に 1024 × 2 MiB 設定済み。VPP startup config は DPDK/HugePages 未使用 |
| 負荷生成 | backend 上の Go `perf-server`（`/bytes/<n>` 固定長応答）、client VM の `wrk` / `ab` |
| 通信 VIP | GRE4 `10.80.0.104:8081`、backend 2 台（`10.80.0.11`, `10.80.0.12`） |
| 並列数 | 50 接続、wrk 2 スレッド、特記なき限り 5 秒 |

ラボは単一ホスト上の仮想化環境（2 vCPU/4 GiB）であり、機能的な性能比較と
コントロールプレーンのスケーリング試験向けです。ベアメタル VPP の線速
ベンチマークには適しません。

## 手順

### データプレーン通信試験

```bash
export KUBECONFIG=/tmp/arcalb-kubeconfig
RUN_BULK=0 RUN_TRAFFIC=1 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=cores2 \
  ./test/e2e/proxmox/performance-tests.sh
```

スクリプトは Linux amd64 用の Go `perf-server` をビルドして両 backend に配置し、
port 8081 で `arcalb-perf-server.service` として起動、一時 GRE4 VIP を作成して
以下を実行します。

- `wrk -t2 -c50 -d5s --latency /bytes/<64|1024|65536>`（リクエスト数・転送量）
- `ab -k -n 20000 -c50 /bytes/64`（p50/p95/p99 レイテンシ）
- `wrk -H "Connection: close"`（新規接続/秒）

生出力と `summary-<label>.txt` は `RESULTS_DIR` に保存されます。

### コントロールプレーン一括試験

```bash
RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=100 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=bulk100 \
  ./test/e2e/proxmox/performance-tests.sh
```

`VIP_COUNT` 個の VirtualIP（GRE4 port 80、backend 2、TCP ヘルスチェック）を生成し、
以下を計測します。

- 作成収束: apply → 全 VIP が `Ready`、`DataPlaneReady`、`Serving`、
  `RouteAdvertised`、`ConfigInSync=True` かつ現 generation になるまで
- 更新収束: 全 VIP の backend weight 変更（非破壊）→ 収束まで
- 削除収束: 全 VIP 削除 → 0 件になるまで
- Agent CPU cores、RSS、goroutine、open FD、失敗カウンタ差分、Kubernetes API
  リクエストレート（`apiserver_request_total` 全体と `resource="virtualips"`）

### CPU コア比較

```bash
./test/e2e/proxmox/set-lb-cores.sh 1
RUN_BULK=0 RUN_TRAFFIC=1 RESULTS_DIR=/tmp/arcalb-perf RESULT_LABEL=cores1 \
  ./test/e2e/proxmox/performance-tests.sh
./test/e2e/proxmox/set-lb-cores.sh 2
```

`set-lb-cores.sh` は Proxmox の VM 131/132 のコア数を変更して再起動し、ノード・
Agent・VIP の復旧を待ちます。

### 長時間連続稼働試験

```bash
DURATION_SECONDS=600 SAMPLE_INTERVAL=30 RESULTS_DIR=/tmp/arcalb-endurance RESULT_LABEL=cores2 \
  ./test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh
```

GRE4 VIP に継続的な `wrk` 通信を流しながら、Agent の CPU、RSS、goroutine、
open FD、失敗数、mismatch、serving/route 状態、ヘルスチェック probe 数、
Pod restart 数をサンプリングします。

## 結果

2026-12-26 のラボ実測値です（特記なき限り LB VM 2 vCPU）。

### スループット、レイテンシ、接続レート

| ペイロード | LB vCPU | リクエスト/秒 | 転送量 | p50 / p95 / p99 | 新規接続/秒 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 64 B | 1 | 18,257 req/s | 3.13 MB/s | 2 / 2 / 4 ms | 7,182 /s |
| 64 B | 2 | 21,033 req/s | 3.61 MB/s | 2 / 2 / 3 ms | 6,408 /s |
| 64 B | 4 | 18,217 req/s | 3.13 MB/s | 2 / 2 / 3 ms | 6,130 /s |
| 1 KiB | 1 | 17,857 req/s | 19.45 MB/s | — | — |
| 1 KiB | 2 | 18,358 req/s | 19.99 MB/s | — | — |
| 1 KiB | 4 | 18,168 req/s | 19.79 MB/s | — | — |
| 64 KiB | 1 | 15,751 req/s | 0.96 GB/s | — | — |
| 64 KiB | 2 | 15,754 req/s | 0.96 GB/s | — | — |
| 64 KiB | 4 | 15,126 req/s | 0.92 GB/s | — | — |

一時 VIP 作成から初回通信成功まで: 2 vCPU 実行で **約 1 秒**
（apply、riseCount 1 のヘルスチェック、VPP プログラミング、初回 HTTP 応答を含む）。

考察:

- LB VM の vCPU を 1→4 に増やしてもスループット・レイテンシは改善しませんでした
  （実行間のばらつき ±10% 程度）。ラボ VPP は既定の単一 main thread・
  AF_PACKET host-interface で動作し、backend/client VM も同じ Proxmox ホストを
  共有しているため、この負荷では LB CPU がボトルネックではありません。
- 64 KiB ペイロードでは約 0.96 GB/s に達し、p50 レイテンシも低い値でした。
  大ペイロードは VM の virtio/AF_PACKET と Go backend に律速されます。
- 新規接続は 50 並列で約 6-7k/s で、keep-alive リクエストより接続確立コストが
  大きくなります。
- 64 B の p99 は 3-4 ms で安定しています。探索実行で wrk の裾が一時的に
  約 200 ms まで上がるケースがありましたが、`ab` の分布では再現せず、共有ホスト上
  の client/backend スケジューリングに起因すると考えています。

### コントロールプレーンのスケーリング

| 規模 | フェーズ | 時間 | Agent CPU (cores) | Agent RSS | goroutine | API req/s (全体 / virtualips) | 結果 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |
| 100 VIP / 200 backend | 作成 | 20 s | 0.073 | 55.4 MB (+13.4) | 238 | 119.5 / 79.2 | 収束・安定 |
| 100 VIP / 200 backend | 更新 | 30 s | 0.076 | 63.9 MB (+8.0) | 243 | 83.5 / 66.7 | 収束・安定 |
| 100 VIP / 200 backend | 削除 | 21 s | 0.020 | 59.1 MB (−4.9) | 43 | 17.5 / 15.0 | 収束・安定 |
| 200 VIP / 400 backend | 作成 | 73 s | — | — | — | 129.4 / 71.8 | 収束したが実行中に Agent restart |
| 200 VIP / 400 backend | 更新 | 17 s | 0.082 | 54.2 MB | 33 | 161.5 / 104.5 | 収束 |
| 200 VIP / 400 backend | 削除 | 41 s | 0.034 | 53.9 MB | 43 | 36.9 / 15.4 | 収束 |
| 500 VIP / 1,000 backend | 作成 | 600 s タイムアウト | — | — | — | — | 未収束（多数の VIP で `ConfigInSync=False`） |
| 1,000 VIP / 2,000 backend | 作成 | 600 s タイムアウト | — | — | — | — | 256 MiB / 512 MiB で Agent が OOMKilled |

主な知見・ボトルネック:

1. **Agent のクライアント側 API スロットリング（修正済み）**: client-go 既定値
   （QPS 5 / Burst 10）では 100 VIP が 600 秒以内に収束せず、status 更新が
   `client-side throttling` で制限されていました。v0.11.0 で Agent の status
   updater、watcher、rollout クライアント向けに `kubernetes.qps` / `burst`
   （既定 50 / 100）を追加したところ、100 VIP は約 20 秒で失敗 0 件のまま
   収束しました。
2. **500 VIP での status 更新と churn**: 2 vCPU ラボでは 500 VIP の多くが
   status TTL 2 分以内に Agent 観測が更新されず `ConfigInSync=False` のまま
   になりました。Agent/Operator の status 書き込み churn と Kubernetes API/etcd
   負荷が VM 構成上の律速です。大規模化にはコントロールプレーンの CPU 増強や
   `agent.statusTTL`、`reconcileInterval`、status 更新頻度の調整が必要です。
3. **1,000 VIP での Agent メモリ上限**: 1,000 VIP 実行は元の 256 MiB と
   引き上げ後の 512 MiB の両方で OOMKilled になりました。再起動直後の RSS は
   約 180-196 MB、goroutine は約 1,390 で処理継続中でした。既定 manifest は
   limits 512 MiB / requests 256 MiB に引き上げましたが、1,000 VIP 以上では
   より大きいメモリ上限（例: 1-2 GiB）とコントロールプレーン sizing の検証が
   必要です。
4. **再起動時の stale クリーンアップは直列**: 多数の VPP VIP を保持した Agent が
   再起動すると、起動時の stale クリーンアップが FRR 経路を 1 VIP ずつ撤回し
   （実測約 0.15 秒/VIP）、大規模失敗後の起動時間が延びます。
5. **VPP/FRR プログラミング**は 100 VIP では主要ボトルネックではありません。
   経路広報は `vtysh` を逐次実行するため、大量 VIP では影響が出ます。

## NUMA・HugePages・DPDK の評価

Proxmox ラボ VM は NUMA 1 ノードで、VPP は AF_PACKET `host-ens19`（DPDK 不使用）、
DPDK プラグインも未ロードです。そのためラボで有意な NUMA/HugePages/DPDK 比較は
実施できません。

- **NUMA**: 1 ノードのため比較不能。本番では VPP の main/worker スレッドと NIC
  キュー、メモリを同じ NUMA ノードに固定してください。
- **HugePages**: LB VM には 1024 × 2 MiB の HugePages がありますが、ラボ VPP
  設定は host-interface 経路で DPDK/HugePages を使用していません。DPDK 対応ホストで
  `memory { main-heap-page-size ... }` / DPDK socket-memory を設定し、同じ通信
  スクリプトで測定してください。
- **DPDK**: ラボの VPP には DPDK プラグインがありません（`vppctl show plugins`
  に DPDK なし）。本番 DPDK 構成では専用 CPU コア（`cpu { main-core,
  corelist-workers }`）、1 GiB または 2 MiB HugePages、NIC キューを使用し、
  同じ手順で上限を測定してください。

## 推奨構成と検証済み範囲

| 規模 | ラボ検証 | 推奨 |
| --- | --- | --- |
| 100 VIP / 200 backend / LB 2 台 | **検証済み**（安定、作成約 20 s、更新約 30 s、削除約 21 s） | LB VM 2 vCPU / 4 GiB、Agent memory limit ≥512 MiB、`kubernetes.qps=50` / `burst=100`、既定 `reconcileInterval=30s` / `statusTTL=2m` |
| 200 VIP / 400 backend / LB 2 台 | 部分的（収束したが Agent restart を観測） | クリーン状態と ≥1 GiB Agent limit で再検証。LB vCPU / control-plane 容量を増強 |
| 500-1,000 VIP | 未検証（2 vCPU/4 GiB ラボで timeout/OOM） | LB ノード ≥4-8 vCPU、Agent memory ≥1-2 GiB、status TTL 延長または status 書き込み頻度削減、本番前にベンチマーク |
| 10,000 VIP / 100,000 backend / LB 32 台 | ラボ未実施 | ベアメタル/DPDK ラボ、HA control plane、sharding/namespace 分離、容量計画が必要。v0.11 ラボ結果は baseline として扱う |

一般ガイダンス:

- Agent の `kubernetes.qps`/`burst` は VIP 数と status 更新レートに合わせて設定し、
  API server を過負荷にしない値にします。
- Agent メモリは VIP/backend 数と保持状態に合わせて sizing し、100-200 VIP/ノード超
  では Pod limit を既定より上げます。
- `reconcileInterval` と `statusTTL` はトレードオフです。TTL を長くすると API
  書き込みは減りますが鮮度が下がり、短くすると control-plane 負荷が増えます。
- データプレーンのスループットは対象 NIC/DPDK 構成で検証してください。ラボの
  AF_PACKET/仮想化構成は測定レートでは CPU ボトルネックではありません。
- 負荷試験中も v0.10.0 の監視を有効にし、`arca_lb_config_propagation_seconds`、
  `arca_lb_failures_total`、`arca_lb_vip_config_mismatch`、Agent RSS/goroutine を
  監視してください。

## 長時間連続稼働の結果

`test/e2e/proxmox/legacy-kubernetes-endurance-tests.sh` を参照してください（継続 HTTP 通信 600 秒、
生 CSV と `summary-cores2.txt` は `RESULTS_DIR` に出力）。

既存 GRE4 VIP への継続 `wrk` 通信による 600 秒 soak を 21 サンプルで実施し、
**PASS** しました。

| 指標 | 開始 | 終了 | 最大 / 増加 | 判定 |
| --- | ---: | ---: | ---: | --- |
| Agent RSS | 40.6 MB | 44.2 MB | 44.2 MB / +3.6 MB | PASS（しきい値 ≤32 MB） |
| goroutine | 44 | 43 | 最大 44 / −1 | PASS（しきい値 ≤50） |
| open FD | 15 | 15 | +0 | PASS（しきい値 ≤20） |
| 失敗数差分 | — | — | 0 | PASS |
| Config mismatch 最大 | — | — | 0 | PASS |
| serving / route / healthy VIP 最小 | — | — | 2 / 2 / 2 | PASS |
| Pod restart | 16 | 16 | +0 | PASS |
| wrk リクエスト/秒 / 失敗 | — | 439.47 req/s | 失敗 0 | PASS |

この実行は `web-vip-gre4` の Python E2E backend に対する `wrk -t2 -c20` で、
絶対リクエストレートは backend 律速でありデータプレーン上限ではありません。
目的は安定性・リーク検出です。10 分間でリソースリーク、健全性低下、失敗蓄積は
観測されませんでした。より長時間・高負荷の soak は対象ハードウェアで再実施して
ください。

## v0.14.0 大量更新と復旧時間

### 重複する status 書き込みの削減

Agent の status updater は、望ましい AgentStatus（generation、backend
正常性/bitmap、Conditions）が保存済みのものと等価で、最後の観測が
`agent.statusTTL` の半分（既定 2m なら 60 秒）より新しい場合、`VirtualIP`
status の書き込みをスキップします。等価な更新では Condition の transition time を
保持します。`UpdateHealthCheckCondition` も重複する `HealthCheckReady` 書き込みを
スキップします。これにより正常な観測を TTL 内に保ちつつ、safety-net reconcile ごとの
status churn を避けます。

- 100 VIP を 130 秒（2m TTL 超）アイドル: 全 VIP が `ConfigInSync=True` を維持し、
  全 Agent 観測が TTL 内に留まりました。
- 100 VIP 作成: 36 秒、status 書き込み 922 回。削除: 20 秒、**status 書き込み 0 回**。
- 200 VIP サイクル: 作成 64-72 秒で初期 status 書き込み 6.3-7.4k（初期観測/health
  遷移）、更新 16-33 秒で 1.5-3.3k、削除 42-43 秒で 116-134 回。定常更新はスキップ。

### 200 VIP 3 サイクル受入試験（2 vCPU / 4 GiB LB、Agent limit 512 MiB）

`RUN_BULK=1 RUN_TRAFFIC=0 VIP_COUNT=200 BULK_CYCLES=3 BULK_PHASES="create update delete"`:

| サイクル | フェーズ | 収束 | ピーク RSS | Agent restart | API status 書き込み | 結果 |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| 1 | create | 64s | 71.5 MB | 0 | 6,329 | PASS |
| 1 | update | 18s | 77.4 MB | 0 | 1,684 | PASS |
| 1 | delete | 42s | 78.7 MB | 0 | 121 | PASS |
| 2 | create | 72s | 77.1 MB | 0 | 7,370 | PASS |
| 2 | update | 16s | 78.2 MB | 0 | 1,480 | PASS |
| 2 | delete | 42s | 79.5 MB | 0 | 116 | PASS |
| 3 | create | 64s | 75.8 MB | 0 | 6,508 | PASS |
| 3 | update | 33s | 85.7 MB | 0 | 3,301 | PASS |
| 3 | delete | 43s | 84.0 MB | 0 | 134 | PASS |

全操作が **120 秒目標**以内（最大 72 秒）に収束し、**予期しない Agent restart は
0 回**（restart reason: none）、config mismatch 0、Agent ピーク RSS 85.7 MB、
最大 goroutine 446（作成中）・削除後 43 でした。`failures_delta` は初期作成で 7-10
（health probe 遷移）、更新で 0-1、削除では series 削除に伴い負値でした。

### 再起動時の古い経路撤回時間

`test/e2e/proxmox/restart-recovery-tests.sh` は一時 VIP を作成し、LB1 の Agent
runtime を停止、LB1 停止中に Kubernetes から VIP を削除してから LB1 を再起動し、
ローカル store に残った古い VPP VIP/FRR 経路のクリーンアップ時間を計測します。

| 一時 VIP 数 | 経過時間（k3s-agent 起動 → クリーンアップ完了） | 残存経路 / VPP VIP |
| ---: | ---: | --- |
| 50 | 10 秒 | 0 / 0 |
| 200 | 11 秒 | 0 / 0 |

Agent は Ready になる前に起動時の stale クリーンアップで全 retained 経路を撤回し
古い VPP VIP を削除しました。手動クリーンアップは不要でした。

### 500 / 1,000 VIP のベンチマークとサポート上限

- 500 VIP（2 vCPU / 4 GiB LB、Agent limit 512 MiB）: 作成が 240 秒以内に収束せず、
  Agent restart は 0。この構成では合格規模ではありません。
- 1,000 VIP: v0.11 の実行で 256/512 MiB 時に OOMKilled。この構成では合格規模では
  なく、control-plane/Agent の増強と別途検証が必要です。
- **このラボ構成で公開するサポート範囲:** 2 vCPU/4 GiB LB VM、Agent memory limit
  512 MiB、`kubernetes.qps=50`、`burst=100` で 100 および 200 VIP（それぞれ
  200 / 400 backend）。それ以上の規模は構成別ベンチマーク合格後に公開します。

## v0.24.0 Controller 回帰テスト

v0.24.0 の回帰テストは、2 台の Active-Active Controller と 2 台の systemd Agent で、
各外部ストレージバックエンド上で Controller 配信経路を 600 秒間動かします。
Kubernetes や `kubectl` には依存しません。ラボ手順は
[E2E 検証環境](./e2e-lab.ja.md) を参照してください。

### 条件

| 項目 | 値 |
| --- | --- |
| 実施日 | 2026-12-27 |
| バージョン | 本リポジトリからビルドした `v0.24.0-rc1` パッケージ |
| Controller | Controller A は `pve01` の systemd `arcalb-controller`（`:9443` gRPC、`:9444` REST、metrics `127.0.0.1:19100`）、Controller B は `pve01` の別プロセス（`:9543` gRPC、REST 無効、metrics `127.0.0.1:19101`） |
| ストレージ | `arcalb-cp` 上の etcd `v3.5.17`、PostgreSQL `16-alpine`、MySQL `8.0.32` コンテナ。1 実行につき 1 バックエンドを両 Controller で共有 |
| Agent | `lb03`（Controller A 接続）と `lb04`（Controller B 接続）の systemd `arcalb-agent`。実 VPP `25.10` / FRR `10.x` と GRE4 通信。heartbeat 2 秒、status 鮮度 8 秒、再接続 0.5-3 秒 |
| 代表構成 | 100 個の固定 GRE4 VIP（`10.90.0.1`-`10.90.0.100`）と 1 個の切替 VIP（`10.82.0.102`）、backend `10.80.0.11`/`10.80.0.12`。切替 VIP の backend を 5 秒ごとに 1 個と 2 個の間で変更（1 実行 120 回） |
| 通信プローブ | クライアント VM から `10.82.0.102:80` へ毎秒 10 HTTP リクエスト。各リクエストを新しい送信元ポートに bind し、以前の backend への VPP LB 5-tuple フローテーブル親和性を古い設定による誤配送と数えない |
| 計測 | REST コミット、認証付き `/api/v1/vips/default/reg-toggle/status` から観測した各 Agent ACK、実通信の backend 変化をクライアントの同一単調クロックで計測。Controller メトリクスを 10 秒ごとに取得し、ストレージコミットヒストグラム、エラー、適用結果、CPU、RSS を記録 |
| 失敗条件 | 測定欠落、NACK、ストレージコミットエラー、予期しない再起動、定常通信失敗、誤配送、VIP/経路の欠落、切替 VIP/経路の残存のいずれかで失敗 |

### 配信・ストレージ書き込みレイテンシ

単位はミリ秒です。コミットはクライアント REST リクエスト時間、ACK はコミット完了から
Controller status がその Agent の適用済みリビジョンを示すまでの時間、通信変化は新しい
backend 構成を観測するまでの時間です。DB 書き込みレイテンシは Controller の
`arca_controller_storage_commit_duration_seconds` ヒストグラム差分で、p95 は
Prometheus バケット上限です。

| バックエンド | コミット avg / p95 / max | lb03 ACK avg / p95 / max | lb04 ACK avg / p95 / max | 通信変化 avg / p95 / max | DB 書き込み avg / p95 | コミット数 | コミットエラー | NACK | 適用 ACK |
| --- | --- | --- | --- | --- | --- | ---: | ---: | ---: | ---: |
| etcd | 11.829 / 15.001 / 18.448 | 5.376 / 7.649 / 21.209 | 5.028 / 6.748 / 18.667 | 606.040 / 1087.749 / 2722.830 | 4.128 / 10.0 | 120 | 0 | 0 | 240 |
| PostgreSQL | 10.159 / 13.266 / 16.271 | 45.569 / 47.256 / 335.903 | 103.498 / 106.959 / 499.306 | 623.020 / 1062.908 / 2065.617 | 4.705 / 10.0 | 121 | 0 | 0 | 240 |
| MySQL | 12.414 / 15.734 / 32.650 | 78.213 / 86.002 / 88.161 | 73.247 / 76.398 / 367.610 | 612.963 / 1053.271 / 1100.668 | 6.509 / 10.0 | 120 | 0 | 0 | 240 |

### プロセスリソース

CPU は実行時間で平均したプロセス CPU コア数、RSS は開始/終了/最大値（MB）です。

| バックエンド | プロセス | サンプル数 | CPU コア | RSS 開始 / 終了 / 最大 (MB) | 最大 goroutine | 最大 FD |
| --- | --- | ---: | ---: | --- | ---: | ---: |
| etcd | controller1 | 51 | 0.0028 | 35.82 / 33.21 / 37.89 | 27 | 13 |
| etcd | controller2 | 51 | 0.0016 | 26.45 / 29.08 / 29.55 | 25 | 11 |
| etcd | agent-lb03 | 51 | 0.0121 | 42.75 / 52.06 / 52.06 | 123 | 15 |
| etcd | agent-lb04 | 51 | 0.0123 | 43.38 / 48.83 / 52.46 | 123 | 14 |
| PostgreSQL | controller1 | 51 | 0.0066 | 27.87 / 30.20 / 30.31 | 21 | 14 |
| PostgreSQL | controller2 | 51 | 0.0037 | 26.07 / 29.15 / 29.15 | 17 | 12 |
| PostgreSQL | agent-lb03 | 51 | 0.0123 | 43.25 / 51.03 / 51.58 | 125 | 14 |
| PostgreSQL | agent-lb04 | 51 | 0.0119 | 43.00 / 49.83 / 52.21 | 124 | 15 |
| MySQL | controller1 | 52 | 0.0062 | 27.69 / 29.86 / 29.86 | 21 | 14 |
| MySQL | controller2 | 52 | 0.0037 | 26.19 / 28.35 / 28.77 | 18 | 12 |
| MySQL | agent-lb03 | 52 | 0.0115 | 43.50 / 49.46 / 53.02 | 124 | 15 |
| MySQL | agent-lb04 | 52 | 0.0115 | 43.12 / 50.55 / 53.56 | 124 | 15 |

### 通信・収束・受入結果

全実行で 120 回の変更を約 601 秒で完了し、予期しない再起動、測定欠落、収束失敗、
NACK はすべて 0 件でした。

| バックエンド | リクエスト | 定常失敗 | 遷移中失敗 | 誤配送 | b1 / b2 応答 | 再起動なし | 経路 / VIP（開始 -> 終了） | 判定 |
| --- | ---: | ---: | ---: | ---: | --- | --- | --- | --- |
| etcd | 5695 | 0 | 0 | 0 | 4257 / 1438 | yes | 各 Agent 101 -> 100、固定経路 100 | PASS |
| PostgreSQL | 5979 | 0 | 0 | 0 | 4482 / 1497 | yes | 各 Agent 101 -> 100、固定経路 100 | PASS |
| MySQL | 5996 | 0 | 0 | 0 | 4506 / 1490 | yes | 各 Agent 101 -> 100、固定経路 100 | PASS |

実行後、両 Agent から切替 VIP と VPP/FRR 状態が除去され、元のラボ k3s クラスタと
VIP が復元されました。開発中、新しい MySQL データベースへ 2 台の Controller を同時に
起動するとスキーママイグレーションが競合する問題が見つかりました。v0.24 では
dialect ごとの advisory lock で SQL マイグレーションを直列化し、MySQL/PostgreSQL の
同時起動統合テストを追加しています。

## v0.25.0 負荷中の復旧・監視・リストア/再起動

v0.25.0 の試験は各ストレージバックエンドで v0.24 の代表構成（固定 GRE4 VIP
100 個 + 切替 VIP `10.82.0.102`、Active-Active Controller 2 台、実 VPP/FRR の
systemd Agent 2 台）を使用しました。Controller/WAN の復旧上限は 15 秒、DB
復旧上限は 30 秒、DB 停止は 35 秒、WAN 分断は 45 秒保持して 30 秒のアラート
継続時間を検証しました。各シナリオで `recovery_traffic_probe.py` が既存
keep-alive 接続と新規接続を別々に計測し、失敗 0 件を必須としました。

### 復旧・収束結果（秒）

| バックエンド | Controller A 片系停止 検知 / 復旧 | Controller B 片系停止 検知 / 復旧 | Controller 全停止 検知 / 復旧 | DB 停止復旧 | WAN 分断復旧 | リストア照合復旧 | Agent 再起動同期 |
| --- | --- | --- | --- | ---: | ---: | ---: | ---: |
| etcd | 18 / 3 | 18 / 5 | 19 / 3 | 19 | 3 | 10 | 2 |
| PostgreSQL | 18 / 3 | 18 / 5 | 19 / 3 | 4 | 4 | 13 | 5 |
| MySQL | 19 / 3 | 19 / 3 | 18 / 5 | 5 | 4 | 25 | 5 |

全シナリオが事前設定した上限内で収束しました。DB 停止中はコミットが失敗して
適用されず、メトリクスとアラートが両 Controller を特定し、復旧後に解消しました。
WAN 分断中は lb03 が更新を受け続け、lb04 は旧 revision のまま通信を継続し、
両 Agent 経由の通信も継続しました。

### 既存接続・新規接続プローブ（リクエスト数 / 失敗数）

| シナリオ | etcd 新規 / 既存 | PostgreSQL 新規 / 既存 | MySQL 新規 / 既存 |
| --- | --- | --- | --- |
| Controller A 片系停止 | 213 / 43、失敗 0 | 217 / 44、失敗 0 | 208 / 43、失敗 0 |
| Controller B 片系停止 | 229 / 46、失敗 0 | 227 / 45、失敗 0 | 220 / 44、失敗 0 |
| Controller 全停止 | 219 / 44、失敗 0 | 219 / 44、失敗 0 | 229 / 46、失敗 0 |
| DB 停止 | 779 / 155、失敗 0 | 454 / 91、失敗 0 | 498 / 102、失敗 0 |
| WAN 分断 | 512 / 102、失敗 0 | 517 / 103、失敗 0 | 505 / 103、失敗 0 |
| リストア + Agent 再起動 | 259 / 52、失敗 0 | 279 / 56、失敗 0 | 259 / 58、失敗 0 |

### リストア/再起動と監視の受入結果

全 3 バックエンドで、バックアップ revision 109 を稼働中 Agent revision 110 の
状態へリストアし、リストア済み Controller が古いスナップショットを阻止して
`restore reconciliation required` を報告しました。`restore reconcile` は
`forceSnapshot=true` で revision 111 に進みました。削除 VIP（バックアップ前
削除の `10.90.0.101`、バックアップ後の更新で失われた `10.90.0.102`、復旧後
削除の `10.90.0.103`）は VPP/FRR から消えたままでした。Controller 停止中に
VPP/FRR 状態をクリアした lb04 を再起動したところ、同期前に VIP 0 / 経路 0 で
広報はなく、Controller 復帰後に revision 113 へ同期し、VIP 101（固定 100 +
切替）と固定経路 100 を 2〜5 秒で復元しました。

アラート条件評価（`controller_alert_eval.py`）は全シナリオで影響ノードを特定
しました。

- `ArcaLBAgentControllerDisconnected`：Controller A 停止時の lb03、Controller B
  停止時の lb04、全停止時の両 Agent、WAN 分断時の lb04 を特定し、復旧後に解消。
- `ArcaLBControllerStorageDown` / `ArcaLBControllerStorageErrors`：保持した DB
  停止中に両 Controller を特定し、コミットエラーと操作エラーを検出。DB 復旧後に
  停止アラートが解消。
- `ArcaLBAgentSyncStale` / `ArcaLBControllerAgentSyncStale`：保持した WAN 分断中
  に lb04 のみを特定（lb03 は fresh のまま）。分断解除後に解消。
- `ArcaLBAgentNACK`：リストア阻止で再接続した lb03 と lb04 を両方特定し、
  `restore reconcile` 前に影響ノードを確認可能。
- `ArcaLBControllerDeliverySlow` は単体テスト・ルール検証で確認。ラボの配信 p95
  は 5 秒しきい値未満でした。

## 生結果と再現手順の補足

テストスクリプトは `RESULTS_DIR` に生出力とサマリーを保存します。

- `environment-<label>.txt`: CPU/NUMA/HugePages/VPP/cluster 環境
- `summary-<label>.txt`: 機械可読な `RESULT phase=...` 形式の結果行
- `wrk-*.txt`、`ab-*.txt`、`wrk-connection-close.txt`: 負荷生成の生出力
- `endurance-<label>.csv`、`summary-<label>.txt`: soak サンプルとリソース増加サマリー

スクリプトには `KUBECONFIG`、ラボ VM への `ubuntu` SSH、`perf-server` ビルド用の
`go` が必要です。client VM に `wrk`/`ab` がなければ自動導入します。
`set-lb-cores.sh` は Proxmox ホスト（既定 `192.168.1.11`）への root SSH も必要です。
