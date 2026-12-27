#!/usr/bin/env bash
# Install or upgrade the arca-lb Controller package. Existing configuration is
# preserved. Pass --no-start to skip restarting the service.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NO_START=0
for arg in "$@"; do
  case "$arg" in
    --no-start) NO_START=1 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done
if [ "$(id -u)" != "0" ]; then
  echo "error: install-controller.sh must be run as root (sudo)" >&2
  exit 1
fi
if ! getent group arcalb >/dev/null 2>&1; then
  groupadd --system arcalb
fi
if ! id arcalb >/dev/null 2>&1; then
  useradd --system --gid arcalb --home-dir /var/lib/arca-lb --shell /usr/sbin/nologin arcalb
fi
install -d -m 0755 /usr/local/bin /usr/local/lib/arca-lb /usr/local/share/doc/arca-lb /etc/arca-lb /etc/systemd/system
install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller
install -m 0755 "$ROOT/bin/arcalb-controller-v2" /usr/local/bin/arcalb-controller-v2
install -m 0755 "$ROOT/bin/arcalbctl" /usr/local/bin/arcalbctl
install -m 0644 "$ROOT/README.md" /usr/local/share/doc/arca-lb/README.md
install -m 0644 "$ROOT/systemd/arcalb-controller.service" /etc/systemd/system/arcalb-controller.service
if [ ! -f /etc/arca-lb/controller.yaml ]; then
  install -m 0640 -g arcalb "$ROOT/config/controller.yaml.example" /etc/arca-lb/controller.yaml
  echo "installed example /etc/arca-lb/controller.yaml (edit endpoints and certificates before starting)"
fi
if [ -f "$ROOT/VERSION" ]; then
  install -m 0644 "$ROOT/VERSION" /usr/local/lib/arca-lb/controller.version
fi
systemctl daemon-reload
systemctl enable arcalb-controller.service >/dev/null
if [ "$NO_START" != "1" ]; then
  systemctl restart arcalb-controller.service
fi
echo "arca-lb Controller installed: $(cat /usr/local/lib/arca-lb/controller.version 2>/dev/null || echo unknown)"
