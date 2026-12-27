# 可観測性と運用手順 (v0.10.0)

[English](./observability.md) | [日本語](./observability.ja.md)

このドキュメントは v0.10.0 の可観測性機能（Agent の Prometheus メトリクス、
VirtualIP の Conditions と Kubernetes Events、アラートルール、Grafana ダッシュボード、
復旧手順、診断情報収集）を説明します。アラートのしきい値と復旧手順は
[高可用性と障害復旧の検証](./ha-recovery.ja.md) で検証した障害シナリオを対象にしています。

## Agent メトリクス

Agent は `metrics.address` + `metrics.path`（既定 `127.0.0.1:9090/metrics`）で
Prometheus メトリクスを公開します。`metrics.enabled: true` が必須です。同梱 manifest は
loopback に限定しているため、外部公開する場合は認証付き proxy または NetworkPolicy で
スクレイプ経路を保護してください。OTLP トレースは `telemetry` で別途設定します。

### メトリクス一覧

| メトリクス | ラベル | 種別 | 意味 |
| --- | --- | --- | --- |
| `arca_lb_backend_up` | `vip`, `backend` | gauge | この Agent から見た backend の正常性（`1` up、`0` down/unknown）。 |
| `arca_lb_vip_healthy_backends` | `vip` | gauge | 正常な backend 数。 |
| `arca_lb_vip_total_backends` | `vip` | gauge | 設定された backend 数。 |
| `arca_lb_vip_serving` | `vip` | gauge | 正常な backend が 1 つ以上あり、この Agent が VIP を処理していれば `1`。 |
| `arca_lb_vip_route_advertised` | `vip` | gauge | この Agent が VIP 経路を広報していれば `1`。 |
| `arca_lb_vip_desired_generation` | `vip` | gauge | Kubernetes から受信した最新 generation。 |
| `arca_lb_vip_applied_generation` | `vip` | gauge | データプレーンに適用済みの generation。 |
| `arca_lb_vip_config_mismatch` | `vip` | gauge | desired と applied の generation が異なれば `1`。 |
| `arca_lb_config_propagation_seconds` | `vip` | histogram | VirtualIP 更新受信からデータプレーン適用までの時間。 |
| `arca_lb_reconcile_total` | `vip` | counter | reconcile 完了回数。 |
| `arca_lb_reconcile_duration_seconds` | `vip` | histogram | reconcile 所要時間。 |
| `arca_lb_failures_total` | `vip`, `component` | counter | コンポーネント別 reconcile 失敗回数（`dataplane`, `route`, `store`）。 |
| `arca_lb_vip_packets_total` | `vip`, `address`, `port`, `protocol`, `kind` | counter | VPP LB のパケット数（`existing_session`, `first_session`, `untracked`, `no_server`）。 |
| `arca_lb_vip_backend_flows` | `vip`, `backend` | gauge | backend ごとの VPP LB フロー数。 |
| `arca_lb_vpp_interface_drops_total` | `interface` | counter | VPP インターフェースのドロップ数。 |
| `arca_lb_vpp_interface_rx_packets_total` | `interface` | counter | VPP インターフェースの受信パケット数。 |
| `arca_lb_vpp_interface_tx_packets_total` | `interface` | counter | VPP インターフェースの送信パケット数。 |
| `arca_lb_vpp_reconnects_total` | — | counter | VPP 再接続回数。 |
| `arca_lb_vpp_errors_total` | `operation` | counter | VPP/API 操作別エラー数。 |
| `arca_lb_vpp_stats_poll_failures_total` | `source` | counter | VPP CLI 統計ポーリング失敗数（`lb_vips`, `interfaces`）。 |
| `arca_healthcheck_probes_total` | `vip`, `backend`, `success` | counter | ヘルスチェック probe 数（OTel instrument）。 |
| `arca_healthcheck_probe_duration_seconds` | `vip`, `backend`, `success` | histogram | ヘルスチェック probe レイテンシ（OTel instrument）。 |
| `arca_healthcheck_probe_jobs_dropped_total` | `vip` | counter | キュー投入前に破棄された probe job 数。 |
| `arca_healthcheck_probe_results_dropped_total` | `vip` | counter | キュー投入前に破棄された probe result 数。 |
| `arca_lb_controller_connected` | — | gauge | Controller ソース Agent がストリーム接続中なら `1`。 |
| `arca_lb_controller_status_fresh` | — | gauge | 最終 Controller 接触が `statusFreshness` 以内なら `1`。 |
| `arca_lb_controller_last_sync_timestamp_seconds` | — | gauge | 最終成功同期時刻（Unix 秒）。 |
| `arca_lb_controller_last_contact_timestamp_seconds` | — | gauge | 最終 Controller 接触時刻（Unix 秒）。 |
| `arca_lb_controller_applied_revision` | — | gauge | Controller から適用した最終 revision。 |

VIP 別トラフィックとインターフェースカウンタは VPP CLI ソケット
（`metrics.vppCliSocket`、既定 `/run/vpp/cli.sock`）を `metrics.vppStatsInterval`
（既定 `10s`）ごとにポーリングして収集します。ソケットが利用できない場合も Agent は
動作を継続し、CLI 由来メトリクスのみスキップします。ポーラーはカウンタの差分を計算し、
VPP 再起動によるカウンタリセットにも対応します。

### カーディナリティ管理

- VIP 単位の系列は `vip`（namespace/name）のみをラベルに持ちます。Agent メトリクスに
  node/cluster ラベルは付けません（Prometheus の `instance` がノードを表します）。
- backend 系列は `VIP 数 × backend 数` に比例します（`arca_lb_backend_up`、
  `arca_lb_vip_backend_flows`、ヘルスチェック probe 系）。backend 数は CRD 上限
  （VIP あたり 512）内に収め、backend あたり 1 系列程度を見込んでください。
- トラフィック系列は `VIP 数 × カウンタ種別（4 種）` で、相関用に `address`、`port`、
  `protocol` を含みます。VIP 削除や backend 削除時に古い系列は削除されます。
- 任意のユーザーラベルやリクエスト単位ラベルは追加しないでください。VPP CLI 由来の
  メトリクスは固定 4 種の LB カウンタとインターフェース名に限定しています。

## Controller メトリクス (v0.24.0)

v2 Controller は `metrics.listenAddress` と `metrics.path`（既定 `/metrics`）で
任意の Prometheus エンドポイントを公開します。既定では無効で、loopback または
管理用アドレスに bind してください。各 Controller プロセスが独立した registry を
持つため、Active-Active の両レプリカを個別に scrape します。

| メトリクス | ラベル | 種別 | 意味 |
| --- | --- | --- | --- |
| `arca_controller_storage_commit_duration_seconds` | — | histogram | `Store.Commit` 呼び出し時間（設定書き込みレイテンシ）。 |
| `arca_controller_storage_commit_errors_total` | — | counter | 失敗した `Store.Commit` 呼び出し数。 |
| `arca_controller_storage_up` | — | gauge | 直近の共有ストレージ操作が成功なら `1`、失敗なら `0`。 |
| `arca_controller_storage_errors_total` | `operation` | counter | 失敗した共有ストレージ操作（`get_revision`、`record_report`、`get_agent`、`watch`）。 |
| `arca_controller_apply_results_total` | `status` | counter | 受理した Agent 適用結果（`applied` または `failed`/NACK）。 |
| `arca_controller_delivery_latency_seconds` | `result` | histogram | Controller が revision を送信してから Agent の適用結果までの時間。 |
| `arca_controller_agent_last_sync_timestamp_seconds` | `agent_uuid`、`node_name`、`target_ref`、`cluster_ref` | gauge | Agent の最終成功同期時刻（Unix 秒）。 |
| `arca_controller_agent_last_heartbeat_timestamp_seconds` | `agent_uuid`、`node_name`、`target_ref`、`cluster_ref` | gauge | 受理した最終 Agent heartbeat/report 時刻。 |
| `arca_controller_agent_last_delivery_latency_seconds` | `agent_uuid`、`node_name`、`target_ref`、`cluster_ref` | gauge | Agent の直近の送信〜適用結果レイテンシ。 |
| `arca_controller_agent_applied_revision` | `agent_uuid`、`node_name`、`target_ref`、`cluster_ref` | gauge | Agent が報告した最終 revision。 |
| `arca_controller_agent_nacks_total` | `agent_uuid`、`node_name`、`target_ref`、`cluster_ref` | counter | Agent ごとの失敗/NACK 適用結果数。 |
| `arca_controller_revision` | — | gauge | この Controller が観測した現在の設定 revision。 |
| `process_cpu_seconds_total`、`process_resident_memory_bytes`、`process_open_fds`、`go_goroutines` | — | process/Go | 標準のプロセス・Go ランタイムメトリクス。 |

コミットヒストグラムの差分と `apply_results_total` の差分を各 Agent の ACK
レイテンシと併せて見ることで、ストレージ書き込み、Controller 配信、データプレーン
収束のどこに時間がかかっているかを分けて確認できます。v0.24 のラボ回帰テストは
これらのメトリクスからバックエンドごとのストレージコミット p95 と NACK 数を
記録します。[性能・スケーラビリティ検証](./performance.ja.md#v0240-controller-回帰テスト)
を参照してください。

## VirtualIP の Conditions と Kubernetes Events

Operator は Agent の観測結果を VirtualIP status に集約します。既存の `Ready`、
`HealthCheckReady`、`Serving`、`RouteAdvertised`、`DataPlaneReady` に加えて v0.10.0 では
以下を追加しました。

| Condition | 意味 |
| --- | --- |
| `ConfigInSync` | 現在の generation に対する Agent 観測がすべて新鮮なら `True`、一部が古ければ `False`、新鮮な観測がなければ `Unknown`。 |

Agent は集約 VirtualIP Condition の status/reason/message が変化した際に Kubernetes
Event を発行し、Operator は `Ready`/spec 検証の変化に対して Event を発行します。
Event reason は `<ConditionType>Changed`（例: `ServingChanged`、
`RouteAdvertisedChanged`、`ConfigInSyncChanged`）です。`False`/`Unknown` は
`Warning`、`True` への回復は `Normal` になります。Event 配信は非同期のため、
表示まで数秒かかることがあります。

```bash
kubectl get virtualips -A
kubectl describe virtualip <name> -n <namespace>
kubectl get events -A --field-selector involvedObject.kind=VirtualIP \
  --sort-by=.lastTimestamp
```

典型的な切り分け手順:

1. `Ready=False`（`InvalidSpec`、`NoBackends`）: VirtualIP spec を修正。
2. `HealthCheckReady=False`: ヘルスチェック設定を修正。
3. `DataPlaneReady=False` / `Serving=False`: backend 正常性、Agent ログ、VPP 接続を確認。
4. `RouteAdvertised=False`: FRR/vtysh と BGP セッションを確認。
5. `ConfigInSync` が `True` でない、または Agent 観測が古い: 該当ノードの Agent Pod と
   Kubernetes API 接続を確認。

## アラートルールと復旧手順

PrometheusRule（Prometheus Operator CRD）を適用します。

```bash
kubectl apply -f deploy/observability/prometheus-rules.yaml
```

`deploy/observability/grafana-dashboard.json` を Grafana にインポートし、Prometheus
データソースを選択します。ダッシュボードには serving/route 状態、backend 正常性、
ヘルスチェックレイテンシ、設定反映/reconcile レイテンシ、desired/applied generation、
失敗数、VIP 別パケット、VPP ドロップ、再接続、backend フローを含みます。

`ArcaLBAgentDown` はスクレイプ job 名が `.*arca-lb-agent.*` に一致する前提です。
Prometheus の設定に合わせて正規表現を調整してください。

### ArcaLBVirtualIPNotServing

- **シグナル**: `arca_lb_vip_serving == 0` が 1 分継続。
- **主な原因**: 全 backend 異常、ヘルスチェック設定ミス、データプレーン適用失敗、
  Agent から VPP への接続不能。
- **復旧手順**:
  1. `kubectl describe vip <name>` で `Serving`、`DataPlaneReady`、
     `HealthCheckReady`、Events を確認。
  2. backend の正常性を Agent ノードから確認し、`arca_lb_backend_up` を確認。
  3. Agent ログで `failed to apply VIP to data plane`、VPP API タイムアウト/再接続を確認。
  4. `vppctl show lb vips verbose` と `systemctl status vpp` を確認。
  5. VPP 再起動後は Agent の再接続/再同期を待つか Agent Pod を再起動
     （[高可用性と障害復旧の検証](./ha-recovery.ja.md) 参照）。

### ArcaLBVirtualIPRouteNotAdvertised

- **シグナル**: `arca_lb_vip_route_advertised == 0 and arca_lb_vip_serving == 1`
  が 1 分継続。
- **主な原因**: FRR 停止、`vtysh` 失敗、BGP セッション断、経路 reconcile エラー。
- **復旧手順**:
  1. `RouteAdvertised` Condition と `RouteAdvertisedChanged` Event を確認。
  2. ノードで `systemctl status frr` と `vtysh -c "show ip route" | grep <vip>` を確認。
  3. `vtysh -c "show bgp summary"` と BGP neighbor 状態を確認。
  4. Agent ログで `failed to reconcile VIP address route` を確認。
  5. 必要なら FRR を再起動。Agent の safety-net reconcile が経路を再広報します。

### ArcaLBConfigMismatch

- **シグナル**: `arca_lb_vip_config_mismatch == 1` が 2 分継続。
- **主な原因**: reconcile 失敗、VPP API タイムアウト、破壊的 drain 中の停止 Agent が
  保持した rollout Lease、Agent watch の停止。
- **復旧手順**:
  1. `arca_lb_vip_desired_generation` と `arca_lb_vip_applied_generation` を比較。
  2. `DataPlaneReady` Condition と Agent ログの apply/store/route エラーを確認。
  3. rollout Lease の期限切れを確認（`kubectl get lease -n arca-lb-system`）。
     旧 Agent が停止していることを確認してから stale Lease を削除。
  4. Agent の Kubernetes API/VPP 接続を確認（[高可用性と障害復旧の検証](./ha-recovery.ja.md) 参照）。

### ArcaLBConfigPropagationSlow

- **シグナル**: `arca_lb_config_propagation_seconds` の p95 が 30 秒超を 5 分継続。
- **主な原因**: 破壊的 VIP 変更の drain（既定ノードあたり 30 秒）、rollout Lease の
  直列化、VPP API タイムアウト、reconcile の頻発。
- **復旧手順**:
  1. 破壊的な VIP 属性/tuning 変更か確認（ノードあたり約 30 秒の drain は想定内）。
  2. Rollout Lease の holder と Agent ログの VPP API タイムアウトを確認。
  3. `arca_lb_reconcile_duration_seconds` と Agent Pod の CPU/メモリを確認。
  4. 既存接続への影響を確認したうえでのみ `retained_vip_tuning_drift_drain` を短縮。

### ArcaLBReconcileFailures

- **シグナル**: `increase(arca_lb_failures_total[5m]) > 0`。
- **主な原因**: データプレーン適用失敗、経路 reconcile 失敗、ローカル store 永続化失敗
  （ディスク枯渇など）。
- **復旧手順**:
  1. `component` ラベル（`dataplane`、`route`、`store`）と Agent ログを確認。
  2. `store`: Agent state ボリュームの空き容量を確認し、空き確保後に Agent を再起動。
  3. `dataplane`: VPP 状態と API ソケット/タイムアウトを確認。
  4. `route`: FRR/vtysh と BGP 接続を確認。

### ArcaLBBackendUnhealthy

- **シグナル**: `arca_lb_backend_up == 0` が 2 分継続。
- **主な原因**: backend プロセス/ポート停止、ネットワーク分断、ヘルスチェックの
  パス/期待ステータス不一致。
- **復旧手順**:
  1. Agent ノードから設定されたヘルスチェックで backend を確認。
  2. `kubectl describe vip` で `HealthCheckReady` と backend 状態を確認。
  3. backend のファイアウォール/経路、ヘルスチェックの port/path を確認。
  4. 意図的な drain の場合は VIP spec から backend を削除。

### ArcaLBHealthCheckFailures

- **シグナル**: VIP/backend あたり 5 分間で 10 回超の probe 失敗。
- **主な原因**: backend 遅延/タイムアウト、probe timeout 不足、パケットロス。
- **復旧手順**:
  1. `arca_healthcheck_probe_duration_seconds` の p95 と `healthCheck.timeoutSeconds` を確認。
  2. backend のレイテンシと Agent ノードからのネットワーク経路を確認。
  3. backend 応答時間を測定したうえで `intervalSeconds`/`timeoutSeconds` を調整。

### ArcaLBVPPReconnects

- **シグナル**: `increase(arca_lb_vpp_reconnects_total[10m]) > 0`。
- **主な原因**: VPP 再起動/クラッシュ、API ソケットの切断。
- **復旧手順**:
  1. ノードで `systemctl status vpp` と VPP ログを確認。
  2. host interface と `lb conf` が復元されていることを確認（ラボは systemd timer、
     本番は VPP startup configuration の永続化を推奨）。
  3. 再同期後に `arca_lb_vip_config_mismatch` が 0 に戻ることを確認。

### ArcaLBVPPInterfaceDrops

- **シグナル**: 5 分間でインターフェースドロップが 100 超。
- **主な原因**: インターフェース down/設定ミス、GRE/encap 問題、バッファ超過。
- **復旧手順**:
  1. `vppctl show interface <iface>` と `vppctl show errors` を確認。
  2. インターフェース状態、MTU、GRE トンネル、VPP host-interface 設定を確認。
  3. LB カウンタの `no server configured` / `untracked packet` から backend 異常や
     未設定を確認。

### ArcaLBVPPStatsPollFailures

- **シグナル**: 15 分間で 3 回超のポーリング失敗。
- **主な原因**: VPP CLI ソケット不在/応答なし、VPP 再起動中。
- **復旧手順**:
  1. `metrics.vppCliSocket` が存在し VPP が動作していることを確認。
  2. Agent ログで `failed to poll VPP LB VIP counters` または
     `failed to poll VPP interface counters` を確認。
  3. 影響は CLI 由来のトラフィック/インターフェースメトリクスのみで、通信処理と
     他のメトリクスは継続します。

### ArcaLBAgentDown

- **シグナル**: `.*arca-lb-agent.*` に一致する job の `up == 0` が 1 分継続。
- **主な原因**: Agent Pod のクラッシュ/退避、ノード障害、metrics listener 停止、
  スクレイプ経路/RBAC 問題。
- **復旧手順**:
  1. `kubectl get pods -n arca-lb-system -o wide` で該当ノードの Agent Pod を確認。
  2. Agent ログと `127.0.0.1:9090` の `/readyz` を確認。
  3. loopback metrics listener へのスクレイプ接続/認証（proxy/NetworkPolicy）を確認。
  4. ノード健全性と kubelet/k3s-agent の状態を確認。

### ArcaLBControllerStorageDown

- **シグナル**: `arca_controller_storage_up == 0` が 30 秒継続。
- **主な原因**: etcd/MySQL/PostgreSQL の停止、Controller からストレージへの
  ネットワーク障害、認証/TLS 失敗、ディスク満杯。
- **復旧手順**:
  1. `arca_controller_storage_errors_total` の Controller `instance` と `operation`、
     Controller ログでストレージエラーを確認。
  2. ネイティブツール（`etcdctl endpoint health`、`mysqladmin ping`、`pg_isready`）で
     backend の健全性と空き容量を確認。
  3. 失敗したコミットが適用されていないこと（`arca_controller_storage_commit_errors_total`
     増加、revision 不変）を確認。
  4. backend を復旧し、`arca_controller_storage_up` が `1` に戻り、新しいコミットが
     全 Agent に収束することを確認。

### ArcaLBControllerStorageErrors

- **シグナル**: `increase(arca_controller_storage_errors_total[5m]) > 0`。
- **主な原因**: ストレージ障害、一時的な読み書きタイムアウト、CAS 競合、容量/ディスク枯渇。
- **復旧手順**:
  1. Controller ログと backend の健全性を確認し、`operation` ラベル
     （`get_revision`、`record_report`、`get_agent`、`watch`）から失敗経路を特定。
  2. 失敗した変更が拒否され Agent に配信されていないことを確認。
  3. ストレージ復旧後に変更を再試行し、revision が進み Agent が `Applied` かつ fresh に
     なることを確認。

### ArcaLBControllerStorageCommitErrors

- **シグナル**: `increase(arca_controller_storage_commit_errors_total[5m]) > 0`。
- **主な原因**: ストレージ障害、一時的な書き込みタイムアウト、CAS 競合、容量/ディスク枯渇。
- **復旧手順**:
  1. Controller ログと backend の健全性を確認し、クライアント競合と backend 障害を切り分ける。
  2. 失敗した変更が拒否され Agent に配信されていないことを確認。
  3. ストレージ復旧後に変更を再試行し、revision が進み Agent が `Applied` かつ fresh に
     なることを確認。

### ArcaLBControllerAgentSyncStale

- **シグナル**: `(arca_controller_agent_applied_revision < on(instance) arca_controller_revision)
  or (time() - arca_controller_agent_last_heartbeat_timestamp_seconds > 10)` が 30 秒継続
  （Controller 側。ラベル `node_name`、`cluster_ref`、`target_ref`、`agent_uuid`）。
- **主な原因**: 全 Controller から Agent が切断、WAN 分断、Agent プロセス障害、
  証明書失効、最新 revision を適用できない状態。
- **復旧手順**:
  1. `node_name`、`cluster_ref`、`target_ref`、`agent_uuid` から対象ノードを特定し、
     `arca_controller_agent_last_heartbeat_timestamp_seconds` と
     `arca_controller_agent_applied_revision` を比較。
  2. Agent の `/status` とログで再接続エラーや NACK を確認。
  3. 各 Controller endpoint への到達性、Agent 証明書の失効/更新を確認。
  4. 復旧後に last sync 時刻が進み、適用 revision が Controller と一致することを確認。

### ArcaLBAgentControllerDisconnected

- **シグナル**: `(arca_lb_controller_connected == 0) or
  (arca_lb_controller_status_fresh == 0)` が 30 秒継続（Agent 側。`instance` が Agent ノード）。
- **主な原因**: Controller 停止、WAN 分断、Agent プロセス障害、Controller 接触の鮮度切れ。
  既存の VPP/FRR 転送は継続します。
- **復旧手順**:
  1. `instance` ラベルから対象 Agent ノードを特定し、
     `arca_lb_controller_last_contact_timestamp_seconds` を確認。
  2. Controller プロセス/endpoint と Agent ログの再接続エラーを確認し、他の Agent が
     接続を維持していることを確認。
  3. 復旧後に `arca_lb_controller_connected` と `arca_lb_controller_status_fresh` が
     `1` に戻り、適用 revision が進むことを確認。

### ArcaLBAgentSyncStale

- **シグナル**: `time() - arca_lb_controller_last_contact_timestamp_seconds > 10`
  が 30 秒継続（Agent 側。`instance` が Agent ノード）。
- **主な原因**: Controller 到達不能、Agent の再起動/再接続ループ、証明書失効、
  このノードでの適用失敗。
- **復旧手順**:
  1. 対象 Agent の `instance` を特定し、
     `arca_lb_controller_last_contact_timestamp_seconds` と
     `arca_lb_controller_applied_revision` を確認。
  2. Agent の `/status` とログ、Controller の稼働、endpoint へのネットワーク経路を確認。
  3. 復旧後に last sync 時刻が進み、適用 revision が Controller と一致することを確認。

### ArcaLBAgentNACK

- **シグナル**: `increase(arca_controller_agent_nacks_total[5m]) > 0`。
- **主な原因**: VPP/FRR 適用失敗、不正な snapshot/delta、VPP API タイムアウト、
  restore reconciliation 要求。
- **復旧手順**:
  1. `node_name`/`agent_uuid` から対象ノードを特定し、`report get --uuid` と Controller
     ログで失敗メッセージを確認。
  2. VPP/FRR 状態と Agent ログで失敗 revision を確認。Agent は前回正常設定を保持し
     通信を継続する。
  3. データプレーンを修正するか restore reconcile を実行し、次の revision が適用され
     NACK が増加しないことを確認。

### ArcaLBControllerDeliverySlow

- **シグナル**: `arca_controller_delivery_latency_seconds` の p95 が 5 秒超で 5 分継続。
- **主な原因**: ストレージ書き込み遅延、Agent 適用/再接続遅延、Controller の CPU/メモリ
  逼迫、大きな snapshot。
- **復旧手順**:
  1. `arca_controller_agent_last_delivery_latency_seconds` と各ノードの last sync/heartbeat
     から遅延 Agent を特定。
  2. `arca_controller_storage_commit_duration_seconds` と backend 健全性を比較し、
     ストレージ遅延と Agent/データプレーン遅延を切り分ける。
  3. 対象 Agent のログで再接続バックオフ、VPP/FRR エラー、リソース逼迫を確認。

## 診断情報収集

同梱スクリプトで Kubernetes および systemd の診断バンドルを収集できます
（同期・NACK の切り分けには `arcalbctl doctor` と `arcalbctl vip list --status` を使用）:

```bash
./scripts/collect-diagnostics.sh /tmp/arcalb-diagnostics.tar.gz
./scripts/collect-diagnostics.sh --mode systemd \
  --systemd-host root@controller.example.test \
  --systemd-host ubuntu@lb01.example.test \
  --controller-endpoint controller.example.test:9443 \
  --controller-cert /path/client.crt --controller-key /path/client.key \
  --controller-ca /path/ca.crt /tmp/arcalb-systemd.tar.gz
```

Kubernetes バンドルはノード/Pod 状態、Operator/Agent workload 定義を含みます。
systemd バンドルはユニット状態、journal、マスクした設定、Agent `/status`・メトリクス、
Controller メトリクス、VPP/FRR 状態、config validate、doctor、VIP status を収集します。
詳細は [CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。
- 全 VirtualIP の spec/status と `kubectl describe` 出力（Conditions/Events）;
- VirtualIP および全 namespace の Kubernetes Events;
- Operator/Agent のログ（current/previous）;
- Agent Pod 内で `wget` が利用可能な場合の `/metrics` スナップショット。

ノード単位のデータプレーン問題では、各 LB ノードでも以下を収集します。

```bash
systemctl status vpp frr k3s-agent
journalctl -u vpp -n 200 --no-pager
journalctl -u frr -n 200 --no-pager
vppctl show lb vips verbose
vppctl show interface
vtysh -c "show ip route" | grep <vip>
```

共有前に機密アドレスをマスクしてください。

## ラボでの検証

`test/e2e/proxmox/observability-tests.sh` は Proxmox ラボで、Agent メトリクス
エンドポイントが serving/route、backend 正常性、ヘルスチェックレイテンシ、
VIP 別トラフィック、backend フロー、VPP インターフェースドロップ、設定反映履歴、
ConfigInSync を公開すること、backend 障害遷移で `ServingChanged` Event が発行され
メトリクスが更新されること、診断バンドルに必要なファイルが含まれることを検証します。

`test/e2e/proxmox/v025-recovery-tests.sh` はさらに、Controller 片系/全停止、DB 停止、
WAN 分断中の Controller/Agent 同期メトリクスを検証します。`controller_alert_eval.py`
で v0.25 のアラート条件を評価し、影響 Controller/Agent ノードを特定できること
（`ArcaLBControllerStorageDown`、`ArcaLBControllerStorageErrors`、
`ArcaLBAgentControllerDisconnected`、`ArcaLBAgentSyncStale`、`ArcaLBAgentNACK`）と、
上記手順で復旧後に条件が解消することを確認します。結果は
[互換性、バージョンスキュー、サポート対応表](./compatibility.ja.md#サポート対応表と検証結果)
に要約します。

## kubectl プラグインの必要性評価

v0.10.0 では専用の `kubectl arca-lb` プラグインは**不要**と判断しました。
既存リソースとツールで検証済みの障害シナリオを扱えます。

- `kubectl get vip` / `kubectl describe vip` で backend 数、Agent 別状態、全 Condition、
  Condition 変化の Event を確認できます。
- `kubectl get events --field-selector involvedObject.kind=VirtualIP` で障害遷移を確認できます。
- `scripts/collect-diagnostics.sh` が標準 `kubectl` のみで診断バンドルを収集します。

マルチクラスタ集約、対話的な drain/rollout 操作、Octavia/Kubernetes の差分ワークフローが
`kubectl` と CRD status で表現できない要件になった場合に再検討します。それまでは標準の
CRD status/Events 契約を維持し、追加バイナリと RBAC 面を増やさない方針です。
