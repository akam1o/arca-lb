# Legacy v1 Components and Deprecation Plan

[English](./legacy-components.md) | [日本語](./legacy-components.ja.md)

This document inventories the legacy v1 Controller, REST API v1, gRPC config
sync, and legacy VPP Syncer code still present in the repository, separates
them from the current v2 Operator + Agent CRD path, and defines a concrete
compatibility and removal plan. It is documentation-only; no code is changed by
this review.

## v0.27.0 and v1.0.0 distribution and support status

- The legacy v1 Controller (`cmd/arcalb-controller`), REST API v1, gRPC
  `ConfigSync` and legacy v1 Agent packages are **not shipped** in v0.27.0
  release packages or container images and are **not supported** for new or
  upgraded production deployments, including v1.0.0.
- Release packages ship `arcalb-controller-v2` + `arcalbctl` (Controller
  package) and the v2 `arcalb-agent` (Agent package). Images are built for
  Operator, Controller v2 and Agent v2 only.
- Legacy source remains in the repository for historical tests and migration
  reference. `make build` may still produce a local `bin/arcalb-controller` for
  those tests, but it is not a release artifact and receives no new features or
  security fixes.
- New installations should use Controller v2 (recommended) or the Kubernetes
  CRD/Operator path. Existing legacy v1 deployments must migrate to Controller
  v2 using snapshot import/Agent migration before claiming v1.0.0 support.
- The old v0.9/v0.10 removal plan below is historical; actual source removal
  requires a future major-version decision and deprecation notice.

## v0.16 Controller (new, separate from legacy v1)

The v0.16 Controller (`cmd/arcalb-controller-v2`, `internal/controller/v2/**`,
`internal/controller/store/**`, `pkg/controllerapi/v1`) is a new implementation
with a dedicated arca-lb etcd backend and mTLS Agent stream. It is separate
from the legacy v1 Controller described below; see
[Controller, Storage Interface and Dedicated etcd](./controller-v2.md).

## Current v2 path (supported)

The supported deployment path is the Kubernetes CRD/Operator/Agent stack:

- `cmd/operator/main.go` and `internal/operator/**` (VirtualIP controller and
  optional admission webhook)
- `api/v1alpha1/**` and `config/crd/bases/**`
- `cmd/arcalb-agent/main.go`
- `internal/agent/watcher/**` (informer-based VirtualIP watch)
- `internal/agent/config/v2_config.go` and `internal/agent/config/yaml.go`
  (`LoadV2Config`; `yaml.go` is the strict YAML helper shared with v1 config)
- `internal/agent/dataplane/**` (`DataPlane` interface, VPP and Noop
  implementations)
- `internal/agent/reconciler/v2_reconciler.go` (per-VIP v2 reconciler)
- `internal/agent/healthcheck/v2_engine.go`, `v2_prober.go`,
  `probe_target.go`, `tls_config.go` (v2 health engine and probers)
- `internal/agent/routing/**` (v2 FRR/Noop router)
- `internal/agent/rollout/**` (Lease-based rollout coordination)
- `internal/agent/status/**` (VirtualIP status updater and aggregation)
- `internal/agent/store/**` (bbolt store for v2 agent state)
- `internal/virtualip/validation/**`
- `internal/pkg/otel/**`
- `config/manager/manager.yaml`, `config/agent/daemonset.yaml`,
  `config/agent-no-frr/daemonset.yaml`, `config/rbac/**`
- `deploy/docker/Dockerfile.operator`, `deploy/docker/Dockerfile.agent`,
  `deploy/config/agent.example.yaml`
- `deploy/kubernetes/README.md` (explicitly says v1 controller/gRPC manifests
  were removed and must not be deployed for v2)

## Legacy v1 inventory

### Controller binary and configuration

| Path | What it is | References / callers |
|------|------------|----------------------|
| `cmd/arcalb-controller/main.go` | Legacy v1 controller entrypoint: loads controller config, opens etcd/MySQL datastore, starts REST API v1 and gRPC ConfigSync servers | Built by `Makefile` target `build` (`CONTROLLER_BIN := bin/arcalb-controller`, `go build ./cmd/arcalb-controller`); default config path `deploy/config/controller.yaml` |
| `cmd/arcalb-controller/main_test.go` | Tests for controller startup/shutdown | Unit tests only |
| `deploy/config/controller.yaml` | Development default controller config (`server`, `datastore`, `grpc`, `log`) | Loaded by `cmd/arcalb-controller` and `cmd/arcalb-controller/main_test.go` |
| `internal/controller/config/**` (`config.go`, `yaml.go`, tests) | Controller config schema, defaults, secret-file loading, validation, `ToDataStoreConfig` | Imported by `cmd/arcalb-controller`, `internal/controller/api`, `internal/controller/grpc`, and `test/integration/controller_agent_test.go` |
| `internal/controller/api/**` (`server.go`, `vip_handlers.go`, `backend_handlers.go`, `errors.go`, tests) | REST API v1 server (`/healthz`, `/readyz`, `/api/v1/vips`, `/api/v1/backends`, `/api/v1/revision`) | Imported by `cmd/arcalb-controller`; tested by `internal/controller/api/*_test.go`; exercised over HTTP by `test/integration/e2e_test.go` |
| `internal/controller/auth/**` (`api_key.go`, tests) | REST/gRPC API key comparison | Imported by `internal/controller/api` and `internal/controller/grpc` |
| `internal/controller/grpc/**` (`server.go`, `auth.go`, `sync_service.go`, tests) | gRPC `ConfigSync` server (`GetConfig`, `WatchConfig`, `RegisterAgent`, `Heartbeat`) | Imported by `cmd/arcalb-controller` and `test/integration/controller_agent_test.go`; uses generated `pkg/grpc` |

### Legacy protocol definitions and generated code

| Path | What it is | References / callers |
|------|------------|----------------------|
| `api/openapi/openapi.yaml` | OpenAPI 3.0.3 specification for Controller REST API v1 | No Go callers; documentation/artifact only |
| `api/proto/config.proto`, `api/proto/sync.proto` | Protobuf definitions for `arcalb.v1` `ConfigSync` | Input to `Makefile` `proto` target (`PROTO_SRC := api/proto`, `PROTO_OUT := pkg/grpc`) |
| `pkg/grpc/*.pb.go`, `pkg/grpc/*_grpc.pb.go` | Generated Go protobuf/gRPC code | Imported by `internal/controller/grpc` and legacy `internal/agent/grpc/client.go` (and their tests) |

### Legacy agent packages

| Path | What it is | References / callers |
|------|------------|----------------------|
| `internal/agent/vpp/**` (`connection.go`, `lb.go`, `sync.go`, `sync_test.go`) | Legacy VPP `Connection`, `LBManager`, and `Syncer` using `internal/common/models` | `NewSyncer` is only called from `internal/agent/vpp/sync_test.go`; `vpp.Connection` is imported by `internal/agent/shutdown/handler.go` (the package-level coupling that must be removed before deleting `internal/agent/vpp`); `connection.go`/`lb.go`/`sync.go` import legacy `internal/agent/config` |
| `internal/agent/grpc/**` (`client.go`, `auth.go`, tests) | Legacy gRPC ConfigSync agent client | Imported only by `internal/agent/shutdown/handler.go` and its own tests; imports `pkg/grpc`, legacy `internal/agent/config`, `internal/common/models` |
| `internal/agent/reconciler/reconciler.go`, `reconciler_test.go` | Legacy v1 `Reconciler` (`VPPSyncer`, `HealthCheckManager` interfaces) | Imported only by `internal/agent/shutdown/handler.go` and tests; imports `internal/agent/state`, legacy `internal/agent/config`, `internal/common/models` |
| `internal/agent/frr/**` (`manager.go`, `static_route.go`, `vtysh.go`) | Legacy v1 FRR `Manager` tied to v1 health states | Imported only by `internal/agent/shutdown/handler.go`; imports legacy `internal/agent/config` and legacy `healthcheck` types |
| `internal/agent/metrics/**` (`collectors.go`, `registry.go`, `server.go`) | Legacy v1 metrics server/collectors | Imported only by `internal/agent/shutdown/handler.go`; imports legacy `internal/agent/config` and legacy `healthcheck` types |
| `internal/agent/state/**` (`manager.go`, tests) | Legacy v1 state manager | Imported only by legacy `internal/agent/reconciler/reconciler.go` and tests |
| `internal/agent/shutdown/handler.go` | Legacy graceful-shutdown handler for v1 components | No production callers (`cmd/arcalb-agent` has its own `shutdownAgent` closure), but it is compiled by `go test ./...` and imports `internal/agent/vpp`, `internal/agent/grpc`, `internal/agent/frr`, `internal/agent/metrics`, legacy `internal/agent/reconciler`, and legacy `healthcheck.Manager` |
| `internal/agent/config/config.go`, `config_test.go` | Legacy v1 agent `Config` (`agent`, `controller`, `vpp`, `frr`, `health_check`, `log`, `metrics`) and `LoadConfig` | Not called by `cmd/arcalb-agent` (which uses `LoadV2Config`); imported by legacy `internal/agent/vpp`, `grpc`, `frr`, `metrics`, `reconciler`, `healthcheck/manager.go`, and tests. `internal/agent/config/yaml.go` is shared with v2 and must stay. |
| Legacy files in `internal/agent/healthcheck/**` (`manager.go`, `callback.go`, `state.go`, `worker.go`, `job.go`, `prober.go`, `http_prober.go`, `tcp_prober.go`, `ping_prober.go`, `tls_hello_prober.go`, and their tests) | Legacy v1 health check `Manager` and probers using `internal/common/models` | `healthcheck.Manager` is imported by `internal/agent/shutdown/handler.go`; legacy probers/state are used by legacy FRR/metrics/shutdown and tests. The v2 engine shares the package with `v2_engine.go`, `v2_prober.go`, `probe_target.go`, and `tls_config.go`. |

### Tests and build/docs references

| Path | What it is | References / callers |
|------|------------|----------------------|
| `test/integration/controller_agent_test.go` | Integration test (`//go:build integration`) starting the legacy gRPC server with etcd | Imports `internal/controller/config`, `internal/controller/grpc`, `internal/common/datastore`, `internal/common/models` |
| `test/integration/e2e_test.go` | Integration test (`//go:build integration`) calling REST API v1 at `http://localhost:8080` (`/api/v1/vips`, `/api/v1/backends`, `/api/v1/revision`) | Uses `internal/common/models`; assumes legacy controller running |
| `Makefile` | `build` target builds `bin/arcalb-controller`; `proto` target generates `pkg/grpc` from `api/proto` | Build/packaging only |
| `docs/configuration.md`, `docs/configuration.ja.md` | "Controller Secret Files" section documents legacy controller `server.api_key_file`, `grpc.api_key_file`, `datastore.mysql.password_file` | Legacy-only section |
| `docs/api.md`, `docs/api.ja.md` | Mention "REST/legacy surfaces" in terminology; otherwise document v2 CRD | Legacy mention only |
| `README.md`, `README.ja.md` | `make proto` documented as "(v1)"; API Reference link says "and REST API (v1)" | Legacy mention only |
| `deploy/kubernetes/README.md` | States v1 controller/gRPC manifests are removed and must not be deployed | v2 deployment guidance |

### Legacy-only vs shared

- **Legacy-only (no v2 runtime dependency):** `cmd/arcalb-controller`,
  `internal/controller/**`, `api/openapi/**`, `api/proto/**`, `pkg/grpc/**`,
  `deploy/config/controller.yaml`, `internal/agent/vpp/**`,
  `internal/agent/grpc/**`, `internal/agent/frr/**`,
  `internal/agent/metrics/**`, `internal/agent/state/**`,
  `internal/agent/shutdown/**`, legacy `internal/agent/config/config.go`,
  legacy `internal/agent/reconciler/reconciler.go`, and the legacy
  `healthcheck` files listed above.
- **Shared package with v2 code (do not delete wholesale):**
  `internal/agent/config` (keep `v2_config.go` and `yaml.go`),
  `internal/agent/reconciler` (keep `v2_reconciler.go`),
  `internal/agent/healthcheck` (keep v2 engine/probers and shared helpers).
- **v2-only runtime path:** Operator and Agent CRD watcher/reconciler,
  `internal/agent/dataplane`, `internal/agent/routing`,
  `internal/agent/rollout`, `internal/agent/status`,
  `internal/agent/store`, `internal/virtualip/validation`.

## Shutdown package coupling

`internal/agent/shutdown/handler.go` is a leftover v1 shutdown orchestrator. It
has no production caller in the v2 agent (`cmd/arcalb-agent/main.go` implements
`shutdownAgent` directly), but because it lives in the module it is compiled
and imported by `go test ./...` / `go build ./...`. Its `Components` struct
holds `*vpp.Connection`, `*grpc.Client`, `*reconciler.Reconciler`,
`*healthcheck.Manager`, `*frr.Manager`, and `*metrics.Server`. In particular,
`internal/agent/shutdown` imports `internal/agent/vpp`, so `internal/agent/vpp`
cannot be removed while this file exists.

Before removing `internal/agent/vpp`, do one of the following as an explicit
prerequisite step:

1. Delete `internal/agent/shutdown/handler.go` (and the now-empty package) if
   the v2 agent does not need a reusable shutdown helper; or
2. Rewrite it against v2 types (`dataplane.DataPlane`, `routing.Router`,
   `reconciler.Manager`, `healthcheck.Engine`, `rollout.Coordinator`) and drop
   all legacy imports.

Also note that `internal/agent/healthcheck` mixes v1 and v2 in one package:
removing the legacy `Manager`/probers requires deleting the v1 files while
keeping `v2_engine.go`, `v2_prober.go`, `probe_target.go`, and `tls_config.go`
(and `validateProbeTarget`/`tcpProbeAddress` are used by both, so split or keep
them with the v2 code). `internal/agent/config/config.go` can be deleted once
legacy `vpp`, `grpc`, `frr`, `metrics`, `reconciler`, and `healthcheck/manager.go`
no longer import it; `yaml.go` remains required by `v2_config.go`.

## Compatibility commitment

For the v0.8.x line:

- The v2 Operator + Agent CRD path is the only supported path for new
  deployments and the only path receiving new features.
- Legacy v1 code remains in the repository and build for source compatibility
  during v0.8.x, but it is **deprecated**. It receives only critical bug and
  security fixes; no new features, no new REST/gRPC endpoints, and no schema
  changes are planned.
- The legacy REST API v1 (`/api/v1/*`) and gRPC `ConfigSync` wire behavior is
  frozen as-is for v0.8.x. There is no compatibility guarantee across v0.9+
  once the deprecation steps below begin.
- There is no data migration path from the legacy controller datastore
  (etcd/MySQL) to `VirtualIP` CRDs. Users still on v1 must recreate their VIP
  definitions as `VirtualIP` resources and migrate to the Operator + Agent
  before removal.
- Existing integration tests for legacy components remain in the tree and
  should keep passing (`go test -tags=integration ./test/integration/...`)
  until their removal step.

## Deprecation and removal plan

The target is to remove legacy v1 code before v1.0.0, with v0.10.0 as the
concrete removal target.

### v0.8.x — mark deprecated, freeze

1. Document the legacy inventory and deprecation in this file, release notes,
   and the configuration/API docs (mark the Controller Secret Files section as
   legacy v1).
2. Keep `make build` producing `arcalb-controller` during v0.8.x only if
   downstream packaging still needs it; add a release note that the binary is
   deprecated and will stop being shipped in v0.9.
3. Do not add new features or fix non-critical bugs in
   `cmd/arcalb-controller`, `internal/controller/**`, `api/openapi/**`,
   `api/proto/**`, `pkg/grpc/**`, `internal/agent/vpp/**`, or the other legacy
   agent packages.
4. Keep the legacy integration tests (`test/integration/*.go`) and unit tests
   in place; they are the safety net until removal.
5. Announce the migration expectation: v1 datastore state is not migrated;
   recreate VIPs as `VirtualIP` CRDs.

### v0.9.x — stop shipping, resolve coupling, remove from docs/build

1. Remove `bin/arcalb-controller` from release artifacts and from the default
   `make build` target (keep the source temporarily only if a documented
   deprecation window is still needed).
2. Remove the legacy controller configuration section from
   `docs/configuration.md`/`.ja.md` and the "REST API (v1)" wording from
   `README.md`/`.ja.md` and `docs/api.md`/`.ja.md`.
3. Resolve the `internal/agent/shutdown` coupling described above (delete the
   package or rewrite it for v2) and remove its legacy imports.
4. Remove the legacy agent packages that have no v2 callers:
   `internal/agent/vpp/**`, `internal/agent/grpc/**`, `internal/agent/frr/**`,
   `internal/agent/metrics/**`, `internal/agent/state/**`,
   `internal/agent/config/config.go` + `config_test.go`, legacy
   `internal/agent/reconciler/reconciler.go` + its test, and legacy
   `internal/agent/healthcheck` files + their tests (keeping v2 files).
5. Remove `api/openapi/**`, `api/proto/**`, `pkg/grpc/**`, the `make proto`
   target, and `deploy/config/controller.yaml`.
6. Keep the legacy controller source/tests only until v0.10.0 unless step 1
   already removed the binary; in either case do not ship it in releases.

### v0.10.0 — removal target

1. Delete `cmd/arcalb-controller/**` and `internal/controller/**` (API v1,
   gRPC server, auth, config, tests).
2. Delete the legacy integration tests (`test/integration/e2e_test.go`,
   `test/integration/controller_agent_test.go`) or replace them with v2
   Operator/Agent integration coverage; ensure `test/integration` no longer
   imports `internal/controller/**` or `pkg/grpc`.
3. Remove remaining Makefile variables/targets referencing the controller or
   proto generation (`CONTROLLER_BIN`, controller build line, `PROTO_SRC`,
   `PROTO_OUT`, `proto` target).
4. Remove all remaining legacy references from docs and deployment manifests;
   verify `go build ./...` and `go test ./...` pass with no legacy packages.
5. Publish a final removal note stating that v1 Controller, REST API v1, gRPC
   ConfigSync, legacy VPP Syncer, and legacy agent packages are gone, and that
   the v2 CRD/Operator/Agent stack is the only supported interface.
