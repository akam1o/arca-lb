# CLI 診断・設定検証・計画停止（v0.26.0）

[English](./planned-shutdown.md) | [日本語](./planned-shutdown.ja.md)

このドキュメントは v0.26.0 の設定検証、同期障害の切り分け、systemd 環境の診断
収集、および Controller・Agent・Kubernetes・ストレージの計画保守手順を説明します。
設定不備と配信障害を切り分け、計画停止前後で経路と通信を確認するための手順です。

## 起動前の設定検証

`arcalbctl config validate` はバイナリと同じ strict な Controller・Agent 設定
ローダーを使用します。Controller 接続なしで、未知キー、YAML 重複キー、複数
ドキュメント、必須項目欠落、不正値を検出します。

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

ファイルごとの結果を JSON で出力し、エラーには対象フィールドパス（例
`storage.type`、`agent.unknownField`）とメッセージを含めます。パスワード、DSN、
token、secret、API key などの秘密値は出力前に `[REDACTED]` へ置換し、不正な
ファイルがあれば非ゼロで終了します。新しいバイナリ起動前や設定変更後に実行し、
設定不備と同期障害を切り分けます。

## doctor、VIP status、診断情報収集

`arcalbctl doctor` はローカル mTLS クライアント証明書と CA、Controller 接続、
Agent 同期、VirtualIP 収束を検査します。

```bash
CTL="arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt"
$CTL doctor
$CTL vip list --status
```

- `doctor` は `healthy` と `client-certificate`、`ca-certificate`、
  `controller-connectivity`、`agent-sync`、`virtual-ips` の各チェック結果を出力
  します。Agent レポート欠落/古い、`APPLIED` 以外、revision の遅れ/先行、NACK
  理由を検出し、異常時は非ゼロ終了します。
- `vip list --status` は既存の `vip list` フィールドに加え、VIP ごとの
  `desiredRevision`、`appliedRevision`、`inSync`、`nackReasons`、Agent 別の適用
  revision/status/freshness を出力します。`--status` なしの `vip list` は従来どおりです。

`scripts/collect-diagnostics.sh` は Kubernetes、systemd、混在環境に対応しました。

```bash
# Kubernetes
scripts/collect-diagnostics.sh --mode kubernetes /tmp/arcalb-k8s.tar.gz

# systemd Controller + Agent（localhost または user@host）
scripts/collect-diagnostics.sh --mode systemd \
  --systemd-host root@controller.example.test \
  --systemd-host ubuntu@lb01.example.test \
  --controller-endpoint controller.example.test:9443 \
  --controller-cert /path/client.crt --controller-key /path/client.key \
  --controller-ca /path/ca.crt \
  --controller-config /path/controller.yaml --agent-config /path/agent.yaml \
  /tmp/arcalb-systemd.tar.gz
```

systemd バンドルはホスト/ネットワーク情報、`arcalb-controller`、
`arcalb-controller-b`、`arcalb-agent`、VPP、FRR のユニット状態と journal、
秘密値をマスクした設定ファイル、Agent `/status`・メトリクス、Controller
メトリクス、VPP/FRR 状態、`config validate`、`doctor`、`vip list --status` を
収集します。Kubernetes バンドルの VirtualIP/イベント/Operator/Agent/メトリクス
構成は維持します。

## 計画停止時の動作と復旧順

| 計画作業 | 作業中の経路 | 既存接続 | 新規接続 | 復旧 / 順序 |
| --- | --- | --- | --- | --- |
| Controller 正常停止/再起動 | Agent は VPP/FRR と VIP 経路広報を維持し、ストリーム終了後に再接続 | 影響なし | 影響なし | Controller レプリカを 1 台ずつ停止/再起動し、active・REST `/readyz`・Agent `doctor` healthy を確認。正常停止は Agent ストリームを即終了し 0〜1 秒 |
| Agent 正常停止/再起動（systemd/Kubernetes Pod） | ノードの VPP/FRR 状態と経路広報を維持し、停止中はヘルスチェックのみ停止 | 影響なし | 影響なし | Agent を再起動し fresh/current と `doctor` healthy を確認。Kubernetes DaemonSet Pod は retained VPP 状態を約 6 秒で引き継ぐ |
| Kubernetes ノード drain | `kubectl drain --ignore-daemonsets` は DaemonSet Agent を退避せず VPP/FRR・経路を維持。Operator Pod は再配置 | 影響なし | 影響なし | 作業後に uncordon し Agent Pod、VIP status、通信を確認。kubelet/VPP/FRR を止める保守はノード障害扱い（経路撤回、当該ノード接続は切断） |
| LB ノード OS 再起動 | ノードの VPP/FRR/BGP 状態が失われ、サービス停止時に経路撤回。残存ノードは継続 | 再起動ノード経由の接続は切断、残存ノード経由は継続 | 新規接続は残存ノードへ収束 | 起動順は storage → VPP/FRR → Controller → Agent。boot ID、service active、Agent fresh/current、VPP VIP/FRR 経路、ECMP 通信を確認 |
| Agent 証明書更新 | 同一 identity の新証明書/鍵を配置して Agent 再起動。VPP/FRR と経路を維持 | 影響なし | 影響なし | Agent UUID 同一・fingerprint 変更・fresh/current・`doctor` healthy を確認。旧証明書拒否は v0.23 方針に従う |
| ストレージ計画保守（etcd/PostgreSQL/MySQL） | 停止中はコミットが失敗し未適用。Agent は直前の正常設定で転送・広報を継続 | 影響なし | 影響なし | ネイティブツールでバックアップ/保守/復元し、ready 後に新規コミットで revision が進み全 Agent が applied/fresh になることを確認。Controller の storage メトリクス/アラートで対象を特定 |
| リストア + Agent 再起動 | [バックアップ、リストア、照合](./backup-restore.ja.md) に従い、リストア版より先の Agent は照合完了後に再起動 | 照合まで維持 | 照合まで維持 | `forceSnapshot` で照合し全 Agent applied/fresh を待ってから Agent 再起動。同期前広報なし、削除 VIP 非復活を確認 |

### 推奨復旧順

1. 変更バイナリ起動前に `arcalbctl config validate` を実行し、設定不備を先に修正する。
2. 外部ストレージの健全性を復旧/確認し、`arcalbctl doctor` と `vip list --status` で Controller を確認する。
3. Agent を 1 ノードずつ起動/再起動し、fresh な `APPLIED` レポートと `inSync=true` を待つ。
4. クライアントから経路と通信を確認する。ノードが稼働継続した場合は既存接続、ECMP 収束後は全 LB ノード経由の新規接続を確認する。
5. `scripts/collect-diagnostics.sh` の結果を障害記録に添付し、`doctor` のチェック名で設定不備、証明書問題、Controller 接続、Agent NACK を切り分ける。

## ラボ検証（v0.26.0）

### systemd ラボ（100 VIP 代表構成、etcd）

`test/e2e/proxmox/v026-planned-shutdown-tests.sh` は固定 VIP 100 + 切替 VIP、
Active-Active Controller 2 台、systemd Agent 2 台で PASS しました。

| 検証 | 結果 | 実測 |
| --- | --- | --- |
| `config validate` | PASS | 正常ファイル受理、未知/必須/不正フィールド特定、秘密値マスク、エラー時非ゼロ |
| `vip list --status` / `doctor` | PASS | 101 VIP すべて desired=applied で inSync、両 Controller で doctor healthy |
| Controller A 正常停止/再起動 | PASS | 停止 0〜1 秒、既存/新規プローブ 133/27 リクエスト失敗 0、VPP/FRR 維持、doctor が lb03 を特定、復旧 3〜4 秒 |
| Agent 正常停止/再起動（lb03） | PASS | VPP/FRR 維持、既存/新規プローブ 111/22 リクエスト失敗 0、doctor が停止 lb03 を特定、復旧 2 秒 |
| Controller/Agent systemd 再起動 | PASS | 既存/新規プローブ 37/8 リクエスト失敗 0、復旧 2 秒 |
| Agent 証明書更新（lb04） | PASS | 既存/新規プローブ 36/7 リクエスト失敗 0、UUID 保持、fingerprint 変更、doctor healthy |
| etcd 計画保守 | PASS | 既存/新規プローブ 185/37 リクエスト失敗 0、保守中コミット失敗、復旧 17 秒 |
| lb04 OS 再起動（通信は lb03 に固定） | PASS | boot 検知 19 秒、service active・Agent fresh 6 秒、VPP/FRR 復元、既存/新規プローブ 279/56 リクエスト失敗 0、復旧 26 秒 |
| systemd 診断バンドル | PASS | unit、journal、Agent status/metrics、マスク設定、config validate、doctor、VIP status を収集 |

PostgreSQL/MySQL の計画保守は v0.25 の `v025-recovery-tests.sh` のストレージ停止
シナリオ（正常 `docker stop`/start、35 秒保持、既存/新規接続失敗 0、復旧 4〜5 秒）
と [バックアップ、リストア、照合](./backup-restore.ja.md) で検証しています。

### Kubernetes ラボ

`test/e2e/proxmox/v026-kubernetes-drain-tests.sh` はクラスタ A（Operator +
DaemonSet Agent、`web-vip-gre4`）で PASS しました。

- `kubectl drain arcalb-lb01 --ignore-daemonsets --delete-emptydir-data --force`
  は 14 秒。DaemonSet Agent Pod はノードに残り、VPP/FRR の VIP・経路を維持し、
  既存/新規プローブは 146/30 リクエストで失敗 0 でした。
- Agent Pod の正常削除/再作成は 6 秒で復旧し、VPP/FRR 状態を保持、既存/新規
  プローブは 68/16 リクエストで失敗 0 でした。
- Kubernetes 診断バンドルに VirtualIP、イベント、Agent ログ、メトリクスが含まれる
  ことを確認しました。

実行手順は [E2E 検証環境](./e2e-lab.ja.md)、アラート/手順は
[可観測性と運用手順](./observability.ja.md) を参照してください。
