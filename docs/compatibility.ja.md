# 互換性、バージョンスキュー、サポート対応表（v0.26.0）

[English](./compatibility.md) | [日本語](./compatibility.ja.md)

このドキュメントは、対応バージョン、アップグレード順、許容するバージョンスキュー、
API/CRD/設定の互換性、検証結果付きの公式サポート対応表、マニフェスト・既定値・
Status・Helm values・設定の廃止予告方針を定義します。

## 対応バージョンとスキュー

| コンポーネント | Controller v0.26.0 での対応 | 備考 |
| --- | --- | --- |
| Controller | v0.26.x、v0.25.x | この範囲ではストレージスキーマと gRPC/REST API は後方互換 |
| Operator | v0.26.x、v0.25.x | 旧 Operator は新しい任意フィールドを省略するが有効 |
| Agent（DaemonSet / systemd） | v0.26.x、v0.25.x | Agent プロトコルは互換。旧 Agent は新しい任意フィールドを無視 |
| Octavia ドライバー | v0.26.x、v0.25.x | Kubernetes CRD モードと Controller REST モードの両方を維持 |
| CRD API | `arca.io/v1alpha1` | served/storage バージョン。変換 webhook 不要 |

**スキュー期間：** `N` / `N-1` の混在構成は、段階的更新または切り戻しのため
最長 **7 日間**（または次の Controller マイナー更新まで、いずれか早い方）対応
します。`N` Controller に対する `N-2` コンポーネントの混在は非対応です。
v0.26 の新規フィールドは任意の追加フィールドで、Controller は有効な v0.25
リクエストを拒否しません。

### アップグレード順

1. **ストレージをバックアップ**します（etcd スナップショット、MySQL ダンプ、
   PostgreSQL ダンプ）。[バックアップ、リストア、照合](./backup-restore.ja.md)
   を参照してください。
2. **Controller レプリカを 1 台ずつ更新**します。ストレージマイグレーションは
   冪等で、同じストレージを共有する Active-Active レプリカ間で advisory lock
   により直列化されます。
3. **Operator を更新**します（Kubernetes CRD インポートを使う場合）。既存の
   `LBCluster`/`VirtualIP` CRD と Status は有効なままです。
4. **Agent をローリング更新**します。systemd ノードは 1 台ずつ、Kubernetes
   DaemonSet は Helm で更新します。スキュー期間中は両展開方式を混在できます。
5. **Octavia ドライバーパッケージを更新**し、Octavia API サービスを再起動します。

### 切り戻し順

可能な限り逆順（Octavia ドライバー、Agent、Operator、Controller）で切り戻します。
対応する `N` / `N-1` スキュー期間内では、前バージョンも同じストレージと CRD
スキーマを読み取れます。設定パースは strict のため、切り戻し先より新しい設定
フィールドは削除してから旧バイナリを起動してください。Agent 証明書の更新や
リストア照合のリビジョンフェンスを行った後に旧 Controller へ切り戻す場合は、
Agent の登録とレポートを確認してください（旧 Controller は証明書フィンガープリントと
リストアフェンスを強制しません）。

## API・CRD・設定の互換性

- **gRPC (`controller/v1`)**：対応スキュー期間内は追加のみ。フィールド番号は
  再利用しません。Agent と管理クライアントは未知フィールドを無視できます。
- **REST (`/api/v1`)**：エンドポイントとレスポンスフィールドは追加のみ。既存の
  所有元（`rest:<identity>`）、冪等性、エラー意味論を維持します。
- **CRD (`arca.io/v1alpha1`)**：既存マニフェスト、`spec` 既定値、Status
  フィールド、`kubectl` 表示列は有効なままです。新規フィールドは任意の追加で、
  Status 追加は後方互換です。クライアントは未知の Status フィールドを無視する
  必要があります。`LBCluster.spec.targetRef` と `VirtualIP.spec.clusterRef` は
  不変のままです。将来 `v1beta1` を導入する場合は、両バージョンの提供、変換テスト、
  文書化されたストレージ移行を経てから `v1alpha1` を廃止予告します。
- **Controller 設定**：YAML は strict です。新規設定は任意で既定値を持ち、既存の
  `deploy/config/controller-v2.yaml` キーの動作を維持します。v0.26 は設定キーを
  変更せず `arcalbctl config validate`、`doctor`、`vip list --status` を追加しました。
  [CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。
- **Agent 設定**：strict YAML で、スキュー期間内は `controller.*`、
  `dataplane.*`、`routing.*`、`metrics.*` を維持します。
- **Helm values**：追加のみで既定値を持ち、v0.12.0〜v0.24.0 の既存 values を
  受け付けます（`test/helm/chart-test.sh` で検証）。
- **Octavia ドライバー**：Kubernetes CRD モードと v0.22 以降の Controller REST
  モードの両方を維持し、既存 `octavia.conf` 設定は有効です。

### 廃止予告期間

- CRD フィールド、Helm value、CLI フラグ、Status フィールド、REST フィールド、
  設定キーの削除・改名には最低 **2 マイナーリリース**（または 6 か月、いずれか
  長い方）の廃止予告とリリースノートの移行手順が必要です。
- 予告期間中は廃止予定フィールドも受け付け、動作を維持します。
- 廃止予告はこのドキュメント、API リファレンス、リリースノートに記載します。

## サポート対応表と検証結果

以下は v0.26.0 の公式サポート範囲です。検証結果が記載された組み合わせのみを
公式サポートとします。結果は Proxmox ラボと自動テストによるもので、詳細条件と
実測値は [E2E 検証環境](./e2e-lab.ja.md) と
[性能とスケーラビリティの検証](./performance.ja.md) を参照してください。

| 展開方式 | 設定ソース / ストレージ | 検証規模 | 検証記録 | サポート状態 |
| --- | --- | --- | --- | --- |
| systemd ベアメタル/VM | Controller v2、Active-Active Controller 2 台 + systemd Agent 2 台、etcd 3.5.17 | 固定 VIP 100 + 切替 VIP 1 | v0.24.0 600 秒回帰、v0.25.0 Controller 片系/全停止、DB 停止、WAN 分断、リストア + Agent 再起動、100 VIP、v0.26.0 config validate・doctor・計画停止/再起動/OS 再起動 | 対応 |
| systemd ベアメタル/VM | Controller v2、PostgreSQL 16 | 固定 VIP 100 + 切替 VIP 1 | v0.24.0 600 秒回帰、v0.25.0 復旧/リストア試験、v0.26.0 設定検証/doctor/計画停止（etcd） | 対応 |
| systemd ベアメタル/VM | Controller v2、MySQL 8.0.32 | 固定 VIP 100 + 切替 VIP 1 | v0.24.0 600 秒回帰、v0.25.0 復旧/リストア試験、v0.26.0 設定検証/doctor/計画停止（etcd） | 対応 |
| Kubernetes Operator + DaemonSet Agent（CRD ソース） | Kubernetes API / CRD。Controller ストレージなし | VIP 100 / 200 | v0.14.0 一括/soak、v0.23.0 段階更新と Helm 更新/切り戻し | CRD ソースとして対応 |
| Kubernetes Agent のみの Helm（Controller ソース） | Controller v2 + etcd 3.5.17 | マルチクラスタ機能シナリオ | v0.21.0 複数 Kubernetes 試験、v0.23.0 DaemonSet/systemd 混在更新 | 文書化されたマルチクラスタ用途で対応。この経路の 100 VIP 規模は個別未計測 |
| Kubernetes Agent のみの Helm（Controller ソース） | Controller v2 + PostgreSQL/MySQL | — | v0.24/v0.25 でこの展開経路の試験なし | 検証まで公式サポート外 |
| Helm DaemonSet + systemd Agent 混在 | Controller v2 + etcd 3.5.17 | 既存 CRD/VIP 構成 | v0.23.0 段階更新/切り戻し | 更新/切り戻しとして対応 |
| Controller REST 直接 / Octavia Controller モード | Controller v2 + etcd（ラボ） | 機能 CRUD/通信シナリオ | v0.22.0 Octavia 受け入れ試験 | REST CRUD と Controller モードで対応。この経路の 100 VIP 規模・他ストレージは個別未計測 |

v0.25.0 の復旧結果：100 VIP の代表構成で Controller 片系/全停止、DB 停止、WAN
分断、リストア/再起動の全シナリオが etcd、PostgreSQL、MySQL で PASS し、既存接続・
新規接続の失敗 0 件、古い VIP の残存・誤配送 0 件でした。復旧時間とアラートによる
影響ノード特定の記録は
[性能とスケーラビリティの検証](./performance.ja.md#v0250-負荷中の復旧監視リストア再起動)
を参照してください。v0.26.0 は systemd etcd 構成での CLI/設定検証・計画停止
（Controller/Agent 正常停止・再起動、証明書更新、etcd 計画保守、OS 再起動）と
Kubernetes ノード drain・Agent Pod 正常再起動の記録を
[CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) に追加しました。

### 公式サポートから除外する未検証の組み合わせ

v0.26.0 では以下を公式サポートとして主張しません。

- 実 OpenStack 環境での Octavia Tempest 実行（P1 保留）。
- IPv6 / デュアルスタックの疎通・経路撤回の検証（P1 保留）。
- ラボの 2 vCPU / 4 GiB Agent 構成での VIP 500 / 1,000（v0.14 で不合格。
  最終規模検証は v1.5 以降に実施）。
- Kubernetes Agent のみの Helm 展開での PostgreSQL / MySQL ストレージ。
- 検証済み MySQL 8.0.32、PostgreSQL 16、etcd 3.5.x 以外のバージョン。
- Controller REST / Octavia 直接モードでの 100 VIP 規模および SQL ストレージ。
- v0.26 Controller との `N-2` バージョンスキュー混在。

## 検証

- `make verify-generate` と `make test` で CRD/Go 検証と生成物の整合を維持し、
  Active-Active Controller の SQL マイグレーション同時起動テストを実施します。
- `test/helm/chart-test.sh` で現行および旧 values の chart をレンダリングします。
- `test/e2e/proxmox/staged-upgrade-tests.sh` で Controller、Operator、DaemonSet
  Agent、systemd Agent の段階的更新と切り戻しをスキュー範囲内で検証します。
- `test/e2e/proxmox/helm-upgrade-tests.sh` で v0.12.0 から順次更新し、各段階で
  直前バージョンへ切り戻します。
- `test/e2e/proxmox/endurance-tests.sh` で etcd/PostgreSQL/MySQL の 10 分
  Controller 回帰試験を実施します。
- `test/e2e/proxmox/v025-recovery-tests.sh` で障害、DB 停止、WAN 分断、監視/
  アラート、リストア/再起動復旧を既存接続・新規接続プローブ付きで検証します。
- `test/e2e/proxmox/v026-planned-shutdown-tests.sh` と
  `test/e2e/proxmox/v026-kubernetes-drain-tests.sh` で config validate、doctor、
  診断バンドル、正常停止、ノード drain、証明書更新、DB 計画保守、OS 再起動を
  検証します。
