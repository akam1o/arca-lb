# 互換性、バージョンスキュー、アップグレード方針（v0.23.0）

[English](./compatibility.md) | [日本語](./compatibility.ja.md)

このドキュメントは、対応する Operator・Controller・Agent・Octavia ドライバー
のバージョン、アップグレード順、許容するバージョンスキュー期間、CRD
`v1alpha1` の互換性、マニフェスト・既定値・Status・Helm values の廃止予告
方針を定義します。

## 対応バージョンとスキュー

| コンポーネント | Controller v0.23.0 での対応 | 備考 |
| --- | --- | --- |
| Controller | v0.23.x、v0.22.x | この範囲ではストレージスキーマと gRPC API は後方互換 |
| Operator | v0.23.x、v0.22.x | 旧 Operator は新しい任意フィールドを省略するが有効 |
| Agent（DaemonSet / systemd） | v0.23.x、v0.22.x | Agent プロトコルは互換。旧 Agent は新しい任意フィールドを無視 |
| Octavia ドライバー | v0.23.x、v0.22.x | Kubernetes CRD モードと Controller REST モードの両方を維持 |
| CRD API | `arca.io/v1alpha1` | served/storage バージョン。変換 webhook 不要 |

**スキュー期間：** `N` / `N-1` の混在構成は、段階的更新または切り戻しのため
最長 **7 日間**（または次の Controller マイナー更新まで、いずれか早い方）対応
します。`N` Controller に対する `N-2` コンポーネントの混在は非対応です。
Controller は有効な v0.22 リクエストを拒否せず、v0.23 の新規フィールドは
任意の追加フィールドです。

### アップグレード順

1. **ストレージをバックアップ**します（etcd スナップショット、MySQL ダンプ、
   PostgreSQL ダンプ）。[バックアップ、リストア、照合](./backup-restore.ja.md)
   を参照してください。
2. **Controller レプリカを 1 台ずつ更新**します。ストレージマイグレーションは
   冪等で、Active-Active レプリカは同じストレージを共有します。
3. **Operator を更新**します（Kubernetes CRD インポートを使う場合）。既存の
   `LBCluster`/`VirtualIP` CRD と Status は有効なままです。
4. **Agent をローリング更新**します。systemd ノードは 1 台ずつ、Kubernetes
   DaemonSet は Helm で更新します。スキュー期間中は両展開方式を混在できます。
5. **Octavia ドライバーパッケージを更新**し、Octavia API サービスを再起動します。

### 切り戻し順

可能な限り逆順（Octavia ドライバー、Agent、Operator、Controller）で切り戻します。
対応する `N` / `N-1` スキュー期間内では、前バージョンも同じストレージと CRD
スキーマを読み取れます。Agent 証明書の更新やリストア照合のリビジョンフェンスを
行った後に旧 Controller へ切り戻す場合は、Agent の登録とレポートを確認して
ください（旧 Controller は証明書フィンガープリントとリストアフェンスを強制
しません）。

## CRD `v1alpha1` 互換性方針

v0.23.0 でも CRD は `arca.io/v1alpha1`（served/storage）を維持し、
[CRD のバージョンと検証の評価](./crd-validation.ja.md) に従います。

- 既存マニフェスト、`spec` の既定値、Status フィールド、`kubectl` の表示列は
  有効なままです。新規フィールドは任意の追加フィールドとします。
- Status の追加は後方互換です。クライアントは未知の Status フィールドを無視
  する必要があります。既存の `Ready`、`Serving`、`RouteAdvertised`、
  `DataPlaneReady`、`LBCluster` Condition の意味は維持します。
- `LBCluster.spec.targetRef` と `VirtualIP.spec.clusterRef` は不変のままです。
- 将来 `v1beta1` を導入する場合は、両バージョンの提供、変換テスト、文書化された
  ストレージ移行を経てから `v1alpha1` を廃止予告します。

### 廃止予告期間

- CRD フィールド、Helm value、CLI フラグ、Status フィールドの削除・改名には
  最低 **2 マイナーリリース**（または 6 か月、いずれか長い方）の廃止予告と
  リリースノートの移行手順が必要です。
- 予告期間中は廃止予定フィールドも受け付け、動作を維持します。
- 廃止予告はこのドキュメント、API リファレンス、リリースノートに記載します。

## Helm values とマニフェストの互換性

- Helm chart バージョンはリリースに合わせます（`0.23.0` / `v0.23.0`）。
- v0.12.0〜v0.22.0 の既存 values は受け付け、新規 values は任意の追加で既定値
  を持ちます。`operator.enabled`、`agent.enabled`、`agent.source`、
  `agent.controller.*`、既存の image/resource/security values の動作は維持します。
- CRD は `deploy/helm/arca-lb/crds/` に同梱されます。Helm は既存 CRD を自動
  更新しないため、新しい任意スキーマフィールドを使う前に
  `kubectl apply -f deploy/helm/arca-lb/crds/`（またはリリースマニフェスト）で
  CRD を明示的に更新します。
- Octavia ドライバーは Kubernetes CRD モードと v0.22 以降の Controller REST
  モードの両方と互換です。既存の `octavia.conf` 設定は有効で、新しいオプション
  （`connection_mode`、`controller_*`）は任意で、既定は従来の Kubernetes モード
  です。

## 検証

- `make verify-generate` と `make test` で CRD/Go 検証と生成物の整合を維持します。
- `test/helm/chart-test.sh` で現行および旧 values の chart をレンダリングします。
- `test/e2e/proxmox/staged-upgrade-tests.sh` で Controller、Operator、DaemonSet
  Agent、systemd Agent の段階的更新と切り戻しをスキュー範囲内で検証します。
- `test/e2e/proxmox/helm-upgrade-tests.sh` で v0.12.0 から順次更新し、各段階で
  直前バージョンへ切り戻します。
