# Agent 更新フロー (v2)

[English](./agent-update-flow.md) | [日本語](./agent-update-flow.ja.md)

このドキュメントでは、`VirtualIP` の変更が Kubernetes API サーバーから v2
Agent を経由して VPP のロードバランサー binary API と FRR に到達するまでの
経路を追跡します。Agent の更新経路を変更またはデバッグするコントリビューター
向けに書かれています。記載しているシンボルとファイル名は現在の実装と一致して
います。

## コンポーネント対応表

| ファイル / パッケージ | 主なシンボル | 役割 |
|----------------------|-------------|------|
| `cmd/arcalb-agent/main.go` | `run`, `vipEventHandler`, `cleanupStaleLastConfigs`, `cleanupRetainedVIP` | プロセスの配線、初回同期、stale クリーンアップ、イベントハンドラー橋渡し、HTTP health/metrics サーバー |
| `internal/agent/watcher/watcher.go` | `Watcher`, `StartWithInitialSync`, `eventHandler`, `initialSyncEventGate` | Informer による VirtualIP 監視、イベントの合流、初回同期ゲート |
| `internal/agent/healthcheck/v2_engine.go` | `Engine`, `UpdateVIP`, `StopVIP`, `HealthyBackends`, `handleResult` | VIP ごとのプローブスケジューリング、ワーカープール、rise/fall 状態、ヘルス変化コールバック |
| `internal/agent/reconciler/v2_reconciler.go` | `Manager`, `vipReconciler`, `routeCoordinator`, `reconcileApplied`, `handleDelete` | VIP ごとの goroutine、drain/rollout 計画、dataplane/route/status の順序制御、安全網ティッカー |
| `internal/agent/dataplane/vpp.go` | `VPP`, `ApplyVIP`, `RemoveVIP`, `RecreateVIP`, `reconcileBackendsLocked` | VPP LB binary API の programming、retained VIP 状態の adoption/検証 |
| `internal/agent/routing/frr.go` | `FRR`, `AnnounceVIP`, `WithdrawVIP` | `vtysh` 経由のノードローカル static VIP route |
| `internal/agent/rollout/lease.go` | `Coordinator`, `RunExclusive` | 破壊的変更をクラスター全体で直列化する Kubernetes Lease |
| `internal/agent/status/updater.go` | `Updater`, `UpdateVIPStatus`, `UpdateHealthCheckCondition`, `RefreshAggregateStatus` | Agent ごとの VirtualIP status と集約 condition |
| `internal/agent/store/store.go` | `Store`, `SavePendingConfig`, `CommitLastConfig`, `SaveHealthState` | ヘルス状態、pending config、last-applied config の bbolt 永続化 |

## 起動と配線

`cmd/arcalb-agent/main.go` の `run()` は次の順序でコンポーネントを生成・接続
します：

1. **設定**: `agentconfig.LoadV2Config(configPath)`（パスは `--config`、次に
   `ARCA_AGENT_CONFIG`、最後に `/etc/arca-lb/agent.yaml`）。
2. **Store**: `store.Open(cfg.Agent.StorePath)` で bbolt データベースを開く。
3. **Data plane**: `dataplane.New(cfg.DataPlane.Type, dataplane.Config{VPP: cfg.DataPlane.VPPConfig})`。
   `vpp` の場合、`NewVPP` が `connectVPP` を呼び、`connect_timeout` まで
   `reconnect_interval` 間隔で `govpp.Connect` をリトライします。`noop` の
   場合は `NewNoop`。
4. **Router**: `routing.enabled` が true かつ `routing.type` が `frr` の
   ときだけ `routing.NewFRR`。それ以外は `routing.NewNoop`。
5. **Status updater**: `agentstatus.NewUpdater` に `agent.id` と
   `agent.statusTTL` を渡す。
6. **Rollout coordinator**: `rollout.enabled` が true のとき
   `agentrollout.New`。
7. **Health check engine**: `healthcheck.NewEngine` に worker 数、最大並行
   チェック数、デフォルトタイムアウト、store、nil コールバックを渡す。
8. **Reconciler manager**: `reconciler.NewManager(dp, router, st, hcEngine,
   cfg.Agent.ReconcileInterval, logger)`。この間隔は VIP ごとの安全網
   ティッカーと route coordinator の検証間隔の両方になります。
   `SetStatusUpdater`、`SetTuningDriftConfig`、`SetRolloutCoordinator` で
   残りの協調コンポーネントを配線します。
9. **Health callback**: `hcEngine.SetCallback` が状態遷移を
   `reconMgr.OnHealthChange(vipKey)` に転送します。
10. **Start**: `hcEngine.Start(ctx)`、`reconMgr.Start(ctx)` の後、
    `vipEventHandler`、watcher、HTTP サーバーを生成します。

## 初回同期と stale クリーンアップ

watcher は `w.StartWithInitialSync(ctx, afterSync)` で開始されます：

1. `StartWithInitialSync` は `SyncPeriod: kubernetes.resyncInterval` の
   controller-runtime cache を作成し、`VirtualIP` informer を取得して、
   `afterSync` が non-nil の場合は `eventHandler` を
   `initialSyncEventGate` でラップして登録します。
2. ゲートが閉じている間、informer の Add/Update/Delete イベントは
   `namespace/name` キーでバッファされ、Add/Update は合流されます。
3. `WaitForCacheSync` の後、`listCurrent` が同期済み cache を読み、
   `afterSync` が `cleanupStaleLastConfigs(syncCtx, st, dp, router,
   rolloutCoordinator, currentVIPs, logger)` を呼びます。
4. `cleanupStaleLastConfigs` は store から全 `last_config` と
   `pending_config` を読み込みます。現在の VIP のマップを作成しますが、
   削除中（`DeletionTimestamp` あり）の VIP はスキップし、不正な spec
   （validation 失敗）はログを残してそのキーの retained 状態を保持します。
5. retained config ごとに dataplane 状態が stale かを判定します：
   - 同じキーに有効な現在の VIP があり、`sameRetainedVIPIdentity`
     （address、port、protocol、encap type、DSCP）が一致 → 保持。
   - 同じキーだが現在の VIP が不正 → 有効な spec が来るまで保持。
   - それ以外は `cleanupRetainedVIP` を実行します。rollout が有効なら
     coordinator 経由で直列化されます。retained address が現在の有効な VIP
     のどれにも使われていなければ route を withdraw し（`withdrawRoute`）、
     `dp.RemoveVIP` を呼び、last-applied または pending の store エントリを
     削除し、キーが存在しない場合のみ health state を削除します。
6. 成功するとコールバックが `healthState.SetReady(true)` を呼び、
   `watcherSyncedCh` を閉じ、`initialSyncGate.Release()` がバッファ済み
   イベント（およびクリーンアップ中に到着したイベント）を通常のハンドラー
   に配信します。

HTTP サーバーは初回同期の**前に**起動されるため、クリーンアップ中も
`/health`、`/livez`、`/readyz` にアクセスできます。`/readyz` は
`healthState.SetReady(true)` まで 503 を返します。

## Watcher → `vipEventHandler`

`internal/agent/watcher/watcher.go` は informer コールバックを変換します：

- `OnAdd`: deletion timestamp がある VIP は `OnVIPDelete`、それ以外は
  `OnVIPUpdate`。
- `OnUpdate`: deletion timestamp → `OnVIPDelete`。`sameObservedSpec`
  （同じ `Generation` と semantic-equal な `Spec`）が成り立つ更新は無視され、
  status のみの更新で reconcile が起きないようにします。それ以外は
  `OnVIPUpdate`。
- `OnDelete`: tombstone を展開して `OnVIPDelete` を呼びます。

`cmd/arcalb-agent/main.go` の `vipEventHandler`：

- `OnVIPUpdate` は `healthcheck.KeyForVIP(vip)` を計算し、
  `vipvalidation.ValidateDataPlane(vip)` で dataplane フィールドを検証します
  （不正な更新はログを残して無視）。その後：
  - `vip.Spec.HealthCheck != nil` なら `hcEngine.UpdateVIP(vip)` を呼びます。
    エラー時はその VIP のチェックを停止し、`HealthCheckReady=False`
    （`InvalidHealthCheck`）condition を記録し、それでも reconciler に
    更新を渡します。成功時は `HealthCheckReady=True`（`Configured`）を記録。
  - health check がなければ `hcEngine.StopVIP(vipKey)` を呼び、
    `HealthCheckReady=True`（`Disabled`）を記録。
  - 最後に `reconciler.OnVIPUpdate(vip)` を呼びます。
- `OnVIPDelete` は `hcEngine.StopVIP(vipKey)` と
  `reconciler.OnVIPDelete(vip)` を呼びます。
- `updateHealthCheckCondition` は status updater の
  `UpdateHealthCheckCondition` で condition を書き込みます。

health check engine は reconciler より**先に**更新されるため、更新直後の最初の
reconcile では最初のプローブが完了するまで backend が `unknown` 状態のままに
見えることがあります。

## Health check engine → reconcile トリガー

`healthcheck.Engine`（`internal/agent/healthcheck/v2_engine.go`）：

- `UpdateVIP` / `startVIPLocked` は runtime health check spec を検証し、
  `V2Prober` を生成し（`newProberFromSpec`）、backend ごとの状態を初期化
  （`unknown`、または store の `LoadHealthState` から復元）して、VIP ごとに
  1 つの `scheduleProbes` goroutine を起動します。
- スケジューラーは `probeJob` をキューに入れ、worker が probe timeout の下で
  `Prober.Probe` を実行し、`processResults` が `handleResult` を呼びます。
- `handleResult` は rise/fall のヒステリシスを適用し、`SaveHealthState` で
  状態を永続化し、状態が変わったとき `main.go` で登録したコールバックを
  呼びます。このコールバックが `reconMgr.OnHealthChange(vipKey)` を呼びます。
- `Manager.OnHealthChange` は対象の VIP 別 reconciler を探し、
  `triggerReconcile()` で goroutine を即座に起こします。
- `HealthyBackends(vipKey, backends)` は状態が `up` の backend だけを返します。
  `vipReconciler.reconcile` では、VIP に health check がない場合は
  `vip.Spec.Backends` をすべて健全として扱います。

## Reconciler Manager と VIP 別 reconciler

`reconciler.Manager`（`internal/agent/reconciler/v2_reconciler.go`）：

- `OnVIPUpdate` は希望する `VirtualIP` のコピーを保持します。キーが削除中なら
  更新は `pendingRecreates` に保存され、そうでなければ `vipReconciler` を
  生成（存在しなければ）して `go vr.run(m.ctx)` を開始し、`vr.update(desired)`
  を呼びます。`update` は `current` を設定して `reconcileCh` をシグナルします。
- `OnVIPDelete` は reconciler を `vips` から `deleting` へ移動し、
  `vr.markDeleted(vip)` を呼びます。クリーンアップは成功するまで 1 秒ごとに
  リトライされ、成功後 `onVIPReconcilerStopped` が保留中の recreate を開始
  するか、エントリを削除します。
- `vipReconciler.run` は context/stop、delete イベント、delete リトライ
  タイマー、`reconcileCh`、および周期が `agent.reconcileInterval` の安全網
  `time.Ticker` を select します。

### Reconcile 経路

`vipReconciler.reconcile(ctx)`：

1. `current` を読みます（nil なら return）。tracer
   `arca-lb/agent/reconciler` で `reconcile` という OpenTelemetry span を
   開始します。
2. `healthTracker.HealthyBackends` から `healthyBackends` を計算します
   （health check がなければ spec の全 backend）し、`hasHealthy` を決めます。
3. `planVIPUpdate(ctx, vip)` を呼びます：
   - `routes.pendingAddressChange` が address 変更を検出。
   - `needsDrainForVIPUpdate` は optional な
     `dataplane.VIPUpdateDrainChecker`（`VPP.NeedsDrainForVIPUpdate` が
     last-applied VIP と有効属性を比較）を使用。
   - `needsDrainForRetainedVIP` は optional な
     `dataplane.RetainedVIPDrainChecker`（`VPP.NeedsDrainForRetainedVIP` が
     cache/実 VPP 状態を確認）を使用。
   - 破壊的変更では rollout key `vip-address/<address>` と
     `drainBeforeApply=true` を返します。
4. rollout が有効で key が非空なら、`runExclusiveRollouts` が
   `rollout.Coordinator.RunExclusive` を各 key（Kubernetes Lease）で呼んで
   から `reconcileApplied` を実行します。そうでなければ直接実行します。
5. `reconcileApplied` は副作用を順序制御します：
   - 外部副作用の前に `persistPendingConfig` →
     `Store.SavePendingConfig`。
   - `routes.prepareAddressChange` が VIP address 変更時に以前の route を
     withdraw。
   - `drainBeforeApply` の場合：`routes.BeginAddressDrain` が共有 address
     route を withdraw して drain owner を記録し、健全な backend があれば
     `TuningDriftConfig.DrainDuration` だけ sleep。
   - **Data plane**: `vr.dp.ApplyVIP(ctx, vip, healthyBackends)`（下記）。
     失敗時は route を withdraw/解放し、`Serving`/`DataPlaneReady`
     condition を失敗に設定。
   - `commitLastConfig` → `Store.CommitLastConfig`（`last_config` を書き、
     `pending_config` を消す）、その後 `setLastAppliedVIP`。
   - `dataplaneTuningDrifts` が `dataplane.TuningDriftReporter` を問い合わせ、
     retained VIP の tuning drift があり policy が `rolling_recreate` なら、
     `repairTuningDrift` が route を drain・sleep し、
     `dataplane.VIPRecreator.RecreateVIP` を呼んで drain を解放。
   - **Route**: `routes.SetServing(ctx, key, address, hasHealthy)`、drain を
     保持していた場合は `routes.FinishDrain`。
   - **Status**: `statusUpdater.UpdateVIPStatus` に `servingCondition`、
     `dataPlaneAppliedCondition`、`routeAdvertisedCondition`（または失敗時の
     condition）を渡して更新。
   - `VIP reconciled` をログ出力。

### Route coordinator

`routeCoordinator` は address ごとの `serving` VIP と 1 つの `advertised`
フラグを追跡し、同じ address を共有する複数 VIP が route を 1 回だけ
announce/withdraw するようにします。また `routeVerificationInterval` 経過後
に `router.AnnounceVIP` を再実行して advertise 済み route を検証（冪等な
リプレイ）します。`BeginDrain` / `BeginAddressDrain` は drain owner を保持し、
`FinishDrain` まで並行更新が address を再 announce できないようにします。

### 削除経路

`vipReconciler.handleDelete(ctx, vip)`：

1. `delete` という OTel span を開始。
2. VPP VIP が消える前にトラフィックを止めるため、dataplane 状態の削除より
   **先に** `routes.Delete` を呼ぶ。
3. `vr.dp.RemoveVIP(ctx, vip)` を呼ぶ。
4. 両方とも成功すればそのキーの `last_config`、`pending_config`、health
   state を削除。どちらかが失敗すればローカル状態を保持し、1 秒ごとに
   リトライする。

### 定期的な安全網

`agent.reconcileInterval` ごとに各 `vipReconciler` はイベントなしでも
`reconcile` を実行します。これにより見逃した watch イベントを修復し、
`dataplane.vpp.state_verification_interval` が経過していれば VPP の cached
状態を再検証します。route coordinator も同じ間隔で advertise 済み route を
リプレイします。

## Data plane: VPP `ApplyVIP` と関連メソッド

`dataplane.DataPlane`（`internal/agent/dataplane/interface.go`）は `VPP` と
`Noop` が実装します。v2 reconciler 経路での呼び出しは次の通りです：

- **`VPP.ApplyVIP(ctx, vip, healthyBackends)`**：
  1. `v.mu` をロックし、`effectiveVIPAttributes`（address、port、protocol、
     encap type、DSCP、service type、flow-table length）を計算し、
     `failOnAllBackendsDown` を確認。
  2. cached `vipEntry` があれば有効属性を比較。不一致なら
     `deleteCachedVIPForAttributeChangeLocked` が `LbVipDump`
     （`lookupVIPLocked`）で実 VIP を確認し、`LbAddDelVip`
     （`IsDel: true`）で削除して cache をクリア。一致し
     `state_verification_interval` が経過していれば
     `refreshCachedVIPLocked` が実 VIP（`LbVipDump`）と backend
     （`LbAsDump`）を dump し、実 VIP が missing または属性が stale なら
     削除・再作成し、`FlowTableLength` から tuning drift を記録。
  3. cached VIP がなければ `adoptExistingVIPLocked` が VPP 内の retained VIP
     を `LbVipDump` で探す。一致する retained VIP は adopt して backend を
     dump（`LbAsDump`）、不一致なら削除して再追加。
  4. 新規 VIP は `addVIPLocked` → `LbAddDelVip`（`IsDel: false`）で encap、
     DSCP、service type、target port、flow-table length を指定して作成。
  5. `reconcileBackendsLocked` は cached backend 集合と `healthyBackends` を
     差分適用します：削除は `removeBackendLocked`（`LbAddDelAs` の
     `IsDel: true`）、追加は `addBackendLocked`（`LbAddDelAs` の
     `IsDel: false`）。一部失敗または希望 backend が 1 つも適用されなければ
     エラーを返します。
  6. cached VIP spec と `lastVerified` を更新。
- **`VPP.RemoveVIP`**：cached VIP があればそれを、なければ
  `LbVipDump` で存在確認した VIP を `LbAddDelVip`（`IsDel: true`）で削除し、
  cache と tuning drift をクリア。
- **`VPP.RecreateVIP`**：tuning-drift 修復のみで使用。VIP を削除
  （`LbAddDelVip` delete）、再追加（`LbAddDelVip` add）、backend を再同期
  （`LbAddDelAs`）。失敗は stage と旧 VIP が残っているか
  （`RouteSafeToRestore`）を持つ `VIPRecreateError` でラップ。
- **`VPP.SetBackends`、`AddBackend`、`RemoveBackend`**：interface と
  VPP/Noop に実装されていますが、v2 reconciler は呼びません。backend の
  変更は `ApplyVIP` → `reconcileBackendsLocked` を経由します。テストやその他
  呼び出し元向けに残っています。
- **`VPP.Close`**：govpp 接続を切断しますが、VPP 内の VIP 設定は残します。

VPP API 対応表：

| 操作 | VPP binary API |
|------|----------------|
| VIP の確認 | `LbVipDump` |
| backend の dump | `LbAsDump` |
| VIP の追加/削除 | `LbAddDelVip` |
| backend の追加/削除 | `LbAddDelAs` |

## シーケンス図

```mermaid
sequenceDiagram
    autonumber
    participant K8s as K8s API / Informer
    participant W as watcher.Watcher
    participant H as vipEventHandler (main.go)
    participant HC as healthcheck.Engine
    participant M as reconciler.Manager / vipReconciler
    participant RC as routeCoordinator
    participant ST as status.Updater
    participant DB as store.Store (bbolt)
    participant DP as dataplane.VPP
    participant VPP as VPP LB binary API
    participant R as routing.FRR
    participant RO as rollout.Coordinator

    Note over W,DB: 起動: StartWithInitialSync → WaitForCacheSync → cleanupStaleLastConfigs → Release gate
    K8s->>W: Add/Update VirtualIP (spec 変更)
    W->>H: OnVIPUpdate(vip)
    H->>HC: UpdateVIP(vip) または StopVIP(key)
    H->>ST: UpdateHealthCheckCondition(HealthCheckReady)
    H->>M: OnVIPUpdate(vip)
    M->>M: vipReconciler を生成/更新 → triggerReconcile
    M->>RO: RunExclusive("vip-address/<addr>") (破壊的変更時)
    M->>DB: SavePendingConfig(spec)
    M->>RC: prepareAddressChange / BeginAddressDrain
    RC->>R: WithdrawVIP(address)
    M->>DP: ApplyVIP(vip, healthyBackends)
    DP->>VPP: LbVipDump / LbAsDump / LbAddDelVip / LbAddDelAs
    DP-->>M: result
    M->>DB: CommitLastConfig(spec)
    M->>RC: SetServing / FinishDrain
    RC->>R: AnnounceVIP(address) (健全 backend あり)
    M->>ST: UpdateVIPStatus(healthyBackends, conditions)

    Note over HC,M: ヘルスプローブの状態遷移
    HC->>HC: probe → handleResult (rise/fall) → SaveHealthState
    HC->>M: OnHealthChange(vipKey) → triggerReconcile
    M->>DP: ApplyVIP(vip, healthyBackends)
    M->>RC: SetServing(hasHealthy)
    M->>ST: UpdateVIPStatus(...)

    Note over K8s,R: 削除
    K8s->>W: Delete / DeletionTimestamp
    W->>H: OnVIPDelete(vip)
    H->>HC: StopVIP(key)
    H->>M: OnVIPDelete(vip)
    M->>RC: Delete(key, address)
    RC->>R: WithdrawVIP(address)
    M->>DP: RemoveVIP(vip)
    DP->>VPP: LbVipDump / LbAddDelVip(IsDel=true)
    M->>DB: DeleteLastConfig / DeletePendingConfig / DeleteHealthStatesForVIP
```

## ヘルス変化とステータス更新の位置付け

- **ヘルス変化**は `healthcheck.Engine.handleResult` で rise/fall の閾値を
  満たした後にのみ発生します。永続化された health record がコールバックより
  先に書かれ、コールバックは既存の VIP 別 reconciler に
  `triggerReconcile` をシグナルするだけで、VPP を直接 programming しません。
  reconciler が `healthyBackends` を再計算し、`ApplyVIP` で希望する backend
  集合全体を適用してから route と status を更新します。
- **ステータス更新**は 2 箇所で行われます：
  - `vipEventHandler` が `UpdateHealthCheckCondition` で
    `HealthCheckReady` を書きます。
  - `vipReconciler.reconcileApplied` が成功時および各失敗分岐（persist 失敗、
    address 変更失敗、drain 失敗、apply 失敗、commit 失敗、tuning-drift 修復
    の失敗/block）で `UpdateVIPStatus` により `Serving`、
    `DataPlaneReady`、`RouteAdvertised` を書きます。
  `status.Updater.UpdateVIPStatus` は競合時リトライし、stale な
  UID/generation/削除中オブジェクトの更新をスキップし、`agent.statusTTL` から
  求めた `ttlSeconds` でこの Agent の `AgentStatus` を upsert し、healthy
  backend bitmap を作成し、`RefreshAggregateStatus` を呼んで fresh な Agent
  観測から集約 `Serving`、`RouteAdvertised`、`DataPlaneReady` condition を
  計算します。Operator も `--agent-status-ttl` と
  `--agent-status-prune-interval` を使って集約 status の更新と期限切れ Agent
  観測の prune を行います。

## コントリビューター向けメモ

- `reconcileApplied` の順序を維持してください：pending config は外部副作用の
  前に永続化し、last-applied config は `ApplyVIP` 成功後にのみ commit し、
  route は破壊的な dataplane 変更の前に drain し、dataplane と route 状態が
  安全になってから再 announce します。
- 破壊的更新には VIP address 変更、有効な VPP 属性変更（encap、DSCP、
  service type、flow-table length）、retained VIP の tuning-drift 再作成が
  含まれます。rollout key は常に address 単位（`vip-address/<address>`）です。
- VPP の転送に影響するフィールドを追加する場合は、必要に応じて
  `internal/agent/dataplane/vpp.go` の `effectiveVIPAttributes`、
  `vipDetailsMatchDesired`、`NeedsDrainForVIPUpdate`、
  `detectTuningDrifts` を更新し、`dataplane_test.go`、
  `v2_reconciler_test.go`、`cmd/arcalb-agent/main_test.go` にテストを追加
  してください。
- watcher は status のみの更新を無視します。status 書き込みで Agent を起こす
  ことを前提にしないでください。
