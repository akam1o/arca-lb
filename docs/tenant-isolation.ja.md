# マルチテナント分離ポリシー (v0.12.0)

[English](./tenant-isolation.md) | [日本語](./tenant-isolation.ja.md)

arca-lb はクラスタスコープの L4 データプレーンコントローラーです。このドキュメントは
マルチテナントクラスタにおける分離モデル、サポート境界、必要な運用ポリシーを定義します。

## 分離モデル

| レイヤー | 分離機構 | 境界 |
| --- | --- | --- |
| VirtualIP リソース | namespace スコープ CRD | テナントは RBAC で自 namespace のみ CRUD 可能 |
| コントロールプレーン RBAC | Operator/Agent は cluster-scoped、テナントは namespace Role | 他 namespace や status subresource へのアクセス不可 |
| データプレーン | LB ノードごとに共有 VPP/FRR | テナント別 VPP はなく、全 VIP がノードのデータプレーン/BGP を共有 |
| ルーティング | 共有 FRR static route + BGP | VIP アドレス経路はグローバル。重複アドレスは競合 |
| 可観測性 | VIP メトリクス/status に namespace/name を含む | metrics endpoint はノードローカル loopback。scrape 経路を制限 |
| Octavia | `driver_arca.namespace` + `project_id` annotation | 同一 namespace を共有する場合は Octavia API 層で project 所有権を強制 |

### テナント向け namespace RBAC

テナントには自 namespace の Role/RoleBinding のみ付与します。

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: virtualip-editor
  namespace: tenant-a
rules:
  - apiGroups: ["arca.io"]
    resources: ["virtualips"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["arca.io"]
    resources: ["virtualips/status"]
    verbs: ["get"]
```

テナントにクラスタ全体の VirtualIP 権限や `config/rbac/role.yaml` の
Agent/Operator ロールを付与しないでください。

## 必須のテナントポリシー

1. **テナントごとに VIP アドレス/ポートプールを分離。** CRD schema は単一
   オブジェクトのみ検証し、namespace 間の重複を検証しません。VPP/FRR は VIP
   アドレス/ポートで状態を管理するため、異なる namespace で同じ
   `(address, port, protocol)` を作成してはいけません。テナントごとに重複しない
   アドレスプールを外部 IPAM や admission ポリシーで割り当ててください。
2. **backend の namespace 所有権。** backend は単なる IP アドレスです。テナントは
   割り当てられた backend のみ参照し、ネットワーク firewall/VRF/セグメンテーションで
   クロステナントの backend spoofing を防ぎます。
3. **信頼できないテナントと namespace を共有しない。** Operator/Agent は既定で全
   namespace を watch します（`kubernetes.namespace: ""`）。厳密な分離が必要な場合は
   テナント/クラスタごとに専用の arca-lb を運用するか、別クラスタに分離してください。
   単一 Agent ではテナント別の VPP 分離を強制できません。
4. **noisy neighbor 対策。** CRD 数に対する namespace ResourceQuota/LimitRange
   （ポリシーコントローラー利用時）を設定し、v0.11 の性能指針に基づき Agent の
   memory/CPU を sizing してください。
5. **Octavia project チェック。** Octavia driver は `project_id` を annotation に
   保存しますが、所有権の強制は Octavia API RBAC が担当します。信頼できない
   Octavia と単一の `driver_arca.namespace` を共有しないでください。

## 既知の制約

- v0.12.0 には組み込み IPAM や namespace を跨ぐ VIP 重複の admission チェックは
  ありません。アドレスプールの分離は運用側で強制します。
- Agent はノードレベルの DaemonSet（v0.12.0 では Linux capability なし）で、
  watch 対象の全 namespace を観測できます。
- FRR BGP と VPP LB 状態はノード単位で共有され、問題のあるテナント VIP が
  flow table/VPP メモリや BGP 経路に影響する可能性があります。
- NetworkPolicy は hostNetwork の Agent には適用されないため、ノード firewall を
  使用してください。

## 検証チェックリスト

- テナント ServiceAccount は自 namespace の VirtualIP のみ CRUD 可能で、
  クロス namespace アクセスの `kubectl auth can-i` は `no`。
- namespace 間に重複した `(address, port, protocol)` が存在しない。
- Operator/Agent RBAC が `config/rbac/role.yaml` と一致し、ワイルドカードがない。
- Agent Pod の securityContext が非 privileged かつ全 capability drop。
