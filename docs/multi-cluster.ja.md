# 複数 LB クラスタの一元管理

[English](./multi-cluster.md) | [日本語](./multi-cluster.ja.md)

このドキュメントは v0.15.0 の同一 Kubernetes クラスタ内での複数 LB クラスタ管理について説明します。`LBCluster` のノード所属と配置ポリシー、`VirtualIP.spec.clusterRef`、Agent 側の分離、旧 Agent 混在時の有効化ゲート、移行手順、Octavia からの配置指定を扱います。

## 概要

1 つの Operator で複数の独立した LB クラスタを管理できます。例えば `default`（外部向け）と `internal`（内部向け）でノード集合と VIP 範囲を分けつつ、同じ Kubernetes 管理プレーンを共有できます。

- `LBCluster` はクラスタスコープで、所属ノード、許可 namespace、VIP の CIDR 範囲を定義します。
- `VirtualIP.spec.clusterRef` で所属する `LBCluster` を選択します。このフィールドは変更できません。
- 1 つのノードは最大 1 つの `LBCluster` にのみ所属できます。
- `clusterRef` のない既存の `VirtualIP` は `default` に属します。
- Agent は自分のノードが所属するクラスタの VIP に対してのみ VPP 設定、ヘルスチェック、FRR 経路広報を行います。他クラスタの VIP は適用せず、所属が変わった場合は保持していた状態を削除します。
- Operator は VIP のクラスタに所属するノードの観測だけで `VirtualIP` status を集約し、クラスタごとの Ready ノード数、VIP 数、障害数を `LBCluster.status` に表示します。

## LBCluster API

```yaml
apiVersion: arca.io/v1alpha1
kind: LBCluster
metadata:
  name: internal
spec:
  nodes:
    - arcalb-lb03
    - arcalb-lb04
  allowedNamespaces:
    - default
  vipRanges:
    - 10.82.0.0/24
```

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: internal-web
  namespace: default
spec:
  clusterRef: internal
  address: 10.82.0.100
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: 10.80.0.11
      weight: 1
```

### LBCluster spec フィールド

| フィールド | 説明 |
| --- | --- |
| `targetRef` | 任意の不変 DeploymentTarget 名。省略時は Operator の設定済み Kubernetes target に割り当てます。 |
| `nodes` | 必須。Kubernetes ノード名の重複しない非空リスト。他の `LBCluster` と重複できません。 |
| `allowedNamespaces` | 任意。許可する namespace のリスト。空の場合はすべての namespace を許可します。 |
| `vipRanges` | 任意。IPv4/IPv6 の CIDR プレフィックスリスト。空の場合はすべてのアドレスを許可します。 |

### LBCluster status フィールド

| フィールド | 説明 |
| --- | --- |
| `active` | VIP を受け付け可能なら true。default クラスタは旧互換のため常に active、それ以外は有効化ゲート完了後に true。 |
| `totalNodes` / `readyNodes` | 所属ノード数と、Ready かつクラスタ対応 Agent の登録が新しいノード数。 |
| `vipCount` / `failedVIPCount` | このクラスタに配置された VirtualIP 数と、配置不正または `Ready=False` の数。 |
| `nodeStatuses` | ノードごとの Kubernetes Ready、Agent 登録、Agent バージョン、最終確認時刻。 |
| `conditions` | `Active`、`AllAgentsUpgraded`、`NodesReady` と理由・メッセージ。 |

### default クラスタ

`default` という明示的な `LBCluster` がない場合、default クラスタは暗黙に存在します。他の `LBCluster` に属さない全ノードを含み、namespace と VIP 範囲の制限はありません。`VirtualIP` だけを利用してきた既存環境をそのまま維持します。明示的な `default` `LBCluster` を作成すると、ノード集合・namespace・範囲を定義でき、記載のないノードはどのクラスタにも属しません。

## 配置の検証

共通の配置ポリシー（`internal/lbcluster`）を Operator、任意の admission webhook、Agent が利用します。次の場合は VIP を拒否します。

- `clusterRef` が存在しないクラスタを指す（`UnknownCluster`）
- namespace が `allowedNamespaces` に含まれない（`NamespaceNotAllowed`）
- アドレスが `vipRanges` の範囲外（`AddressOutOfRange`）
- 2 つ以上のクラスタが同じノードを含む（`NodeOverlap`）
- 同じアドレスが別クラスタの VIP で使用済み（`AddressConflict`）
- 選択した非 default クラスタがまだ active でない（`ClusterInactive`）
- クラスタ spec が不正（`ClusterSpecInvalid`）

Operator は `Ready=False` と配置理由を設定し、VIP をデータプレーンに適用しません。任意の admission webhook（`--enable-webhooks=true`）を有効にすると、同じ理由で作成・更新 API を直接拒否し、使用中の `LBCluster` 削除も admission で拒否します。webhook 無効時も、Operator の finalizer が VIP 参照中のクラスタ削除を止め、Agent が配置を検証するため他クラスタのデータプレーン状態は作られません。API レベルで確実に拒否する場合は webhook を有効にしてください。

### 所属変更の禁止と移行

`spec.clusterRef` は CRD の CEL（`self == oldSelf`）と webhook で不変です。VIP を別クラスタへ移行するには:

1. 移行元の `VirtualIP` を削除する。
2. 移行元の全ノードで VPP VIP エントリと FRR/BGP 経路が撤回されるまで待つ。
3. 新しい `clusterRef` を指定して移行先の `VirtualIP`（同名でも別名でも可）を作成する。
4. 移行先ノードで経路が広報され、移行元ノードに VPP エントリや経路がないことを確認する。

`test/e2e/proxmox/multi-cluster-tests.sh` がこの確認を自動化します。

## 旧 Agent 混在時の有効化ゲート

v0.15.0 より前の Agent はクラスタによるフィルタリングなしに全 `VirtualIP` を監視します。旧 Agent が別クラスタの VIP を誤って適用しないよう、次の仕組みを設けています。

- v0.15.0 以降の Agent は登録 namespace（`POD_NAMESPACE`、既定 `arca-lb-system`）にノードごとの `Lease` `arcalb-agent-<node>` を作成し、ラベル `app.kubernetes.io/name=arca-lb-agent`、アノテーション `arca.io/agent-version` と `arca.io/cluster-capable=true` を設定します。
- Operator は全 Agent Pod に対応する新しく有効な Lease が揃うまで、非 default `LBCluster` の `Active=True` を設定しません。Lease がない、または古い場合は `AgentsNotUpgraded` として inactive のままにします。
- 新 Agent はクラスタが `Active` になってから非 default VIP を適用します。
- default クラスタはアップグレード中も active のままで、既存の旧 VIP の通信を維持します。

追加の `LBCluster` や明示クラスタ向け VIP を作る前に、全 Agent と Operator を更新してください。admission webhook も inactive な非 default クラスタ向け VIP を拒否します。

## Agent と Operator のスコープ

- Agent の Watcher は `VirtualIP` と `LBCluster` の両方を監視します。
- 起動時の stale retained クリーンアップは、自ノードのクラスタに属する VIP だけを保持し、他クラスタや無効な VIP の保持状態は撤回・削除します。
- `VirtualIP` や `LBCluster` の変更で所属が外れた場合、Agent はヘルスチェックを停止し、経路を撤回して VPP VIP を削除します。
- `VirtualIP.status.agentStatuses` と集約ヘルス・条件は VIP のクラスタに所属するノードの観測だけに絞られ、他クラスタのノード観測が VIP を healthy にしたり TTL を延ばしたりできません。
- `LBCluster.status` にクラスタごとの Ready ノード数、VIP 数、障害数を表示します。

## Octavia からの配置指定

Octavia ドライバーは次を追加しました。

- `[driver_arca] default_cluster_ref`（既定 `default`）: flavor で指定しない場合に使うクラスタ。
- flavor メタデータ `cluster_ref`: ロードバランサー/リスナーごとのクラスタ選択。

Octavia が作成する `VirtualIP` には `spec.clusterRef` が入ります。既存のフィールドなし VIP は `default` のままです。既存リスナーの `cluster_ref` 変更は拒否されるため、移行元のクリーンアップを確認後にリスナー/VIP を削除して再作成して移行します。

## 検証結果（Proxmox ラボ）

v0.15.0 のラボ検証では 2 クラスタ × 2 ノードを使用しました。

| クラスタ | ノード | VIP 範囲 |
| --- | --- | --- |
| `default` | `arcalb-lb01`, `arcalb-lb02` | `10.80.0.0/24`, `10.82.0.0/24` |
| `internal` | `arcalb-lb03`, `arcalb-lb04` | `10.82.0.0/24` |

`ENABLE_MULTI_CLUSTER=1` で `lb03`/`lb04`（VMID 136/137、2 vCPU / 2 GiB、VPP `10.80.0.23`/`.24`、Linux health `10.80.0.33`/`.34`）、`10.82.0.0/24` 向け backend の GRE トンネル/ループバック、client の BGP ピア `192.168.1.47`/`.48` を作成・設定します。

`test/e2e/proxmox/multi-cluster-tests.sh` は以下をすべて PASS しました。

- 両クラスタが 2/2 Ready ノードで active;
- 各クラスタ 10 VIP の同時作成・更新・削除がすべて healthy で、非所属ノードの VPP エントリ/FRR 経路が 0 件;
- default（`10.80.0.102`）と internal（`10.82.0.102`）VIP の通信と BGP 経路;
- 不正配置が `UnknownCluster`、`NamespaceNotAllowed`、`AddressOutOfRange`、`AddressConflict` で拒否され、データプレーンに適用されない;
- `clusterRef` の直接変更が immutable として拒否される;
- 移行で移行元の VPP/FRR 状態を撤回してから移行先で広報;
- internal の両ノードで VPP/FRR/k3s-agent を停止すると internal 通信が失敗し BGP 経路が撤回される間、default の通信・経路・status・クラスタ Ready が正常を維持し、復旧後に internal の通信・経路・status が回復;
- 使用中の `LBCluster` 削除は finalizer でブロックされ VIP も healthy を維持し、VIP 削除後にクラスタ削除が完了。

## 制限事項

- ノードと VIP はそれぞれ 1 つの LB クラスタにのみ所属でき、ノードを複数クラスタで共有できません。
- Kubernetes Direct モードでは LB ノードは同一 Kubernetes クラスタ内に限られます。中央 Controller から複数の独立した Kubernetes クラスタを横断管理する場合は [複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。
- LB クラスタ間で VIP を自動フェイルオーバーしません。配置は明示的で `clusterRef` は不変です。
- 任意の admission webhook を有効にすると API レベルで拒否できます。無効時は Operator が不正 VIP を `Ready=False` にし Agent が分離を強制しますが、不正なオブジェクト自体は削除するまで API server に残ります。
