# arca-lb トラブルシューティング

[English](./troubleshooting.md) | [日本語](./troubleshooting.ja.md)

このドキュメントでは、Controller モード、Kubernetes Direct モード、VPP、FRR、およびバックエンドにおける一般的な問題と解決方法を説明します。

## Controller v2 と CLI 診断

Controller モード（systemd または Kubernetes）では、まず組み込みの診断コマンドで状態を確認してください。

```bash
# 起動・再起動前に Controller / Agent の YAML 設定を検証
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml

# Controller 到達性、ストレージ、証明書、Agent 同期状態を点検
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  doctor

# VIP の集約ステータスと Agent ごとの同期状態を確認
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  vip list --status
```

障害調査やバグ報告向けに診断バンドルを収集する場合は、リポジトリ内の `scripts/collect-diagnostics.sh`（Kubernetes / systemd / 混在構成に対応）を使用してください。詳細は [CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。

### Controller v2・Agent ストリームの問題

1. **Agent の登録失敗、または `Unauthenticated` / `PermissionDenied` でストリームが切断される**
   - Agent クライアント証明書が `grpc.clientCAFile` で署名されており、失効していないことを確認します。
   - 証明書の SAN/SPIFFE 識別子が登録済み `AgentRegistration` および `authorization.targetPolicies` と一致していることを確認します。
   - 詳細は [Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md) を参照してください。

2. **Controller がストレージエラーを返す、または VIP 更新が失敗する**
   - 専用 etcd、PostgreSQL、または MySQL への接続性と TLS 資格情報を確認します。
   - Controller ログ（systemd では `journalctl -u arcalb-controller -f`、Kubernetes では `kubectl logs`）を確認します。
   - バックアップからのリストア直後は [バックアップ、リストア、照合](./backup-restore.ja.md) の照合手順に従ってください。

3. **Agent が `NACK` を返す、またはステータスが stale になる**
   - `arcalbctl vip list --status` と Agent の `/status`（`curl http://127.0.0.1:9090/status`）で、失敗したリビジョンとエラー内容を確認します。
   - ステートレス Agent は新しいリビジョンの適用に失敗しても直前の正常設定をメモリ上に維持します。VPP/FRR や VIP 設定の原因を解消すれば、次の同期で収束します。

## Operator の問題 (v2)

### Operator が起動しない

**症状**: Operator Pod が CrashLoopBackOff になる。

**原因と解決方法**:

1. **CRD が未インストール**
   - CRD をインストール: `kubectl apply -f config/crd/bases/`
   - 確認: `kubectl get crd virtualips.arca.io`

2. **RBAC の設定ミス**
   - RBAC を適用: `kubectl apply -f config/rbac/`
   - ServiceAccount の権限を確認。

3. **イメージが見つからない**
   - Deployment のイメージ名とタグを確認。
   - 手動プル: `docker pull <image>`

### VirtualIP のステータスが更新されない

**症状**: VirtualIP にステータスが表示されない、または古いステータスのまま。

**原因と解決方法**:

1. **Operator が動作していない**
   - Pod の状態を確認: `kubectl get pods -l app.kubernetes.io/name=arca-lb-operator`
   - ログを確認: `kubectl logs -l app.kubernetes.io/name=arca-lb-operator`

2. **RBAC の問題**
   - Operator は `virtualips/status` の `update` 権限が必要。
   - `config/rbac/role.yaml` を確認。

3. **Finalizer が残っている**
   - メタデータを確認: `kubectl get vip <name> -o yaml`
   - 必要に応じて finalizer を削除: `kubectl edit vip <name>`

4. **Agent の status 観測値が期限切れ、または prune されない**
   - Agent 設定の `agent.statusTTL`（デフォルト `2m`、上限 `1h`）と Operator の `--agent-status-ttl`（デフォルト `0` は `2m` を使用）を確認してください。
   - Operator の `--agent-status-prune-interval`（デフォルト `0` は実効 TTL の半分、`<= 2s` の場合は TTL 自体）を確認してください。
   - Agent が `virtualips/status` を更新できること、およびノードの時計が極端にずれていないことを確認してください。

### Admission バリデーションが失敗する

**症状**: `kubectl apply` でアドミッションエラーが返される。

**原因と解決方法**:

1. **不正なフィールド値**
   - エラーメッセージで具体的なフィールドを確認。
   - 有効な値については [API リファレンス](./api.ja.md) を参照。

2. **任意の Webhook が未登録**
   - CRD スキーマバリデーションは CRD 適用時点で常に有効です。
   - `--enable-webhooks` を有効化している場合は、Webhook 設定と証明書が有効か確認。

## Agent の問題

### Agent が起動しない

**症状**: Agent Pod が CrashLoopBackOff になる、または起動に失敗する。

**原因と解決方法**:

1. **設定ファイルが見つからない、または不正**
   - ConfigMap のマウント先を確認: `/etc/arca-lb/agent.yaml`
   - 設定のパースは strict で、未知のフィールド、重複した YAML キー、複数の YAML ドキュメントは起動失敗になります。
   - `dataplane.type` と `routing.type` は必須です（暗黙の `noop` デフォルトはありません）。`vpp`/`frr` を指定するか、明示的に `noop` を設定してください。
   - エラーメッセージで不正な `dataplane.vpp.*` 値（例: `encap_type`、`service_type`、`dscp`、`new_flows_table_length`、`connect_timeout`、`reconnect_interval`、`state_verification_interval`、`rolling_recreate_drain`）や不正な環境変数上書き（`ARCA_AGENT_STATUS_TTL`、`ARCA_OTLP_INSECURE`、`ARCA_ROLLOUT_ENABLED`）を確認してください。

2. **Kubernetes API 接続エラー**
   - Agent の ServiceAccount の RBAC を確認。
   - kubeconfig / in-cluster 認証を確認。

3. **VPP 接続エラー**
   - VPP が動作中か確認: `systemctl status vpp`
   - VPP ソケットパスを確認: `/run/vpp/api.sock`
   - DaemonSet spec でのソケットマウントを確認。
   - `dataplane.vpp.connect_timeout` と `reconnect_interval` を確認。Agent は `connect_timeout` まで初回 VPP 接続をリトライします。

4. **権限の問題**
   - Agent は `/run/vpp/api.sock` と（FRR 有効時は）`/run/frr` への読み書き権限が必要です。
   - 強化された Agent は非特権（`privileged: false`、全 capability drop）で動作するため、`privileged: true` にするのではなく、ソケットの所有者・グループ権限と hostPath マウントを確認してください。

### VIP が VPP に適用されない

**症状**: Kubernetes で VirtualIP が作成されているが VPP に反映されない。

**原因と解決方法**:

1. **Watcher がイベントを受信していない**
   - Agent ログで watch エラーを確認。
   - `kubernetes.namespace` の設定を確認。
   - `kubernetes.resyncInterval` の設定を確認。

2. **Reconciler のエラー**
   - Agent ログでリコンシリエーションエラーを確認。
   - DataPlane / Router のエラーを確認。

3. **VPP LB プラグインの問題**
   - VPP LB プラグインが有効か確認。
   - VPP の設定を確認: `vppctl show lb vip`

### ヘルスチェックが失敗する

**症状**: バックエンドのヘルスチェックが失敗と報告される。

**原因と解決方法**:

1. **ネットワーク接続性**
   - Agent からバックエンドへの接続を確認。
   - ファイアウォールルールを確認。

2. **ヘルスチェック設定**
   - VirtualIP CR のヘルスチェック設定を確認（port、path、expectedCodes）。
   - VirtualIP のステータスを確認: `kubectl get vip <name> -o yaml`

3. **タイムアウト設定**
   - タイムアウトが短すぎないか確認。
   - VirtualIP spec の `healthCheck.timeoutSeconds` を調整。

### FRR BGP 経路広報が機能しない

**症状**: VIP 経路が BGP で広報されない。

**原因と解決方法**:

1. **FRR が動作していない**
   - FRR が動作中か確認: `systemctl status frr`
   - Agent 設定で `routing.type: frr` になっているか確認。

2. **vtysh が見つからない**
   - Agent 設定の `routing.vtyshPath` を確認。
   - デフォルト: `/usr/bin/vtysh`
   - `routing.enabled: true` と `routing.type: frr` になっているか確認してください。そうでなければ Agent は noop router を使用します。

3. **BGP ピア設定**
   - BGP ピアの設定が正しいか確認。
   - 確認: `vtysh -c "show bgp summary"`

## メトリクスの問題

### Prometheus メトリクスを取得できない

**症状**: `/metrics` エンドポイントにアクセスできない。

**原因と解決方法**:

1. **メトリクスが無効**
   - Agent 設定で `metrics.enabled: true` になっているか確認。

2. **ポートの問題**
   - メトリクスのポートを確認（Agent のデフォルト: `127.0.0.1:9090`）。
   - 同梱 manifest は metrics を loopback に限定し、認証なしの Prometheus
     auto-scrape annotation を有効化しません。metrics を公開する場合は、
     認証済み proxy または NetworkPolicy で制限した scrape 経路を使用してください。

3. **メトリクスサーバーが起動していない**
   - Agent ログでメトリクスサーバーのエラーを確認。

4. **VPP CLI 由来のメトリクスが欠けている**
   - `metrics.vppCliSocket`（既定 `/run/vpp/cli.sock`）が存在し VPP が動作していることを確認。
   - `arca_lb_vpp_stats_poll_failures_total` と Agent ログのポーリングエラーを確認。
   - CLI ソケットが利用できない場合、VIP 別トラフィックとインターフェースドロップのみスキップされ、通信処理と他のメトリクスは継続します。

メトリクス一覧・アラート・復旧手順は [可観測性と運用手順](./observability.ja.md) を参照してください。

## ログの確認

### Controller v2 ログ（systemd）

```bash
journalctl -u arcalb-controller -f
```

### Operator ログ

```bash
# Operator ログのストリーミング
kubectl logs -f -l app.kubernetes.io/name=arca-lb-operator
```

Operator のログ詳細度を上げる場合は、Deployment マニフェストまたは Helm values のコンテナ `args` に `--zap-log-level=debug` を指定してください。

### Agent ログ (v2)

```bash
# Agent ログ（Kubernetes）
kubectl logs -f -l app.kubernetes.io/name=arca-lb-agent

# Agent ログ（systemd）
journalctl -u arcalb-agent -f

# スタンドアロン Agent
sudo ./bin/arcalb-agent --config deploy/config/agent.example.yaml
```

### VPP ログ

```bash
# systemd の場合
journalctl -u vpp -f

# 直接ログファイル
tail -f /var/log/vpp/vpp.log

# VPP の状態確認
vppctl show lb vip verbose
vppctl show lb as
```

### FRR ログ

```bash
# systemd の場合
journalctl -u frr -f

# 直接ログファイル
tail -f /var/log/frr/frr.log
```

## kubectl でのデバッグ

```bash
# 全 VIP をステータス付きで表示
kubectl get vip -o wide

# 特定の VIP を詳しく確認
kubectl get vip web-vip -o yaml

# 変更の監視
kubectl get vip -w

# イベントの確認
kubectl describe vip web-vip

# Agent Pod の確認
kubectl get pods -l app.kubernetes.io/name=arca-lb-agent -o wide

# Operator Pod の確認
kubectl get pods -l app.kubernetes.io/name=arca-lb-operator
```

## VPP LB API 互換性（VPP 25.10）

`go.fd.io/govpp v0.13.0` の binapi は VPP 25.10 向けに生成されています。VPP は
`25.10-release` に固定し（例: `apt-mark hold vpp vpp-plugin-core
libvppinfra`）、新しい VPP への自動アップグレードを避けてください。

Agent が吸収している VPP LB API の既知の挙動:

- `lb_add_del_vip` は IPv4 プレフィックス長を ip46 形式（`96 + 32 = 128`）で
  期待し、enum フィールドをホストバイトオーダーで比較します。異なる VPP
  バージョンや古い Agent では `ip6-gre6 ::/32` の VIP が作られたり、`-97`
  （`INVALID_ADDRESS_FAMILY`）が返ったりします。
- `lb_vip_dump` は `encap` フィールドに `lb_vip_type` を返し、protocol を 0 に
  切り詰め、NAT の service フィールドをバイトスワップし、flow-table 長を
  切り詰めて返します。Agent は状態検証時にこれらを正規化します。正規化しない
  場合、30 秒ごとの検証で正常な VIP が削除・再作成されます。
- 削除した VIP は VPP が garbage collection を実行するまで `lb_vip_dump` に
  残ります（CLI コマンドは GC を起動しますが、バイナリ API は起動しません）。
  Agent は既存 VIP を adopt する前に追加を試みるため、削除後の再作成で古い
  VIP を復活させません。`show lb vips verbose` には `removed` のエントリが
  残ることがあるため、active なエントリと `used` の backend のみを確認して
  ください。

Agent は接続断を次の reconcile で検知して再接続し、VPP キャッシュを破棄して
全 VirtualIP を再同期します。復旧時間は `agent.reconcileInterval`（既定 30s）が
上限で、health state の遷移があればより早く reconcile されます。個々の VPP API
呼び出しは `dataplane.vpp.api_timeout`（既定 5s）でタイムアウトし、タイムアウト
自体は再接続を起こしませんが、次の reconcile で再試行されます。VPP 再起動後も
ノードの interface/`lb conf` 設定が残るよう永続化してください（Proxmox ラボでは
`arcalb-vpp-config.timer` を使用）。

## FRR が "mgmtd is not running" を返す

Agent イメージには FRR のクライアントツール（`vtysh`）が含まれており、
`mgmtd` を持つホスト FRR を前提としています。Ubuntu 標準の FRR 8.4 には
`mgmtd` がなく、`vtysh` は `mgmtd is not running` で失敗します。各 LB ノードに
`deb.frrouting.org` から FRR 10.x を導入し、`zebra`/`bgpd`（`/etc/frr/daemons`
に `mgmtd` があれば `mgmtd` も）を有効化し、Agent 起動前に
`/run/frr/mgmtd.vty` が存在することを確認してください。

## バックエンドの応答が VIP ではなく実サーバー IP になる

カプセル化方式とバックエンドのデータプレーンを確認してください:

- **GRE4**: 各バックエンドに LB ノードの VPP データプレーン IP ごとの GRE
  トンネルを作成し、VIP を `lo` に設定し、`ip_gre` をロードします。
- **L3DSR**: LB は宛先を実 IP に書き換えて DSCP を設定します。バックエンドは
  DSCP に基づいて宛先を VIP に戻す必要があります。行わないと TCP スタックが
  実 IP を送信元に応答し、クライアントに拒否されます。
- **NAT4**: `lb conf ip4-src-address <LB data IP>` を設定し、バックエンド側
  インターフェースで `lb set interface nat4 in <interface>` を有効化します。

ヘルスチェックはデフォルトで backend の `address` をプローブします。別の
アドレス経由でのみ到達できる場合は `backends[].monitorAddress` を使用して
ください。

## FAQ

### Q: VirtualIP が「Not Ready」のままになる

**A**: 以下を確認してください：

1. Agent が正しいネームスペースを監視しているか。
2. VPP 接続が健全か（Agent ログ）。
3. バックエンドが健全か（VIP ステータスを確認）。
4. Operator ログでリコンシリエーションエラーがないか。

### Q: VIP 作成後にトラフィックが流れない

**A**: 以下を確認してください：

1. VIP が VPP に設定されているか: `vppctl show lb vip`
2. バックエンドが追加されているか: `vppctl show lb as`
3. BGP 経路が広報されているか（FRR 使用時）: `vtysh -c "show ip route"`
4. バックエンドが健全で稼働中か。
5. バックエンドサーバーが正しく設定されているか（[バックエンド設定](./backend-setup.ja.md) 参照）。
