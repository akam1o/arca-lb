#!/usr/bin/env bash
# Install or upgrade the arca-lb Agent package. Existing configuration is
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
  echo "error: install-agent.sh must be run as root (sudo)" >&2
  exit 1
fi
if ! getent group arcalb >/dev/null 2>&1; then
  groupadd --system arcalb
fi
if ! id arcalb >/dev/null 2>&1; then
  useradd --system --gid arcalb --home-dir /var/lib/arca-lb --shell /usr/sbin/nologin arcalb
fi
install -d -m 0755 /usr/local/bin /usr/local/lib/arca-lb /usr/local/share/doc/arca-lb /etc/arca-lb /etc/systemd/system
install -d -m 0750 -o root -g arcalb /etc/arca-lb/agent
install -d -m 0755 /var/lib/arca-lb
chown arcalb:arcalb /var/lib/arca-lb
install -m 0755 "$ROOT/bin/arcalb-agent" /usr/local/bin/arcalb-agent
install -m 0644 "$ROOT/README.md" /usr/local/share/doc/arca-lb/README.md
install -m 0644 "$ROOT/systemd/arcalb-agent.service" /etc/systemd/system/arcalb-agent.service
if [ ! -f /etc/arca-lb/agent.yaml ]; then
  install -m 0640 -g arcalb "$ROOT/config/agent.yaml.example" /etc/arca-lb/agent.yaml
  echo "installed example /etc/arca-lb/agent.yaml (edit Controller endpoint and certificates before starting)"
fi
if [ -f "$ROOT/VERSION" ]; then
  install -m 0644 "$ROOT/VERSION" /usr/local/lib/arca-lb/agent.version
fi
systemctl daemon-reload
systemctl enable arcalb-agent.service >/dev/null
if [ "$NO_START" != "1" ]; then
  systemctl restart arcalb-agent.service
fi
echo "arca-lb Agent installed: $(cat /usr/local/lib/arca-lb/agent.version 2>/dev/null || echo unknown)"
