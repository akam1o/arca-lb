# arca-lb Development Environment

[English](./development.md) | [日本語](./development.ja.md)

This document explains how to set up the development environment for arca-lb.

## Requirements

### Required

- **Go**: 1.27.5 toolchain. The module language version is `go 1.27.0`, and CI/developer builds use the pinned `toolchain go1.27.5` from `go.mod`.
- **Git**: 2.0+
- **Make**: 3.0+
- **Kubernetes**: 1.28+ (for integration testing)
- **kubectl**: configured for dev cluster

### Optional

- **golangci-lint**: Code quality checks (`make lint` automatically runs `golangci-lint/v2` via `go run`)
- **controller-gen**: CRD and DeepCopy code generation
- **protoc**: Protocol Buffers compiler (for Controller v2 and legacy v1 gRPC code generation)
- **Docker**: 20.10+ (for container images)
- **kind**: Local K8s cluster for testing
- **VPP**: 25.10 (matching `go.fd.io/govpp v0.13.0` binapi) and **FRR** 10.x (with `mgmtd`) for the real data-plane lab

## Setup Steps

### 1. Clone the repository

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
```

### 2. Install dependencies

```bash
make deps
```

### 3. Install developer tools

#### controller-gen (required for CRD development)

```bash
make install-controller-gen
# or
go install sigs.k8s.io/controller-tools/cmd/controller-gen@latest
```

#### golangci-lint

`make lint` runs the pinned `golangci-lint/v2` version (`v2.16.0`) automatically via `go run`, so no separate installation is required.

#### protoc

```bash
# macOS
brew install protobuf

# Linux (Ubuntu/Debian)
sudo apt-get install protobuf-compiler

# Install plugins
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
```

### 4. Set up a dev Kubernetes cluster (optional)

```bash
# Using kind
kind create cluster --name arca-lb-dev

# Install CRDs
make manifests
kubectl apply -f config/crd/bases/
```

## Development Workflow

### 1. Change code

```bash
# Create a branch
git checkout -b feature/my-feature

# Edit code
# ...

# Format code
make fmt

# Run linters
make lint

# Run tests
make test
```

### 2. Update CRD types

When modifying `api/v1alpha1/types.go`:

```bash
# Regenerate CRD manifests
make manifests

# Regenerate DeepCopy methods
make generate

# Re-apply CRDs to the dev cluster
kubectl apply -f config/crd/bases/
```

### 3. Update Protocol Buffers

```bash
# Edit proto files:
#   api/proto/controller/v1/controller.proto (Controller v2)
#   api/proto/*.proto (legacy v1)

# Generate Go and gRPC code
make proto
```

### 4. Build and test

```bash
# Build binaries (arcalb-controller-v2, arcalb-operator, arcalb-agent, arcalbctl)
make build

# Run unit tests with race detector
make test

# Coverage report
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

### 5. Run locally

```bash
# Run Controller v2
./bin/arcalb-controller-v2 --config deploy/config/controller-v2.yaml

# Run the Operator (connects to current kubeconfig context)
./bin/arcalb-operator --metrics-bind-address=:8080

# Run the Agent (with noop data plane for testing)
./bin/arcalb-agent --config deploy/config/agent.yaml

# Validate configs with arcalbctl
./bin/arcalbctl config validate --controller-config deploy/config/controller-v2.yaml
```

## Debugging

### Debug the Operator

```bash
# Run with verbose logging
./bin/arcalb-operator --metrics-bind-address=:8080
# controller-runtime uses zap logger in dev mode by default
```

### Debug the Agent

```bash
# Set log.level: "debug" in the agent config file
./bin/arcalb-agent --config deploy/config/agent.yaml
```

Use the `noop` data plane and router for development without VPP/FRR:

```yaml
dataplane:
  type: "noop"
routing:
  enabled: false
  type: "noop"
```

### Debug VPP

```bash
# Connect to VPP CLI
sudo vppctl

# Check VIPs
show lb vip

# Check backends
show lb as
```

### Inspect VirtualIP resources

```bash
# List all VIPs
kubectl get vip -o wide

# View detailed status
kubectl get vip web-vip -o yaml

# Watch for changes
kubectl get vip -w
```

## Code Style

### Go guidelines

- Follow [Effective Go](https://go.dev/doc/effective_go)
- Format with `gofmt`
- Run `golangci-lint` for quality checks

### Naming

- **Packages**: lowercase, singular
- **Types**: PascalCase
- **Functions**: PascalCase (exported), camelCase (unexported)
- **Constants**: PascalCase for exported, camelCase for unexported

### Error handling

```go
// Handle errors explicitly
if err != nil {
    return fmt.Errorf("context: %w", err)
}
```

### Logging

```go
// Use log/slog for structured logging (v2)
slog.Info("VIP reconciled",
    "vip", vipName,
    "backends", len(backends),
)
```

## Testing

### Unit tests

```bash
# Run all tests
make test

# Run a specific package
go test ./internal/agent/reconciler/...

# Race detector
go test -race ./...
```

### Integration tests

The legacy v1 integration tests are still available:

```bash
go test -tags=integration ./test/integration/...
```

The current Operator + Agent E2E tests are:

```bash
# Kubernetes control loop with the noop data plane (no VPP/FRR needed)
./test/e2e/kind-e2e.sh

# Full VPP + FRR + GRE4 data-plane lab on the Proxmox host
# See docs/e2e-lab.md for VM creation, provisioning, and smoke-test details.
./test/e2e/proxmox/provision.sh
./test/e2e/proxmox/smoke-test.sh
```

See [E2E Verification Environment](./e2e-lab.md) for the topology, prerequisites,
and verification steps.

### Coverage

```bash
# Generate coverage report
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

## Key Makefile Targets

```bash
make help             # Show all targets
make build            # Build Controller v2, Operator, Agent, and arcalbctl
make test             # Run tests with race detector
make lint             # Run golangci-lint v2
make manifests        # Generate CRD manifests
make generate         # Generate DeepCopy methods
make verify-generate  # Verify generated CRD/DeepCopy files are up to date
make proto            # Generate Protocol Buffers / gRPC code
make packages         # Build bare-metal/VM systemd packages (linux/amd64)
make fmt              # Format code
make vet              # Run go vet
make clean            # Remove build artifacts
```

## Release

### Version tags

Pushing a `v*` tag triggers `.github/workflows/release.yml` to create a **draft**
GitHub Release with generated release notes (tags containing `-`, such as
`v1.0.0-rc.1`, are prereleases). The same tag push runs
`.github/workflows/build.yml`, which tests, scans, builds/pushes the Operator,
Controller and Agent images with SBOMs/signatures, attaches binaries, systemd
packages, image archives, the Helm chart (also pushed to
`oci://ghcr.io/akam1o/charts`) and versioned Octavia wheel/sdist, then runs
`release-verify` to generate and sign the checksum manifest, verify all required
assets and only then publish the release. See
[Security Hardening](./security.md) and
[Release Notes v1.0.0](./release-notes-v1.0.0.md).

```bash
git tag -a v1.0.0 -m "Release v1.0.0"
git push origin v1.0.0
```

### Build Docker images

```bash
make docker  # Operator and Agent images
docker build -f deploy/docker/Dockerfile.controller -t arcalb-controller:latest .
```

## Troubleshooting

### Build errors

```bash
# Refresh dependencies
go mod tidy
go mod download
```

### Test errors

```bash
# Clear test cache
go clean -testcache
go test ./...
```

### CRD not updating

```bash
# Regenerate and reapply
make manifests
kubectl apply -f config/crd/bases/
```

## Next Steps

- See [Architecture](./architecture.md) to understand the system design
- See the [Contribution Guide](./contributing.md) to contribute to the project
