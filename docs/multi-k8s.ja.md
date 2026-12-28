# 複数 Kubernetes クラスタの横断管理

[English](./multi-k8s.md) | [日本語](./multi-k8s.ja.md)

v0.21.0 では、1 つの中央 Controller から独立した複数の Kubernetes クラスタを
管理できます。各リモート Kubernetes クラスタは `DeploymentTarget` として登録し、
そこにはステートレス Agent だけを Helm で導入します。配置、設定配信、Agent 認可、
Revision、Status は Controller が所有します。

## トポロジと配置モデル

```text
Controller（中央、mTLS gRPC）
  ├─ DeploymentTarget tokyo-k8s（Kubernetes）
  │    ├─ LBCluster tokyo-public    → Agent ノード arcalb-lb01
  │    └─ LBCluster tokyo-internal  → Agent ノード arcalb-lb02
  └─ DeploymentTarget osaka-k8s（Kubernetes）
       └─ LBCluster osaka-public    → Agent ノード arcalb-lb01, arcalb-lb02
```

- `DeploymentTarget` は一意な名前と `Kubernetes` 種別を持ちます。リモート
  クラスタごとに 1 つ登録します。
- 1 つの target に複数の `LBCluster` を配置できます。同じ target 内で
  ノード集合が重複してはいけません。
- ノード名は target 単位で分離されます。`tokyo-k8s` の `arcalb-lb01` と
  `osaka-k8s` の `arcalb-lb01` は別の Agent であり、所属クラスタ、設定、経路、
  Status も別です。同じ target 内の同名ノードは引き続き `NodeOverlap` で拒否します。
- `VirtualIP` は Kubernetes と同じ定義・配置制約を使用します。`clusterRef` が
  所属 `LBCluster` を選択し、namespace と CIDR 範囲を検証し、`clusterRef` は
  不変で、2 つのクラスタが同じ VIP アドレスを所有できません。

## Agent のみの Helm 導入

`deploy/helm/arca-lb` チャートは Controller ソースの Agent のみを導入できます。

```bash
helm install arca-lb-agent oci://ghcr.io/akam1o/charts/arca-lb \
  --version 1.0.0 \
  --namespace arcalb-remote --create-namespace \
  --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=controller.example.test:9443 \
  --set agent.controller.targetRef=tokyo-k8s \
  --set agent.image.tag=v1.0.0
```

この構成で生成されるもの:

- `DaemonSet/arca-lb-agent` と `ConfigMap/arca-lb-agent-config`
- `ServiceAccount/arca-lb-agent`（`automountServiceAccountToken: false`）
- Operator Deployment、PodDisruptionBudget、Kubernetes の ClusterRole /
  ClusterRoleBinding は**生成しません**（Controller ソース Agent は
  Kubernetes API を使用しません）
- `--skip-crds` によりリモートクラスタに `VirtualIP` / `LBCluster` CRD を
  導入しません

### ノード固有証明書とクラスタ自動解決

各 Agent はノード登録に結び付いた一意な mTLS 証明書を提示する必要があります。
複数ノードのリモートクラスタでは、各ノードの `/etc/arca-lb/agent-certs/` に
一意な証明書を配置します。

```text
/etc/arca-lb/agent-certs/ca.crt
/etc/arca-lb/agent-certs/client.crt
/etc/arca-lb/agent-certs/client.key
```

DaemonSet はこの hostPath を読み取り専用でマウントします。ノードごとに一意な
URI SAN（例: `spiffe://tokyo-k8s/arcalb-lb01`）を使用します。
`agent.controller.existingSecret` で Secret をマウントすることもできますが、
1 つの Secret は DaemonSet の全 Pod で共有されるため、単一ノードクラスタなど
1 ノードだけの構成向けです。複数ノードではノード固有証明書を使用してください。

`agent.controller.targetRef` を設定し、`agent.controller.clusterRef` を空に
すると、Controller がその target 内で Kubernetes ノード名を含む一意な
`LBCluster` を解決します。これにより 1 つの Agent DaemonSet で target 上の
複数 `LBCluster` を扱えます。ノードがどのクラスタにも所属していない場合や複数に
所属している場合は登録を拒否し、Agent は配置が直るまで再試行します。明示的な
`clusterRef` も引き続き使用できます。

Helm values には `heartbeatInterval`、`statusFreshness`、`reconnectMin`、
`reconnectMax` もあります。パッケージバイナリはビルドバージョンを報告し、
チャートは `controller.version` が空の場合に `.Chart.AppVersion` を設定します。

### target・cluster・VIP の登録

中央 Controller に対して `arcalbctl` を使用します。

```bash
export CTL='arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt'

$CTL target upsert --name tokyo-k8s --type Kubernetes --region tokyo
$CTL target upsert --name osaka-k8s --type Kubernetes --region osaka

$CTL cluster upsert --name tokyo-public --target tokyo-k8s \
  --nodes arcalb-lb01 --allowed-namespaces default --vip-ranges 10.80.0.0/24
$CTL cluster upsert --name tokyo-internal --target tokyo-k8s \
  --nodes arcalb-lb02 --allowed-namespaces default --vip-ranges 10.80.0.0/24
$CTL cluster upsert --name osaka-public --target osaka-k8s \
  --nodes arcalb-lb01,arcalb-lb02 --allowed-namespaces default --vip-ranges 10.82.0.0/24

$CTL vip upsert --namespace default --name tokyo-web --cluster tokyo-public \
  --address 10.80.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz
$CTL vip upsert --namespace default --name osaka-web --cluster osaka-public \
  --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 \
  --backends 10.80.0.11:1,10.80.0.12:1 \
  --hc-type http --hc-port 80 --hc-path /healthz
```

登録と Status は `agent list` と `report get` で確認します。

```bash
$CTL agent list
$CTL report get --uuid <agent-uuid>
```

## 同期時刻と Status の鮮度

Controller は最後に適用成功した時刻を保存し、Controller 設定の
`statusFreshness`（既定 `30s`）と最後のハートビートからレポートの鮮度を計算します。

```yaml
# controller.yaml
statusFreshness: 30s
```

`ManagementService.GetAgentReport` / `arcalbctl report get` は次を返します。

- `lastSyncUnixNano`: 最後にスナップショット/差分の適用に成功した時刻
- `lastHeartbeatUnixNano`: 最後の ACK/NACK またはハートビート
- `statusAgeSeconds`: 読み取り時点のハートビート経過秒数
- `fresh`: ハートビート経過が `statusFreshness` 以内なら true

適用失敗時は `lastHeartbeat` と失敗 Status を更新しますが、`lastSyncUnixNano` は
進めません。管理回線が切断されると Controller は最後のレポートを保持し、
ハートビートが `statusFreshness` を超えると `fresh` が false になります。
Agent は転送を継続します。

Agent はローカル Status を `GET http://127.0.0.1:9090/status`（Kubernetes では
hostNetwork Pod のノード上のポート）で公開します。

```json
{
  "ready": true,
  "connected": false,
  "status_fresh": false,
  "last_sync_time": "2026-12-27T03:50:50Z",
  "last_sync_unix_nano": 1798343450000000000,
  "last_controller_contact_time": "2026-12-27T03:51:01Z",
  "last_controller_contact_unix_nano": 1798343461000000000,
  "applied_revision": 8
}
```

Agent 設定の `statusFreshness`（既定 `30s`）が `status_fresh` を制御します。
`/readyz` は初回同期成功後は ready のままなので、管理回線停止中もノードは転送を
継続します。回線停止中は最終同期時刻が最後に適用した Revision の時刻のまま
止まり、`connected` / `status_fresh` が false になります。

## 再接続と障害中の削除反映

管理回線が復旧すると、Agent は最後に適用した Revision で再接続します。

1. 保持された履歴が一致する場合、Controller は障害中に確定した変更（VIP 削除を
   含む）をクラスタ単位の差分として送信します。
2. 履歴欠落、基準 Revision 不一致、target/LBCluster ポリシー変更がある場合は
   全量スナップショットを送信します。
3. ステートレス Applier が望ましい集合へ収束させ、削除 VIP を VPP から削除して
   FRR/BGP 経路を撤回し、ヘルスチェックを停止し、新規・更新 VIP をロールバック付きで
   適用します。
4. Agent が新しい Revision を ACK すると、レポートが fresh になり
   `lastSyncUnixNano` が進みます。

各 Agent ストリームはクラスタ単位に分離され、ストレージのコミットはクラスタを
またぐメッセージなしで Revision ごとに配信されるため、片方の回線が停止しても
別 target の更新は継続します。

## 検証（Proxmox ラボ）

`test/e2e/proxmox/multi-k8s-tests.sh` は、物理 `pve01` の中央 Controller と
`arcalb-cp` の Docker 上の外部 etcd（Kubernetes 外）で、2 つの独立した k3s
クラスタを管理します。

- `tokyo-k8s`: `arcalb-cp` + `arcalb-lb01`/`arcalb-lb02`、Helm Agent のみの
  リリース、2 つの LBCluster（`tokyo-public`、`tokyo-internal`）
- `osaka-k8s`: `lb03`/`lb04` に独立した k3s server/agent を構築し、Kubernetes
  ノード名を `arcalb-lb01`/`arcalb-lb02` として tokyo と同名に再利用、1 つの
  LBCluster（`osaka-public`）

確認結果:

- 4 Agent すべてが `targetRef` + ノード名からクラスタを自動解決し、0–1 秒で
  Revision 8 を適用
- 各ノードは所属クラスタの VIP/経路だけを programming し、別 target の同名
  ノードは別 UUID・スナップショット・レポートを持ち、他クラスタの VPP 状態は 0 件
- tokyo / osaka の VIP への GRE4 通信が期待どおりのノードを経由
- `lb03`/`lb04 → pve01:9443` を遮断すると、Agent `/status` は即座に
  `connected=false`、4–5 秒で `status_fresh=false`、Controller の osaka レポートは
  0–3 秒で stale、クラスタ B の転送は継続
- クラスタ B 遮断中に tokyo VIP 更新が 1 秒で適用され通信継続。osaka VIP 削除は
  中央で確定したが旧 VIP は VPP に残り転送継続
- 回線復旧後、osaka の両 Agent が 0–1 秒で Revision 10 を適用して fresh になり、
  0–1 秒で VPP/FRR/BGP 状態を削除、削除 VIP への通信が失敗、`lastSyncUnixNano` が
  進み、再接続収束は合計 5 秒

## 制限事項

- チャートの `crds/` は常に同梱されるため、Agent のみのリモート導入では
  `--skip-crds` を使用します。
- 1 つの Secret では複数ノードの DaemonSet にノード固有の識別子を配布できない
  ため、ノード固有証明書（`certHostPath`）または外部のノード別配布を使用します。
- 証明書ローテーション/失効、テナント単位の target 認可、バックアップ・リストアは
  v0.23 で拡張します。
