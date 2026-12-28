# arca-lb 設定ガイド

[English](./configuration.md) | [日本語](./configuration.ja.md)

このドキュメントでは、arca-lb の Controller v2、Agent、Operator、および CRD の設定方法を説明します。

Controller や Agent を起動・再起動する前に、次のコマンドで設定ファイルを検証できます。

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

## Controller v2 設定（`arcalb-controller-v2`）

`arcalb-controller-v2` は `--config` で YAML 設定ファイルを読み込みます（全体例は `deploy/config/controller-v2.yaml` を参照）。

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `grpc.listenAddress` | Agent および `ManagementService` 用の mTLS gRPC リスンアドレス | `:9443` |
| `grpc.certFile` / `grpc.keyFile` | サーバー TLS 証明書・秘密鍵 | なし（必須） |
| `grpc.clientCAFile` | Agent および管理クライアント証明書を検証する CA バンドル | なし（必須） |
| `grpc.managementIdentities` | `ManagementService` の呼び出しを許可するクライアント証明書識別子 | `[]` |
| `rest.listenAddress` | mTLS 認証付き HTTPS REST API のリスンアドレス（空で無効） | `""` |
| `rest.allowedIdentities` | REST API の呼び出しを許可するクライアント識別子（空は CA 署名済み全クライアント許可） | `[]` |
| `metrics.listenAddress` / `metrics.path` | 任意の Prometheus メトリクスエンドポイント（空で無効） | `""` / `/metrics` |
| `authorization.targetPolicies` | 識別子ごとに操作可能な `DeploymentTarget` を制限する任意の認可ポリシー（`*` は全対象） | `[]` |
| `storage.type` | 共有ストレージバックエンド：`etcd`（専用 arca-lb etcd）、`postgres`、または `mysql` | `etcd` |
| `storage.etcd.*` | 専用 etcd のエンドポイント、`keyPrefix`、TLS クライアント証明書・鍵・CA、タイムアウト | — |
| `storage.postgres.*` | PostgreSQL の host、port、user、`passwordFile`、database、`sslMode`、`watchPollInterval` | — |
| `storage.mysql.*` | MySQL の host、port、user、`passwordFile`、database、`tlsMode`、`watchPollInterval` | — |
| `statusFreshness` | ステータス報告で Agent ハートビートを stale と見なすまでの経過時間 | `30s` |
| `log.level` / `log.format` | ログレベル（`debug`、`info`、`warn`、`error`）と形式（`json`、`text`） | `info` / `json` |

ストレージ・mTLS・認可の詳細は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md)、[認証付き Controller REST API](./controller-rest.ja.md)、[Agent 証明書管理](./agent-certificates.ja.md) を参照してください。

## Agent 設定 (v2)

Agent は YAML 設定ファイルから設定を読み込みます。パスは `--config` フラグまたは `ARCA_AGENT_CONFIG` 環境変数で指定します（デフォルト: `/etc/arca-lb/agent.yaml`）。設定のパースは strict で、未知のフィールド、重複した YAML キー、複数の YAML ドキュメントは拒否されます。

`dataplane.type` と `routing.type` は**必須**で、暗黙のデフォルトはありません。本番では `vpp` と `frr` を、開発では明示的に `noop` を指定してください。`dataplane.vpp` の設定は `dataplane.type` が `vpp` のときに適用され、ブロックを省略した場合は以下の VPP デフォルト値が使われます。

以下の例では、本番向けの VPP データプレーンと FRR routing を明示的に有効化しています。

```yaml
agent:
  id: "agent-01"
  storePath: "/var/lib/arca-lb/agent.db"
  reconcileInterval: "30s"
  statusTTL: "2m"

kubernetes:
  kubeconfig: ""           # 空 = クラスター内設定を使用
  namespace: ""            # 空 = すべての namespace を監視
  resyncInterval: "30s"
  qps: 50                  # status/watch/rollout 用 API クライアントの QPS
  burst: 100               # API クライアントの burst

dataplane:
  type: "vpp"              # 必須: "vpp" または "noop"
  vpp:
    socket_path: "/run/vpp/api.sock"
    connect_timeout: "10s"
    api_timeout: "5s"
    reconnect_interval: "5s"
    encap_type: "L3DSR"
    dscp: 10
    service_type: "CLUSTERIP"
    new_flows_table_length: 65536
    fail_on_all_backends_down: false
    state_verification_interval: "30s"
    retained_vip_tuning_drift_policy: "rolling_recreate"
    retained_vip_tuning_drift_drain: "30s"
    rolling_recreate_drain: "30s"

routing:
  enabled: true
  type: "frr"              # 必須: "frr" または "noop"
  vtyshPath: "/usr/bin/vtysh"
  routeTag: 10000
  cmdTimeout: "10s"

rollout:
  enabled: true
  leaseNamespace: "arca-lb-system"
  leaseDuration: "2m"
  retryInterval: "1s"

healthCheck:
  workerCount: 4
  maxConcurrentChecks: 64
  defaultTimeout: "3s"

metrics:
  enabled: true
  address: "127.0.0.1:9090"
  path: "/metrics"

telemetry:
  otlpEndpoint: ""         # 空 = 無効
  otlpInsecure: false      # plaintext collector の場合のみ true

log:
  level: "info"            # "debug", "info", "warn", "error"
  format: "json"           # "json" または "text"
```

### Agent 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `agent.id` | Agent の一意な識別子（agent ID として検証され、空の場合はホスト名を使用） | ホスト名 |
| `agent.source` | 設定取得元：`kubernetes`（CRD watch）または `controller`（ステートレス mTLS Controller ストリーム） | `kubernetes` |
| `agent.storePath` | bbolt データベースファイルのパス | `/var/lib/arca-lb/agent.db` |
| `agent.reconcileInterval` | 安全網の Reconcile と route 検証の間隔（イベント発生時は即座に Reconcile） | `30s` |
| `agent.statusTTL` | VirtualIP status に書き込むこの Agent の観測値の TTL。正の値が必要。`1h` を超える値は status updater で `1h` に丸められます。変化しない観測は TTL の半分で更新し、重複書き込みをスキップします。 | `2m` |

### Controller ソース設定

`agent.source` が `controller` の場合、Agent は Kubernetes API 資格情報とローカル DB を使用しません。mTLS で Controller に登録し、全量スナップショットを受信してリビジョン別 ACK/NACK とハートビートを送信し、直前の正常設定だけをメモリに保持します。

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `controller.endpoint` | Controller の gRPC エンドポイント | なし（必須） |
| `controller.certFile` / `controller.keyFile` | mTLS 用 Agent クライアント証明書・鍵 | なし（必須） |
| `controller.caFile` | Controller サーバを検証する CA バンドル | なし（必須） |
| `controller.agentUUID` | 任意の不変 Agent UUID。空の場合は証明書識別子による冪等登録 | `""` |
| `controller.targetRef` | 登録する DeploymentTarget 名 | なし（必須） |
| `controller.clusterRef` | 登録する LBCluster 名。空にすると `controller.targetRef` 上で `controller.nodeName` を含む一意な `LBCluster` を自動解決 | `""` |
| `controller.nodeName` | 登録するノード名。既定は `agent.id` | `agent.id` |
| `controller.version` | 登録・hello で送る Agent バージョン | `0.18.0` |
| `controller.capabilities` | Controller と交渉する capability | `[controller-source, full-snapshot, ack-nack, stateless]` |
| `controller.heartbeatInterval` | ハートビート間隔。正の値が必要 | `10s` |
| `controller.statusFreshness` | ローカル `/status` の鮮度判定に使う最大経過時間。正の値が必要 | `30s` |
| `controller.reconnectMin` / `controller.reconnectMax` | 指数バックオフ再接続の下限・上限 | `1s` / `30s` |

### Kubernetes 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `kubernetes.kubeconfig` | kubeconfig ファイルのパス（空 = クラスター内設定） | `""` |
| `kubernetes.namespace` | VirtualIP リソースを監視するネームスペース（空の場合はすべての namespace を監視） | `""` |
| `kubernetes.registrationNamespace` | 複数クラスタ有効化ゲート用のノード別 Agent capability Lease を置く namespace | `POD_NAMESPACE` 環境変数、その後 `arca-lb-system` |
| `kubernetes.resyncInterval` | Informer の再同期間隔 | `30s` |
| `kubernetes.qps` | status 更新・watcher・rollout lease 用 Kubernetes API クライアントの QPS（環境変数 `ARCA_KUBERNETES_QPS`） | `50` |
| `kubernetes.burst` | Agent の Kubernetes API クライアントの burst（環境変数 `ARCA_KUBERNETES_BURST`） | `100` |

### DataPlane 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `dataplane.type` | データプレーンバックエンド (`vpp` または `noop`)。必須。 | なし（必須） |
| `dataplane.vpp.socket_path` | VPP API ソケットパス（空でない文字列） | `/run/vpp/api.sock` |
| `dataplane.vpp.connect_timeout` | VPP への初回接続タイムアウト。正の値が必要 | `10s` |
| `dataplane.vpp.api_timeout` | 個々の VPP API リクエストのタイムアウト。正の値が必要 | `5s` |
| `dataplane.vpp.reconnect_interval` | VPP 接続時のリトライ間隔。正の値が必要 | `5s` |
| `dataplane.vpp.encap_type` | カプセル化タイプ (`GRE4`、`GRE6`、`L3DSR`、`NAT4`、`NAT6`) | `L3DSR` |
| `dataplane.vpp.dscp` | L3DSR VIP のデフォルト DSCP（整数 `1`-`63`。L3DSR 以外では無視） | `10` |
| `dataplane.vpp.service_type` | VPP LB サービス種別 (`CLUSTERIP` または `NODEPORT`) | `CLUSTERIP` |
| `dataplane.vpp.new_flows_table_length` | 新規接続用フローテーブルサイズ。`4294967295` 以下の 2 の冪乗整数 | `65536` |
| `dataplane.vpp.fail_on_all_backends_down` | true の場合、backend が設定されているが健全な backend が 0 の VIP の適用/再作成を失敗させる | `false` |
| `dataplane.vpp.state_verification_interval` | `LbVipDump`/`LbAsDump` でキャッシュされた VPP VIP/backend 状態を再検証する間隔。正の値が必要 | `30s` |
| `dataplane.vpp.retained_vip_tuning_drift_policy` | retained VIP の tuning drift の扱い (`rolling_recreate` または `preserve`。空は reconciler で `rolling_recreate` に正規化) | `rolling_recreate` |
| `dataplane.vpp.retained_vip_tuning_drift_drain` | tuning drift がある retained VIP を再作成する前の drain 時間。指定時は正の値が必要 | `30s`（実効値） |
| `dataplane.vpp.rolling_recreate_drain` | `retained_vip_tuning_drift_drain` 未指定時に使うフォールバック drain 時間。指定時は正の値が必要 | 未指定（実効フォールバック `30s`） |

duration は Go の duration 文字列（例: `30s`、`2m`）、整数（秒）、浮動小数（秒）を受け付けます。`dataplane.vpp` 配下の未知のキーは拒否されます。

### Routing 設定

`routing.enabled` が true かつ `routing.type` が `frr` の場合、Agent は `vtysh` 経由で VIP の static route を管理します。それ以外の場合は `routing.type` が `frr` でも noop router を使用します。Kubernetes デプロイでは FRR はノード上で稼働している前提で、Agent は `/run/frr` の runtime socket directory をマウントして利用します。Agent は FRR プロセスの起動や BGP peer の設定は行いません。

同梱の `config/agent/daemonset.yaml` は FRR 必須の本番向けマニフェストです。開発用途やデータプレーンのみの検証で `routing.enabled: false` または `routing.type: noop` が必要な場合は、Pod が `vtysh` を待機せず `/run/frr` もマウントしない `config/agent-no-frr/` をデプロイしてください。

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `routing.enabled` | BGP 経路管理を有効化（`routing.type: frr` が必要） | `false` |
| `routing.type` | Router バックエンド (`frr` または `noop`)。必須。 | なし（必須） |
| `routing.vtyshPath` | vtysh コマンドのパス | `/usr/bin/vtysh` |
| `routing.routeTag` | Static Route のタグ値 | `10000` |
| `routing.cmdTimeout` | vtysh コマンドのタイムアウト。正の値が必要 | `10s` |

### Rollout 設定

有効な場合、Agent は Kubernetes `Lease` を使い、VIP address 変更や retained VIP の rolling recreate などの disruptive な変更をクラスター全体で直列化します。

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `rollout.enabled` | クラスター全体の rollout 直列化を有効化 | `false` |
| `rollout.leaseNamespace` | rollout Lease を作成する namespace | `POD_NAMESPACE` 環境変数、その後 `arca-lb-system` |
| `rollout.leaseDuration` | 他 Agent が Lease を引き継げるまでの時間。正の値が必要 | `2m` |
| `rollout.retryInterval` | 他 Agent が Lease を保持している間の待機間隔。正の値が必要 | `1s` |

### HealthCheck 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `healthCheck.workerCount` | ヘルスチェックワーカー goroutine 数。正の値が必要 | `4` |
| `healthCheck.maxConcurrentChecks` | 最大並行プローブ実行数および内部 job/result キューのサイズ。正の値が必要 | `64` |
| `healthCheck.defaultTimeout` | デフォルトのプローブタイムアウト。正の値が必要 | `3s` |

### Metrics 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `metrics.enabled` | Prometheus メトリクスエンドポイントを有効化 | `false` |
| `metrics.address` | メトリクスおよび health HTTP サーバーのリスンアドレス | `127.0.0.1:9090` |
| `metrics.path` | メトリクスエンドポイントの HTTP パス（metrics 有効時は `/` で始まり、`/health`、`/livez`、`/readyz` 以外であること） | `/metrics` |
| `metrics.vppStatsInterval` | VPP CLI から VIP 別トラフィック・インターフェースドロップを取得する間隔。負の値は不可。`0` でポーリング無効 | `10s` |
| `metrics.vppCliSocket` | トラフィック/インターフェースメトリクス用の VPP CLI unix socket。利用不可の場合は CLI 由来メトリクスのみスキップ | `/run/vpp/cli.sock` |

Agent HTTP サーバーは `metrics.address` で常に `/health`、`/livez`、`/readyz` を提供します。`/readyz` は初回同期と stale クリーンアップが完了するまで 503 を返します。同梱の Agent manifest は metrics と health endpoint を loopback に bind し、認証なしの Prometheus auto-scrape annotation は有効化しません。node-local loopback listener の外へ metrics を公開する場合は、kube-rbac-proxy、NetworkPolicy 付き Service、または別の認証済み scrape 経路を使用してください。

### Telemetry 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `telemetry.otlpEndpoint` | OTLP コレクターエンドポイント（空 = 無効） | `""` |
| `telemetry.otlpInsecure` | TLS を使わない plaintext OTLP collector へトレースを送信する | `false` |

### Log 設定

| パラメータ | 説明 | デフォルト |
|-----------|------|-----------|
| `log.level` | ログレベル (`debug`、`info`、`warn`、`error`) | `info` |
| `log.format` | ログフォーマット (`json` または `text`) | `json` |

## Operator 設定

Operator はコマンドラインフラグで設定します：

| フラグ | 説明 | デフォルト |
|------|------|-----------|
| `--metrics-bind-address` | メトリクスエンドポイントのアドレス | `127.0.0.1:8080` |
| `--health-probe-bind-address` | ヘルスプローブエンドポイントのアドレス | `:8081` |
| `--enable-webhooks` | Admission Webhook を有効化 | `false` |
| `--leader-elect` | Leader Election を有効化 | `false` |
| `--agent-status-ttl` | `ttlSeconds` を持たない Agent ごとの VirtualIP status 観測値のフォールバック最大経過時間。`0` はデフォルト（`2m`）を使用。status 集約時に `1h` を上限として丸められます。 | `0`（`2m` を使用） |
| `--agent-status-prune-interval` | 現在の Agent ごとの status を持つ VirtualIP を再確認する間隔。`0` は `--agent-status-ttl` の半分（`<= 2s` の場合は TTL 自体） | `0` |
| `--controller-endpoint` | Controller v2 への CRD インポート用 gRPC エンドポイント（空で無効） | `""` |
| `--controller-cert-file` / `--controller-key-file` / `--controller-ca-file` | Controller management mTLS 用クライアント証明書・鍵・CA | `""` |
| `--controller-target-name` | `spec.targetRef` 未設定の `LBCluster` に割り当てる DeploymentTarget 名 | `kubernetes` |
| `--controller-target-type` | インポートする target 種別（`kubernetes`、`baremetal`、`vm`） | `kubernetes` |
| `--controller-target-region` | インポートする target の region | `""` |

Operator は controller-runtime の zap ログフラグ（`--zap-devel`、`--zap-encoder`、`--zap-log-level`、`--zap-stacktrace-level`、`--zap-time-encoding`）も受け付けます。`config/manager/manager.yaml` は `--agent-status-ttl=2m` と `--agent-status-prune-interval=1m` を設定しています。

## Controller Secret ファイル（旧 v1）

> **非推奨:** この節は旧 v1 Controller（`cmd/arcalb-controller`）のみに
> 該当します。v2 Operator + Agent 経路はこれらの設定を使用しません。
> [旧コンポーネント](./legacy-components.ja.md) を参照してください。

旧 Controller は機密値をファイルから読み込めます。これにより、Kubernetes
Secret をマウントし、YAML 設定ファイルに secret material を直接書かずに
運用できます。直接値と対応する file フィールドは同時に指定しないでください。

| パラメータ | 説明 |
|-----------|------|
| `server.api_key_file` | REST API key を含むファイル |
| `grpc.api_key_file` | gRPC API key を含むファイル |
| `datastore.mysql.password_file` | MySQL password を含むファイル |

## VirtualIP CRD 設定

VIP は Kubernetes Custom Resource として設定します：

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip
  namespace: default
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP             # TCP または UDP
  encapType: L3DSR           # GRE4, GRE6, L3DSR, NAT4, NAT6
  dscp: 10                   # 任意の DSCP override、1-63 (DSCP ベース L3DSR 用)
  backends:
    - address: 10.0.1.1
      weight: 1              # 1-100
    - address: 10.0.1.2
      weight: 1
  healthCheck:
    type: http               # http, https, tcp, ping, tls-hello
    intervalSeconds: 5
    timeoutSeconds: 3
    riseCount: 3
    fallCount: 2
    http:
      port: 8080
      path: /healthz
      method: GET
      expectedCodes: [200]
```

### VirtualIP Spec フィールド

| フィールド | 説明 | 必須 |
|----------|------|------|
| `clusterRef` | 所属する `LBCluster` 名。省略時は `default`。作成後は変更不可 | いいえ |
| `address` | 仮想 IP アドレス | はい |
| `port` | 仮想ポート (1-65535) | はい |
| `protocol` | トランスポートプロトコル (TCP, UDP) | はい |
| `encapType` | カプセル化タイプ (GRE4, GRE6, L3DSR, NAT4, NAT6) | いいえ (デフォルト: L3DSR) |
| `dscp` | DSCP ベース L3DSR 用の任意 DSCP override (指定時 1-63。省略時は Agent の既定値) | いいえ |
| `backends` | バックエンドサーバーのリスト | いいえ |
| `healthCheck` | ヘルスチェック設定 | いいえ |

### Backend Spec フィールド

| フィールド | 説明 | 必須 |
|----------|------|------|
| `address` | バックエンド IP アドレス | はい |
| `weight` | 希望するトラフィック重み (1-100)。デフォルト: 1。正の不均等な weight も受け付けて backend spec に保存しますが、現在の VPP LB plugin 経路では metadata のみです。全 backend は weight なしで programming され、実トラフィック分散は重み付きになりません。 | いいえ |

### HealthCheck Spec フィールド

| フィールド | 説明 | 必須 |
|----------|------|------|
| `type` | プローブタイプ (http, https, tcp, ping, tls-hello) | はい |
| `intervalSeconds` | プローブ間隔（秒） | いいえ (デフォルト: 5) |
| `timeoutSeconds` | プローブタイムアウト（秒） | いいえ (デフォルト: 3) |
| `riseCount` | 健全と判定する連続成功回数 | いいえ (デフォルト: 3) |
| `fallCount` | 不健全と判定する連続失敗回数 | いいえ (デフォルト: 2) |
| `http` | HTTP/HTTPS プローブ設定 | いいえ |
| `tcp` | TCP プローブ設定 | いいえ |

ヘルスチェックの時間設定は、現在は秒単位のフィールドです。将来の API/model revision でミリ秒単位の interval/timeout に対応する予定です。現行バージョンでは秒単位の整数値を指定してください。

## LBCluster CRD 設定

`LBCluster` は LB クラスタの所属と配置ポリシーを定義するクラスタスコープのリソースです：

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

| フィールド | 説明 | 必須 |
|----------|------|------|
| `nodes` | Kubernetes ノード名。LBCluster 間で重複不可 | はい |
| `allowedNamespaces` | このクラスタに VIP を配置できる namespace。空はすべて許可 | いいえ |
| `vipRanges` | 許可する VIP の IPv4/IPv6 CIDR プレフィックス。空はすべて許可 | いいえ |

`VirtualIP.spec.clusterRef` でクラスタを選択し、省略した VIP は `default` に属します。非 default クラスタは、全 Agent が新しいクラスタ対応 Lease（`kubernetes.registrationNamespace` の `arcalb-agent-<node>`）を公開するまで `Active=False` のままです。有効化ゲート、status、移行、Octavia からの配置指定は [複数 LB クラスタの一元管理](./multi-cluster.ja.md) を参照してください。

## 環境変数による設定

### Agent (v2)

環境変数による上書きは YAML ファイルを読み込んだ後、デフォルト適用と検証の前に適用されます。不正な boolean や duration は起動失敗になります。

| 環境変数 | 上書き対象 | 備考 |
|---------|-----------|------|
| `ARCA_AGENT_CONFIG` | 設定ファイルパス | `cmd/arcalb-agent` が `--config` 空のときに読み込み。`--config` が優先。デフォルト `/etc/arca-lb/agent.yaml` |
| `ARCA_AGENT_ID` | `agent.id` | |
| `ARCA_AGENT_SOURCE` | `agent.source` | `kubernetes` または `controller` |
| `ARCA_CONTROLLER_ENDPOINT` | `controller.endpoint` | |
| `ARCA_CONTROLLER_CERT_FILE` / `ARCA_CONTROLLER_KEY_FILE` / `ARCA_CONTROLLER_CA_FILE` | `controller.certFile` / `keyFile` / `caFile` | |
| `ARCA_CONTROLLER_AGENT_UUID` | `controller.agentUUID` | |
| `ARCA_CONTROLLER_TARGET_REF` | `controller.targetRef` | |
| `ARCA_CONTROLLER_CLUSTER_REF` | `controller.clusterRef` | |
| `ARCA_CONTROLLER_NODE_NAME` | `controller.nodeName` | |
| `ARCA_AGENT_STATUS_TTL` | `agent.statusTTL` | Go duration 文字列 |
| `ARCA_KUBECONFIG` | `kubernetes.kubeconfig` | |
| `ARCA_NAMESPACE` | `kubernetes.namespace` | |
| `ARCA_KUBERNETES_QPS` | `kubernetes.qps` | |
| `ARCA_KUBERNETES_BURST` | `kubernetes.burst` | |
| `ARCA_DATAPLANE_TYPE` | `dataplane.type` | |
| `ARCA_OTLP_ENDPOINT` | `telemetry.otlpEndpoint` | |
| `ARCA_OTLP_INSECURE` | `telemetry.otlpInsecure` | Boolean (`true`/`false`) |
| `ARCA_METRICS_ADDRESS` | `metrics.address` | |
| `ARCA_ROLLOUT_ENABLED` | `rollout.enabled` | Boolean (`true`/`false`) |
| `ARCA_ROLLOUT_LEASE_NAMESPACE` | `rollout.leaseNamespace` | |
| `POD_NAMESPACE` | `rollout.leaseNamespace` と `kubernetes.registrationNamespace` のフォールバック | 各設定が空のときに使用。その後 `arca-lb-system` |

```bash
# 設定ファイルのパスを指定
./bin/arcalb-agent --config /path/to/agent.yaml

# または環境変数で指定
export ARCA_AGENT_CONFIG=/path/to/agent.yaml
./bin/arcalb-agent

# 個別設定を上書き
export ARCA_DATAPLANE_TYPE=vpp
export ARCA_ROLLOUT_ENABLED=true
```

### 旧 Agent (v1, 非推奨)

これらの変数は旧 `internal/agent/config.LoadConfig` 経路でのみ読み込まれ、
v2 Agent バイナリでは使用されません。

| 環境変数 | 上書き対象 |
|---------|-----------|
| `ARCA_AGENT_ID` | `agent.id` |
| `ARCA_CONTROLLER_ADDRESS` | `controller.address` |
| `ARCA_CONTROLLER_API_KEY` | `controller.api_key` |
| `ARCA_VPP_SOCKET` | `vpp.socket_path` |
| `ARCA_LOG_LEVEL` | `log.level` |
| `ARCA_LOG_FORMAT` | `log.format` |
| `ARCA_TLS_ENABLED` | `controller.tls.enabled` |
| `ARCA_TLS_CERT` | `controller.tls.cert_file` |
| `ARCA_TLS_KEY` | `controller.tls.key_file` |
| `ARCA_TLS_CA` | `controller.tls.ca_file` |

## 次のステップ

- [API リファレンス](./api.ja.md) を参照して、VirtualIP CRD スキーマを確認します
- Controller v2 のストレージ設定と mTLS 手順は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md) を参照してください
- [トラブルシューティング](./troubleshooting.ja.md) を参照して、問題の解決方法を確認します
