#!/usr/bin/env bash
# v0.21.0 management across two independent Kubernetes clusters.
#
# Topology:
#   pve01 (192.168.1.11)  central Controller package + external etcd client
#   arcalb-cp (192.168.1.41) Docker external etcd + k3s server for tokyo-k8s
#   lb01/lb02             tokyo-k8s workers (Helm Agent-only, source=controller)
#   lb03/lb04             osaka-k8s (lb03 server, lb04 agent; node names lb01/lb02)
#                         Helm Agent-only, source=controller
#   client (192.168.1.46) GRE4 traffic to tokyo and osaka VIPs
#
# Requires: packages built with `make packages VERSION=v0.21.0`, Helm and kubectl
# on the workstation, ENABLE_MULTI_CLUSTER=1 lab, and Docker on arcalb-cp.
# The script restores cluster A's original CRD-source workloads and rejoins
# lb03/lb04 to cluster A on exit unless KEEP_LAB=1.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.21.0}"
IMAGE_TAG="${IMAGE_TAG:-v0.21.0-lab}"
LEGACY_IMAGE_TAG="${LEGACY_IMAGE_TAG:-v0.15.0-lab}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
HELM_BIN="${HELM_BIN:-helm}"
KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
TIMEOUT="${TIMEOUT:-180}"
KEEP_LAB="${KEEP_LAB:-0}"
CLUSTER_B_CREATED=0
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
if [ ! -f "$CONTROLLER_ARCHIVE" ]; then
  echo "error: missing $CONTROLLER_ARCHIVE (run: make packages VERSION=${VERSION})" >&2
  exit 1
fi
for bin in "$HELM_BIN" "$KUBECTL_BIN"; do
  if ! command -v "$bin" >/dev/null 2>&1 && [ ! -x "$bin" ]; then
    echo "error: $bin not found" >&2
    exit 1
  fi
done

WORK="$(mktemp -d)"
KUBECONFIG_A="$WORK/kubeconfig-a"
KUBECONFIG_B="$WORK/kubeconfig-b"
TOKEN_A="$(ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo cat /var/lib/rancher/k3s/server/node-token')"

log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }

ssh_vm() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
ssh_vm_cmd() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$*"
}
ssh_vm_root() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"
}
ssh_vm_root_cmd() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' <<<"$*"
}
ssh_pve() {
  ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"
}
scp_to_vm() {
  scp "${SSH_OPTS[@]}" "$1" "${SSH_USER}@${2}:${3}"
}
scp_to_pve() {
  scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:${2}"
}
kubectl_a() { "$KUBECTL_BIN" --kubeconfig "$KUBECONFIG_A" "$@"; }
kubectl_b() { "$KUBECTL_BIN" --kubeconfig "$KUBECONFIG_B" "$@"; }
helm_a() { KUBECONFIG="$KUBECONFIG_A" "$HELM_BIN" "$@"; }
helm_b() { KUBECONFIG="$KUBECONFIG_B" "$HELM_BIN" "$@"; }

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
    -subj "/CN=arca-lb-v021-lab-ca" \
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
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/server.key" 2>/dev/null
  openssl req -new -key "$dir/server.key" -subj "/CN=server" -out "$dir/server.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/server.ext" -out "$dir/server.crt" >/dev/null 2>&1
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/operator.key" 2>/dev/null || \
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/operator.key" 2>/dev/null
  openssl req -new -key "$dir/operator.key" -subj "/CN=operator" -out "$dir/operator.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/operator.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/operator.crt" >/dev/null 2>&1
  gen_agent_cert "$dir" tokyo-lb01 "URI:spiffe://tokyo-k8s/arcalb-lb01"
  gen_agent_cert "$dir" tokyo-lb02 "URI:spiffe://tokyo-k8s/arcalb-lb02"
  gen_agent_cert "$dir" osaka-lb01 "URI:spiffe://osaka-k8s/arcalb-lb01"
  gen_agent_cert "$dir" osaka-lb02 "URI:spiffe://osaka-k8s/arcalb-lb02"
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

write_controller_config() {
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
    keyPrefix: /arca-lb/controller/v1-v021-lab
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
EOF
}

cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: restoring lab"
    for host in "$LB3" "$LB4"; do
      ssh_vm_root "$host" <<'EOF' >/dev/null 2>&1 || true
set +e
for chain in OUTPUT INPUT; do
  while iptables -C "$chain" -p tcp -d 192.168.1.11 --dport 9443 -j REJECT --reject-with tcp-reset 2>/dev/null; do
    iptables -D "$chain" -p tcp -d 192.168.1.11 --dport 9443 -j REJECT --reject-with tcp-reset
  done
  while iptables -C "$chain" -p tcp -s 192.168.1.11 --sport 9443 -j REJECT --reject-with tcp-reset 2>/dev/null; do
    iptables -D "$chain" -p tcp -s 192.168.1.11 --sport 9443 -j REJECT --reject-with tcp-reset
  done
done
EOF
    done
    if [ -f "$KUBECONFIG_A" ]; then
      helm_a uninstall arcalb-remote-a -n arcalb-remote >/dev/null 2>&1 || true
      kubectl_a delete namespace arcalb-remote --ignore-not-found --wait=false >/dev/null 2>&1 || true
    fi
    if [ -f "$KUBECONFIG_B" ]; then
      helm_b uninstall arcalb-remote-b -n arcalb-remote >/dev/null 2>&1 || true
      kubectl_b delete namespace arcalb-remote --ignore-not-found --wait=false >/dev/null 2>&1 || true
    fi
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo docker rm -f arcalb-etcd-v021 >/dev/null 2>&1 || true' >/dev/null 2>&1

    # Restore cluster A original CRD-source Operator/Agent workloads.
    if [ -f "$KUBECONFIG_A" ]; then
      kubectl_a apply -f "$ROOT/config/crd/bases/" >/dev/null 2>&1 || true
      kubectl_a apply -f "$ROOT/config/rbac/" >/dev/null 2>&1 || true
      sed "s|image: arcalb-operator:latest|image: arcalb-operator:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" \
        "$ROOT/config/manager/manager.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
      sed "s|image: arcalb-agent:latest|image: arcalb-agent:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" \
        "$ROOT/config/agent/daemonset.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
    fi

    # Tear down cluster B and rejoin lb03/lb04 to cluster A.
    if [ "$CLUSTER_B_CREATED" = "1" ] || [ -f "$KUBECONFIG_B" ]; then
      for host in "$LB3" "$LB4"; do
        ssh_vm_root "$host" <<'EOF' >/dev/null 2>&1 || true
set +e
[ -x /usr/local/bin/k3s ] && cp /usr/local/bin/k3s /opt/k3s.bin
if [ -x /usr/local/bin/k3s-uninstall.sh ]; then /usr/local/bin/k3s-uninstall.sh; fi
if [ -x /usr/local/bin/k3s-agent-uninstall.sh ]; then /usr/local/bin/k3s-agent-uninstall.sh; fi
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
EOF
        ssh_vm_root "$host" "$TOKEN_A" <<'EOF' >/dev/null 2>&1 || true
set +e
token=$1
host_ip=$(hostname -I | awk '{print $1}')
[ -x /opt/k3s.bin ] && install -m 0755 /opt/k3s.bin /usr/local/bin/k3s
curl -sfL https://get.k3s.io | INSTALL_K3S_SKIP_DOWNLOAD=true K3S_URL="https://192.168.1.41:6443" K3S_TOKEN="$token" INSTALL_K3S_EXEC="agent --node-ip ${host_ip}" sh -
EOF
      done
      # Wait for cluster A nodes and restore old Agent pods on lb03/lb04.
      for _ in $(seq 1 90); do
        ready=$(kubectl_a get nodes --no-headers 2>/dev/null | grep -c ' Ready ' || true)
        [ "$ready" -ge 5 ] && break
        sleep 2
      done
      for host in "$LB3" "$LB4"; do
        ssh_vm_root_cmd "$host" 'if [ -f /opt/arcalb-legacy-images.tar ]; then k3s ctr images import /opt/arcalb-legacy-images.tar >/dev/null 2>&1 || true; fi; rm -f /opt/arcalb-legacy-images.tar' >/dev/null 2>&1 || true
      done
      for node in arcalb-lb03 arcalb-lb04; do
        kubectl_a delete pod -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector "spec.nodeName=${node}" --ignore-not-found >/dev/null 2>&1 || true
      done
      for _ in $(seq 1 90); do
        ready=$(kubectl_a get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector spec.nodeName=arcalb-lb03 -o jsonpath='{.items[0].status.containerStatuses[0].ready}' 2>/dev/null || true)
        [ "$ready" = "true" ] && break
        sleep 2
      done
    fi
    for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
      ssh_vm_root_cmd "$host" 'rm -rf /etc/arca-lb/agent-certs /opt/k3s.bin /opt/arcalb-legacy-images.tar' >/dev/null 2>&1 || true
    done
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19; sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

agent_uuid() {
  ctl "agent list" | jq -r --arg target "$1" --arg node "$2" '.agents[] | select(.targetRef == $target and .nodeName == $node) | .agentUuid'
}
agent_report() {
  local target="$1" node="$2"
  local uuid
  uuid=$(agent_uuid "$target" "$node")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  ctl "report get --uuid ${uuid}"
}
agent_report_applied() {
  local target="$1" node="$2" want_rev="${3:-}"
  local uuid
  uuid=$(agent_uuid "$target" "$node")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  if [ -n "$want_rev" ]; then
    ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$want_rev" '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) == $rev)' >/dev/null
  else
    ctl "report get --uuid ${uuid}" | jq -e '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) > 0)' >/dev/null
  fi
}
agent_report_fresh() {
  local target="$1" node="$2" want_fresh="$3" want_rev="${4:-}"
  local uuid
  uuid=$(agent_uuid "$target" "$node")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  if [ -n "$want_rev" ]; then
    ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$want_rev" --argjson fresh "$want_fresh" '.found == true and ((.report.fresh // false) == $fresh) and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) == $rev)' >/dev/null
  else
    ctl "report get --uuid ${uuid}" | jq -e --argjson fresh "$want_fresh" '.found == true and ((.report.fresh // false) == $fresh)' >/dev/null
  fi
}
wait_agent_revision() {
  local target="$1" node="$2" revision="$3"
  wait_until "${target}/${node} Agent applied revision ${revision}" "$TIMEOUT" agent_report_applied "$target" "$node" "$revision"
}
agent_report_revision() {
  agent_report "$1" "$2" | jq -r '.report.revision'
}
agent_report_lastsync() {
  agent_report "$1" "$2" | jq -r '.report.lastSyncUnixNano'
}
agent_report_revision_is() {
  [ "$(agent_report_revision "$1" "$2")" = "$3" ]
}
agent_report_lastsync_changed() {
  [ "$(agent_report_lastsync "$1" "$2")" != "$3" ]
}

vpp_has_vip() {
  local host="$1" vip="$2"
  ssh_vm "$host" "sudo vppctl show lb vips verbose" 2>/dev/null | awk -v vip="$vip" '
    /^ ip[46]-/ { found = (index($0, vip) > 0 && $0 !~ /removed/); next }
    found { exit 0 }
    END { if (!found) exit 1 }
  '
}
vpp_lacks_vip() { ! vpp_has_vip "$1" "$2"; }
route_has_vip() {
  ssh_vm "$1" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -q "${2}/32"
}
route_lacks_vip() { ! route_has_vip "$1" "$2"; }
client_curl_ok() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://$1/ >/dev/null"
}
client_curl_fails() {
  ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 2 http://$1/ >/dev/null"
}
client_bgp_has() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo vtysh -c 'show ip bgp $1/32'" 2>/dev/null | grep -q "65000"
}
client_bgp_lacks() {
  ! ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo vtysh -c 'show ip bgp $1/32'" 2>/dev/null | grep -q "65000"
}
agent_status_field() {
  local host="$1" field="$2"
  ssh_vm "$host" "curl -sf --max-time 2 http://127.0.0.1:9090/status" | jq -r ".${field}"
}
wait_agent_status() {
  local host="$1" field="$2" want="$3"
  wait_until "${host} Agent /status ${field}=${want}" 60 bash -c "[ \"\$(ssh ${SSH_OPTS[*]} ${SSH_USER}@${host} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | jq -r '.${field}')\" = '${want}' ]"
}

helm_daemonset_ready() {
  local kubeconfig="$1"
  local desired updated available
  desired=$("$KUBECTL_BIN" --kubeconfig "$kubeconfig" -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null || true)
  updated=$("$KUBECTL_BIN" --kubeconfig "$kubeconfig" -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.updatedNumberScheduled}' 2>/dev/null || true)
  available=$("$KUBECTL_BIN" --kubeconfig "$kubeconfig" -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.numberAvailable}' 2>/dev/null || true)
  [ -n "$desired" ] && [ "$desired" != "0" ] && [ "$desired" = "$updated" ] && [ "$desired" = "$available" ]
}
helm_a_ready() { helm_daemonset_ready "$KUBECONFIG_A"; }
helm_b_ready() { helm_daemonset_ready "$KUBECONFIG_B"; }

# --- setup -------------------------------------------------------------------
log "generating certificates and controller config"
gen_certs
write_controller_config
mkdir -p "$WORK/pkg"
cp "$CONTROLLER_ARCHIVE" "$WORK/pkg/"

log "starting external etcd on ${CP}:23790"
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "sudo docker rm -f arcalb-etcd-v021 >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-etcd-v021 --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v021 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "external etcd is ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"

log "installing Controller package ${VERSION} on pve01"
ssh_pve "mkdir -p /tmp/arcalb-v021 && rm -rf /tmp/arcalb-controller-${VERSION} && mkdir -p /tmp/arcalb-controller-${VERSION}"
scp_to_pve "$CONTROLLER_ARCHIVE" "/tmp/arcalb-v021/$(basename "$CONTROLLER_ARCHIVE")"
ssh_pve "tar -xzf /tmp/arcalb-v021/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION} && /tmp/arcalb-controller-${VERSION}/install.sh --no-start"
scp_to_pve "$WORK/controller.yaml" /tmp/arcalb-v021/controller.yaml
scp_to_pve "$WORK/certs/ca.crt" /tmp/arcalb-v021/ca.crt
scp_to_pve "$WORK/certs/server.crt" /tmp/arcalb-v021/server.crt
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v021/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v021/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v021/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/controller.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v021/ca.crt /etc/arca-lb/operator/ca.crt; systemctl enable --now arcalb-controller"
wait_until "Controller management RPC ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null'"

# --- kubeconfigs and cluster B ----------------------------------------------
log "collecting cluster A kubeconfig and creating independent cluster B"
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo cat /etc/rancher/k3s/k3s.yaml' | sed "s|https://127.0.0.1:6443|https://${CP}:6443|" >"$KUBECONFIG_A"
wait_until "cluster A nodes are ready" 60 bash -c "'$KUBECTL_BIN' --kubeconfig '$KUBECONFIG_A' get nodes --no-headers | grep -c ' Ready ' | grep -q '^[3-9]'"

# Remove cluster A's original CRD-source Operator/Agent workloads so only the
# Helm-installed Controller-source Agent runs during the test.
kubectl_a delete daemonset arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete deployment arca-lb-operator -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-agent -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-operator -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
for host in "$LB1" "$LB2"; do
  ssh_vm_root_cmd "$host" 'pkill -f "^/app/arcalb-agent" >/dev/null 2>&1 || true; for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ":9090 " || break; sleep 1; done' >/dev/null 2>&1 || true
done

for host in "$LB3" "$LB4"; do
  ssh_vm_root "$host" "$LEGACY_IMAGE_TAG" <<'EOF'
set -e
legacy_tag=$1
k3s ctr images export /opt/arcalb-legacy-images.tar "docker.io/library/arcalb-agent:${legacy_tag}" "docker.io/library/arcalb-operator:${legacy_tag}" >/dev/null 2>&1 || true
cp /usr/local/bin/k3s /opt/k3s.bin
if [ -x /usr/local/bin/k3s-agent-uninstall.sh ]; then /usr/local/bin/k3s-agent-uninstall.sh; fi
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
install -m 0755 /opt/k3s.bin /usr/local/bin/k3s
EOF
done
ssh_vm_root "$LB3" <<'EOF'
set -e
curl -sfL https://get.k3s.io | INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_EXEC="server --node-name arcalb-lb01 --node-ip 192.168.1.47 --advertise-address 192.168.1.47 --tls-san 192.168.1.47 --cluster-cidr 10.52.0.0/16 --service-cidr 10.53.0.0/16 --disable traefik --disable servicelb --write-kubeconfig-mode 644" sh -
EOF
CLUSTER_B_CREATED=1
wait_until "cluster B server is ready" 120 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB3} 'sudo k3s kubectl get nodes --no-headers' | grep -Eq '^arcalb-lb01[[:space:]]+Ready'"
TOKEN_B="$(ssh_vm "$LB3" 'sudo cat /var/lib/rancher/k3s/server/node-token')"
ssh_vm_root "$LB4" "$TOKEN_B" <<'EOF'
set -e
token=$1
curl -sfL https://get.k3s.io | INSTALL_K3S_SKIP_DOWNLOAD=true K3S_URL="https://192.168.1.47:6443" K3S_TOKEN="$token" INSTALL_K3S_EXEC="agent --node-name arcalb-lb02 --node-ip 192.168.1.48" sh -
EOF
wait_until "cluster B has two Ready nodes (arcalb-lb01/arcalb-lb02)" 120 ssh_vm "$LB3" "sudo k3s kubectl get nodes --no-headers | grep -c ' Ready ' | grep -q '^2$'"
ssh_vm "$LB3" 'sudo cat /etc/rancher/k3s/k3s.yaml' | sed "s|https://127.0.0.1:6443|https://${LB3}:6443|" >"$KUBECONFIG_B"

# --- build and import Agent image -------------------------------------------
log "building Agent image ${IMAGE_TAG} on ${CP}"
SRC_TAR="$WORK/src.tar.gz"
COPYFILE_DISABLE=1 tar --exclude=.git --exclude=.gocache --exclude=.gomodcache \
  --exclude=.gotmp --exclude=bin --exclude=dist --exclude='octavia-driver/.venv' \
  -czf "$SRC_TAR" -C "$ROOT" .
scp "${SSH_OPTS[@]}" "$SRC_TAR" "${SSH_USER}@${CP}:/tmp/arcalb-v021-src.tar.gz"
ssh_vm_root "$CP" "$IMAGE_TAG" <<'EOF'
set -e
tag=$1
src="$(mktemp -d /tmp/arcalb-v021-src.XXXXXX)"
tar --no-same-owner -xzf /tmp/arcalb-v021-src.tar.gz -C "$src"
cd "$src"
docker build -f deploy/docker/Dockerfile.agent -t "arcalb-agent:${tag}" . >/dev/null
docker save "arcalb-agent:${tag}" | gzip >/tmp/arcalb-agent-v021.tar.gz
rm -rf "$src"
EOF
for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
  scp "${SSH_OPTS[@]}" "${SSH_USER}@${CP}:/tmp/arcalb-agent-v021.tar.gz" "${SSH_USER}@${host}:/tmp/arcalb-agent-v021.tar.gz"
  ssh_vm_root_cmd "$host" 'k3s ctr images import /tmp/arcalb-agent-v021.tar.gz >/dev/null'
done

# --- node-local certificates ------------------------------------------------
for spec in "${LB1}:tokyo-lb01" "${LB2}:tokyo-lb02" "${LB3}:osaka-lb01" "${LB4}:osaka-lb02"; do
  host="${spec%%:*}"; name="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v021-certs"
  scp "${SSH_OPTS[@]}" "$WORK/certs/ca.crt" "$WORK/certs/${name}.crt" "$WORK/certs/${name}.key" "${SSH_USER}@${host}:/tmp/arcalb-v021-certs/"
  ssh_vm_root "$host" "$name" <<'EOF'
set -e
name=$1
install -d -m 0700 /etc/arca-lb/agent-certs
install -m 0600 "/tmp/arcalb-v021-certs/${name}.crt" /etc/arca-lb/agent-certs/client.crt
install -m 0600 "/tmp/arcalb-v021-certs/${name}.key" /etc/arca-lb/agent-certs/client.key
install -m 0600 /tmp/arcalb-v021-certs/ca.crt /etc/arca-lb/agent-certs/ca.crt
EOF
done

# --- Controller targets/clusters/VIPs ---------------------------------------
log "registering two Kubernetes targets, three LBClusters and VIPs"
ctl "target upsert --name tokyo-k8s --type Kubernetes --region tokyo" >/dev/null
ctl "target upsert --name osaka-k8s --type Kubernetes --region osaka" >/dev/null
ctl "cluster upsert --name tokyo-public --target tokyo-k8s --nodes arcalb-lb01 --allowed-namespaces default --vip-ranges 10.80.0.0/24" >/dev/null
ctl "cluster upsert --name tokyo-internal --target tokyo-k8s --nodes arcalb-lb02 --allowed-namespaces default --vip-ranges 10.80.0.0/24" >/dev/null
ctl "cluster upsert --name osaka-public --target osaka-k8s --nodes arcalb-lb01,arcalb-lb02 --allowed-namespaces default --vip-ranges 10.82.0.0/24" >/dev/null
ctl "vip upsert --namespace default --name tokyo-web --cluster tokyo-public --address 10.80.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
ctl "vip upsert --namespace default --name tokyo-internal --cluster tokyo-internal --address 10.80.0.100 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
ctl "vip upsert --namespace default --name osaka-web --cluster osaka-public --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null

# Clear retained VPP/FRR state left by the lab's previous CRD-source Agents so
# the stateless Agents start from the Controller's desired configuration.
for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
  ssh_vm_root_cmd "$host" 'systemctl restart vpp frr; for _ in $(seq 1 30); do vppctl show version >/dev/null 2>&1 && break; sleep 1; done; sleep 6' >/dev/null
done

# --- Helm Agent-only installs ------------------------------------------------
log "installing Agent-only Helm releases on cluster A (tokyo-k8s) and cluster B (osaka-k8s)"
helm_a install arcalb-remote-a "$ROOT/deploy/helm/arca-lb" -n arcalb-remote --create-namespace --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=192.168.1.11:9443 \
  --set agent.controller.targetRef=tokyo-k8s \
  --set agent.controller.heartbeatInterval=2s \
  --set agent.controller.statusFreshness=6s \
  --set agent.controller.reconnectMin=500ms \
  --set agent.controller.reconnectMax=3s \
  --set agent.image.repository=arcalb-agent \
  --set agent.image.tag="$IMAGE_TAG" \
  --set agent.image.pullPolicy=IfNotPresent >/dev/null
helm_b install arcalb-remote-b "$ROOT/deploy/helm/arca-lb" -n arcalb-remote --create-namespace --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=192.168.1.11:9443 \
  --set agent.controller.targetRef=osaka-k8s \
  --set agent.controller.heartbeatInterval=2s \
  --set agent.controller.statusFreshness=6s \
  --set agent.controller.reconnectMin=500ms \
  --set agent.controller.reconnectMax=3s \
  --set agent.image.repository=arcalb-agent \
  --set agent.image.tag="$IMAGE_TAG" \
  --set agent.image.pullPolicy=IfNotPresent >/dev/null
if ! wait_until "cluster A Helm Agent DaemonSet is ready" 180 helm_a_ready; then
  kubectl_a get pods -n arcalb-remote -o wide >&2 || true
  kubectl_a describe pods -n arcalb-remote >&2 || true
  kubectl_a logs -n arcalb-remote -l app.kubernetes.io/name=arca-lb-agent --all-containers --tail=100 >&2 || true
  exit 1
fi
if ! wait_until "cluster B Helm Agent DaemonSet is ready" 180 helm_b_ready; then
  kubectl_b get pods -n arcalb-remote -o wide >&2 || true
  kubectl_b describe pods -n arcalb-remote >&2 || true
  kubectl_b logs -n arcalb-remote -l app.kubernetes.io/name=arca-lb-agent --all-containers --tail=100 >&2 || true
  for host in "$LB3" "$LB4"; do
    ssh_vm_cmd "$host" 'systemctl is-active k3s k3s-agent 2>&1; sudo k3s ctr images ls 2>/dev/null | grep arcalb || true' >&2 || true
  done
  exit 1
fi

# --- initial convergence and isolation --------------------------------------
log "waiting for four Agents to auto-resolve their clusters and apply configuration"
for spec in "tokyo-k8s:arcalb-lb01" "tokyo-k8s:arcalb-lb02" "osaka-k8s:arcalb-lb01" "osaka-k8s:arcalb-lb02"; do
  wait_until "${spec} Agent reports applied and fresh" 120 agent_report_fresh "${spec%%:*}" "${spec##*:}" true
done
rev=$(ctl "snapshot get --cluster osaka-public" | jq -r '.snapshot.revision')
for spec in "tokyo-k8s:arcalb-lb01" "tokyo-k8s:arcalb-lb02" "osaka-k8s:arcalb-lb01" "osaka-k8s:arcalb-lb02"; do
  wait_agent_revision "${spec%%:*}" "${spec##*:}" "$rev"
done
wait_until "lb01 VPP has tokyo-web only" 60 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -q 10.80.0.102"
wait_until "lb01 VPP lacks tokyo-internal/osaka VIPs" 30 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -Eq '10.80.0.100|10.82.0.102' && exit 1 || exit 0"
wait_until "lb02 VPP has tokyo-internal only" 60 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB2} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -q 10.80.0.100"
wait_until "lb02 VPP lacks tokyo-public/osaka VIPs" 30 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB2} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -Eq '10.80.0.102|10.82.0.102' && exit 1 || exit 0"
for host in "$LB3" "$LB4"; do
  wait_until "${host} VPP has osaka-web" 60 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${host} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -q 10.82.0.102"
  wait_until "${host} VPP lacks tokyo VIPs" 30 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${host} 'sudo vppctl show lb vips verbose' 2>/dev/null | grep -Eq '10.80.0.100|10.80.0.102' && exit 1 || exit 0"
done
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 via 10.80.0.21 dev ens19; sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19"
wait_until "client traffic to tokyo VIP" 60 client_curl_ok 10.80.0.102
wait_until "client traffic to osaka VIP" 60 client_curl_ok 10.82.0.102
wait_until "client BGP has osaka VIP" 60 client_bgp_has 10.82.0.102
wait_until "lb01 Agent /status is connected and fresh" 60 bash -c "[ \"\$(ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | jq -r '.connected,.status_fresh' | tr '\n' ' ')\" = 'true true ' ]"
echo "    PASS: two Kubernetes clusters, three LBClusters and same node names across targets are isolated"

# --- management outage for cluster B ----------------------------------------
log "disconnecting cluster B management link (lb03/lb04 -> pve01:9443)"
for host in "$LB3" "$LB4"; do
  ssh_vm_root "$host" <<'EOF'
set -e
for chain in OUTPUT INPUT; do
  iptables -C "$chain" -p tcp -d 192.168.1.11 --dport 9443 -j REJECT 2>/dev/null || iptables -I "$chain" 1 -p tcp -d 192.168.1.11 --dport 9443 -j REJECT --reject-with tcp-reset
  iptables -C "$chain" -p tcp -s 192.168.1.11 --sport 9443 -j REJECT 2>/dev/null || iptables -I "$chain" 1 -p tcp -s 192.168.1.11 --sport 9443 -j REJECT --reject-with tcp-reset
done
ss -K dst 192.168.1.11 dport = 9443 >/dev/null 2>&1 || true
EOF
done
wait_agent_status "$LB3" connected false
wait_agent_status "$LB4" connected false
wait_agent_status "$LB3" status_fresh false
wait_until "Controller marks osaka arcalb-lb01 report stale" 60 agent_report_fresh osaka-k8s arcalb-lb01 false
wait_until "Controller marks osaka arcalb-lb02 report stale" 60 agent_report_fresh osaka-k8s arcalb-lb02 false
osaka_rev_before=$(ctl "snapshot get --cluster osaka-public" | jq -r '.snapshot.revision')
osaka_last_sync_before=$(agent_report osaka-k8s arcalb-lb01 | jq -r '.report.lastSyncUnixNano')
wait_until "cluster B traffic continues during management outage" 30 client_curl_ok 10.82.0.102
echo "    PASS: cluster B forwarding continues while status freshness becomes stale"

# Update cluster A while cluster B is isolated.
tokyo_rev_before=$(ctl "snapshot get --cluster tokyo-public" | jq -r '.snapshot.revision')
ctl "vip upsert --namespace default --name tokyo-web --cluster tokyo-public --address 10.80.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
tokyo_rev_after=$((tokyo_rev_before + 1))
wait_agent_revision tokyo-k8s arcalb-lb01 "$tokyo_rev_after"
wait_until "cluster A traffic after update during B outage" 60 client_curl_ok 10.80.0.102
wait_until "cluster A report fresh after update" 30 agent_report_fresh tokyo-k8s arcalb-lb01 true "$tokyo_rev_after"
echo "    PASS: cluster A update applied while cluster B management link is down"

# Delete the osaka VIP while cluster B cannot receive the change.
ctl "vip delete --namespace default --name osaka-web" >/dev/null
osaka_rev_after=$(ctl "snapshot get --cluster osaka-public" | jq -r '.snapshot.revision')
wait_until "osaka Agent report remains old during outage" 30 agent_report_revision_is osaka-k8s arcalb-lb01 "$osaka_rev_before"
wait_until "cluster B still forwards deleted VIP during outage" 30 client_curl_ok 10.82.0.102
wait_until "cluster B still has VPP entry during outage" 30 vpp_has_vip "$LB3" 10.82.0.102
echo "    PASS: VIP deletion during outage is pending and old VIP still forwards"

# --- reconnection and convergence -------------------------------------------
log "restoring cluster B management link"
for host in "$LB3" "$LB4"; do
  ssh_vm_root "$host" <<'EOF'
set -e
for chain in OUTPUT INPUT; do
  while iptables -C "$chain" -p tcp -d 192.168.1.11 --dport 9443 -j REJECT --reject-with tcp-reset 2>/dev/null; do
    iptables -D "$chain" -p tcp -d 192.168.1.11 --dport 9443 -j REJECT --reject-with tcp-reset
  done
  while iptables -C "$chain" -p tcp -s 192.168.1.11 --sport 9443 -j REJECT --reject-with tcp-reset 2>/dev/null; do
    iptables -D "$chain" -p tcp -s 192.168.1.11 --sport 9443 -j REJECT --reject-with tcp-reset
  done
done
EOF
done
reconnect_start=$(date +%s)
wait_agent_revision osaka-k8s arcalb-lb01 "$osaka_rev_after"
wait_agent_revision osaka-k8s arcalb-lb02 "$osaka_rev_after"
wait_until "osaka arcalb-lb01 report fresh after reconnect" 60 agent_report_fresh osaka-k8s arcalb-lb01 true "$osaka_rev_after"
wait_until "osaka arcalb-lb02 report fresh after reconnect" 60 agent_report_fresh osaka-k8s arcalb-lb02 true "$osaka_rev_after"
wait_until "lb03 VPP removes deleted VIP" 60 vpp_lacks_vip "$LB3" 10.82.0.102
wait_until "lb04 VPP removes deleted VIP" 60 vpp_lacks_vip "$LB4" 10.82.0.102
wait_until "lb03 FRR removes deleted VIP route" 60 route_lacks_vip "$LB3" 10.82.0.102
wait_until "lb04 FRR removes deleted VIP route" 60 route_lacks_vip "$LB4" 10.82.0.102
wait_until "client BGP withdraws deleted VIP" 60 client_bgp_lacks 10.82.0.102
wait_until "client traffic fails for deleted VIP" 30 client_curl_fails 10.82.0.102
wait_until "osaka lb01 /status fresh after reconnect" 60 bash -c "[ \"\$(ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB3} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | jq -r '.connected,.status_fresh' | tr '\n' ' ')\" = 'true true ' ]"
wait_until "osaka last sync timestamp advances after reconnect" 60 agent_report_lastsync_changed osaka-k8s arcalb-lb01 "$osaka_last_sync_before"
converge_seconds=$(( $(date +%s) - reconnect_start ))
echo "    PASS: cluster B reconnected and removed deleted VIP in ${converge_seconds}s"

log "all v0.21.0 multi-Kubernetes-cluster tests passed"
