#!/usr/bin/env bash
# Build bare-metal/VM deployment packages for Linux amd64.
# Outputs dist/packages/arcalb-controller-<version>-linux-amd64.tar.gz and
# dist/packages/arcalb-agent-<version>-linux-amd64.tar.gz with sha256 files.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
VERSION="${VERSION:-dev}"
OUT="${PACKAGES_DIR:-$ROOT/dist/packages}"
mkdir -p "$OUT"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

export GOOS=linux GOARCH=amd64 CGO_ENABLED=0
go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o "$TMP/arcalb-controller-v2" "$ROOT/cmd/arcalb-controller-v2"
go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o "$TMP/arcalb-agent" "$ROOT/cmd/arcalb-agent"
go build -trimpath -ldflags "-s -w" -o "$TMP/arcalbctl" "$ROOT/cmd/arcalbctl"

# Controller package
C="$TMP/controller"
mkdir -p "$C/bin" "$C/systemd" "$C/config"
install -m 0755 "$TMP/arcalb-controller-v2" "$C/bin/arcalb-controller-v2"
install -m 0755 "$TMP/arcalbctl" "$C/bin/arcalbctl"
install -m 0644 "$ROOT/deploy/systemd/arcalb-controller.service" "$C/systemd/arcalb-controller.service"
install -m 0644 "$ROOT/deploy/config/controller-v2.yaml" "$C/config/controller.yaml.example"
install -m 0644 "$ROOT/deploy/PACKAGE-README.md" "$C/README.md"
install -m 0755 "$ROOT/deploy/systemd/install-controller.sh" "$C/install.sh"
printf '%s\n' "$VERSION" >"$C/VERSION"
chmod 0644 "$C/VERSION"

# Agent package
A="$TMP/agent"
mkdir -p "$A/bin" "$A/systemd" "$A/config"
install -m 0755 "$TMP/arcalb-agent" "$A/bin/arcalb-agent"
install -m 0644 "$ROOT/deploy/systemd/arcalb-agent.service" "$A/systemd/arcalb-agent.service"
sed -E "s/^  version: .*/  version: \"${VERSION}\"/" "$ROOT/deploy/config/agent-controller.example.yaml" >"$A/config/agent.yaml.example"
chmod 0644 "$A/config/agent.yaml.example"
install -m 0644 "$ROOT/deploy/PACKAGE-README.md" "$A/README.md"
install -m 0755 "$ROOT/deploy/systemd/install-agent.sh" "$A/install.sh"
printf '%s\n' "$VERSION" >"$A/VERSION"
chmod 0644 "$A/VERSION"

CONTROLLER_ARCHIVE="$OUT/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$OUT/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
tar -C "$C" -czf "$CONTROLLER_ARCHIVE" .
tar -C "$A" -czf "$AGENT_ARCHIVE" .
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  if command -v sha256sum >/dev/null 2>&1; then
    (cd "$(dirname "$archive")" && sha256sum "$(basename "$archive")" >"$(basename "$archive").sha256")
  else
    (cd "$(dirname "$archive")" && shasum -a 256 "$(basename "$archive")" >"$(basename "$archive").sha256")
  fi
done
echo "packages written to $OUT"
ls -l "$OUT"/arcalb-*-${VERSION}-linux-amd64.tar.gz*
