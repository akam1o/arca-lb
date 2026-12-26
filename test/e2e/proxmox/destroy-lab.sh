#!/usr/bin/env bash
# Destroy the arca-lb Proxmox E2E lab VMs (VMIDs 130-137).
#
# Run ON the Proxmox VE host. Set REMOVE_BRIDGE=1 to also remove vmbr120 from
# /etc/network/interfaces.
set -euo pipefail

BRIDGE="${BRIDGE:-vmbr120}"
REMOVE_BRIDGE="${REMOVE_BRIDGE:-0}"

if ! command -v qm >/dev/null 2>&1; then
  echo "error: this script must run on the Proxmox VE host" >&2
  exit 1
fi

for vmid in 137 136 135 134 133 132 131 130; do
  if qm status "$vmid" >/dev/null 2>&1; then
    echo "==> destroying VM $vmid"
    qm stop "$vmid" --timeout 30 >/dev/null 2>&1 || true
    qm destroy "$vmid" --destroy-unreferenced-disks 1 --purge 1
  fi
done

if [ "$REMOVE_BRIDGE" = "1" ] && grep -q "^auto ${BRIDGE}$" /etc/network/interfaces; then
  cp /etc/network/interfaces "/etc/network/interfaces.bak-arcalb-$(date +%Y%m%d%H%M%S)"
  python3 - "$BRIDGE" <<'PY'
import re
import sys
from pathlib import Path
bridge = sys.argv[1]
p = Path('/etc/network/interfaces')
text = p.read_text()
pattern = re.compile(rf'\n?auto {re.escape(bridge)}\niface {re.escape(bridge)} inet manual\n(?:\t.*\n|#.*\n)*')
p.write_text(pattern.sub('\n', text))
PY
  ifreload -a
fi

echo "lab destroyed"
