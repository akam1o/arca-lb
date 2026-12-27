#!/usr/bin/env bash
# v0.23.0 staged upgrade and rollback test with mixed DaemonSet and systemd
# Agents. Starts with Controller/Agent v0.22.0, upgrades Controller, one
# systemd Agent, DaemonSet Agents and the remaining systemd Agent to v0.23.0-rc1
# within the supported N/N-1 skew, then rolls back and verifies traffic.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
OLD_VERSION="${OLD_VERSION:-v0.22.0}"
NEW_VERSION="${NEW_VERSION:-v0.23.0-rc1}"
IMAGE_TAG="${IMAGE_TAG:-v0.23.0-rc1}"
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
TIMEOUT="${TIMEOUT:-180}"
KEEP_LAB="${KEEP_LAB:-0}"
HELM_BIN="${HELM_BIN:-helm}"
KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

for version in "$OLD_VERSION" "$NEW_VERSION"; do
  for archive in "$PACKAGES_DIR/arcalb-controller-${version}-linux-amd64.tar.gz" "$PACKAGES_DIR/arcalb-agent-${version}-linux-amd64.tar.gz"; do
    [ -f "$archive" ] || { echo "error: missing $archive (run: make packages VERSION=${version})" >&2; exit 1; }
  done
done
for bin in "$HELM_BIN" "$KUBECTL_BIN"; do
  command -v "$bin" >/dev/null 2>&1 || [ -x "$bin" ] || { echo "error: $bin not found" >&2; exit 1; }
done

WORK="$(mktemp -d)"
KUBECONFIG_A="$WORK/kubeconfig-a"
log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_cmd() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$*"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_vm_root_cmd() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' <<<"$*"; }
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }
kubectl_a() { "$KUBECTL_BIN" --kubeconfig "$KUBECONFIG_A" "$@" 2>/dev/null || "$KUBECTL_BIN" --kubeconfig "$KUBECONFIG_A" "$@"; }
helm_a() { KUBECONFIG="$KUBECONFIG_A" "$HELM_BIN" "$@"; }

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then echo "    PASS: $description ($(( $(date +%s) - start ))s)"; return 0; fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then fail "timeout waiting for $description (${timeout}s)"; fi
    sleep 1
  done
}

cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: restoring cluster A and stopping test services"
    if [ -f "$KUBECONFIG_A" ]; then
      helm_a uninstall arcalb-remote -n arcalb-remote >/dev/null 2>&1 || true
      kubectl_a delete namespace arcalb-remote --ignore-not-found --wait=false >/dev/null 2>&1 || true
      kubectl_a label node arcalb-lb01 arca-lb-test- >/dev/null 2>&1 || true
      kubectl_a label node arcalb-lb02 arca-lb-test- >/dev/null 2>&1 || true
    fi
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    ssh_cp 'sudo docker rm -f arcalb-etcd-v023-upg >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    for host in "$CP" "$LB1" "$LB2"; do
      ssh_vm_root_cmd "$host" 'rm -rf /etc/arca-lb/agent-certs' >/dev/null 2>&1 || true
    done
    if [ -f "$KUBECONFIG_A" ]; then
      for _ in $(seq 1 90); do
        ready=$(kubectl_a get nodes --no-headers 2>/dev/null | grep -c ' Ready ' || true)
        [ "$ready" -ge 5 ] && break
        sleep 2
      done
      kubectl_a apply -f "$ROOT/config/crd/bases/" >/dev/null 2>&1 || true
      kubectl_a apply -f "$ROOT/config/rbac/" >/dev/null 2>&1 || true
      sed "s|image: arcalb-operator:latest|image: arcalb-operator:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" "$ROOT/config/manager/manager.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
      sed "s|image: arcalb-agent:latest|image: arcalb-agent:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" "$ROOT/config/agent/daemonset.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
      for _ in $(seq 1 90); do
        ready=$(kubectl_a get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --no-headers 2>/dev/null | grep -c ' Running ' || true)
        [ "$ready" -ge 4 ] && break
        sleep 2
      done
    fi
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19; sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

gen_certs() {
  local dir="$WORK/certs"; mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v023-upgrade-ca" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -addext "subjectKeyIdentifier=hash" -addext "authorityKeyIdentifier=keyid:always" -out "$dir/ca.crt" >/dev/null 2>&1
  cat >"$dir/server.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=serverAuth
subjectAltName=DNS:pve01,DNS:localhost,IP:192.168.1.11,IP:127.0.0.1
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  cat >"$dir/client.ext" <<'EXT'
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/server.key" 2>/dev/null
  openssl req -new -key "$dir/server.key" -subj "/CN=server" -out "$dir/server.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/server.ext" -out "$dir/server.crt" >/dev/null 2>&1
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/operator.key" 2>/dev/null
  openssl req -new -key "$dir/operator.key" -subj "/CN=operator" -out "$dir/operator.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/operator.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/operator.crt" >/dev/null 2>&1
  for spec in "lb03:spiffe://vm-site/lb03" "lb04:spiffe://vm-site/lb04" "arcalb-lb01:spiffe://k8s-a/arcalb-lb01" "arcalb-lb02:spiffe://k8s-a/arcalb-lb02"; do
    gen_agent_cert "$dir" "${spec%%:*}" "${spec#*:}"
  done
}
gen_agent_cert() {
  local dir="$1" name="$2" san="$3"
  cat >"$dir/agent.ext" <<EXT
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=URI:${san}
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
  openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
}

write_controller_config() {
  cat >"$WORK/controller.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v023-upgrade
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
YAML
}

install_controller_version() {
  local version="$1"
  local archive="$PACKAGES_DIR/arcalb-controller-${version}-linux-amd64.tar.gz"
  log "installing Controller package ${version} on pve01"
  scp_to_pve "$archive" "/tmp/arcalb-v023-upg/$(basename "$archive")"
  ssh_pve "rm -rf /tmp/arcalb-controller-${version} && mkdir -p /tmp/arcalb-controller-${version} && tar -xzf /tmp/arcalb-v023-upg/$(basename "$archive") -C /tmp/arcalb-controller-${version} && /tmp/arcalb-controller-${version}/install.sh --no-start && systemctl restart arcalb-controller"
  wait_until "Controller ${version} active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller"
  wait_until "Controller version file ${version}" 60 ssh_pve "test \"\$(cat /usr/local/lib/arca-lb/controller.version)\" = '${version}'"
  wait_until "Controller ${version} management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null'"
}
install_systemd_agent() {
  local host="$1" node="$2" version="$3"
  local archive="$PACKAGES_DIR/arcalb-agent-${version}-linux-amd64.tar.gz"
  log "installing systemd Agent ${version} on ${node}"
  scp "${SSH_OPTS[@]}" "$archive" "${SSH_USER}@${host}:/tmp/arcalb-v023-upg/$(basename "$archive")"
  ssh_vm_root "$host" "$node" "$(basename "$archive")" "$version" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v023-upg/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/agent-${node}.yaml /etc/arca-lb/agent.yaml
sed -E "s/^  version: .*/  version: \"${version}\"/" /etc/arca-lb/agent.yaml > /tmp/arcalb-v023-upg/agent.yaml.tmp
install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/agent.yaml.tmp /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
systemctl restart arcalb-agent
INSTALL
}

agent_uuid() {
  ctl "agent list" | jq -r --arg target "$1" --arg node "$2" '.agents[] | select(.targetRef == $target and .nodeName == $node) | .agentUuid' | head -n1
}
agent_applied() {
  local uuid; uuid=$(agent_uuid "$1" "$2")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  ctl "report get --uuid ${uuid}" | jq -e '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) > 0)' >/dev/null
}
agent_version_is() {
  ctl "agent list" | jq -e --arg target "$1" --arg node "$2" --arg version "$3" '.agents[] | select(.targetRef == $target and .nodeName == $node and .version == $version)' >/dev/null
}
helm_daemonset_ready() {
  local desired updated available
  desired=$(kubectl_a -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null || true)
  updated=$(kubectl_a -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.updatedNumberScheduled}' 2>/dev/null || true)
  available=$(kubectl_a -n arcalb-remote get ds arca-lb-agent -o jsonpath='{.status.numberAvailable}' 2>/dev/null || true)
  [ -n "$desired" ] && [ "$desired" != "0" ] && [ "$desired" = "$updated" ] && [ "$desired" = "$available" ]
}
client_curl_ok() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://$1/ >/dev/null"; }
vpp_has_vip() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose" 2>/dev/null | awk -v vip="$2" '
    /^ ip[46]-/ { found = (index($0, vip) > 0 && $0 !~ /removed/); next }
    found { exit 0 }
    END { if (!found) exit 1 }
  '
}

log "generating certificates and Controller config"
gen_certs
write_controller_config
mkdir -p "$WORK/certs-src"
ssh_pve "rm -rf /tmp/arcalb-v023-upg && mkdir -p /tmp/arcalb-v023-upg"
scp_to_pve "$WORK/controller.yaml" /tmp/arcalb-v023-upg/controller.yaml
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v023-upg/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v023-upg/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v023-upg/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v023-upg/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/controller.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v023-upg/ca.crt /etc/arca-lb/operator/ca.crt"

log "starting external etcd and Controller ${OLD_VERSION}"
ssh_cp "sudo docker rm -f arcalb-etcd-v023-upg >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-etcd-v023-upg --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v023-upg --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "external etcd ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"
install_controller_version "$OLD_VERSION"

log "collecting cluster A kubeconfig and stopping original CRD-source workloads"
ssh_cp 'sudo cat /etc/rancher/k3s/k3s.yaml' | sed "s|https://127.0.0.1:6443|https://${CP}:6443|" >"$KUBECONFIG_A"
wait_until "cluster A nodes ready" 60 bash -c "'$KUBECTL_BIN' --kubeconfig '$KUBECONFIG_A' get nodes --no-headers | grep -c ' Ready ' | grep -q '^[3-9]'"
kubectl_a delete daemonset arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete deployment arca-lb-operator -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-agent -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-operator -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
for host in "$LB1" "$LB2"; do
  ssh_vm_root_cmd "$host" 'pkill -f "^/app/arcalb-agent" >/dev/null 2>&1 || true; for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ":9090 " || break; sleep 1; done' >/dev/null 2>&1 || true
done

log "registering targets, clusters and VIPs"
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "target upsert --name k8s-a --type Kubernetes --region lab" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24" >/dev/null
ctl "cluster upsert --name k8s-edge --target k8s-a --nodes arcalb-lb01,arcalb-lb02 --allowed-namespaces default --vip-ranges 10.80.0.0/24" >/dev/null
ctl "vip upsert --namespace default --name vm-web --cluster vm-edge --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null
ctl "vip upsert --namespace default --name k8s-web --cluster k8s-edge --address 10.80.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1 --hc-type http --hc-port 80 --hc-path /healthz --hc-interval 2 --hc-timeout 1 --hc-rise 1 --hc-fall 2 --hc-expected-codes 200" >/dev/null

log "starting systemd Agents ${OLD_VERSION} on lb03/lb04 outside Kubernetes"
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v023-upg"
  scp "${SSH_OPTS[@]}" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v023-upg/"
  sed -e 's/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:9443/' \
      -e "s#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/${node}.crt#" \
      -e "s#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/${node}.key#" \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e "s/nodeName: lb01/nodeName: ${node}/" -e "s/id: lb01/id: ${node}/" \
      -e 's/heartbeatInterval: 10s/heartbeatInterval: 2s/' -e 's/statusFreshness: 30s/statusFreshness: 8s/' \
      -e 's/format: json/format: text/' "$ROOT/deploy/config/agent-controller.example.yaml" >"$WORK/agent-${node}.yaml"
  scp "${SSH_OPTS[@]}" "$WORK/agent-${node}.yaml" "${SSH_USER}@${host}:/tmp/arcalb-v023-upg/agent-${node}.yaml"
  ssh_vm_root "$host" <<'STOP'
set -e
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
STOP
  install_systemd_agent "$host" "$node" "$OLD_VERSION"
done
wait_until "vm-site/lb03 Agent applied" "$TIMEOUT" agent_applied vm-site lb03
wait_until "vm-site/lb04 Agent applied" "$TIMEOUT" agent_applied vm-site lb04

log "installing Helm Agent-only DaemonSet ${OLD_VERSION} on cluster A"
kubectl_a label node arcalb-lb01 arca-lb-test=agent --overwrite >/dev/null
kubectl_a label node arcalb-lb02 arca-lb-test=agent --overwrite >/dev/null
for spec in "${LB1}:arcalb-lb01" "${LB2}:arcalb-lb02"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v023-upg-certs"
  scp "${SSH_OPTS[@]}" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v023-upg-certs/"
  ssh_vm_root "$host" "$node" <<'CERTS'
set -e
node=$1
install -d -m 0700 /etc/arca-lb/agent-certs
install -m 0600 "/tmp/arcalb-v023-upg-certs/${node}.crt" /etc/arca-lb/agent-certs/client.crt
install -m 0600 "/tmp/arcalb-v023-upg-certs/${node}.key" /etc/arca-lb/agent-certs/client.key
install -m 0600 /tmp/arcalb-v023-upg-certs/ca.crt /etc/arca-lb/agent-certs/ca.crt
CERTS
  ssh_vm "$host" "sudo k3s ctr images pull ghcr.io/akam1o/arca-lb-agent:${OLD_VERSION} >/dev/null"
done
helm_a install arcalb-remote "$ROOT/deploy/helm/arca-lb" -n arcalb-remote --create-namespace --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=192.168.1.11:9443 \
  --set agent.controller.targetRef=k8s-a \
  --set agent.controller.version="$OLD_VERSION" \
  --set agent.controller.heartbeatInterval=2s \
  --set agent.controller.statusFreshness=6s \
  --set agent.controller.reconnectMin=500ms \
  --set agent.controller.reconnectMax=3s \
  --set agent.nodeSelector.arca-lb-test=agent \
  --set agent.image.repository=ghcr.io/akam1o/arca-lb-agent \
  --set agent.image.tag="$OLD_VERSION" \
  --set agent.image.pullPolicy=IfNotPresent >/dev/null
wait_until "DaemonSet Agents ready" 180 helm_daemonset_ready
wait_until "k8s-a/arcalb-lb01 Agent applied" "$TIMEOUT" agent_applied k8s-a arcalb-lb01
wait_until "k8s-a/arcalb-lb02 Agent applied" "$TIMEOUT" agent_applied k8s-a arcalb-lb02
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19; sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19"
wait_until "traffic to k8s-web" 60 client_curl_ok 10.80.0.102
wait_until "traffic to vm-web" 60 client_curl_ok 10.82.0.102
echo "    PASS: mixed DaemonSet and systemd Agents running with Controller ${OLD_VERSION}"

log "staged upgrade 1/4: Controller to ${NEW_VERSION}"
install_controller_version "$NEW_VERSION"
wait_until "traffic after Controller upgrade" 60 client_curl_ok 10.80.0.102
wait_until "vm traffic after Controller upgrade" 60 client_curl_ok 10.82.0.102
agent_version_is vm-site lb03 "$OLD_VERSION" || fail "lb03 version changed unexpectedly"
agent_version_is k8s-a arcalb-lb01 "$OLD_VERSION" || fail "DaemonSet Agent version changed unexpectedly"
echo "    PASS: Controller upgraded while v0.22 Agents stayed in N-1 skew"

log "staged upgrade 2/4: systemd Agent lb03 to ${NEW_VERSION}"
install_systemd_agent "$LB3" lb03 "$NEW_VERSION"
wait_until "lb03 version ${NEW_VERSION}" 60 agent_version_is vm-site lb03 "$NEW_VERSION"
wait_until "lb03 applied after upgrade" "$TIMEOUT" agent_applied vm-site lb03
wait_until "vm traffic after lb03 upgrade" 60 client_curl_ok 10.82.0.102
agent_version_is vm-site lb04 "$OLD_VERSION" || fail "lb04 version changed unexpectedly"
echo "    PASS: lb03 upgraded while lb04 and DaemonSet Agents remained on v0.22"

log "staged upgrade 3/4: DaemonSet Agents to ${NEW_VERSION}"
SRC_TAR="$WORK/src.tar.gz"
COPYFILE_DISABLE=1 tar --no-xattrs --exclude=.git --exclude=.gocache --exclude=.gomodcache --exclude=.gotmp --exclude=bin --exclude=dist --exclude='octavia-driver/.venv' -czf "$SRC_TAR" -C "$ROOT" .
scp "${SSH_OPTS[@]}" "$SRC_TAR" "${SSH_USER}@${CP}:/tmp/arcalb-v023-src.tar.gz"
ssh_vm_root "$CP" "$IMAGE_TAG" <<'BUILD'
set -e
tag=$1
src="$(mktemp -d /tmp/arcalb-v023-src.XXXXXX)"
tar --no-same-owner -xzf /tmp/arcalb-v023-src.tar.gz -C "$src"
cd "$src"
docker build -f deploy/docker/Dockerfile.agent -t "arcalb-agent:${tag}" . >/dev/null
docker save "arcalb-agent:${tag}" | gzip >/tmp/arcalb-agent-v023.tar.gz
rm -rf "$src"
BUILD
for host in "$LB1" "$LB2"; do
  scp "${SSH_OPTS[@]}" "${SSH_USER}@${CP}:/tmp/arcalb-agent-v023.tar.gz" "${SSH_USER}@${host}:/tmp/arcalb-agent-v023.tar.gz"
  ssh_vm_root_cmd "$host" 'k3s ctr images import /tmp/arcalb-agent-v023.tar.gz >/dev/null' >/dev/null
done
helm_a upgrade arcalb-remote "$ROOT/deploy/helm/arca-lb" -n arcalb-remote --skip-crds \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=192.168.1.11:9443 \
  --set agent.controller.targetRef=k8s-a \
  --set agent.controller.version="$NEW_VERSION" \
  --set agent.controller.heartbeatInterval=2s \
  --set agent.controller.statusFreshness=6s \
  --set agent.controller.reconnectMin=500ms \
  --set agent.controller.reconnectMax=3s \
  --set agent.nodeSelector.arca-lb-test=agent \
  --set agent.image.repository=arcalb-agent \
  --set agent.image.tag="$IMAGE_TAG" \
  --set agent.image.pullPolicy=IfNotPresent >/dev/null
wait_until "DaemonSet Agents rolled out" 180 helm_daemonset_ready
wait_until "DaemonSet lb01 version ${NEW_VERSION}" 60 agent_version_is k8s-a arcalb-lb01 "$NEW_VERSION"
wait_until "DaemonSet lb02 version ${NEW_VERSION}" 60 agent_version_is k8s-a arcalb-lb02 "$NEW_VERSION"
wait_until "k8s traffic after DaemonSet upgrade" 60 client_curl_ok 10.80.0.102
echo "    PASS: DaemonSet Agents upgraded within N/N-1 skew"

log "staged upgrade 4/4: systemd Agent lb04 to ${NEW_VERSION}"
install_systemd_agent "$LB4" lb04 "$NEW_VERSION"
wait_until "lb04 version ${NEW_VERSION}" 60 agent_version_is vm-site lb04 "$NEW_VERSION"
wait_until "lb04 applied after upgrade" "$TIMEOUT" agent_applied vm-site lb04
wait_until "vm traffic after lb04 upgrade" 60 client_curl_ok 10.82.0.102
for spec in "vm-site:lb03" "vm-site:lb04" "k8s-a:arcalb-lb01" "k8s-a:arcalb-lb02"; do
  agent_version_is "${spec%%:*}" "${spec##*:}" "$NEW_VERSION" || fail "${spec} version not ${NEW_VERSION}"
done
echo "    PASS: all Agents and Controller upgraded to ${NEW_VERSION}"

log "staged rollback: DaemonSet Agents, Controller and systemd Agents to ${OLD_VERSION}"
helm_a rollback arcalb-remote 1 -n arcalb-remote >/dev/null
wait_until "DaemonSet rollback ready" 180 helm_daemonset_ready
wait_until "DaemonSet lb01 rollback version ${OLD_VERSION}" 60 agent_version_is k8s-a arcalb-lb01 "$OLD_VERSION"
install_controller_version "$OLD_VERSION"
install_systemd_agent "$LB3" lb03 "$OLD_VERSION"
install_systemd_agent "$LB4" lb04 "$OLD_VERSION"
for spec in "vm-site:lb03" "vm-site:lb04" "k8s-a:arcalb-lb01" "k8s-a:arcalb-lb02"; do
  wait_until "${spec} rollback version ${OLD_VERSION}" 60 agent_version_is "${spec%%:*}" "${spec##*:}" "$OLD_VERSION"
done
wait_until "k8s traffic after rollback" 60 client_curl_ok 10.80.0.102
wait_until "vm traffic after rollback" 60 client_curl_ok 10.82.0.102
echo "    PASS: mixed DaemonSet/systemd rollback restored ${OLD_VERSION} with traffic preserved"

log "all v0.23.0 staged upgrade and rollback checks passed"
