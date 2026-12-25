# Agent Update Flow (v2)

[English](./agent-update-flow.md) | [日本語](./agent-update-flow.ja.md)

This document traces how a `VirtualIP` change travels from the Kubernetes API
server through the v2 agent to the VPP load-balancer binary API and FRR. It is
written for contributors who need to modify or debug the agent update path.
Every symbol and file name below matches the current implementation.

## Component map

| File / package | Key symbols | Responsibility |
|----------------|-------------|----------------|
| `cmd/arcalb-agent/main.go` | `run`, `vipEventHandler`, `cleanupStaleLastConfigs`, `cleanupRetainedVIP` | Process wiring, initial sync, stale cleanup, event handler bridge, HTTP health/metrics server |
| `internal/agent/watcher/watcher.go` | `Watcher`, `StartWithInitialSync`, `eventHandler`, `initialSyncEventGate` | Informer-based VirtualIP watch, event coalescing, initial-sync gate |
| `internal/agent/healthcheck/v2_engine.go` | `Engine`, `UpdateVIP`, `StopVIP`, `HealthyBackends`, `handleResult` | Per-VIP probe scheduling, worker pool, rise/fall state, health-change callback |
| `internal/agent/reconciler/v2_reconciler.go` | `Manager`, `vipReconciler`, `routeCoordinator`, `reconcileApplied`, `handleDelete` | One goroutine per VIP, drain/rollout planning, dataplane/route/status sequencing, safety-net ticker |
| `internal/agent/dataplane/vpp.go` | `VPP`, `ApplyVIP`, `RemoveVIP`, `RecreateVIP`, `reconcileBackendsLocked` | VPP LB binary API programming and retained-VIP state adoption/verification |
| `internal/agent/routing/frr.go` | `FRR`, `AnnounceVIP`, `WithdrawVIP` | Node-local static VIP routes via `vtysh` |
| `internal/agent/rollout/lease.go` | `Coordinator`, `RunExclusive` | Cluster-wide Kubernetes Lease serialization for disruptive changes |
| `internal/agent/status/updater.go` | `Updater`, `UpdateVIPStatus`, `UpdateHealthCheckCondition`, `RefreshAggregateStatus` | Per-agent VirtualIP status and aggregate conditions |
| `internal/agent/store/store.go` | `Store`, `SavePendingConfig`, `CommitLastConfig`, `SaveHealthState` | bbolt persistence for health state, pending config, last-applied config |

## Startup and wiring

`run()` in `cmd/arcalb-agent/main.go` constructs and connects the components in
this order:

1. **Configuration**: `agentconfig.LoadV2Config(configPath)` (path from
   `--config`, then `ARCA_AGENT_CONFIG`, then `/etc/arca-lb/agent.yaml`).
2. **Store**: `store.Open(cfg.Agent.StorePath)` opens the bbolt database.
3. **Data plane**: `dataplane.New(cfg.DataPlane.Type, dataplane.Config{VPP: cfg.DataPlane.VPPConfig})`.
   For `vpp`, `NewVPP` calls `connectVPP`, which retries `govpp.Connect` until
   `connect_timeout` using `reconnect_interval`. For `noop`, `NewNoop`.
4. **Router**: `routing.NewFRR` only when `routing.enabled` is true and
   `routing.type` is `frr`; otherwise `routing.NewNoop`.
5. **Status updater**: `agentstatus.NewUpdater` with `agent.id` and
   `agent.statusTTL`.
6. **Rollout coordinator**: `agentrollout.New` when `rollout.enabled` is true.
7. **Health check engine**: `healthcheck.NewEngine` with worker count, max
   concurrent checks, default timeout, the store, and a nil callback.
8. **Reconciler manager**: `reconciler.NewManager(dp, router, st, hcEngine,
   cfg.Agent.ReconcileInterval, logger)`. The interval becomes both the per-VIP
   safety-net ticker and the route-coordinator verification interval.
   `SetStatusUpdater`, `SetTuningDriftConfig`, and `SetRolloutCoordinator` wire
   the remaining collaborators.
9. **Health callback**: `hcEngine.SetCallback` forwards state transitions to
   `reconMgr.OnHealthChange(vipKey)`.
10. **Start**: `hcEngine.Start(ctx)`, `reconMgr.Start(ctx)`, then create the
    `vipEventHandler`, watcher, and HTTP server.

## Initial sync and stale cleanup

The watcher is started through
`w.StartWithInitialSync(ctx, afterSync)`:

1. `StartWithInitialSync` creates a controller-runtime cache with
   `SyncPeriod: kubernetes.resyncInterval`, gets the `VirtualIP` informer, and
   installs an `eventHandler` wrapped by `initialSyncEventGate` when `afterSync`
   is non-nil.
2. While the gate is closed, informer Add/Update/Delete events are buffered
   (keyed by `namespace/name`, with Add/Update coalescing).
3. After `WaitForCacheSync`, `listCurrent` reads the synced cache and invokes
   `afterSync`, which calls `cleanupStaleLastConfigs(syncCtx, st, dp, router,
   rolloutCoordinator, currentVIPs, logger)`.
4. `cleanupStaleLastConfigs` loads all `last_config` and `pending_config`
   entries from the store. It builds maps of current VIPs, skipping terminating
   VIPs (`DeletionTimestamp` set) and invalid specs (validation failure is
   logged and the retained state for that key is preserved).
5. For each retained config it decides whether the dataplane state is stale:
   - Same key with a valid current VIP and `sameRetainedVIPIdentity`
     (address, port, protocol, encap type, DSCP) → keep it.
   - Same key with an invalid current VIP → preserve retained state until a
     valid spec arrives.
   - Otherwise `cleanupRetainedVIP` runs, serialized through the rollout
     coordinator when enabled. It withdraws the route when the retained address
     is not used by any current valid VIP (`withdrawRoute`), calls
     `dp.RemoveVIP`, deletes the last-applied or pending store entry, and
     deletes health states only when the key no longer exists.
6. On success the callback calls `healthState.SetReady(true)`, closes
   `watcherSyncedCh`, and `initialSyncGate.Release()` delivers buffered events
   (and any events that arrived during cleanup) to the normal handler.

The HTTP server starts **before** initial sync, so `/health`, `/livez`, and
`/readyz` are reachable while cleanup runs. `/readyz` returns 503 until
`healthState.SetReady(true)`.

## Watcher → `vipEventHandler`

`internal/agent/watcher/watcher.go` translates informer callbacks:

- `OnAdd`: a VIP with a deletion timestamp calls `OnVIPDelete`; otherwise
  `OnVIPUpdate`.
- `OnUpdate`: deletion timestamp → `OnVIPDelete`; updates where
  `sameObservedSpec` (same `Generation` and semantic-equal `Spec`) hold are
  ignored so status-only updates do not trigger reconciliation; otherwise
  `OnVIPUpdate`.
- `OnDelete`: unwraps tombstones and calls `OnVIPDelete`.

`vipEventHandler` in `cmd/arcalb-agent/main.go`:

- `OnVIPUpdate` computes `healthcheck.KeyForVIP(vip)`, validates dataplane
  fields with `vipvalidation.ValidateDataPlane(vip)` (invalid updates are logged
  and ignored), then:
  - if `vip.Spec.HealthCheck != nil`, calls `hcEngine.UpdateVIP(vip)`; on error
    it stops that VIP's checks, records a `HealthCheckReady=False`
    (`InvalidHealthCheck`) condition, and still forwards to the reconciler;
    on success it records `HealthCheckReady=True` (`Configured`);
  - if there is no health check, calls `hcEngine.StopVIP(vipKey)` and records
    `HealthCheckReady=True` (`Disabled`);
  - finally calls `reconciler.OnVIPUpdate(vip)`.
- `OnVIPDelete` calls `hcEngine.StopVIP(vipKey)` and
  `reconciler.OnVIPDelete(vip)`.
- `updateHealthCheckCondition` writes the condition through the status updater
  (`UpdateHealthCheckCondition`).

Note that the health check engine is updated **before** the reconciler is
triggered, so the first reconcile after an update may see backends still in
`unknown` state until the first probe completes.

## Health check engine → reconcile trigger

`healthcheck.Engine` (`internal/agent/healthcheck/v2_engine.go`):

- `UpdateVIP` / `startVIPLocked` validates the runtime health check spec,
  builds a `V2Prober` (`newProberFromSpec`), initializes per-backend state
  (`unknown`, or restored from the store via `LoadHealthState`), and starts one
  `scheduleProbes` goroutine per VIP.
- Schedulers enqueue `probeJob` items; workers run `Prober.Probe` under the
  probe timeout; `processResults` calls `handleResult`.
- `handleResult` applies rise/fall hysteresis, persists state with
  `SaveHealthState`, and on a state change invokes the callback registered in
  `main.go`, which calls `reconMgr.OnHealthChange(vipKey)`.
- `Manager.OnHealthChange` finds the per-VIP reconciler and calls
  `triggerReconcile()`, waking the goroutine immediately.
- `HealthyBackends(vipKey, backends)` returns only backends whose state is `up`.
  In `vipReconciler.reconcile`, when a VIP has no health check, all
  `vip.Spec.Backends` are treated as healthy.

## Reconciler Manager and per-VIP reconciler

`reconciler.Manager` (`internal/agent/reconciler/v2_reconciler.go`):

- `OnVIPUpdate` stores the desired `VirtualIP` copy. If the key is currently
  deleting, the update is kept in `pendingRecreates`; otherwise it creates a
  `vipReconciler` (if absent), starts `go vr.run(m.ctx)`, and calls
  `vr.update(desired)`, which sets `current` and signals `reconcileCh`.
- `OnVIPDelete` moves the reconciler from `vips` to `deleting` and calls
  `vr.markDeleted(vip)`; cleanup is retried every second until it succeeds,
  then `onVIPReconcilerStopped` either starts a pending recreate or removes the
  entry.
- `vipReconciler.run` selects on context/stop, delete events, delete retry
  timers, `reconcileCh`, and a safety-net `time.Ticker` whose period is
  `agent.reconcileInterval`.

### Reconcile path

`vipReconciler.reconcile(ctx)`:

1. Reads `current`; returns if nil. Starts an OpenTelemetry span named
   `reconcile` from tracer `arca-lb/agent/reconciler`.
2. Computes `healthyBackends` from `healthTracker.HealthyBackends` (or all spec
   backends when there is no health check) and `hasHealthy`.
3. Calls `planVIPUpdate(ctx, vip)`:
   - `routes.pendingAddressChange` detects an address change.
   - `needsDrainForVIPUpdate` uses the optional
     `dataplane.VIPUpdateDrainChecker` (`VPP.NeedsDrainForVIPUpdate` compares
     effective VIP attributes from the last-applied VIP).
   - `needsDrainForRetainedVIP` uses the optional
     `dataplane.RetainedVIPDrainChecker` (`VPP.NeedsDrainForRetainedVIP`
     inspects cached/live VPP state).
   - A disruptive change produces rollout keys `vip-address/<address>` and
     `drainBeforeApply=true`.
4. If rollouts are enabled and keys are non-empty, `runExclusiveRollouts` calls
   `rollout.Coordinator.RunExclusive` for each key (Kubernetes Lease) before
   entering `reconcileApplied`; otherwise `reconcileApplied` runs directly.
5. `reconcileApplied` sequences the side effects:
   - `persistPendingConfig` → `Store.SavePendingConfig` before any external
     side effect.
   - `routes.prepareAddressChange` withdraws a previous address route if the
     VIP address changed.
   - If `drainBeforeApply`: `routes.BeginAddressDrain` withdraws the shared
     address route and records a drain owner, then sleeps
     `TuningDriftConfig.DrainDuration` when healthy backends exist.
   - **Data plane**: `vr.dp.ApplyVIP(ctx, vip, healthyBackends)` (see below).
     On failure the route is withdrawn/released and
     `Serving`/`DataPlaneReady` conditions are set to failure.
   - `commitLastConfig` → `Store.CommitLastConfig` (writes `last_config` and
     clears `pending_config`), then `setLastAppliedVIP`.
   - `dataplaneTuningDrifts` queries `dataplane.TuningDriftReporter`; if
     retained VIP tuning drift is present and policy is `rolling_recreate`,
     `repairTuningDrift` drains the route, sleeps, calls
     `dataplane.VIPRecreator.RecreateVIP`, and releases the drain.
   - **Route**: `routes.SetServing(ctx, key, address, hasHealthy)`, then
     `routes.FinishDrain` if a drain was held.
   - **Status**: `statusUpdater.UpdateVIPStatus` with
     `servingCondition`, `dataPlaneAppliedCondition`, and
     `routeAdvertisedCondition` (or failure-specific conditions).
   - Logs `VIP reconciled`.

### Route coordinator

`routeCoordinator` tracks per-address `serving` VIPs and one `advertised` flag
so multiple VIPs sharing an address only announce/withdraw the route once. It
also re-verifies an advertised route after `routeVerificationInterval` by
calling `router.AnnounceVIP` again (idempotent replay). `BeginDrain` /
`BeginAddressDrain` hold a drain owner so concurrent updates cannot re-announce
the address until `FinishDrain`.

### Delete path

`vipReconciler.handleDelete(ctx, vip)`:

1. Starts an OTel span named `delete`.
2. Calls `routes.Delete` **before** removing dataplane state so traffic stops
   before the VPP VIP disappears.
3. Calls `vr.dp.RemoveVIP(ctx, vip)`.
4. If both succeed, deletes `last_config`, `pending_config`, and health states
   for the key. If either fails, local state is preserved and the goroutine
   retries every second.

### Periodic safety net

Every `agent.reconcileInterval`, each `vipReconciler` runs `reconcile` even
without an event. This repairs missed watch events and re-verifies VPP cached
state when `dataplane.vpp.state_verification_interval` has elapsed. The route
coordinator also replays advertised routes on the same interval.

## Data plane: VPP `ApplyVIP` and friends

`dataplane.DataPlane` (`internal/agent/dataplane/interface.go`) is implemented
by `VPP` and `Noop`. In the v2 reconciler path the calls are:

- **`VPP.ApplyVIP(ctx, vip, healthyBackends)`**:
  1. Locks `v.mu`; computes `effectiveVIPAttributes` (address, port, protocol,
     encap type, DSCP, service type, flow-table length) and checks
     `failOnAllBackendsDown`.
  2. If a cached `vipEntry` exists: compares effective attributes. On mismatch,
     `deleteCachedVIPForAttributeChangeLocked` looks up the live VIP with
     `LbVipDump` (`lookupVIPLocked`) and deletes it with `LbAddDelVip`
     (`IsDel: true`), then clears the cache. If attributes match and
     `state_verification_interval` has elapsed, `refreshCachedVIPLocked` dumps
     the live VIP (`LbVipDump`) and backends (`LbAsDump`), deletes/recreates if
     the live VIP is missing or has stale attributes, and records tuning drift
     from `FlowTableLength`.
  3. If no cached VIP exists, `adoptExistingVIPLocked` looks up a retained VIP
     in VPP (`LbVipDump`). Matching retained VIPs are adopted and their
     backends dumped (`LbAsDump`); mismatched retained VIPs are deleted and
     re-added.
  4. New VIPs are created with `addVIPLocked` → `LbAddDelVip` (`IsDel: false`)
     with encap, DSCP, service type, target port, and flow-table length.
  5. `reconcileBackendsLocked` diffs the cached backend set against
     `healthyBackends`: removals use `removeBackendLocked` (`LbAddDelAs` with
     `IsDel: true`), additions use `addBackendLocked` (`LbAddDelAs` with
     `IsDel: false`). It fails if some operation failed or no desired backend
     was applied.
  6. Updates the cached VIP spec and `lastVerified`.
- **`VPP.RemoveVIP`**: uses the cached VIP if present, otherwise checks
  `LbVipDump`; deletes with `LbAddDelVip` (`IsDel: true`) and clears cache and
  tuning drift.
- **`VPP.RecreateVIP`**: used only by tuning-drift repair; deletes the VIP
  (`LbAddDelVip` delete), adds it again (`LbAddDelVip` add), and reconciles
  backends (`LbAddDelAs`). Failures are wrapped in `VIPRecreateError` with a
  stage and whether the old VIP is still present (`RouteSafeToRestore`).
- **`VPP.SetBackends`, `AddBackend`, `RemoveBackend`**: implemented on the
  interface and VPP/Noop, but the v2 reconciler does not call them; backend
  changes flow through `ApplyVIP` → `reconcileBackendsLocked`. They remain
  available for tests and other callers.
- **`VPP.Close`**: disconnects the govpp connection; the VIP configuration in
  VPP is left in place.

VPP API mapping summary:

| Operation | VPP binary API |
|-----------|----------------|
| Inspect VIP | `LbVipDump` |
| Dump backends | `LbAsDump` |
| Add/delete VIP | `LbAddDelVip` |
| Add/delete backend | `LbAddDelAs` |

## Sequence diagram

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

    Note over W,DB: Startup: StartWithInitialSync → WaitForCacheSync → cleanupStaleLastConfigs → Release gate
    K8s->>W: Add/Update VirtualIP (spec change)
    W->>H: OnVIPUpdate(vip)
    H->>HC: UpdateVIP(vip) or StopVIP(key)
    H->>ST: UpdateHealthCheckCondition(HealthCheckReady)
    H->>M: OnVIPUpdate(vip)
    M->>M: create/update vipReconciler → triggerReconcile
    M->>RO: RunExclusive("vip-address/<addr>") if disruptive
    M->>DB: SavePendingConfig(spec)
    M->>RC: prepareAddressChange / BeginAddressDrain
    RC->>R: WithdrawVIP(address)
    M->>DP: ApplyVIP(vip, healthyBackends)
    DP->>VPP: LbVipDump / LbAsDump / LbAddDelVip / LbAddDelAs
    DP-->>M: result
    M->>DB: CommitLastConfig(spec)
    M->>RC: SetServing / FinishDrain
    RC->>R: AnnounceVIP(address) when healthy
    M->>ST: UpdateVIPStatus(healthyBackends, conditions)

    Note over HC,M: Health probe state transition
    HC->>HC: probe → handleResult (rise/fall) → SaveHealthState
    HC->>M: OnHealthChange(vipKey) → triggerReconcile
    M->>DP: ApplyVIP(vip, healthyBackends)
    M->>RC: SetServing(hasHealthy)
    M->>ST: UpdateVIPStatus(...)

    Note over K8s,R: Delete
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

## Where health changes and status updates fit

- **Health changes** enter through `healthcheck.Engine.handleResult` only after
  rise/fall thresholds are met. The persisted health record is written before
  the callback fires, and the callback only signals the existing per-VIP
  reconciler (`triggerReconcile`); it does not program VPP directly. The
  reconciler recomputes `healthyBackends` and applies the full desired backend
  set through `ApplyVIP`, then updates routes and status.
- **Status updates** happen in two places:
  - `vipEventHandler` writes `HealthCheckReady` via
    `UpdateHealthCheckCondition`.
  - `vipReconciler.reconcileApplied` writes `Serving`, `DataPlaneReady`, and
    `RouteAdvertised` via `UpdateVIPStatus` on success and on each failure
    branch (persist failure, address change failure, drain failure, apply
    failure, commit failure, tuning-drift repair failure/block).
  `status.Updater.UpdateVIPStatus` retries on conflict, skips updates for stale
  UID/generation/deleting objects, upserts this agent's `AgentStatus` with
  `ttlSeconds` derived from `agent.statusTTL`, builds the healthy-backend
  bitmap, and calls `RefreshAggregateStatus` to compute aggregate `Serving`,
  `RouteAdvertised`, and `DataPlaneReady` conditions across fresh agent
  observations. The Operator also refreshes aggregate status and prunes expired
  agent observations using its `--agent-status-ttl` and
  `--agent-status-prune-interval` settings.

## Contributor notes

- Preserve the ordering in `reconcileApplied`: pending config is persisted
  before external effects, last-applied config is committed only after
  `ApplyVIP` succeeds, and routes are drained before disruptive dataplane
  changes and only re-announced after the dataplane and route state are safe.
- Disruptive updates include VIP address changes, effective VPP attribute
  changes (encap, DSCP, service type, flow-table length), and retained VIP
  tuning-drift recreates. Rollout keys are always address-scoped
  (`vip-address/<address>`).
- If you add a field that affects VPP forwarding, update
  `effectiveVIPAttributes`, `vipDetailsMatchDesired`, `NeedsDrainForVIPUpdate`,
  and `detectTuningDrifts` in `internal/agent/dataplane/vpp.go` as appropriate,
  then add tests in `dataplane_test.go`, `v2_reconciler_test.go`, and
  `cmd/arcalb-agent/main_test.go`.
- The watcher ignores status-only updates; do not rely on writing status to
  wake the agent.
