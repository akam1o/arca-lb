# ステートレス Controller ストリーム Agent（v0.18.0）

[English](./stateless-agent.md) | [日本語](./stateless-agent.ja.md)

v0.18.0 で、Kubernetes CRD watch 経路から v0.16/v0.17 Controller へ段階的に移行するためのステートレス Agent ソースを追加しました。

## ノードごとの設定取得元

`agent.source` で Agent プロセスごとに設定取得元を 1 つ選択します。

- `kubernetes`（既定）: 既存の CRD watcher、VirtualIP status updater、capability Lease、ローカル bbolt store を使用。
- `controller`: `arcalb-controller-v2` へのステートレス mTLS gRPC ストリーム。Kubernetes API クライアント、CRD/status/Lease 書き込み、ローカル DB を開きません。直前の正常設定だけをメモリに保持します。

```yaml
agent:
  id: lb01
  source: controller
controller:
  endpoint: controller.example.test:9443
  certFile: /etc/arca-lb/agent/client.crt
  keyFile: /etc/arca-lb/agent/client.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: kubernetes
  clusterRef: default
  nodeName: lb01
  version: "0.18.0"
  heartbeatInterval: 10s
  reconnectMin: 1s
  reconnectMax: 30s
```

Agent 証明書の識別子（URI SAN 優先、次に DNS SAN、CN）を不変の Agent UUID に結び付けます。`controller.agentUUID` は任意で、空の場合は証明書識別子と配置による冪等登録を行い、Controller が既存 UUID を再利用します。異なる target 上の同名ノードは別 UUID・別スナップショット・別 status レポートになります。`controller.clusterRef` を空にすると、`controller.targetRef` 上の `LBCluster` のうち `controller.nodeName` を含む一意なクラスタを Controller が解決します。これは複数 Kubernetes クラスタへの Agent のみの Helm 導入で使用します。詳細は [複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。

`GET /status` は `connected`、`status_fresh`、`last_sync_time`、`last_controller_contact_time`、`applied_revision` を返します。Agent 設定の `statusFreshness`（既定 `30s`）が鮮度を制御し、`/readyz` は管理回線停止中も転送を継続するため ready のままです。

## スナップショット適用、ACK/NACK、ロールバック

1. 起動時は必ず全量スナップショットを要求します（hello revision 0）。
2. スナップショットは変更前に全件検証します。
3. 望ましい VIP を VPP/FRR に適用します。ヘルスチェック付き VIP は、プローブが正常バックエンドを報告するまで経路を広報しません。
4. VIP の適用/削除や経路操作のいずれかが失敗した場合、メモリ上の直前の正常設定（データプレーン、経路、ヘルスチェック）へ戻し、`ApplyResult{FAILED, error}`（NACK）を送信します。
5. 成功時はスナップショットリビジョンに対する `ApplyResult{APPLIED}`（ACK）を送信します。
6. ハートビートは最終適用リビジョンを送り、Controller の `resync_required` 応答で再接続して新しい全量スナップショットを取得します。

## 障害・再起動時の動作

- Controller 不通時に Agent だけが再起動しても、DB を開かず、保持中の VPP/FRR 状態を削除しません。指数バックオフで再試行し、全量スナップショット受信まで状態を変更しません。
- ノード再起動でローカル設定を失った場合、全量同期前に新しい経路を広報しません。ヘルスチェック付き VIP はプローブ成功まで経路広報を待ちます。
- 未移行ノード向けに CRD ソースも残しています。Agent 設定を切り替えて 1 ノードずつ再起動して移行します。移行中、Operator の LBCluster controller は capability Lease（CRD ソース）または `controller-source` capability を持つ Controller の AgentRegistration（Controller ソース）のどちらも受け入れるため、意図しない LBCluster の無効化を防ぎます。

## 検証

- ステートレス Applier テスト：部分適用失敗時の直前正常設定へのロールバック、ヘルスチェックによる経路広報/撤回、空スナップショットによる削除、不正スナップショット拒否時の状態不変。
- Controller + ステートレスクライアント mTLS テスト：登録、全量スナップショット適用、ACK/レポート、リビジョン 2 配信、capability 交渉、正常終了。
- Controller 不通での起動：データプレーン/ルーターへの変更なし、保持状態を維持。
- 異なる target の同名ノード：スナップショット、UUID、レポートが分離され、別 target の UUID なりすましを拒否。
- Operator LBCluster テスト：Controller 登録 capability により移行中の無効化を防止し、別 target の Agent は受け入れない。

## 制限事項

- CRD ソース Agent は互換性のためローカル bbolt store を使用します。Controller ソースはステートレスです。
- 差分同期と Active-Active Controller の動作は [Controller 高可用性と差分同期](./controller-availability.ja.md) を参照してください。
- ベアメタル/VM 向けパッケージと systemd 展開は [ベアメタル・VM への展開](./bare-metal-vm.ja.md) を参照してください。
