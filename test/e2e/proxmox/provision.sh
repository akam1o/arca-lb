#!/usr/bin/env bash
# Provision the arca-lb Proxmox E2E lab created by create-lab.sh.
#
# Run from a workstation that can SSH to ubuntu@192.168.1.41-46 and has kubectl
# and docker available. The script is idempotent enough to re-run on an existing
# lab: it skips k3s installation when already present and rewrites the lab
# configuration files/services.
#
# Topology:
#   cp       192.168.1.41  k3s server (tainted, control plane only)
#   lb01     192.168.1.42  k3s agent + VPP 25.10 + FRR 10.7 (data IP 10.80.0.21, health IP .31)
#   lb02     192.168.1.43  k3s agent + VPP 25.10 + FRR 10.7 (data IP 10.80.0.22, health IP .32)
#   backend01 192.168.1.44 10.80.0.11, VIPs on lo, GRE tunnels to LB nodes
#   backend02 192.168.1.45 10.80.0.12, VIPs on lo, GRE tunnels to LB nodes
#   client   192.168.1.46 10.80.0.10, FRR BGP peer, ECMP route for lab VIPs
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
BE1="${BE1:-192.168.1.44}"
BE2="${BE2:-192.168.1.45}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
IMAGE_TAG="${IMAGE_TAG:-v0.8.0-lab}"
BUILD_IMAGES="${BUILD_IMAGES:-1}"
ENABLE_MULTI_CLUSTER="${ENABLE_MULTI_CLUSTER:-0}"

SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
run() {
  local host="$1"
  shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_script() {
  local host="$1"
  shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'bash -s' -- "$@"
}
run_root_script() {
  local host="$1"
  shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"
}

WAIT_HOSTS=("$CP" "$LB1" "$LB2" "$BE1" "$BE2" "$CLIENT")
if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then
  WAIT_HOSTS+=("$LB3" "$LB4")
fi
echo "==> waiting for cloud-init and SSH on all lab VMs"
for host in "${WAIT_HOSTS[@]}"; do
  for _ in $(seq 1 60); do
    if run "$host" 'true' >/dev/null 2>&1; then
      break
    fi
    sleep 2
  done
  run "$host" 'sudo cloud-init status --wait >/dev/null 2>&1 || true'
done

echo "==> installing k3s server on $CP"
run_root_script "$CP" <<'EOF'
set -e
if [ ! -x /usr/local/bin/k3s ]; then
  curl -sfL https://get.k3s.io | INSTALL_K3S_EXEC="server --node-ip 192.168.1.41 --advertise-address 192.168.1.41 --tls-san 192.168.1.41 --disable traefik --disable servicelb --write-kubeconfig-mode 644" sh -
fi
systemctl is-active k3s >/dev/null 2>&1 || systemctl start k3s
for i in $(seq 1 60); do
  /usr/local/bin/k3s kubectl get nodes >/dev/null 2>&1 && break
  sleep 2
done
/usr/local/bin/k3s kubectl taint nodes arcalb-cp node-role.kubernetes.io/control-plane:NoSchedule --overwrite >/dev/null 2>&1 || true
EOF
TOKEN="$(run "$CP" 'sudo cat /var/lib/rancher/k3s/server/node-token')"

provision_lb() {
  local host="$1" node_ip="$2" vpp_ip="$3" linux_ip="$4" hostname="$5"
  echo "==> provisioning LB node $hostname ($host)"
  run_root_script "$host" "$node_ip" "$vpp_ip" "$linux_ip" "$hostname" "$TOKEN" <<'EOF'
set -e
NODE_IP=$1; VPP_IP=$2; LINUX_IP=$3; HOSTNAME=$4; TOKEN=$5
export DEBIAN_FRONTEND=noninteractive

# VPP 25.10 matches govpp v0.13.0 binapi (generated from VPP 25.10).
if ! dpkg -s vpp 2>/dev/null | grep -q 'Version: 25.10'; then
  curl -fsSL https://packagecloud.io/install/repositories/fdio/release/script.deb.sh | bash >/dev/null 2>&1 || true
  apt-get update -qq
  apt-get install -y --allow-downgrades vpp=25.10-release vpp-plugin-core=25.10-release libvppinfra=25.10-release >/dev/null
fi
apt-mark hold vpp vpp-plugin-core libvppinfra >/dev/null

# FRR 10.x provides mgmtd/vtysh compatible with the agent image's FRR tools.
if ! dpkg -s frr 2>/dev/null | grep -q '^Version: 10\.'; then
  curl -fsSL https://deb.frrouting.org/frr/keys.asc | gpg --dearmor --yes -o /usr/share/keyrings/frrouting.gpg
  echo "deb [signed-by=/usr/share/keyrings/frrouting.gpg] https://deb.frrouting.org/frr noble frr-stable" > /etc/apt/sources.list.d/frr.list
  apt-get update -qq
  apt-get -o Dpkg::Options::="--force-confold" install -y frr >/dev/null
  apt-get -o Dpkg::Options::="--force-confold" install -f -y >/dev/null
fi

if [ ! -x /usr/local/bin/k3s ]; then
  curl -sfL https://get.k3s.io | K3S_URL="https://192.168.1.41:6443" K3S_TOKEN="$TOKEN" INSTALL_K3S_EXEC="agent --node-ip ${NODE_IP}" sh -
fi
systemctl is-active k3s-agent >/dev/null 2>&1 || systemctl restart k3s-agent

cat >/etc/netplan/60-data.yaml <<YAML
network:
  version: 2
  ethernets:
    ens19:
      dhcp4: false
      dhcp6: false
      addresses:
        - ${LINUX_IP}/24
YAML
chmod 600 /etc/netplan/60-data.yaml
netplan apply

cat >/usr/local/sbin/arcalb-vpp-config.sh <<SCRIPT
#!/bin/bash
set -e
for i in \$(seq 1 30); do
  if vppctl show version >/dev/null 2>&1; then
    break
  fi
  sleep 1
done
ip link set ens19 up || true
vppctl create host-interface name ens19 >/dev/null 2>&1 || true
vppctl set interface ip address host-ens19 ${VPP_IP}/24 >/dev/null 2>&1 || true
vppctl set interface state host-ens19 up
vppctl lb conf ip4-src-address ${VPP_IP}
SCRIPT
chmod +x /usr/local/sbin/arcalb-vpp-config.sh

cat >/etc/systemd/system/arcalb-vpp-config.service <<UNIT
[Unit]
Description=Configure arca-lb VPP host interface
After=vpp.service
[Service]
Type=oneshot
ExecStart=/usr/local/sbin/arcalb-vpp-config.sh
UNIT
cat >/etc/systemd/system/arcalb-vpp-config.timer <<'TIMER'
[Unit]
Description=Keep arca-lb VPP host interface configured across VPP restarts
[Timer]
OnBootSec=5s
OnUnitActiveSec=5s
AccuracySec=1s
[Install]
WantedBy=timers.target
TIMER
systemctl daemon-reload
systemctl reset-failed arcalb-vpp-config.service >/dev/null 2>&1 || true
systemctl enable --now arcalb-vpp-config.timer >/dev/null
systemctl restart vpp
sleep 3
systemctl start arcalb-vpp-config.service

sed -i 's/^zebra=no/zebra=yes/; s/^bgpd=no/bgpd=yes/; s/^mgmtd=no/mgmtd=yes/' /etc/frr/daemons
cat >/etc/frr/frr.conf <<FRR
frr defaults traditional
hostname ${HOSTNAME}
log syslog informational
service integrated-vtysh-config
!
router bgp 65000
 bgp router-id ${NODE_IP}
 no bgp ebgp-requires-policy
 neighbor 192.168.1.46 remote-as 65001
 redistribute static
!
FRR
systemctl restart frr
EOF
}
provision_lb "$LB1" 192.168.1.42 10.80.0.21 10.80.0.31 arcalb-lb01
provision_lb "$LB2" 192.168.1.43 10.80.0.22 10.80.0.32 arcalb-lb02
if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then
  provision_lb "$LB3" 192.168.1.47 10.80.0.23 10.80.0.33 arcalb-lb03
  provision_lb "$LB4" 192.168.1.48 10.80.0.24 10.80.0.34 arcalb-lb04
fi

echo "==> provisioning client ($CLIENT)"
run_root_script "$CLIENT" "$ENABLE_MULTI_CLUSTER" <<'EOF'
set -e
export DEBIAN_FRONTEND=noninteractive
if ! dpkg -s frr 2>/dev/null | grep -q '^Version: 10\.'; then
  curl -fsSL https://deb.frrouting.org/frr/keys.asc | gpg --dearmor --yes -o /usr/share/keyrings/frrouting.gpg
  echo "deb [signed-by=/usr/share/keyrings/frrouting.gpg] https://deb.frrouting.org/frr noble frr-stable" > /etc/apt/sources.list.d/frr.list
  apt-get update -qq
  apt-get -o Dpkg::Options::="--force-confold" install -y frr >/dev/null
  apt-get -o Dpkg::Options::="--force-confold" install -f -y >/dev/null
fi
cat >/etc/netplan/60-data.yaml <<'YAML'
network:
  version: 2
  ethernets:
    ens19:
      dhcp4: false
      dhcp6: false
      addresses:
        - 10.80.0.10/24
YAML
chmod 600 /etc/netplan/60-data.yaml
netplan apply
cat >/etc/sysctl.d/99-arcalb-lab.conf <<'SYS'
net.ipv4.fib_multipath_hash_policy = 1
SYS
sysctl --system >/dev/null
sed -i 's/^zebra=no/zebra=yes/; s/^bgpd=no/bgpd=yes/; s/^mgmtd=no/mgmtd=yes/' /etc/frr/daemons
cat >/etc/frr/frr.conf <<'FRR'
frr defaults traditional
hostname arcalb-client
log syslog informational
service integrated-vtysh-config
!
router bgp 65001
 bgp router-id 192.168.1.46
 no bgp ebgp-requires-policy
 neighbor 192.168.1.42 remote-as 65000
 neighbor 192.168.1.43 remote-as 65000
FRR
if [ "$1" = "1" ]; then
  cat >>/etc/frr/frr.conf <<'FRR'
 neighbor 192.168.1.47 remote-as 65000
 neighbor 192.168.1.48 remote-as 65000
FRR
fi
cat >>/etc/frr/frr.conf <<'FRR'
!
FRR
systemctl restart frr
# 10.80.0.100: L3DSR control-plane VIP (route via LB01). 10.80.0.102: GRE4 VIP (ECMP).
ip route replace 10.80.0.100/32 via 10.80.0.21 dev ens19
ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19
ip neigh flush dev ens19 || true
EOF

provision_backend() {
  local host="$1" backend_ip="$2"
  echo "==> provisioning backend $host ($backend_ip)"
  run_root_script "$host" "$backend_ip" "$ENABLE_MULTI_CLUSTER" <<'EOF'
set -e
BIP=$1
MULTI=${2:-0}
cat >/etc/netplan/60-data.yaml <<YAML
network:
  version: 2
  ethernets:
    ens19:
      dhcp4: false
      dhcp6: false
      addresses:
        - ${BIP}/24
YAML
chmod 600 /etc/netplan/60-data.yaml
netplan apply
cat >/etc/sysctl.d/99-arcalb-l3dsr.conf <<'SYS'
net.ipv4.conf.lo.arp_ignore = 1
net.ipv4.conf.lo.arp_announce = 2
net.ipv4.conf.all.arp_ignore = 1
net.ipv4.conf.all.arp_announce = 2
net.ipv4.conf.all.rp_filter = 0
net.ipv4.conf.default.rp_filter = 0
net.ipv4.conf.lo.rp_filter = 0
SYS
sysctl --system >/dev/null
ip addr add 10.80.0.100/32 dev lo 2>/dev/null || true
ip addr add 10.80.0.102/32 dev lo 2>/dev/null || true
if [ "$MULTI" = "1" ]; then
  ip addr add 10.82.0.100/32 dev lo 2>/dev/null || true
  ip addr add 10.82.0.102/32 dev lo 2>/dev/null || true
fi
modprobe ip_gre 2>/dev/null || true
TUNNEL_PAIRS="lb01 10.80.0.21 lb02 10.80.0.22"
if [ "$MULTI" = "1" ]; then
  TUNNEL_PAIRS="$TUNNEL_PAIRS lb03 10.80.0.23 lb04 10.80.0.24"
fi
set -- $TUNNEL_PAIRS
while [ "$#" -ge 2 ]; do
  name=$1; rip=$2; shift 2
  ip tunnel add "arca-${name}" mode gre local "$BIP" remote "$rip" ttl 64 2>/dev/null || ip tunnel change "arca-${name}" local "$BIP" remote "$rip"
  ip link set "arca-${name}" up
done
mkdir -p /opt/arcalb-lab
cat >/opt/arcalb-lab/backend.py <<'PY'
import http.server, os, socket, sys, threading
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def do_GET(self):
        status = 200
        if self.path.startswith('/healthz'):
            if os.path.exists('/tmp/arcalb-unhealthy'):
                status = 503
                body = b'unhealthy\n'
            else:
                body = b'ok\n'
        else:
            body = (socket.gethostname() + '\n').encode()
        self.send_response(status)
        self.send_header('Content-Type', 'text/plain')
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, fmt, *args):
        sys.stderr.write('%s - %s\n' % (self.address_string(), fmt % args))
threading.Thread(target=lambda: http.server.ThreadingHTTPServer(('0.0.0.0', 8080), H).serve_forever(), daemon=True).start()
http.server.ThreadingHTTPServer(('0.0.0.0', 80), H).serve_forever()
PY
cat >/etc/systemd/system/arcalb-backend.service <<'UNIT'
[Unit]
Description=arca-lb E2E backend HTTP server
After=network-online.target
Wants=network-online.target
[Service]
ExecStartPre=-/sbin/ip addr add 10.80.0.100/32 dev lo
ExecStartPre=-/sbin/ip addr add 10.80.0.102/32 dev lo
ExecStartPre=-/sbin/ip addr add 10.82.0.100/32 dev lo
ExecStartPre=-/sbin/ip addr add 10.82.0.102/32 dev lo
ExecStartPre=-/sbin/sysctl -p /etc/sysctl.d/99-arcalb-l3dsr.conf
ExecStart=/usr/bin/python3 /opt/arcalb-lab/backend.py
Restart=always
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now arcalb-backend.service
systemctl restart arcalb-backend.service
EOF
}
provision_backend "$BE1" 10.80.0.11
provision_backend "$BE2" 10.80.0.12

echo "==> waiting for Kubernetes nodes"
KUBECONFIG_FILE="$(mktemp)"
run "$CP" 'sudo cat /etc/rancher/k3s/k3s.yaml' \
  | sed "s|https://127.0.0.1:6443|https://${CP}:6443|" >"$KUBECONFIG_FILE"
export KUBECONFIG="$KUBECONFIG_FILE"
EXPECTED_NODES=3
if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then EXPECTED_NODES=5; fi
for _ in $(seq 1 60); do
  if [ "$(kubectl get nodes --no-headers 2>/dev/null | grep -c ' Ready ')" -ge "$EXPECTED_NODES" ]; then
    break
  fi
  sleep 2
done
kubectl get nodes -o wide

if [ "$BUILD_IMAGES" = "1" ]; then
  echo "==> building images on the Linux control-plane VM ($CP)"
  run_root_script "$CP" <<'EOF'
set -e
if ! command -v docker >/dev/null 2>&1; then
  apt-get update -qq
  DEBIAN_FRONTEND=noninteractive apt-get install -y docker.io >/dev/null
fi
EOF
  TMP_SRC="$(mktemp -d)"
  COPYFILE_DISABLE=1 tar --exclude=.git --exclude=.gocache --exclude=.gomodcache \
    --exclude=.gotmp --exclude=bin --exclude='octavia-driver/.venv' \
    -czf "$TMP_SRC/src.tar.gz" -C "$ROOT" .
  scp "${SSH_OPTS[@]}" "$TMP_SRC/src.tar.gz" "${SSH_USER}@${CP}:/tmp/arcalb-src.tar.gz"
  run_root_script "$CP" "$IMAGE_TAG" <<'EOF'
set -e
TAG=$1
SRC_DIR="$(mktemp -d /tmp/arcalb-src.XXXXXX)"
tar --no-same-owner -xzf /tmp/arcalb-src.tar.gz -C "$SRC_DIR"
cd "$SRC_DIR"
docker build -f deploy/docker/Dockerfile.operator -t "arcalb-operator:${TAG}" .
docker build -f deploy/docker/Dockerfile.agent -t "arcalb-agent:${TAG}" .
docker save "arcalb-operator:${TAG}" | gzip >/tmp/arcalb-operator.tar.gz
docker save "arcalb-agent:${TAG}" | gzip >/tmp/arcalb-agent.tar.gz
rm -rf "$SRC_DIR"
EOF
  TMP_IMG="$(mktemp -d)"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'cat /tmp/arcalb-operator.tar.gz' >"$TMP_IMG/operator.tar.gz"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'cat /tmp/arcalb-agent.tar.gz' >"$TMP_IMG/agent.tar.gz"
  IMPORT_HOSTS=("$LB1" "$LB2")
  if [ "$ENABLE_MULTI_CLUSTER" = "1" ]; then IMPORT_HOSTS+=("$LB3" "$LB4"); fi
  for host in "${IMPORT_HOSTS[@]}"; do
    scp "${SSH_OPTS[@]}" "$TMP_IMG/operator.tar.gz" "$TMP_IMG/agent.tar.gz" "${SSH_USER}@${host}:/tmp/"
    run_root_script "$host" <<'EOF'
set -e
k3s ctr images import /tmp/operator.tar.gz >/dev/null
k3s ctr images import /tmp/agent.tar.gz >/dev/null
EOF
  done
  rm -rf "$TMP_SRC" "$TMP_IMG"
fi

echo "==> deploying arca-lb"
kubectl apply -f "$ROOT/config/crd/bases/" >/dev/null
kubectl apply -f "$ROOT/config/rbac/" >/dev/null
sed "s|image: arcalb-operator:latest|image: arcalb-operator:${IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" \
  "$ROOT/config/manager/manager.yaml" | kubectl apply -f -
sed "s|image: arcalb-agent:latest|image: arcalb-agent:${IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" \
  "$ROOT/config/agent/daemonset.yaml" | kubectl apply -f -
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=120s
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=120s
kubectl get pods -n arca-lb-system -o wide
echo "provisioning complete"
