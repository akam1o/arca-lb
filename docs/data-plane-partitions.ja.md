# データプレーン分断と経路除外 (v0.13.0)

[English](./data-plane-partitions.md) | [日本語](./data-plane-partitions.ja.md)

このドキュメントは v0.13.0 のデータプレーン分断の調査結果（障害の観測点、
自動撤回・復旧条件、手動除外、BFD の検知範囲、ラボ実測値）を記載します。
以前の障害シナリオは [高可用性と障害復旧の検証](./ha-recovery.ja.md) を参照してください。

## 障害がどこから見えるか

1 台のクライアントから LB ノードへの通信断は、そのノード全体の転送障害を
意味しません。v0.13.0 では `test/e2e/proxmox/failure-tests.sh` に第 2 の観測点を
追加しました。一時 GRE4 VIP（`10.80.0.105`）を LB1/LB2 の backend `10.80.0.11`
で提供し、client VM と peer/backend02 VM（`192.168.1.45`）の両方から LB1/LB2 経由で
到達させます。スクリプトは以下を記録します。

- 経路別疎通（`client-via-lb1`、`peer-via-lb1`、LB2 経路）
- クライアントの BGP path（`show ip bgp <vip>`）
- LB1 の FRR static route の有無
- 新規接続失敗期間（障害発生から復旧または手動除外までの秒数）

これにより以下を区別します。

| 観測 | 意味 |
| --- | --- |
| client 経路のみ失敗、peer 経路は成功、BGP path は維持 | クライアント分断/ローカルリンク・ポリシー問題。ノード全体障害ではない |
| peer（監視）経路のみ失敗、client 経路は成功、BGP path は維持 | 監視観測点/経路の問題。ノード全体障害ではない |
| client・peer 両方の LB1 経路が失敗、BGP/API は生存 | アンダーレイの BGP/BFD では見えない可能性があるノード全体転送障害 |
| 両経路失敗かつ VPP API タイムアウト/接続断 | ノードローカル VPP 障害。Agent が検知して自動撤回可能 |
| LB2 経路が残り新規接続が成功 | 残存経路は正常。除外すべきは LB1 のみ |

## 自動撤回・復旧の条件

### Agent が自動撤回するもの

Agent は既存 reconciler でローカルデータプレーン状態を検証/適用できない場合
（VPP API タイムアウト、VPP 接続断など）、または VIP の全 backend が異常な場合に
VIP アドレス経路を撤回します。撤回は `agent.reconcileInterval` +
`dataplane.vpp.api_timeout`（既定 30 秒 + 5 秒）以内に収まります。復旧条件は:

1. VPP API/接続が復帰し、目的の VIP/backend 状態が検証・適用される
2. 1 つ以上の backend が正常（`Serving=True`）
3. route coordinator がアドレスを再広報する（reconcile 成功時または次の
   safety-net reconcile 時）

ノード全体の VPP 障害（プロセス停止/一時停止）では、そのノードの BGP path のみが
自動撤回され、残存 LB ノードは広報と新規接続処理を継続します。

### 自動撤回されないもの

VPP API、FRR/BGP、ローカル VIP 状態は正常だが転送だけが失敗する場合
（クライアント向け経路のパケットドロップ、host forwarding の blackhole、control plane
は正常で data plane 経路だけ断など）は Agent が検知できません。v0.13.0 には
ノードローカルの転送プローブや BFD 統合がないため、経路は広報されたままとなり、
運用者または外部システムが対応するまで障害ノードへ通信が black-hole する可能性が
あります。単一クライアント/監視の分断は外部からはノード転送障害と同じ症状に見える
ため、単一観測点の失敗で経路を撤回してはいけません（正常ノードを除外してしまう）。

## 手動除外手順

複数の独立した観測点から LB1 の転送だけが壊れている（BGP/API は生存）と確認できた場合:

1. LB2 が正常に VIP を広報していること（`show ip bgp <vip>` に LB2 next hop がある、
   LB2 経由の新規接続が成功）を確認。
2. Agent の safety-net reconcile で static route がすぐ再広報されないよう、BGP レベルで
   LB1 を除外します。ノード全体障害では LB1 の上流/client 向け BGP セッションを
   shutdown します（LB1 上の全 VIP を除外。単一 VIP なら prefix-list/route-map を使用）:

   ```bash
   vtysh -c "configure terminal" \
         -c "router bgp 65000" \
         -c "neighbor <upstream> shutdown" \
         -c "end"
   ```

   FRR static route だけを撤回する方法（`no ip route <vip>/32 Null0 tag 10000`）は、
   VIP が serving のままなら次の safety-net reconcile で Agent が再広報するため一時的です。
   Agent 停止と併用する break-glass または即時メンテナンス時のみ使用してください。
3. client の BGP path から LB1 が消え、LB2 path が残り新規接続が LB2 で成功することを
   確認。LB1 のローカル FRR route は残っていても広報されていなければ問題ありません。
4. LB1 の転送障害を修復し、BGP を復帰（`no neighbor <upstream> shutdown`）します。
   VIP を再作成せず BGP path が復帰します。static route 撤回を使った場合は Agent の
   safety-net reconcile を待つか、VirtualIP に annotation を付けて即時 reconcile:

   ```bash
   kubectl annotate virtualip <name> -n <namespace> \
     arca.io/reconcile-at="$(date +%s)" --overwrite
   ```

5. LB1 の BGP path が復帰し LB1 経由通信が回復したことを確認。

ノード全体の VPP 障害では、期待される reconcile 時間内に自動撤回されない場合を
除き手動撤回せず、VPP を修復して自動再広報を確認してください。

## BFD の検知範囲評価

v0.13.0 は BFD 未実装で、v1.x 候補です。LB ノードと上流ルーター間の BGP セッションに
BFD を導入すると、その BGP/アンダーレイ経路の障害（ルーターリンク/ノード障害、
LB-ルーター経路の forwarding blackhole）を検知して高速に経路撤回できます。ただし
以下は対象外です。

- 単一クライアントから LB への経路障害（クライアント分断やクライアント側フィルタ）
- LB-ルーターの BGP 経路が正常な場合の backend→client 戻り経路障害
- アンダーレイ/BGP セッションと BFD ピアが生存したままの VPP 転送障害
  （Agent の VPP API 検知は VPP プロセス/API 障害を対象とし、任意のパケットドロップは
  対象外）

外部監視は end-to-end の経路障害を検知できますが、クライアント/監視の分断と
ノード全体の転送障害を区別するには 2 つ以上の独立観測点が必要です。単一観測点の
失敗だけで経路を撤回してはいけません。

## ラボ検証

`test/e2e/proxmox/failure-tests.sh` の対象:

- **テスト 10（クライアント/監視分断）:** client のみ、次に peer/monitor のみから
  LB1 VPP MAC 宛てを遮断。各 35 秒（30 秒 reconcile 間隔より長い）保持し、相手経路・
  LB1 の BGP path・FRR 経路が維持されることを確認。新規接続失敗期間を記録。
- **テスト 11（ノード全体の転送のみ障害）:** 両観測点から LB1 VPP MAC 宛てを遮断
  （BGP/API は生存）。自動撤回されないこと、LB2 の新規接続成功、手動 BGP neighbor
  shutdown で LB1 のみ除外、障害解除・BGP 復帰後に LB1 が再広報することを確認。
- **テスト 12（ノード全体の VPP 障害）:** LB1 の VPP を一時停止。両経路失敗、
  Agent が LB1 のみ自動撤回、LB2 が新規接続を処理、VPP 復帰後に LB1 が再広報する
  ことを確認。

実測結果（2 vCPU LB VM、2026-12-26）:

| ケース | 経路 / BGP | 経路撤回 | 新規接続失敗 | 復旧 |
| --- | --- | --- | --- | --- |
| テスト 10: client のみ分断 | client-via-LB1 失敗、peer-via-LB1 成功、LB1 の BGP path あり | なし | 39 秒（35 秒保持＋確認） | client 経路 ≤1 秒で復旧 |
| テスト 10: 監視のみ分断 | peer-via-LB1 失敗、client-via-LB1 成功、LB1 の BGP path あり | なし | 38 秒（35 秒保持＋確認） | peer 経路 ≤1 秒で復旧 |
| テスト 11: ノード全体の転送のみ障害 | client/peer 両方の LB1 経路失敗、LB1 の BGP path あり | 自動撤回なし（BFD/ローカルプローブなし） | 手動除外まで 40 秒 | 手動 BGP neighbor shutdown で LB1 path を約 1 秒で撤回、LB2 の新規接続成功。障害解除＋BGP 復帰後、LB1 の BGP path は 3 秒で復帰し通信回復 |
| テスト 12: ノード全体の VPP 障害 | client/peer 両方の LB1 経路失敗 | LB1 経路を自動撤回（検知 15 秒、BGP path 撤回まで 25 秒） | 26 秒（LB2 経由の新規接続は成功） | VPP 復帰 → LB1 経路再広報 29 秒、障害から LB1 通信復旧まで合計 56 秒 |

補足:

- 35 秒の分断保持は既定 30 秒 reconcile 間隔を超えており、client のみ・監視のみの
  障害では経路が撤回されないことを確認しています。
- テスト 11 では LB1 のみ除外され（LB2 の BGP path と新規接続は正常）、BGP neighbor
  shutdown 中も LB1 のローカル static route は残りました。
- テスト 12 では LB1 のみ自動撤回され、LB2 は BGP path を維持して新規接続を処理し、
  VPP 復帰後に LB1 が再広報しました。検知・復旧は `reconcileInterval`（30 秒）+
  `api_timeout`（5 秒）に収まります。

## 回帰保証

- 単一クライアント/監視観測点の失敗では経路を撤回しない（テスト 10 は reconcile
  間隔より長く保持して route/BGP 維持を検証）。
- 失敗した LB ノードの path のみ撤回し、残存ノードの BGP path と新規接続は正常。
- 自動復旧では VPP 復帰後に再広報、手動除外では転送復旧後に Agent safety-net
  reconcile で再広報。
