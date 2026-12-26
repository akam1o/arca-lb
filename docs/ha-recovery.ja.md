# 高可用性と障害復旧の検証 (v0.9.0)

[English](./ha-recovery.md) | 日本語

このドキュメントは v0.9.0 で検証した障害シナリオ、自動化、実測値、既知の制約、
手動復旧が必要な条件をまとめます。再現環境は
[E2E 検証環境](./e2e-lab.ja.md) の Proxmox ラボで、自動テストは
`test/e2e/proxmox/failure-tests.sh` と `test/e2e/proxmox/chaos-tests.sh` にあります。

## 検証環境

| 項目 | 値 |
| --- | --- |
| Kubernetes | k3s `v1.37.4+k3s1`、3 VM（`arcalb-cp`、`arcalb-lb01`、`arcalb-lb02`） |
| データプレーン | VPP `25.10-release`、FRR `10.7.1` |
| VIP | GRE4 `10.80.0.102:80`、backend `10.80.0.11` / `10.80.0.12` |
| クライアント | 両 LB の VPP データ IP（`10.80.0.21`、`10.80.0.22`）への ECMP 経路 |
| Agent 既定値 | `reconcileInterval: 30s`、`stateVerificationInterval: 30s`、`api_timeout: 5s`、rollout `leaseDuration: 2m` |
| ヘルスチェック | HTTP `GET /healthz` 2 秒間隔、`riseCount: 2`、`fallCount: 2` |
| 破壊的変更の drain | `retained_vip_tuning_drift_drain` / `rolling_recreate_drain`: 30s |

## 障害シナリオと実測結果

実測値は 2026-12-25/26 のラボ実行時のもので、`failure-tests.sh` または手動確認で
観測した wall-clock 時間です。

| シナリオ | 期待動作 | 実測結果 | 手動操作 |
| --- | --- | --- | --- |
| Agent 再起動（強制 Pod 削除含む） | 既存通信を維持し、再起動後に設定を再同期 | VIP 経由の keep-alive HTTP 接続が `kubectl delete pod --grace-period=0 --force` 後も継続。新 Agent が retained VPP VIP/backend を adopt し、約 1-2 秒で reconcile 完了 | 不要 |
| Operator 停止・Kubernetes API 切断 | 最後の正常設定で通信継続、復旧後に変更反映 | Operator 停止は `chaos-tests.sh`（テスト 3）で自動化: Operator を 0 にしても VIP 通信は継続し、VIP 更新も Agent 経由で反映、2 に戻すと status 集約（`observedGeneration`）が約 13-16 秒で追いつきました。Kubernetes API サーバ停止は `chaos-tests.sh`（テスト 4）で自動化: control-plane VM の `k3s` を停止しても両 LB ノードの VIP 通信は継続し、再起動後に API・Operator・Agent・復旧後の VIP 変更が約 11-19 秒で収束（Agent の変更反映は約 7 秒）しました。ノード単位の API 切断は `failure-tests.sh`（テスト 13）で自動化: LB1 の API 通信を双方向に遮断すると、LB1 はキャッシュ済み設定（2 backend）で通信を継続し、LB2 は 1 backend への変更を反映。遮断解除後、LB1 は再接続して保留中の変更を約 3 秒で反映しました。 | 不要。API/Operator の疎通確認 |
| VPP 再起動 | VIP/backend 設定を自動復元 | 次の reconcile で Agent が再接続し、VPP キャッシュを破棄して全 VirtualIP を再同期。通信復旧は計測で 11 秒・22 秒・23 秒・24 秒。ラボでは `arcalb-vpp-config.timer` が host-interface と `lb conf` を約 5 秒で復元。既存 TCP 接続は VPP 状態消失のため切断 | 本番は VPP startup config 等で永続化していれば不要。ラボは timer 使用 |
| FRR 再起動 | 広報条件を満たす経路を再広報 | safety-net reconcile が static route と BGP path を再広報。計測 21 秒〜59 秒（reconcile の位相に依存。最新実行は 58 秒） | 不要 |
| Backend 部分障害 | 正常 backend に新規接続を振り分け | backend 削除で VIP は再作成されず、新規接続は正常 backend のみ使用。削除 backend への既存 keep-alive 接続は VPP フローエントリにより閉じるまで転送継続を確認 | 不要 |
| Backend 全障害・復旧 | ポリシーに従い経路を撤回・再広報 | ヘルスチェック失敗後、クライアント BGP 経路を約 3-8 秒で撤回。VIP は `Serving=False` / `RouteAdvertised=False`、通信失敗。復旧後は約 4-5 秒で BGP 再広報と通信回復 | 不要 |
| LB ノード障害 | ECMP 収束、残存ノードで新規接続受付 | LB1 の FRR+VPP 停止で BGP path は即時撤回。クライアント経路収束後 LB2 が即時応答。LB1 は約 46-50 秒（最近の実行では 43-49 秒）で復旧（VPP timer + Agent 再接続 + 経路再広報）し、両ノード ECMP に復帰。LB1 上の既存接続は切断 | 上流 BGP/ECMP の収束が必要。v0.9.0 は BFD 未対応 |
| ローカル DB 破損 | Kubernetes 設定から安全に復旧 | `test/e2e/proxmox/chaos-tests.sh` で自動化: LB1 の Agent runtime 停止 → `/var/lib/arca-lb/agent.db` 削除 → 再起動。Kubernetes/VPP からローカル状態を再構築し、通信・経路が約 10-15 秒で復旧 | DB 削除と Agent 再起動（ラボでは自動化） |

- **Kubernetes API 切断**: ノード単位の切断（テスト 13）では LB1 の API
  通信を双方向に遮断し watch 接続をリセットしました。Agent は VPP の
  最後の正常設定を保持して通信を継続し、API サーバ上の保留変更は接続復旧後に
  反映されました。API サーバ全体の停止（chaos テスト 4）でも同様に
  キャッシュ設定で通信が継続し、control plane 復旧後に両 Agent が更新を
  再受信しました。

## VIP 再作成の条件

Reconciler は適用済み VIP の identity と forwarding 属性を比較します。

- **VIP 再作成なし**（VPP VIP index 不変）: 同一設定の再適用、backend 追加/削除、
  backend weight のメタデータ変更、health state 変更。backend 更新は
  `LbAddDelAs` のみ実行します。削除 backend への既存接続は flush されず、
  フロー timeout または接続終了まで継続することがあります。
- **VIP 再作成あり**: VIP の `address`、`port`、`protocol`、`encapType`、
  実効 L3DSR `dscp` の変更。VIP アドレス経路を撤回し、設定した drain 時間を
  待って VIP を削除・再追加し、経路を再広報します。rollout Lease により
  複数 LB ノード間で直列化されます。
- **Tuning のみの drift**（`new_flows_table_length`）:
  `retained_vip_tuning_drift_policy: rolling_recreate`（既定）では同じ
  drain・再作成を行い、`preserve` では retained 状態を維持します。

ラボ実測: GRE4 VIP の port 80 → 8080 変更では、LB1 の FRR 経路撤回まで約 30 秒
（直列化 drain）、両ノードの再作成・経路再広報完了まで約 62 秒。port 80 への復元は
約 63 秒（各ノードが rollout Lease で直列化され約 30 秒ずつ drain）。drain 中の既存接続は旧 VPP 状態で転送されましたが、再作成後は新規接続が
新属性を使用するため、呼び出し側は接続リセットを想定してください。

## 接続ドレインとローリングアップグレード

- drain 時間は破壊的更新ごとに既定 30 秒で、rollout Lease によりノード間で
  直列化されます。2 台構成では最大で約 2 × drain 時間 + reconcile 時間かかります。
- Agent DaemonSet のローリング再起動（または強制 Pod 削除）は VPP に触れないため、
  既存接続は維持され、新 Pod が retained VIP 状態を adopt します。
- 破壊的更新の drain 中に Agent を強制終了すると、rollout Lease の期限
  （`rollout.leaseDuration`、既定 2m）まで次の破壊的更新が待機します。実際に
  ラボで観測しました。`leaseDuration` を短くするか、旧 Agent の停止を確認後に
  古い Lease を削除してください。

## VPP API タイムアウトとカオス確認

- **VPP API タイムアウト**（`api_timeout`、既定 5s）: `SIGSTOP` で VPP を停止すると
  Agent reconcile が
  `VPP API timeout after 5s during LbVipDump: context deadline exceeded` で失敗。
  Agent は healthy のまま、設定変更も行わず、`SIGCONT` 後に即時復帰しました。
  タイムアウトは reconcile 間隔を含め 34 秒以内に観測されました。保留中の変更は
  次の reconcile で再試行します（上限は `agent.reconcileInterval`）。
- **プロセス終了**: Agent Pod の強制削除（`--grace-period=0 --force`）を確認。
  既存接続は維持され、新 Agent が retained VPP 状態から復旧しました。
- **ネットワーク分断**: v0.13.0 で `failure-tests.sh` に第 2 観測点とノード全体障害の
  検証を追加しました。詳細は
  [データプレーン分断と経路除外](./data-plane-partitions.ja.md) を参照してください。
  テスト 10 は client のみ、次に peer/monitor のみから LB1 VPP MAC 宛てを遮断し、
  各 30 秒 reconcile 間隔より長く保持して、相手経路・BGP path・FRR 経路が維持される
  ことを確認（単一 client/監視障害では撤回しない）。テスト 11 は両観測点から遮断
  しつつ BGP/API を生存させ、転送のみの障害は自動検知されず（BFD/ローカル転送
  プローブなし）、LB2 の新規接続成功、手動 BGP neighbor shutdown で LB1 のみ除外、復旧・BGP 復帰後に
  LB1 が再広報することを確認。テスト 12 は LB1 の VPP を一時停止し、Agent が LB1 のみ
  自動撤回、LB2 が新規接続を処理、VPP 復帰後に LB1 が再広報することを確認しました。
- **ディスク枯渇**: `test/e2e/proxmox/chaos-tests.sh` で自動化。LB1 の
  `/var/lib/arca-lb` に 256 KiB の tmpfs をマウントし Agent 起動前に満杯にしました。
  Agent は `failed to open local store` をログ出力して Ready になれませんでしたが、
  LB1 経由の VPP 通信は継続しました。空き容量を確保すると Agent は約 16-17 秒で Ready（全体 24-25 秒）に復旧しました。稼働中のディスク満杯は bbolt の永続化
  （health state、pending/last-applied config）失敗とログ出力が想定されますが、
  bbolt は事前確保済みページ内には書き込めるため、稼働中の書き込み失敗経路は別途
  計測していません。空き容量を確保して Agent を再起動してください。Kubernetes が
  source of truth です。
- **ヘルスチェックの flapping**: `failure-tests.sh`（テスト 9）で自動化。両 backend の
  `/tmp/arcalb-unhealthy` を約 43-44 秒間で 4 サイクル切り替え（2 秒 probe、
  `riseCount`/`fallCount` 1）しました。FRR 経路の遷移ログは **4 回の撤回と 4 回の
  再広報**（初期 up 状態を除く）で、各 health state 遷移が 1 回の撤回/広報に対応し、
  追加の damping はありませんでした。BGP 安定性に応じて `intervalSeconds`、
  `riseCount`、`fallCount` を調整してください。

## しきい値と設定指針

- `agent.reconcileInterval`（既定 30s）は health 遷移がない場合に VPP/FRR 接続断を
  検知する上限です。小さくすると VPP/FRR 再起動からの復旧が早くなりますが、定期 API
  負荷が増えます。
- `dataplane.vpp.api_timeout`（既定 5s）は VPP API のハングで reconciler が無期限に
  ブロックされるのを防ぎます。これ自体は再接続トリガーではありません。
- `rollout.leaseDuration`（既定 2m）は破壊的更新中に Agent が停止した場合の引継ぎ上限です。
- `retained_vip_tuning_drift_drain` / `rolling_recreate_drain`（既定 30s）は破壊的
  VIP 再作成前に新規通信を迂回させる時間です。
- ヘルスチェックの `intervalSeconds` × `fallCount`（+ reconcile 遅延）が全 backend
  障害時の経路撤回時間を決めます。2 秒間隔・fallCount 2 では約 3-7 秒でした。

## 手動復旧が必要な条件

1. **drain 中の Agent 停止による古い rollout Lease**: `rollout.leaseDuration` を
   待つか、holder 停止確認後に古い `Lease` オブジェクトを削除。
2. **ローカル DB 破損**: Agent 停止 → `/var/lib/arca-lb/agent.db` 削除 → 再起動。
3. **データプレーンのみのネットワーク分断**: ネットワーク修復または上流 ECMP/BGP から
   対象ノードを除外（手動 `vtysh` 経路撤回。[データプレーン分断と経路除外](./data-plane-partitions.ja.md) 参照）。
   BFD による自動撤回は未対応。
4. **LB ノードのディスク満杯**: 容量確保後に Agent 再起動。bbolt 永続化エラーをログ確認。
5. **VPP 再起動後の VPP 設定**: 本番ノードでは interface/`lb conf` を VPP startup や
   ノードサービスで永続化（ラボは `arcalb-vpp-config.timer` を 5 秒間隔で実行）。
