# Agent 登録、証明書更新、失効、ノード廃止（v0.23.0）

[English](./agent-certificates.md) | [日本語](./agent-certificates.ja.md)

Controller ストリーム Agent は、Controller の `grpc.clientCAFile` で署名された
クライアント証明書で認証します。証明書識別子（URI SAN 優先、次に DNS SAN、
最後に CN）は 1 つの不変 Agent UUID と 1 つの target/cluster/node 配置に
結び付けられます。

## 登録（Enrollment）

1. Controller はクライアント証明書チェーンを検証し、識別子とリーフ証明書の
   SHA-256 フィンガープリントを取得します。
2. `AgentService.Enroll` は target、LBCluster、node 所属を検証します。
3. 初回登録で Agent UUID を作成し、登録に証明書フィンガープリントを記録します。
   同じ識別子・証明書での再接続はその UUID を再利用します。
4. 1 つの識別子は 1 つの配置にのみ対応します。別 UUID、別クラスタ/ノード、
   失効済み識別子の提示は `PermissionDenied` で拒否します。
5. Agent 証明書は `ManagementService` を呼べず、他 Agent のストリームを
   開けず、ストリームは自クラスタに限定されます。

これは Kubernetes DaemonSet Agent と BareMetal/VM の systemd Agent に共通
適用され、証明書識別子と登録の検査は全展開方式で共有されます。

## 証明書更新（ローテーション）

同じ識別子（例: `spiffe://<target>/<node>` URI SAN）のまま新しい秘密鍵で
ノード証明書を更新します。

1. Controller クライアント CA から同じ識別子の新しい証明書/鍵を発行します。
   旧証明書はロールバック用に、新証明書が受理されるまで保管します。
2. ノード上の証明書/鍵ファイルを置き換えます。
   - systemd: `/etc/arca-lb/agent/<node>.crt` と `.key`（または
     `controller.certFile`/`controller.keyFile` のパス）。
   - Kubernetes: Agent DaemonSet が使うノード固有証明書ディレクトリまたは
     ノードごとの Secret を更新します。
3. Agent を再起動します（systemd `systemctl restart arcalb-agent`、
   Kubernetes は Pod を再起動/ロールアウト）。
4. Agent は同じ識別子で `Enroll` を呼びます。Controller は既存の UUID と配置を
   維持し、`certFingerprint` を更新し、以前のフィンガープリントを
   `revokedFingerprints` に追加します。
5. 旧証明書は登録とストリームの両方で拒否されます。旧証明書を使う既存
   ストリームも次のメッセージ/イベントで終了します。`arcalbctl agent list`
   （フィンガープリント更新）と Agent ステータス/レポート（現在リビジョンで
   `APPLIED`）を確認します。

新しい証明書が別識別子の場合は、Agent 登録を更新するか、配置が許せば新規
登録として登録させ、旧登録を廃止します。

## 失効とノード廃止

ノードの侵害、廃止、資格情報の恒久無効化が必要な場合は Agent 登録を失効
させます。

```bash
arcalbctl --endpoint controller.example.test:9443 \
  --cert /etc/arca-lb/operator/client.crt \
  --key /etc/arca-lb/operator/client.key \
  --ca /etc/arca-lb/operator/ca.crt \
  agent revoke --uuid <agent-uuid> --reason "node retired"
```

- 失効は墓標として保持されます。登録は `revoked=true`、`revokedAt`、
  `revocationReason`、フィンガープリントとともに一覧に残り、同じ識別子は
  再登録できません。
- 失効済み登録での再接続・既存ストリームは `PermissionDenied` で失敗します。
  Agent はノードをドレイン/停止するまで最後の VPP/FRR 状態で転送を続けます。
  コントロールプレーンの資格情報失効だけではノードのデータプレーン設定は
  消えません。
- 廃止を完了するには、LBCluster からノードを外し（そのノードを除いた
  `arcalbctl cluster upsert`）、残りの Agent が更新後の配置/設定を適用するのを
  待ち、トラフィックをドレイン/撤回してから Agent を停止しローカルの
  VPP/FRR 状態をクリーンアップします。不要な VIP は削除します。
- `arcalbctl agent list` で有効・更新済み・失効済みの登録を監査できます。
  証明書フィンガープリントと失効リストは管理 API に公開されます。

## target 単位の認可

Controller 設定で管理/REST 識別子を特定の展開先 target に制限できます。

```yaml
authorization:
  targetPolicies:
    - identity: operator
      targets: ["*"]
    - identity: tenant-a
      targets: ["tokyo-k8s"]
```

`authorization.targetPolicies` が空の場合は従来の動作（すべての管理/REST
識別子がすべての target を管理可能）を維持します。設定されている場合、
一致するポリシーのない識別子は target 単位の操作を拒否されます。ポリシーは
target、LBCluster、VirtualIP、snapshot、Agent 登録、失効、REST 操作に適用され、
一覧レスポンスは許可された target にフィルタされます。target 認可に加えて
LBCluster の namespace/VIP 範囲検査も適用されます。テナント境界の詳細は
[マルチテナント分離ポリシー](./tenant-isolation.ja.md) を参照してください。
