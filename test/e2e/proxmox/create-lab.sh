#!/usr/bin/env bash
# Create the arca-lb Proxmox E2E lab VMs.
#
# Run this script ON the Proxmox VE host (for example via ssh root@192.168.1.11).
# It is idempotent: existing VMs and the isolated bridge are left in place.
#
# Environment overrides:
#   TEMPLATE_VMID=9004          Ubuntu 24.04 cloud-init template
#   STORAGE=zfs01               Proxmox storage for cloned disks
#   BRIDGE=vmbr120              Isolated data-plane bridge
#   SSH_PUBKEY=/root/akamio.pub Public key injected into the VMs
#   GATEWAY=192.168.1.1         Management network gateway
#   DNS=1.1.1.1                 Management network DNS
#   IP_PREFIX=192.168.1         Management subnet prefix
#   ENABLE_MULTI_CLUSTER=0      Set to 1 to create lb03/lb04 for v0.15 multi-cluster tests
set -euo pipefail

TEMPLATE_VMID="${TEMPLATE_VMID:-9004}"
STORAGE="${STORAGE:-zfs01}"
BRIDGE="${BRIDGE:-vmbr120}"
SSH_PUBKEY="${SSH_PUBKEY:-/root/akamio.pub}"
GATEWAY="${GATEWAY:-192.168.1.1}"
DNS="${DNS:-1.1.1.1}"
IP_PREFIX="${IP_PREFIX:-192.168.1}"
ENABLE_MULTI_CLUSTER="${ENABLE_MULTI_CLUSTER:-0}"

if ! command -v qm >/dev/null 2>&1; then
  echo "error: this script must run on the Proxmox VE host" >&2
  exit 1
fi
if [ ! -f "$SSH_PUBKEY" ]; then
  echo "error: SSH public key not found: $SSH_PUBKEY" >&2
  exit 1
fi

# Isolated L2 data-plane network for client, LB nodes, and backends.
if ! grep -q "^auto ${BRIDGE}$" /etc/network/interfaces; then
  cp /etc/network/interfaces "/etc/network/interfaces.bak-arcalb-$(date +%Y%m%d%H%M%S)"
  cat >> /etc/network/interfaces <<EOF

auto ${BRIDGE}
iface ${BRIDGE} inet manual
	bridge-ports none
	bridge-stp off
	bridge-fd 0
#arca-lb e2e data plane (isolated)
EOF
  ifreload -a
fi

create_vm() {
  local vmid="$1" name="$2" ip="$3" cores="$4" memory="$5" disk_gb="$6" data_nic="$7"
  if qm status "$vmid" >/dev/null 2>&1; then
    echo "VM $vmid ($name) already exists; skipping"
    return
  fi
  echo "==> creating VM $vmid ($name, ${IP_PREFIX}.${ip})"
  qm clone "$TEMPLATE_VMID" "$vmid" --name "$name" --full --storage "$STORAGE" >/dev/null
  qm set "$vmid" \
    --cores "$cores" --memory "$memory" --cpu host \
    --ciuser ubuntu --sshkeys "$SSH_PUBKEY" \
    --ipconfig0 "ip=${IP_PREFIX}.${ip}/24,gw=${GATEWAY}" \
    --nameserver "$DNS" --serial0 socket --vga serial0
  qm resize "$vmid" scsi0 "${disk_gb}G" >/dev/null
  if [ "$data_nic" = "yes" ]; then
    qm set "$vmid" --net1 "virtio,bridge=${BRIDGE},firewall=0"
  fi
  qm start "$vmid"
}

# VMIDs 130-135, management IPs .41-.46.
create_vm 130 arcalb-cp        41 2 3072 20 no
create_vm 131 arcalb-lb01      42 2 4096 20 yes
create_vm 132 arcalb-lb02      43 2 4096 20 yes
create_vm 133 arcalb-backend01 44 1 1024  8 yes
create_vm 134 arcalb-backend02 45 1 1024  8 yes
create_vm 135 arcalb-client    46 1  768  8 yes
if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then
  create_vm 136 arcalb-lb03      47 2 2048 20 yes
  create_vm 137 arcalb-lb04      48 2 2048 20 yes
fi

echo "==> waiting for SSH on the lab VMs"
WAIT_IPS="41 42 43 44 45 46"
if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then
  WAIT_IPS="$WAIT_IPS 47 48"
fi
for ip in $WAIT_IPS; do
  for _ in $(seq 1 60); do
    if ssh -o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=2 \
      "ubuntu@${IP_PREFIX}.${ip}" true >/dev/null 2>&1; then
      break
    fi
    sleep 2
  done
done

qm list | grep -E 'arcalb-' || true
