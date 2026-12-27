#!/usr/bin/env bash
# v0.20.0 bare-metal and VM deployment acceptance test.
#
# Lab topology (requires ENABLE_MULTI_CLUSTER=1 provisioning):
#   pve01 (192.168.1.11)  physical Proxmox host: external etcd client,
#                         Controller package, bare-metal Agent package (noop dataplane)
#   lb03  (192.168.1.47)  VM outside Kubernetes (k3s-agent stopped): VPP 25.10 + FRR 10.7 Agent
#   lb04  (192.168.1.48)  VM outside Kubernetes (k3s-agent stopped): VPP 25.10 + FRR 10.7 Agent
#   client (192.168.1.46) GRE4 traffic to 10.82.0.102 via lb03/lb04
#   cp (192.168.1.41)     Docker host running external etcd (not Kubernetes)
#
# The script installs packages, registers BareMetal/VM targets and clusters,
# creates/updates/deletes VIPs with arcalbctl, verifies real VPP/FRR/BGP traffic,
# checks cross-cluster authorization, reboots both VM LB nodes, and upgrades and
# rolls back Controller and Agent packages. Test services are stopped and the
# VM nodes are restored to k3s-agent on exit unless KEEP_LAB=1.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
OLD_VERSION="${OLD_VERSION:-v0.20.0-rc1}"
NEW_VERSION="${NEW_VERSION:-v0.20.0}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
TIMEOUT="${TIMEOUT:-180}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

for version in "$OLD_VERSION" "$NEW_VERSION"; do
  for archive in \
    "$PACKAGES_DIR/arcalb-controller-${version}-linux-amd64.tar.gz" \
    "$PACKAGES_DIR/arcalb-agent-${version}-linux-amd64.tar.gz"; do
    if [ ! -f "$archive" ]; then
      echo "error: missing package $archive (run: make packages VERSION=...)" >&2
      exit 1
    fi
  done
done

WORK="$(mktemp -d)"
cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping test services and restoring k3s-agent on VM nodes"
    ctl_quiet vip delete --namespace default --name vm-web >/dev/null 2>&1
    ctl_quiet vip delete --namespace default --name bm-web >/dev/null 2>&1
    ctl_quiet cluster delete --name vm-edge >/dev/null 2>&1
    ctl_quiet cluster delete --name bm-edge >/dev/null 2>&1
    ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" 'systemctl disable --now arcalb-agent arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo docker rm -f arcalb-etcd-v020 >/dev/null 2>&1 || true' >/dev/null 2>&1
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true" >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }

ssh_vm() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
ssh_vm_root() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"
}
ssh_pve() {
  ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"
}
scp_to_vm() {
  local src="$1" host="$2" dest="$3"
  scp "${SSH_OPTS[@]}" "$src" "${SSH_USER}@${host}:${dest}"
}
scp_to_pve() {
  local src="$1" dest="$2"
  scp "${SSH_OPTS[@]}" "$src" "root@${PROXMOX_HOST}:${dest}"
}

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}
ctl_quiet() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*" 2>/dev/null
}

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start
  start=$(date +%s)
  while true; do
    if "$@"; then
      echo "    PASS: $description ($(( $(date +%s) - start ))s)"
      return 0
    fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then
      fail "timeout waiting for $description (${timeout}s)"
    fi
    sleep 1
  done
}

gen_certs() {
  local dir="$WORK/certs"
  mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 \
    -subj "/CN=arca-lb-v020-lab-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "$dir/ca.crt" >/dev/null 2>&1

  cat >"$dir/server.ext" <<'EOF'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:pve01,DNS:localhost,IP:192.168.1.11,IP:127.0.0.1
EOF
  cat >"$dir/client.ext" <<'EOF'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
EOF
  local name
  for name in server; do
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
    openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
    openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
      -days 30 -sha256 -extfile "$dir/server.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
  done

  # operator: CN identity used by grpc.managementIdentities
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/operator.key" 2>/dev/null
  openssl req -new -key "$dir/operator.key" -subj "/CN=operator" -out "$dir/operator.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/operator.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/operator.crt" >/dev/null 2>&1

  gen_agent_cert "$dir" pve01 "URI:spiffe://baremetal-site/pve01"
  gen_agent_cert "$dir" lb03 "URI:spiffe://vm-site/lb03"
  gen_agent_cert "$dir" lb04 "URI:spiffe://vm-site/lb04"
}

gen_agent_cert() {
  local dir="$1" name="$2" san="$3"
  cat >"$dir/agent.ext" <<EOF
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=${san}
EOF
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
  openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
}

write_configs() {
  cat >"$WORK/controller.yaml" <<EOF
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator
storage:
  type: etcd
  etcd:
    endpoints:
      - http://${CP}:23790
    keyPrefix: /arca-lb/controller/v1-v020-lab
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
log:
  level: info
  format: text
EOF
  cat >"$WORK/agent-pve01.yaml" <<'EOF'
agent:
  id: pve01
  source: controller
  reconcileInterval: 30s
controller:
  endpoint: 192.168.1.11:9443
  certFile: /etc/arca-lb/agent/pve01.crt
  keyFile: /etc/arca-lb/agent/pve01.key
  caFile: /etc/arca-lb/agent/ca.crt
  targetRef: baremetal-site
  clusterRef: bm-edge
  nodeName: pve01
  heartbeatInterval: 10s
  reconnectMin: 1s
  reconnectMax: 10s
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
metrics:
  enabled: true
  address: "127.0.0.1:9090"
  path: /metrics
log:
  level: info
  format: text
EOF
  sed -e 's/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:9443/' \
      -e 's#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/lb03.crt#' \
      -e 's#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/lb03.key#' \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e 's/nodeName: lb01/nodeName: lb03/' \
      -e 's/id: lb01/id: lb03/' \
      -e 's/format: json/format: text/' \
      "$WORK/agent-example.yaml" >"$WORK/agent-lb03.yaml"
  sed -e 's/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:9443/' \
      -e 's#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/lb04.crt#' \
      -e 's#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/lb04.key#' \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e 's/nodeName: lb01/nodeName: lb04/' \
      -e 's/id: lb01/id: lb04/' \
      -e 's/format: json/format: text/' \
      "$WORK/agent-example.yaml" >"$WORK/agent-lb04.yaml"
}

install_controller_package() {
  local version="$1"
  log "installing Controller package ${version} on pve01"
  ssh_pve "rm -rf /tmp/arcalb-controller-${version} && mkdir -p /tmp/arcalb-controller-${version} && tar -xzf /tmp/arcalb-v020/arcalb-controller-${version}-linux-amd64.tar.gz -C /tmp/arcalb-controller-${version}"
  ssh_pve "/tmp/arcalb-controller-${version}/install.sh --no-start"
}

install_agent_package() {
  local host="$1" version="$2" user="$3"
  log "installing Agent package ${version} on ${host}"
  if [ "$user" = "root" ]; then
    ssh_pve "rm -rf /tmp/arcalb-agent-${version} && mkdir -p /tmp/arcalb-agent-${version} && tar -xzf /tmp/arcalb-v020/arcalb-agent-${version}-linux-amd64.tar.gz -C /tmp/arcalb-agent-${version} && /tmp/arcalb-agent-${version}/install.sh --no-start"
  else
    ssh_vm_root "$host" "$version" <<'EOF'
set -e
version=$1
rm -rf "/tmp/arcalb-agent-${version}"
mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v020/arcalb-agent-${version}-linux-amd64.tar.gz" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
EOF
  fi
}

upgrade_package() {
  local kind="$1" host="$2" version="$3" user="$4"
  log "upgrading ${kind} package to ${version} on ${host}"
  if [ "$user" = "root" ]; then
    if [ "$kind" = "controller" ]; then
      ssh_pve "rm -rf /tmp/arcalb-controller-${version} && mkdir -p /tmp/arcalb-controller-${version} && tar -xzf /tmp/arcalb-v020/arcalb-controller-${version}-linux-amd64.tar.gz -C /tmp/arcalb-controller-${version} && /tmp/arcalb-controller-${version}/install.sh"
    else
      ssh_pve "rm -rf /tmp/arcalb-agent-${version} && mkdir -p /tmp/arcalb-agent-${version} && tar -xzf /tmp/arcalb-v020/arcalb-agent-${version}-linux-amd64.tar.gz -C /tmp/arcalb-agent-${version} && /tmp/arcalb-agent-${version}/install.sh"
    fi
  else
    ssh_vm_root "$host" "$kind" "$version" <<'EOF'
set -e
kind=$1
version=$2
rm -rf "/tmp/arcalb-${kind}-${version}"
mkdir -p "/tmp/arcalb-${kind}-${version}"
tar -xzf "/tmp/arcalb-v020/arcalb-${kind}-${version}-linux-amd64.tar.gz" -C "/tmp/arcalb-${kind}-${version}"
"/tmp/arcalb-${kind}-${version}/install.sh"
EOF
  fi
}

agent_uuid() {
  ctl "agent list" | jq -r --arg node "$1" '.agents[] | select(.nodeName == $node) | .agentUuid'
}

agent_report_applied() {
  local node="$1" want_rev="${2:-}"
  local uuid
  uuid=$(agent_uuid "$node")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  if [ -n "$want_rev" ]; then
    ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$want_rev" '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) == $rev)' >/dev/null
  else
    ctl "report get --uuid ${uuid}" | jq -e '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) > 0)' >/dev/null
  fi
}

wait_agent_revision() {
  local node="$1" revision="$2"
  wait_until "${node} Agent applied revision ${revision}" "$TIMEOUT" agent_report_applied "$node" "$revision"
}

agent_version() {
  local node="$1" want="$2"
  ctl "agent list" | jq -e --arg node "$node" --arg version "$want" '.agents[] | select(.nodeName == $node and .version == $version)' >/dev/null
}

wait_agent_version() {
  local node="$1" want="$2"
  wait_until "${node} Agent registration reports version ${want}" "$TIMEOUT" agent_version "$node" "$want"
}

vpp_has_vip() {
  local host="$1" vip="$2"
  ssh_vm "$host" "sudo vppctl show lb vips verbose" 2>/dev/null | awk -v vip="$vip" '
    /^ ip[46]-/ {
      found = (index($0, vip) > 0 && $0 !~ / removed/)
      next
    }
    found { exit 0 }
    END { if (!found) exit 1 }
  '
}
route_has_vip() {
  local host="$1" vip="$2"
  ssh_vm "$host" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -q "${vip}/32"
}
vpp_lacks_vip() { ! vpp_has_vip "$1" "$2"; }
route_lacks_vip() { ! route_has_vip "$1" "$2"; }

client_route_ok() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null"
}
client_route_fails() {
  ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 2 http://10.82.0.102/ >/dev/null"
}
client_bgp_has_vip() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo vtysh -c 'show ip bgp 10.82.0.102/32'" 2>/dev/null | grep -q "192.168.1.47"
}
client_bgp_lacks_vip() {
  ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo vtysh -c 'show ip bgp 10.82.0.102/32'" 2>/dev/null | grep -q "65000"
}

wait_vm_nodes_applied() {
  local revision="$1"
  wait_agent_revision lb03 "$revision"
  wait_agent_revision lb04 "$revision"
}

# --- certificate and configuration setup -------------------------------------
log "generating lab certificates"
gen_certs
ssh_pve "mkdir -p /tmp/arcalb-v020"
ssh_pve "rm -rf /etc/arca-lb/controller /etc/arca-lb/agent /etc/arca-lb/operator"
mkdir -p "$WORK/pkg"
cp "$PACKAGES_DIR"/arcalb-*"$OLD_VERSION"*.tar.gz "$PACKAGES_DIR"/arcalb-*"$NEW_VERSION"*.tar.gz "$WORK/pkg/"
# fetch the packaged agent example for VM config generation
tar -xzf "$PACKAGES_DIR/arcalb-agent-${OLD_VERSION}-linux-amd64.tar.gz" -C "$WORK" ./config/agent.yaml.example
cp "$WORK/config/agent.yaml.example" "$WORK/agent-example.yaml"
write_configs

# copy packages and certificates to all nodes
for host in "$PROXMOX_HOST" "$LB3" "$LB4"; do
  if [ "$host" = "$PROXMOX_HOST" ]; then
    scp "${SSH_OPTS[@]}" "$WORK"/pkg/*.tar.gz "root@${PROXMOX_HOST}:/tmp/arcalb-v020/"
  else
    ssh_vm "$host" "mkdir -p /tmp/arcalb-v020"
    scp "${SSH_OPTS[@]}" "$WORK"/pkg/*.tar.gz "${SSH_USER}@${host}:/tmp/arcalb-v020/"
  fi
done

# --- external etcd (Docker on cp, not Kubernetes) ----------------------------
log "starting external etcd on ${CP}:23790"
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "sudo docker rm -f arcalb-etcd-v020 >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-etcd-v020 --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v020 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "external etcd is ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"

# --- Controller package on physical pve01 ------------------------------------
install_controller_package "$OLD_VERSION"
scp_to_pve "$WORK/controller.yaml" /tmp/arcalb-v020/controller.yaml
scp_to_pve "$WORK/certs/ca.crt" /tmp/arcalb-v020/ca.crt
scp_to_pve "$WORK/certs/server.crt" /tmp/arcalb-v020/server.crt
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v020/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v020/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v020/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/agent /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/controller.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/ca.crt /etc/arca-lb/operator/ca.crt; systemctl enable --now arcalb-controller"
wait_until "Controller is active on pve01" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'systemctl is-active --quiet arcalb-controller'"
wait_until "Controller management RPC is ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null'"

# --- targets and clusters -----------------------------------------------------
log "registering BareMetal and VM targets/clusters via arcalbctl"
ctl "target upsert --name baremetal-site --type BareMetal --region lab" >/dev/null
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "cluster upsert --name bm-edge --target baremetal-site --nodes pve01 --allowed-namespaces default --vip-ranges 10.90.0.0/24" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24" >/dev/null

# --- physical pve01 Agent package (noop dataplane) ---------------------------
install_agent_package "$PROXMOX_HOST" "$OLD_VERSION" root
scp_to_pve "$WORK/agent-pve01.yaml" /tmp/arcalb-v020/agent-pve01.yaml
scp_to_pve "$WORK/certs/pve01.crt" /tmp/arcalb-v020/pve01.crt
scp_to_pve "$WORK/certs/pve01.key" /tmp/arcalb-v020/pve01.key
ssh_pve "install -m 0640 -o root -g arcalb /tmp/arcalb-v020/agent-pve01.yaml /etc/arca-lb/agent.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/ca.crt /etc/arca-lb/agent/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/pve01.crt /etc/arca-lb/agent/pve01.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v020/pve01.key /etc/arca-lb/agent/pve01.key; systemctl enable arcalb-agent >/dev/null; systemctl restart arcalb-agent"

# --- VM Agents outside Kubernetes --------------------------------------------
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v020"
  scp "${SSH_OPTS[@]}" "$WORK/agent-${node}.yaml" "${SSH_USER}@${host}:/tmp/arcalb-v020/agent.yaml"
  scp "${SSH_OPTS[@]}" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v020/"
done

install_agent_package "$LB3" "$OLD_VERSION" ubuntu
install_agent_package "$LB4" "$OLD_VERSION" ubuntu
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm_root "$host" "$node" <<'EOF'
set -e
node=$1
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
# Stopping k3s-agent leaves already-running pod shims behind; stop the
# Kubernetes Agent process so its metrics port and VPP ownership are released.
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do
  ss -ltn 2>/dev/null | grep -q ':9090 ' || break
  sleep 1
done
install -m 0640 -o root -g arcalb /tmp/arcalb-v020/agent.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v020/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v020/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v020/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
systemctl restart arcalb-agent
EOF
done

wait_agent_revision pve01 ""
wait_agent_revision lb03 ""
wait_agent_revision lb04 ""
log "all three Agents enrolled and applied their initial snapshots"

# --- authorization checks -----------------------------------------------------
log "checking node authorization on the real control plane"
scp_to_pve "$WORK/certs/lb03.crt" /tmp/arcalb-v020/lb03.crt
scp_to_pve "$WORK/certs/lb03.key" /tmp/arcalb-v020/lb03.key
if ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /tmp/arcalb-v020/lb03.crt --key /tmp/arcalb-v020/lb03.key --ca /etc/arca-lb/operator/ca.crt agent list" >"$WORK/agent-mgmt.out" 2>&1; then
  fail "Agent certificate was allowed to call ManagementService"
fi
grep -q "PermissionDenied" "$WORK/agent-mgmt.out" || { cat "$WORK/agent-mgmt.out" >&2; fail "Agent ManagementService call did not fail with PermissionDenied"; }
echo "    PASS: Agent certificate rejected by ManagementService (PermissionDenied)"

# --- physical bare-metal VIP CRUD through Agent ACK/report -------------------
log "bare-metal VIP create/update/delete on bm-edge (physical pve01 Agent)"
ctl "vip upsert --namespace default --name bm-web --cluster bm-edge --address 10.90.0.10 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" >/dev/null
rev=$(ctl "snapshot get --cluster bm-edge" | jq -r '.snapshot.revision')
wait_agent_revision pve01 "$rev"
ctl "vip upsert --namespace default --name bm-web --cluster bm-edge --address 10.90.0.10 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.12:1" >/dev/null
rev=$((rev + 1))
wait_agent_revision pve01 "$rev"
wait_until "bare-metal VIP is not programmed on VM nodes" 20 bash -c "! ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB3} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -q 10.90.0.10"
ctl "vip delete --namespace default --name bm-web" >/dev/null
rev=$((rev + 1))
wait_agent_revision pve01 "$rev"
ctl "vip list --cluster bm-edge" | jq -e '.vips == null or (.vips | length) == 0' >/dev/null
echo "    PASS: bare-metal VIP create/update/delete applied by pve01 Agent"

# --- VM VIP with real VPP/FRR/BGP/GRE4 traffic --------------------------------
log "VM VIP create on vm-edge (lb03/lb04, real VPP 25.10 + FRR 10.7)"
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
rev=$(ctl "snapshot get --cluster vm-edge" | jq -r '.snapshot.revision')
wait_vm_nodes_applied "$rev"
wait_until "lb03 VPP has vm-web" 60 vpp_has_vip "$LB3" 10.82.0.102
wait_until "lb04 VPP has vm-web" 60 vpp_has_vip "$LB4" 10.82.0.102
wait_until "lb03 FRR route has vm-web" 60 route_has_vip "$LB3" 10.82.0.102
wait_until "lb04 FRR route has vm-web" 60 route_has_vip "$LB4" 10.82.0.102
wait_until "client BGP route has vm-web" 60 client_bgp_has_vip
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19"
wait_until "client HTTP through 10.82.0.102" 60 client_route_ok
for _ in $(seq 1 12); do
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.82.0.102/" || true
done >"$WORK/backend-hosts.txt"
if ! grep -q "arcalb-backend01" "$WORK/backend-hosts.txt" || ! grep -q "arcalb-backend02" "$WORK/backend-hosts.txt"; then
  cat "$WORK/backend-hosts.txt" >&2
  fail "GRE4 traffic did not reach both backends"
fi
echo "    PASS: GRE4 traffic reached both backends through lb03/lb04"

log "VM VIP update (remove backend02) and restore"
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
rev=$((rev + 1))
wait_vm_nodes_applied "$rev"
wait_until "client HTTP after VM VIP update" 60 client_route_ok
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
rev=$((rev + 1))
wait_vm_nodes_applied "$rev"
wait_until "client HTTP after VM VIP restore" 60 client_route_ok
echo "    PASS: VM VIP update applied and traffic preserved"

log "VM VIP delete removes VPP, FRR and BGP state"
ctl "vip delete --namespace default --name vm-web" >/dev/null
rev=$((rev + 1))
wait_vm_nodes_applied "$rev"
wait_until "lb03 VPP removes vm-web" 60 vpp_lacks_vip "$LB3" 10.82.0.102
wait_until "lb04 VPP removes vm-web" 60 vpp_lacks_vip "$LB4" 10.82.0.102
wait_until "lb03 FRR removes vm-web" 60 route_lacks_vip "$LB3" 10.82.0.102
wait_until "lb04 FRR removes vm-web" 60 route_lacks_vip "$LB4" 10.82.0.102
wait_until "client BGP withdraws vm-web" 60 client_bgp_lacks_vip
wait_until "client traffic fails after VM VIP delete" 30 client_route_fails
echo "    PASS: VM VIP deletion withdrew VPP/FRR/BGP state"

log "recreate vm-web for reboot and upgrade tests"
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
rev=$((rev + 1))
wait_vm_nodes_applied "$rev"
wait_until "client HTTP after VM VIP recreate" 60 client_route_ok

# --- OS reboot recovery on VM LB nodes ---------------------------------------
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  log "rebooting VM LB node ${node} (${host})"
  boot_before=$(ssh_vm "$host" "cat /proc/sys/kernel/random/boot_id")
  ssh_vm "$host" "sudo systemctl reboot" >/dev/null 2>&1 || true
  sleep 8
  wait_until "${node} returns after reboot with new boot_id" 180 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${host} 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | grep -vq '^${boot_before}$'"
  wait_until "${node} vpp/frr/agent are active" 120 ssh_vm "$host" "systemctl is-active --quiet vpp && systemctl is-active --quiet frr && systemctl is-active --quiet arcalb-agent"
  wait_agent_revision "$node" "$rev"
  wait_until "${node} VPP restored vm-web" 120 vpp_has_vip "$host" 10.82.0.102
  wait_until "${node} FRR restored vm-web" 120 route_has_vip "$host" 10.82.0.102
  wait_until "client HTTP after ${node} reboot" 120 client_route_ok
  echo "    PASS: ${node} recovered automatically after OS reboot"
done

# --- Agent package upgrade and rollback on VM nodes --------------------------
# /tmp is cleared by the OS reboot above, so copy both package versions again.
for host in "$LB3" "$LB4"; do
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v020"
  scp "${SSH_OPTS[@]}" "$WORK"/pkg/*.tar.gz "${SSH_USER}@${host}:/tmp/arcalb-v020/"
done
uuid_lb03_before=$(agent_uuid lb03)
uuid_lb04_before=$(agent_uuid lb04)
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  upgrade_package agent "$host" "$NEW_VERSION" ubuntu
  wait_until "${node} service active after upgrade" 60 ssh_vm "$host" "systemctl is-active --quiet arcalb-agent"
  wait_until "${node} version file is ${NEW_VERSION}" 60 ssh_vm "$host" "test \"\$(cat /usr/local/lib/arca-lb/agent.version)\" = '${NEW_VERSION}'"
  wait_agent_version "$node" "$NEW_VERSION"
  wait_agent_revision "$node" "$rev"
done
wait_until "client HTTP after VM Agent upgrade" 60 client_route_ok
[ "$(agent_uuid lb03)" = "$uuid_lb03_before" ] || fail "lb03 UUID changed across upgrade"
[ "$(agent_uuid lb04)" = "$uuid_lb04_before" ] || fail "lb04 UUID changed across upgrade"
echo "    PASS: VM Agent package upgraded with config/UUID preserved"

for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  upgrade_package agent "$host" "$OLD_VERSION" ubuntu
  wait_until "${node} service active after rollback" 60 ssh_vm "$host" "systemctl is-active --quiet arcalb-agent"
  wait_until "${node} version file is ${OLD_VERSION}" 60 ssh_vm "$host" "test \"\$(cat /usr/local/lib/arca-lb/agent.version)\" = '${OLD_VERSION}'"
  wait_agent_version "$node" "$OLD_VERSION"
  wait_agent_revision "$node" "$rev"
done
wait_until "client HTTP after VM Agent rollback" 60 client_route_ok
[ "$(agent_uuid lb03)" = "$uuid_lb03_before" ] || fail "lb03 UUID changed across rollback"
[ "$(agent_uuid lb04)" = "$uuid_lb04_before" ] || fail "lb04 UUID changed across rollback"
echo "    PASS: VM Agent package rolled back with config/UUID preserved"

# --- Controller package upgrade/rollback and physical Agent package ----------
controller_rev=$(ctl "snapshot get --cluster vm-edge" | jq -r '.snapshot.revision')
upgrade_package controller "$PROXMOX_HOST" "$NEW_VERSION" root
wait_until "Controller service active after upgrade" 60 ssh_pve "systemctl is-active --quiet arcalb-controller"
wait_until "Controller version file is ${NEW_VERSION}" 60 ssh_pve "test \"\$(cat /usr/local/lib/arca-lb/controller.version)\" = '${NEW_VERSION}'"
wait_until "Controller management ready after upgrade" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt snapshot get --cluster vm-edge >/dev/null'"
wait_agent_revision lb03 "$controller_rev"
wait_agent_revision lb04 "$controller_rev"
wait_until "client HTTP after Controller upgrade" 60 client_route_ok
echo "    PASS: Controller package upgraded with revision/state preserved"

upgrade_package controller "$PROXMOX_HOST" "$OLD_VERSION" root
wait_until "Controller service active after rollback" 60 ssh_pve "systemctl is-active --quiet arcalb-controller"
wait_until "Controller version file is ${OLD_VERSION}" 60 ssh_pve "test \"\$(cat /usr/local/lib/arca-lb/controller.version)\" = '${OLD_VERSION}'"
wait_until "Controller management ready after rollback" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt snapshot get --cluster vm-edge >/dev/null'"
wait_agent_revision lb03 "$controller_rev"
wait_agent_revision lb04 "$controller_rev"
wait_until "client HTTP after Controller rollback" 60 client_route_ok
echo "    PASS: Controller package rolled back with revision/state preserved"

upgrade_package agent "$PROXMOX_HOST" "$NEW_VERSION" root
wait_until "pve01 Agent active after upgrade" 60 ssh_pve "systemctl is-active --quiet arcalb-agent"
wait_until "pve01 Agent version file is ${NEW_VERSION}" 60 ssh_pve "test \"\$(cat /usr/local/lib/arca-lb/agent.version)\" = '${NEW_VERSION}'"
wait_agent_version pve01 "$NEW_VERSION"
wait_agent_revision pve01 "$controller_rev"
upgrade_package agent "$PROXMOX_HOST" "$OLD_VERSION" root
wait_until "pve01 Agent active after rollback" 60 ssh_pve "systemctl is-active --quiet arcalb-agent"
wait_until "pve01 Agent version file is ${OLD_VERSION}" 60 ssh_pve "test \"\$(cat /usr/local/lib/arca-lb/agent.version)\" = '${OLD_VERSION}'"
wait_agent_version pve01 "$OLD_VERSION"
wait_agent_revision pve01 "$controller_rev"
echo "    PASS: physical pve01 Agent package upgraded and rolled back"

log "all v0.20.0 bare-metal/VM acceptance checks passed"
