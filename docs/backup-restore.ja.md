# バックアップ、リストア、照合（v0.23.0）

[English](./backup-restore.md) | [日本語](./backup-restore.ja.md)

Controller は設定、所有元、Agent 登録、レポート、リビジョン履歴、セッション
epoch をすべて外部バックエンド（etcd、MySQL、PostgreSQL）に保存します。
バックエンドのネイティブツールでバックアップし、Controller から参照する前に
別環境へリストアします。

## 保持が必要な情報

リストアでは次を保持する必要があります。

- `owner` とアノテーションを含む `DeploymentTarget`、`LBCluster`、`VirtualIP`
- Agent 登録（不変 UUID、target/cluster/node、mTLS 識別子、証明書
  フィンガープリント、失効状態）
- 設定リビジョンと変更履歴（差分配信に必要。履歴がない場合は全量
  スナップショットにフォールバック）
- Agent セッション epoch とレポート（古いセッションによる巻き戻し防止）

ネイティブバックエンドのバックアップは Controller のキー/行をそのままコピー
するため、これらすべてを保持します。

## バックアップ手順

### etcd

専用 arca-lb etcd のスナップショットを取得します。

```bash
docker exec arcalb-etcd etcdctl \
  --endpoints http://127.0.0.1:2379 \
  snapshot save /etcd-data/arcalb-$(date +%Y%m%d-%H%M%S).db
docker cp arcalb-etcd:/etcd-data/arcalb-<timestamp>.db ./arcalb-etcd.db
```

Controller のキープレフィックスは既定で `/arca-lb/controller/v1` です。
専用 etcd 全体のスナップショットは Kubernetes と共有していないため問題
ありません。

### MySQL

```bash
docker exec arcalb-mysql mysqldump \
  -uroot -p"$MYSQL_ROOT_PASSWORD" --single-transaction --routines \
  arcalb > arcalb-mysql.sql
```

別データベースまたは別サーバーへリストアします。

```bash
docker exec -i arcalb-mysql-restore mysql \
  -uroot -p"$MYSQL_ROOT_PASSWORD" arcalb_restore < arcalb-mysql.sql
```

### PostgreSQL

```bash
docker exec arcalb-postgres pg_dump \
  -U arcalb -Fc arcalb > arcalb-postgres.dump
```

別データベースまたは別サーバーへリストアします。

```bash
docker exec -i arcalb-postgres-restore pg_restore \
  -U arcalb -d arcalb_restore --clean --if-exists < arcalb-postgres.dump
```

## 別環境へのリストア

1. バックアップを新しい etcd クラスタ、MySQL データベース、PostgreSQL
   データベースへリストアします。照合が完了するまで隔離してください。
2. 新しい Controller を、リストアしたストレージと元環境と同じ
   `grpc`/`rest` 証明書、`managementIdentities`、`rest.allowedIdentities`、
   `authorization.targetPolicies` で設定します。
3. **Agent を起動する前**、または接続直後に管理 API でリストア照合を実行
   します。

   ```bash
   arcalbctl --endpoint controller.example.test:9443 \
     --cert /etc/arca-lb/operator/client.crt \
     --key /etc/arca-lb/operator/client.key \
     --ca /etc/arca-lb/operator/ca.crt \
     restore reconcile --min-revision <observed-running-revision>
   ```

   `--min-revision` は任意です。稼働中リビジョンの最大値が既知の場合
   （例: Agent `/status`）に指定します。Controller はリストア済み Agent
   レポートからも最大観測リビジョンを読み取ります。
4. Agent を起動/再起動し、レポートが新リビジョンへ収束し状態が fresh で
   あることを確認します。
5. その後でリストア済み Controller を本番クライアントへ公開します。

## リストア保護と照合の動作

### 古いスナップショットの防止

Agent がリストア済み Controller のリビジョンより大きい
`lastAppliedRevision` で再接続すると、Controller は**古いスナップショットを
送信しません**。代わりにその Agent のレポートを `Failed`（
`restore reconciliation required: running revision X ahead of Controller
revision Y`）として記録し、再試行可能な `restore_reconciliation_required`
エラーを送ってストリームを閉じます。稼働中 Agent は現在の VPP/FRR 状態を
維持し転送を継続します。これにより古いバックアップが新しい稼働設定を
黙って巻き戻すことを防ぎます。

### `ReconcileRestore`

`arcalbctl restore reconcile`（RPC `ManagementService.ReconcileRestore`）:

1. リストアされたすべての target、LBCluster、VirtualIP を共通配置ルール
   （target の存在、LBCluster spec の有効性、ノード重複なし、
   namespace/VIP 範囲/アドレス配置）で検証します。不正なリストア状態は
   配布せず `FailedPrecondition` で拒否します。
2. Agent 登録を照合し、target/cluster/node の配置が無効になった未失効の登録を
   削除します。失効済みの墓標は保持し、廃止済み識別子の再登録を防ぎます。
3. リソースの所有元（`kubernetes`、`management`、`rest:<identity>`）、
   アノテーション、証明書フィンガープリント、失効状態を保持します。
   リストア後も所有元検査は有効です。
4. 設定リビジョンを
   `max(restored revision, restored Agent reports, --min-revision) + 1` に
   原子的コミットで進め、`forceSnapshot` 履歴マーカーを記録します。
   リビジョンフェンスにより、リストア済みリビジョンと稼働中リビジョンが
   同じでも設定が異なる場合に、再接続したすべての Agent が新リビジョンの
   全量スナップショットを受信します。
5. 以前のリビジョン、新リビジョン、最大観測リビジョン、オブジェクト数、
   削除登録数、`forceSnapshot=true` を返します。

`ReconcileRestore` は管理識別子に限定されます。
`authorization.targetPolicies` が設定されている場合は、`"*"` target 権限を
持つ識別子だけがグローバルなリストア照合を実行できます。

## 復旧時間とデータ損失

リストア手順はバックアップ取得後にコミットされた変更を意図的に破棄します。
失われる更新範囲は次のとおりです。

```text
(backup revision, max observed running revision]
```

復旧前後で次を記録します。

- バックアップ時刻とリビジョン
- Agent で観測した最大稼働リビジョン（`--min-revision` / レポート）
- `restore reconcile` の `previousRevision`、`maxObservedRevision`、
  `newRevision`、`agentsRemoved`
- リストア済み Controller 起動から全 Agent が新リビジョンを `Applied` かつ
  fresh で報告するまでの時間
- 廃止・失効した、または再接続できなかった Agent
- 失われた具体的な変更（リビジョン範囲と対象 target/cluster/VIP）

Proxmox ラボ（`test/e2e/proxmox/backup-restore-tests.sh`）は etcd、MySQL、
PostgreSQL で、稼働中 Agent のリビジョンがリストア済みバックアップより
進んでいる状態からこの手順を実行し、古いスナップショット防止、照合、
復旧時間と失われた更新範囲を確認します。結果は
[E2E 検証環境](./e2e-lab.ja.md) に記載します。

## Agent 再起動との組み合わせ

リストア済みバックアップより先のリビジョンで稼働中の Agent を再起動する前に、
リストア照合を完了する必要があります。ステートレス Agent は再起動でメモリ上の
`lastAppliedRevision` を失うため、照合前に再起動すると古いリストア済みスナップ
ショットを受け入れてしまいます。次の順序で実施してください。

1. バックエンドをリストアし、稼働中の Agent が通信を継続したままリストア済み
   Controller を起動します。Agent レポートで古いスナップショット阻止
   （`restore reconciliation required`）を確認します。
2. `arcalbctl restore reconcile` を実行します。`forceSnapshot` フェンス付きで
   リビジョンが進むため、全 Agent が新しいリビジョンを `Applied` かつ fresh に
   報告するまで待ちます。
3. その後で Agent を再起動します。VPP/FRR 状態を持たない再起動 Agent は全量
   スナップショット適用前に VIP/経路を広報してはいけません。同期後はリストア済み
   VIP 集合と一致し、バックアップ前または復旧後に削除した VIP が含まれないことを
   確認します。
4. Agent 再起動後も削除 VIP が VPP/FRR から消えたままであること、リストア
   リビジョンを拒否した Agent がないことを `arca_controller_agent_nacks_total` /
   アラートで確認します。

v0.25 ラボ（`test/e2e/proxmox/v025-recovery-tests.sh`）は etcd、MySQL、
PostgreSQL でこの順序を検証し、Controller 停止中に VPP/FRR 状態をクリアした
Agent を再起動して、削除 VIP が復活しないことも確認します。

## 注意事項

- `storage.*` の認証情報と TLS ファイルはリストア環境でも用意してください。
  Controller はこれらを保存しません。
- 変更履歴がバックアップされていない、または削除された場合、Agent は差分では
  なく全量スナップショットを受信します。安全ですが再接続時のペイロードは
  増加します。
- 旧環境の複数 Controller が同じリストア済みバックエンドへ接続したまま
  バックアップをリストアしないでください。切り替え完了まで旧環境と新環境を
  隔離してください。
