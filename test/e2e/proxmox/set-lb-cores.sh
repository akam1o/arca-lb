#!/usr/bin/env bash
# Change vCPU core count for the Proxmox lab LB VMs and wait for recovery.
# Requires SSH access to the Proxmox host as root and KUBECONFIG for the lab.
set -euo pipefail

CORES="${1:-}"
if [ -z "$CORES" ]; then
  echo "usage: $0 <cores>" >&2
  exit 1
fi
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
PROXMOX_USER="${PROXMOX_USER:-root}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB1_VMID="${LB1_VMID:-131}"
LB2_VMID="${LB2_VMID:-132}"
SSH_USER="${SSH_USER:-ubuntu}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
SSH_OPTS=("${SSH_OPTS[@]}")

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

wait_vm_ssh() {
  local host="$1"
  for _ in $(seq 1 90); do
    if ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'true' >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  echo "error: timeout waiting for SSH on $host" >&2
  return 1
}

wait_node_and_agent() {
  local node="$1"
  for _ in $(seq 1 120); do
    local status ready
    status=$(kubectl get node "$node" --no-headers 2>/dev/null | awk '{print $2}' || true)
    ready=$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent \
      --field-selector "spec.nodeName=${node}" -o jsonpath='{.items[0].status.containerStatuses[0].ready}' 2>/dev/null || true)
    if [ "$status" = "Ready" ] && [ "$ready" = "true" ]; then
      return 0
    fi
    sleep 2
  done
  echo "error: timeout waiting for node/agent $node" >&2
  return 1
}

for pair in "${LB1}:${LB1_VMID}:arcalb-lb01" "${LB2}:${LB2_VMID}:arcalb-lb02"; do
  IFS=: read -r host vmid node <<<"$pair"
  echo "==> setting VM $vmid ($node) cores=$CORES and rebooting"
  ssh "${SSH_OPTS[@]}" "${PROXMOX_USER}@${PROXMOX_HOST}" "qm set $vmid -cores $CORES >/dev/null && qm reboot $vmid >/dev/null"
  wait_vm_ssh "$host"
  wait_node_and_agent "$node"
done

for _ in $(seq 1 60); do
  healthy=$(kubectl get virtualip web-vip-gre4 -o jsonpath='{.status.healthyBackends}' 2>/dev/null || true)
  if [ "$healthy" = "2" ]; then
    break
  fi
  sleep 2
done
echo "==> LB nodes ready with cores=$CORES"
for host in "$LB1" "$LB2"; do
  echo "  $host: $(ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'nproc') vCPU"
done
