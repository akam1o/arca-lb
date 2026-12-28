# Octavia Provider Driver 互換性と運用

[English](./octavia-compatibility.md) | [日本語](./octavia-compatibility.ja.md)

このドキュメントは `arca` provider driver の Octavia API 互換性一覧、冪等性、
status 不一致からの復旧、Tempest 統合テスト手順、導入・アップグレード・ロールバック手順を
記載します。セットアップは [OpenStack Octavia 連携](./octavia.ja.md)、route ERROR 復旧は
[Octavia 運用ガイド](./octavia-operations.ja.md) を参照してください。

## 互換性一覧

| Octavia リソース / フィールド | 対応 | arca マッピング | 備考 |
| --- | --- | --- | --- |
| LoadBalancer (`vip_address`, `vip_subnet_id`, `flavor`) | 対応 | LB コンテキストを保持し Listener 作成時に VirtualIP 作成 | `vip_address` 必須。不正 IP は拒否 |
| LoadBalancer `admin_state_up` | 対応 | annotation 経由で VirtualIP backend をクリア/復元 | 再有効化時に pool member を復元 |
| LoadBalancer delete | 対応 | 関連 VirtualIP を削除 | listener がある場合 `cascade=False` は拒否 |
| Listener (`protocol`, `protocol_port`) | 対応 | 1 Listener = 1 VirtualIP | TCP/UDP/HTTP/HTTPS をマップ。protocol/port 検証 |
| Listener `default_pool_id` | 対応 | pool annotation + backend 復元 | |
| Listener update（core fields） | 制限付き | pool 状態を持つ既存 listener VIP の core fields 変更を拒否 | 安全でない変更を拒否 |
| Pool (`lb_algorithm`, `protocol`) | 部分対応 | backend リスト。algorithm はメタデータ扱い | L4 は VPP flow hashing。API 互換のため受理 |
| Pool `admin_state_up` | 対応 | pool backend の drain/復元 | |
| Member (`address`, `protocol_port`, `weight`, `monitor_address`, `monitor_port`, `admin_state_up`) | 対応 | `backends[]`、weight メタデータ、monitor address/port | `protocol_port` は listener port と一致必須。`weight=0` は draining。backup member は拒否 |
| HealthMonitor (HTTP/HTTPS/TCP/PING/TLS-HELLO) | 対応 | `spec.healthCheck` | UDP-CONNECT 拒否。member probe port 混在拒否。expected_codes の範囲解析 |
| L7Policy / L7Rule | 非対応 | — | L4 のみのため拒否/非サポート |
| AvailabilityZone / Flavor metadata | 部分対応 | `encap_type`、`dscp`、`cluster_ref` メタデータ | 未知メタデータ/AZ メタデータは拒否 |
| IPv6 VIP/backend | GRE6/NAT6 で対応 | VirtualIP アドレスファミリ検証 | L3DSR/NAT4 は IPv4 必須 |
| `provisioning_status` | 対応 | `ACTIVE`/`ERROR`/`DELETED` 更新 | VirtualIP の ready 状態と操作結果を反映 |
| `operating_status` | 対応 | `ONLINE`/`DEGRADED`/`OFFLINE`/`ERROR`/`DRAINING` | Ready/Serving/RouteAdvertised/DataPlaneReady/health から算出 |

### Driver オプション

| オプション | 既定値 | 意味 |
| --- | --- | --- |
| `driver_arca.connection_mode` | `kubernetes` | `kubernetes` CRD モードまたは `controller` 直接 REST モード（v0.22.0 以降） |
| `driver_arca.kubernetes_config` | `""`（in-cluster） | kubeconfig パス（Kubernetes モード） |
| `driver_arca.controller_endpoint` | `""` | Controller REST エンドポイント（Controller モード） |
| `driver_arca.controller_ca_file` / `controller_cert_file` / `controller_key_file` | `""` | Controller 相互 TLS ファイル（Controller モード） |
| `driver_arca.controller_timeout` | `10` | Controller REST API のリクエストタイムアウト（秒） |
| `driver_arca.namespace` | `arca-lb-system` | VirtualIP を作成する namespace |
| `driver_arca.default_cluster_ref` | `default` | flavor で `cluster_ref` 未指定時の既定 `LBCluster` |
| `driver_arca.default_encap_type` | `L3DSR` | flavor 未指定時の encapType |
| `driver_arca.default_dscp` | `10` | L3DSR の既定 DSCP |
| `driver_arca.status_sync_interval` | `10` | 定期 status 再同期間隔（秒） |

## 冪等性

Octavia/Octavia taskflow のタイムアウト・競合リトライで安全に再実行できます。

- VirtualIP 名は決定論的: `octavia-<sha256(lb_id:listener_id)[:40]>`。
- `listener_create` が 409 を受けた場合、既存 VirtualIP を読み、LB/listener 所有
  annotation を確認して重複作成せず spec/annotation を patch します。
- `update_virtualip` は楽観的競合を最大 `K8S_UPDATE_MAX_ATTEMPTS`（5）回再読込して
  リトライします。
- Member/pool/health-monitor 更新は annotation map と決定論的 backend リストで冪等に
  収束します。
- 削除は 404 を許容し DELETED status を通知します。

`octavia-driver/tests`（`test_idempotency_recovery.py` を含む）と CI の
`Octavia Driver Test` で検証しています。

## Provisioning/Operating Status の整合性と不一致復旧

| VirtualIP 状態 | Octavia status |
| --- | --- |
| Ready=True, RouteAdvertised=True, 全 backend 正常 | `ACTIVE` / `ONLINE` |
| Ready=True, 一部 backend 正常 | `ACTIVE` / `DEGRADED` |
| Ready=True, 正常 backend ありだが route 未広報 | `ACTIVE` / `ERROR` |
| backend なし / admin down | 状況に応じ `ACTIVE` または `ERROR` / `OFFLINE` |
| Ready=False（NoBackends 以外） | `ERROR` / `ERROR` |
| Agent status 期限切れ / 古い generation | 更新スキップまたは `DEGRADED` |

不一致シナリオと復旧:

1. **Kubernetes watch の欠落/再起動**: `VirtualIPStatusWatcher` は起動時 list と
   `status_sync_interval` ごとの再同期で現在 status を Octavia に push します。
   generation が古い condition は Agent/Operator の追いつきまで無視されます。
2. **route 障害後に Octavia status が固まる**: FRR/vtysh/BGP を修正し、Agent の
   safety reconcile を待つか VirtualIP に annotation を付けて即時 reconcile を
   トリガーします。次の status event で `ONLINE`/`DEGRADED` が push されます。
3. **Octavia DB 損失後の孤立 VirtualIP**: VirtualIP には
   `arca.io/octavia-loadbalancer-id` と listener/pool annotation があるため、
   `kubectl get virtualips -l app.kubernetes.io/managed-by=octavia-arca-driver` で
   一覧化し、明示的に reconcile/削除します。Octavia create の再実行は決定論的名前を
   採用するため冪等です。
4. **Kubernetes に VirtualIP があるが Octavia にない**: 同じ ID で Octavia リソースを
   再作成するか、アクティブな Octavia オブジェクトがないことを確認後に孤立 VirtualIP
   を削除します。競合時は既存オブジェクトを安全に patch します。
5. **status 更新 callback の失敗**: watcher は backoff 付きで callback をリトライし、
   失敗カウンタ/health を公開します。定期同期が次の間隔で再試行します。

## Tempest 統合テスト

`octavia-driver/tempest/` に Tempest プラグインテストの骨子を用意しています。
`octavia-tempest-plugin` と `arca` provider が登録された OpenStack CI 環境を対象とし、
loadbalancer/listener/pool/member/healthmonitor のライフサイクル、冪等リトライ、
status mapping（`ONLINE`/`DEGRADED`/`ERROR`/`OFFLINE`）を確認します。

```bash
cd octavia-driver
pip install .
# octavia-tempest-plugin 導入済みの Tempest 環境で:
tempest run --regex 'octavia_arca' --config-file /etc/tempest/tempest.conf
```

このテストは OpenStack 環境が必要で、Kubernetes のみの Proxmox ラボでは実行しません。
driver 単体テストは CI で実行されます。前提・テスト選択・cleanup は
`octavia-driver/tempest/README.md` を参照してください。

## 導入・アップグレード・ロールバック

### 新規導入

1. Octavia API ホストに driver パッケージを導入: `pip install .`（またはリポジトリの
   サブディレクトリから）。
2. `/etc/octavia/octavia.conf` に `arca` provider と `[driver_arca]` オプションを追加。
3. `deploy/kubernetes/octavia-rbac.yaml` で Kubernetes RBAC を作成し、Octavia API 用
   ServiceAccount の kubeconfig を配置。
4. Octavia API を再起動し `openstack loadbalancer provider list` を確認。

### アップグレード

1. CRD `arca.io/v1alpha1` の互換性を保ったまま、先に arca-lb Kubernetes コンポーネント
   を Helm または manifest でアップグレード。
2. 全 Octavia API ホストの Python パッケージを同一バージョンに更新。
3. Octavia API をローリング再起動し、provider 一覧と既存 LB の status 同期を確認。
   VirtualIP 名・annotation は安定しているため再作成されません。
4. サンプル LB の作成/更新/削除と status mapping を確認。

### ロールバック

1. Octavia ホストに前バージョンの Python パッケージ/wheel を保持。
2. Octavia API を停止し前バージョンを再インストールして再起動、provider 登録と既存
   VirtualIP status 同期を確認。
3. 新 driver が旧 driver の知らない annotation/field を書き込んだ場合でも VirtualIP は
   有効な Kubernetes オブジェクトなので削除せず、旧 driver または手動で reconcile します。
   CRD 互換性を確認してから arca-lb Kubernetes コンポーネントをロールバックします。

v0.23.0 の P1 OpenStack Tempest 実行と IPv6/デュアルスタックのラボ実行は
未実施（保留）で、専用ラボの結果を記録するまで対応表では正式サポート外と
明記します。
