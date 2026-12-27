#!/usr/bin/env bash
# v0.22.0 OpenStack Octavia driver and authenticated REST API acceptance test.
#
# Topology (requires ENABLE_MULTI_CLUSTER=1 lab):
#   pve01 (192.168.1.11)  physical Proxmox host: external etcd client,
#                         Controller package (gRPC :9443 + REST :9444)
#   arcalb-cp (192.168.1.41) Docker external etcd (not Kubernetes)
#   lb03  (192.168.1.47)  VM outside Kubernetes (k3s-agent stopped): VPP/FRR Agent
#   lb04  (192.168.1.48)  VM outside Kubernetes (k3s-agent stopped): VPP/FRR Agent
#   client (192.168.1.46) GRE4 traffic to 10.82.0.102 via lb03/lb04
#
# No Kubernetes API is used by the Controller, Agents, REST client or Octavia
# driver during the test. The script restores k3s-agent on lb03/lb04 on exit
# unless KEEP_LAB=1.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.22.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
TIMEOUT="${TIMEOUT:-180}"
KEEP_LAB="${KEEP_LAB:-0}"
TUNNEL_PORT="${TUNNEL_PORT:-19444}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$PACKAGES_DIR/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  if [ ! -f "$archive" ]; then
    echo "error: missing $archive (run: make packages VERSION=${VERSION})" >&2
    exit 1
  fi
done
if [ ! -x "$ROOT/octavia-driver/.venv/bin/python" ]; then
  echo "error: missing octavia-driver virtualenv at $ROOT/octavia-driver/.venv" >&2
  exit 1
fi

WORK="$(mktemp -d)"
TUNNEL_PID=""
LB_ID="11111111-1111-4111-8111-111111111111"
LISTENER_ID="22222222-2222-4222-8222-222222222222"
POOL_ID="33333333-3333-4333-8333-333333333333"
HM_ID="44444444-4444-4444-8444-444444444444"
MEMBER1_ID="55555555-5555-4555-8555-555555555555"
MEMBER2_ID="66666666-6666-4666-8666-666666666666"
VIP_ADDRESS="10.82.0.102"
MEMBER1_ADDRESS="10.80.0.11"
MEMBER2_ADDRESS="10.80.0.12"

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
scp_to_pve() {
  scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"
}

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}
ctl_quiet() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*" 2>/dev/null
}

rest_call() {
  local method="$1" path="$2" cert="$3" data="${4:-}" headers="${5:-}"
  local auth="--cacert /etc/arca-lb/rest/ca.crt --cert /etc/arca-lb/rest/${cert}.crt --key /etc/arca-lb/rest/${cert}.key"
  local extra=""
  if [ -n "$headers" ]; then
    extra="-H '${headers}'"
  fi
  if [ -n "$data" ]; then
    ssh_pve "curl -sS -w '\n%{http_code}' -X '${method}' ${auth} ${extra} -H 'Content-Type: application/json' --data-binary @- 'https://127.0.0.1:9444${path}'" <<<"$data"
  else
    ssh_pve "curl -sS -w '\n%{http_code}' -X '${method}' ${auth} ${extra} 'https://127.0.0.1:9444${path}'"
  fi
}

rest_status() { printf '%s\n' "$1" | tail -n1; }
rest_body() { printf '%s\n' "$1" | sed '$d'; }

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

cleanup() {
  local code=$?
  set +e
  if [ -n "$TUNNEL_PID" ]; then
    kill "$TUNNEL_PID" >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping test services and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" 'sudo docker rm -f arcalb-etcd-v022 >/dev/null 2>&1 || true' >/dev/null 2>&1
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true" >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

gen_certs() {
  local dir="$WORK/certs"
  mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 \
    -subj "/CN=arca-lb-v022-lab-ca" \
    -addext "basicConstraints=critical,CA:TRUE" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -addext "subjectKeyIdentifier=hash" \
    -addext "authorityKeyIdentifier=keyid:always" \
    -out "$dir/ca.crt" >/dev/null 2>&1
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
  openssl x509 -req -in "$dir/server.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/server.ext" -out "$dir/server.crt" >/dev/null 2>&1
  for name in operator octavia-driver rest-client rest-other; do
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
    openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
    openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
      -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
  done
  gen_agent_cert "$dir" lb03 "URI:spiffe://vm-site/lb03"
  gen_agent_cert "$dir" lb04 "URI:spiffe://vm-site/lb04"
}

gen_agent_cert() {
  local dir="$1" name="$2" san="$3"
  cat >"$dir/agent.ext" <<EXT
basicConstraints=CA:FALSE
keyUsage=digitalSignature
extendedKeyUsage=clientAuth
subjectAltName=${san}
subjectKeyIdentifier=hash
authorityKeyIdentifier=keyid,issuer
EXT
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
  openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
  openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
}

write_configs() {
  cat >"$WORK/controller.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities:
    - operator
rest:
  listenAddress: ":9444"
  allowedIdentities:
    - octavia-driver
    - rest-client
    - rest-other
storage:
  type: etcd
  etcd:
    endpoints:
      - http://${CP}:23790
    keyPrefix: /arca-lb/controller/v1-v022-lab
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
statusFreshness: 8s
log:
  level: info
  format: text
YAML
  tar -xzf "$AGENT_ARCHIVE" -C "$WORK" ./config/agent.yaml.example
  for spec in "${LB3}:lb03" "${LB4}:lb04"; do
    local node="${spec##*:}"
    sed -e 's/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:9443/' \
        -e "s#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/${node}.crt#" \
        -e "s#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/${node}.key#" \
        -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
        -e 's/clusterRef: default/clusterRef: vm-edge/' \
        -e "s/nodeName: lb01/nodeName: ${node}/" \
        -e "s/id: lb01/id: ${node}/" \
        -e 's/heartbeatInterval: 10s/heartbeatInterval: 2s/' \
        -e 's/statusFreshness: 30s/statusFreshness: 8s/' \
        -e 's/format: json/format: text/' \
        "$WORK/config/agent.yaml.example" >"$WORK/agent-${node}.yaml"
  done
}

agent_uuid() {
  ctl "agent list" | jq -r --arg node "$1" '.agents[] | select(.nodeName == $node) | .agentUuid'
}

agent_report_applied() {
  local node="$1"
  local uuid
  uuid=$(agent_uuid "$node")
  [ -n "$uuid" ] && [ "$uuid" != "null" ] || return 1
  ctl "report get --uuid ${uuid}" | jq -e '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) > 0)' >/dev/null
}

rest_ready() {
  local out status
  out=$(rest_call GET /readyz rest-client "" "")
  status=$(rest_status "$out")
  [ "$status" = "200" ]
}

rest_vip_status_ready() {
  local name="$1" out status body
  out=$(rest_call GET "/api/v1/vips/default/${name}/status" rest-client "" "")
  status=$(rest_status "$out")
  body=$(rest_body "$out")
  [ "$status" = "200" ] || return 1
  printf '%s' "$body" | jq -e '.status.ready == true and (.status.agents | length) == 2 and all(.status.agents[]; .fresh == true)' >/dev/null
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

run_driver() {
  local action="$1"
  PYTHONPATH="$ROOT/octavia-driver" "$ROOT/octavia-driver/.venv/bin/python" \
    "$ROOT/test/e2e/proxmox/octavia-controller-acceptance.py" \
    --endpoint "https://127.0.0.1:${TUNNEL_PORT}" \
    --ca "$WORK/certs/ca.crt" \
    --cert "$WORK/certs/octavia-driver.crt" \
    --key "$WORK/certs/octavia-driver.key" \
    --namespace default --cluster-ref vm-edge \
    --lb-id "$LB_ID" --listener-id "$LISTENER_ID" \
    --pool-id "$POOL_ID" --hm-id "$HM_ID" \
    --vip-address "$VIP_ADDRESS" \
    --member1-id "$MEMBER1_ID" --member1-address "$MEMBER1_ADDRESS" \
    --member2-id "$MEMBER2_ID" --member2-address "$MEMBER2_ADDRESS" \
    --action "$action"
}

# --- setup --------------------------------------------------------------------
log "generating lab certificates"
gen_certs
write_configs
ssh_pve "rm -rf /tmp/arcalb-v022 && mkdir -p /tmp/arcalb-v022"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v022/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v022/

log "starting external etcd on ${CP}:23790"
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "sudo docker rm -f arcalb-etcd-v022 >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-etcd-v022 --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v022 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
wait_until "external etcd is ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null"

log "installing Controller package ${VERSION} on pve01"
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} && mkdir -p /tmp/arcalb-controller-${VERSION} && tar -xzf /tmp/arcalb-v022/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION} && /tmp/arcalb-controller-${VERSION}/install.sh --no-start"
scp_to_pve "$WORK/controller.yaml" /tmp/arcalb-v022/controller.yaml
for name in ca server; do
  scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v022/${name}.crt"
done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v022/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v022/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v022/operator.key
for name in octavia-driver rest-client rest-other; do
  scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v022/${name}.crt"
  scp_to_pve "$WORK/certs/${name}.key" "/tmp/arcalb-v022/${name}.key"
done
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator /etc/arca-lb/rest; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/controller.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/ca.crt /etc/arca-lb/operator/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/ca.crt /etc/arca-lb/rest/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/operator.crt /etc/arca-lb/rest/operator.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/operator.key /etc/arca-lb/rest/operator.key; for name in octavia-driver rest-client rest-other; do install -m 0640 -o root -g arcalb /tmp/arcalb-v022/\${name}.crt /etc/arca-lb/rest/\${name}.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v022/\${name}.key /etc/arca-lb/rest/\${name}.key; done; systemctl enable --now arcalb-controller"
wait_until "Controller is active on pve01" 60 ssh_pve "systemctl is-active --quiet arcalb-controller"
wait_until "Controller REST API is ready" 60 rest_ready

log "registering VM and BareMetal targets/clusters via arcalbctl"
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "target upsert --name bm-site --type BareMetal --region lab" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24" >/dev/null
ctl "cluster upsert --name bm-edge --target bm-site --nodes pve01 --allowed-namespaces default --vip-ranges 10.90.0.0/24" >/dev/null

log "installing Agent packages ${VERSION} on lb03/lb04 outside Kubernetes"
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v022"
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "${SSH_USER}@${host}:/tmp/arcalb-v022/"
  scp "${SSH_OPTS[@]}" "$WORK/agent-${node}.yaml" "${SSH_USER}@${host}:/tmp/arcalb-v022/agent.yaml"
  scp "${SSH_OPTS[@]}" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v022/"
done
for spec in "${LB3}:lb03" "${LB4}:lb04"; do
  host="${spec%%:*}"; node="${spec##*:}"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1
archive=$2
version=$3
rm -rf "/tmp/arcalb-agent-${version}"
mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v022/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do
  ss -ltn 2>/dev/null | grep -q ':9090 ' || break
  sleep 1
done
install -m 0640 -o root -g arcalb /tmp/arcalb-v022/agent.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v022/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v022/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v022/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
systemctl restart arcalb-agent
INSTALL
done
wait_until "lb03 Agent applied initial snapshot" "$TIMEOUT" agent_report_applied lb03
wait_until "lb04 Agent applied initial snapshot" "$TIMEOUT" agent_report_applied lb04
echo "    PASS: both VM Agents enrolled and applied without Kubernetes"

# --- REST API tests -----------------------------------------------------------
log "testing authenticated REST API ownership, idempotency and placement"
out=$(rest_call GET /api/v1/revision operator "" "")
status=$(rest_status "$out")
[ "$status" = "403" ] || fail "unlisted identity on REST returned ${status}, want 403"
echo "    PASS: REST rejected identity not listed in rest.allowedIdentities (403)"

rest_body_json='{"metadata":{"name":"rest-web","namespace":"default","annotations":{"arca.io/test":"rest"}},"spec":{"clusterRef":"vm-edge","address":"10.82.0.30","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}'
out=$(rest_call POST /api/v1/vips rest-client "$rest_body_json" "Idempotency-Key: rest-create-1")
status=$(rest_status "$out"); body=$(rest_body "$out")
[ "$status" = "201" ] || fail "REST create returned ${status}: ${body}"
rest_rev=$(printf '%s' "$body" | jq -r '.revision')
[ "$(printf '%s' "$body" | jq -r '.owner')" = "rest:rest-client" ] || fail "unexpected REST owner: ${body}"
[ "$(printf '%s' "$body" | jq -r '.metadata.annotations["arca.io/test"]')" = "rest" ] || fail "REST annotations not preserved: ${body}"
out=$(rest_call POST /api/v1/vips rest-client "$rest_body_json" "Idempotency-Key: rest-create-1")
status=$(rest_status "$out"); body=$(rest_body "$out")
[ "$status" = "200" ] || fail "REST idempotent retry returned ${status}: ${body}"
[ "$(printf '%s' "$body" | jq -r '.revision')" = "$rest_rev" ] || fail "REST idempotent retry advanced revision"
echo "    PASS: REST create and same-key retry were idempotent (201 then 200, revision ${rest_rev})"

out=$(rest_call POST /api/v1/vips rest-client '{"metadata":{"name":"rest-web","namespace":"default"},"spec":{"clusterRef":"vm-edge","address":"10.82.0.31","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}' "")
status=$(rest_status "$out")
[ "$status" = "409" ] || fail "duplicate REST create different spec returned ${status}, want 409"
out=$(rest_call POST /api/v1/vips rest-client '{"metadata":{"name":"rest-web2","namespace":"default"},"spec":{"clusterRef":"vm-edge","address":"10.82.0.31","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}' "Idempotency-Key: rest-create-1")
status=$(rest_status "$out")
[ "$status" = "409" ] || fail "REST idempotency key reuse returned ${status}, want 409"
out=$(rest_call POST /api/v1/vips rest-client '{"metadata":{"name":"rest-bad-range","namespace":"default"},"spec":{"clusterRef":"vm-edge","address":"10.90.0.31","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}' "")
status=$(rest_status "$out")
[ "$status" = "400" ] || fail "REST out-of-range VIP returned ${status}, want 400"
out=$(rest_call POST /api/v1/vips rest-client '{"metadata":{"name":"rest-bad-ns","namespace":"other"},"spec":{"clusterRef":"vm-edge","address":"10.82.0.32","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}' "")
status=$(rest_status "$out")
[ "$status" = "400" ] || fail "REST disallowed namespace returned ${status}, want 400"
echo "    PASS: REST rejected duplicate, key reuse, out-of-range address and disallowed namespace"

rest_update='{"metadata":{"name":"rest-web","namespace":"default","resourceVersion":"'"$rest_rev"'","annotations":{"arca.io/test":"rest-updated"}},"spec":{"clusterRef":"vm-edge","address":"10.82.0.30","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.12","weight":1}]}}'
out=$(rest_call PUT /api/v1/vips/default/rest-web rest-other "$rest_update" "")
status=$(rest_status "$out")
[ "$status" = "403" ] || fail "REST cross-owner update returned ${status}, want 403"
out=$(rest_call DELETE /api/v1/vips/default/rest-web rest-other "" "")
status=$(rest_status "$out")
[ "$status" = "403" ] || fail "REST cross-owner delete returned ${status}, want 403"
out=$(rest_call PUT /api/v1/vips/default/rest-web rest-client "$rest_update" "")
status=$(rest_status "$out"); body=$(rest_body "$out")
[ "$status" = "200" ] || fail "REST owner update returned ${status}: ${body}"
new_rev=$(printf '%s' "$body" | jq -r '.revision')
[ "$new_rev" -gt "$rest_rev" ] || fail "REST update did not advance revision"
out=$(rest_call PUT /api/v1/vips/default/rest-web rest-client "$rest_update" "")
status=$(rest_status "$out")
[ "$status" = "409" ] || fail "REST stale resourceVersion returned ${status}, want 409"
wait_until "REST VIP status is ready after Agent apply" "$TIMEOUT" rest_vip_status_ready rest-web
echo "    PASS: REST cross-owner update/delete rejected; owner update applied; stale CAS rejected; status ready"

out=$(rest_call DELETE /api/v1/vips/default/rest-web rest-client "" "")
status=$(rest_status "$out")
[ "$status" = "204" ] || fail "REST owner delete returned ${status}, want 204"
out=$(rest_call DELETE /api/v1/vips/default/rest-web rest-client "" "Idempotency-Key: rest-delete-1")
status=$(rest_status "$out")
[ "$status" = "204" ] || fail "REST delete retry returned ${status}, want 204"
out=$(rest_call GET /api/v1/vips/default/rest-web rest-client "" "")
status=$(rest_status "$out")
[ "$status" = "404" ] || fail "REST get after delete returned ${status}, want 404"
echo "    PASS: REST delete was idempotent and removed the VIP"

# --- Octavia driver direct to Controller -------------------------------------
log "starting local SSH tunnel to Controller REST :9444 for the Octavia driver"
ssh -N -L "127.0.0.1:${TUNNEL_PORT}:127.0.0.1:9444" \
  -o ExitOnForwardFailure=yes -o BatchMode=yes -o StrictHostKeyChecking=no \
  "root@${PROXMOX_HOST}" &
TUNNEL_PID=$!
sleep 1
kill -0 "$TUNNEL_PID" >/dev/null 2>&1 || fail "SSH tunnel to Controller REST failed"

log "creating Octavia load balancer resources through the provider driver (no Kubernetes)"
driver_out=$(run_driver create)
echo "    ${driver_out}"
vip_name=$(printf '%s' "$driver_out" | jq -r '.vip')
out=$(rest_call GET "/api/v1/vips/default/${vip_name}" rest-client "" "")
status=$(rest_status "$out"); body=$(rest_body "$out")
[ "$status" = "200" ] || fail "Octavia-created VIP not found via REST: ${status} ${body}"
[ "$(printf '%s' "$body" | jq -r '.owner')" = "rest:octavia-driver" ] || fail "unexpected Octavia VIP owner: ${body}"
[ "$(printf '%s' "$body" | jq -r '.spec.healthCheck.intervalSeconds')" = "2" ] || fail "Octavia health check missing: ${body}"
wait_until "Octavia VIP status ready with both Agents" "$TIMEOUT" rest_vip_status_ready "$vip_name"

wait_until "lb03 VPP has Octavia VIP" 60 vpp_has_vip "$LB3" "$VIP_ADDRESS"
wait_until "lb04 VPP has Octavia VIP" 60 vpp_has_vip "$LB4" "$VIP_ADDRESS"
wait_until "lb03 FRR route has Octavia VIP" 60 route_has_vip "$LB3" "$VIP_ADDRESS"
wait_until "lb04 FRR route has Octavia VIP" 60 route_has_vip "$LB4" "$VIP_ADDRESS"
wait_until "client BGP route has Octavia VIP" 60 client_bgp_has_vip
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19"
wait_until "client HTTP through Octavia VIP" 60 client_route_ok
for _ in $(seq 1 12); do
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.82.0.102/" || true
done >"$WORK/backend-hosts.txt"
if ! grep -q "arcalb-backend01" "$WORK/backend-hosts.txt" || ! grep -q "arcalb-backend02" "$WORK/backend-hosts.txt"; then
  cat "$WORK/backend-hosts.txt" >&2
  fail "GRE4 traffic did not reach both backends through Octavia VIP"
fi
echo "    PASS: Octavia driver created VIP via Controller REST and real GRE4 traffic reached both backends"

log "testing Octavia create retry and cross-owner protection"
driver_out=$(run_driver retry-create)
echo "    ${driver_out}"
out=$(rest_call GET "/api/v1/vips?cluster_ref=vm-edge" rest-client "" "")
body=$(rest_body "$out")
[ "$(printf '%s' "$body" | jq '[.items[] | select(.metadata.annotations["arca.io/octavia-listener-id"] == "'"$LISTENER_ID"'")] | length')" = "1" ] || fail "Octavia create retry duplicated VIP: ${body}"
out=$(rest_call DELETE "/api/v1/vips/default/${vip_name}" rest-other "" "")
status=$(rest_status "$out")
[ "$status" = "403" ] || fail "REST cross-owner delete of Octavia VIP returned ${status}, want 403"
if ctl "vip delete --namespace default --name ${vip_name}" >"$WORK/ctl-cross-owner.out" 2>&1; then
  fail "gRPC management delete overwrote Octavia-owned VIP"
fi
grep -q "PermissionDenied" "$WORK/ctl-cross-owner.out" || { cat "$WORK/ctl-cross-owner.out" >&2; fail "gRPC cross-owner delete did not return PermissionDenied"; }
out=$(rest_call POST /api/v1/vips rest-client '{"metadata":{"name":"rest-address-conflict","namespace":"default"},"spec":{"clusterRef":"bm-edge","address":"10.82.0.102","port":80,"protocol":"TCP","encapType":"GRE4","backends":[{"address":"10.80.0.11","weight":1}]}}' "")
status=$(rest_status "$out")
[ "$status" = "400" ] || [ "$status" = "409" ] || fail "REST cross-cluster address conflict returned ${status}, want 400/409"
echo "    PASS: Octavia retry did not duplicate VIP; REST and gRPC rejected cross-owner changes"

log "updating Octavia member weight, member set and health monitor through the driver"
driver_out=$(run_driver update-weight)
echo "    ${driver_out}"
wait_until "client HTTP after Octavia member weight update" 60 client_route_ok
out=$(rest_call GET "/api/v1/vips/default/${vip_name}" rest-client "" "")
body=$(rest_body "$out")
[ "$(printf '%s' "$body" | jq -r '.spec.backends[] | select(.address == "'"$MEMBER2_ADDRESS"'") | .weight')" = "5" ] || fail "member weight update not reflected: ${body}"

driver_out=$(run_driver remove-member)
echo "    ${driver_out}"
wait_until "client HTTP after Octavia member removal" 60 client_route_ok
for _ in $(seq 1 6); do
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.82.0.102/" || true
done >"$WORK/single-backend-hosts.txt"
if grep -q "arcalb-backend02" "$WORK/single-backend-hosts.txt" || ! grep -q "arcalb-backend01" "$WORK/single-backend-hosts.txt"; then
  cat "$WORK/single-backend-hosts.txt" >&2
  fail "traffic did not follow removed member"
fi
out=$(rest_call GET "/api/v1/vips/default/${vip_name}" rest-client "" "")
body=$(rest_body "$out")
[ "$(printf '%s' "$body" | jq '.spec.backends | length')" = "1" ] || fail "member removal not reflected: ${body}"

driver_out=$(run_driver restore-member)
echo "    ${driver_out}"
wait_until "client HTTP after Octavia member restore" 60 client_route_ok
for _ in $(seq 1 12); do
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.82.0.102/" || true
done >"$WORK/restored-backend-hosts.txt"
if ! grep -q "arcalb-backend01" "$WORK/restored-backend-hosts.txt" || ! grep -q "arcalb-backend02" "$WORK/restored-backend-hosts.txt"; then
  cat "$WORK/restored-backend-hosts.txt" >&2
  fail "traffic did not return to both backends after member restore"
fi

driver_out=$(run_driver update-hm)
echo "    ${driver_out}"
out=$(rest_call GET "/api/v1/vips/default/${vip_name}" rest-client "" "")
body=$(rest_body "$out")
[ "$(printf '%s' "$body" | jq -r '.spec.healthCheck.intervalSeconds')" = "3" ] || fail "health monitor update not reflected: ${body}"
wait_until "client HTTP after Octavia health monitor update" 60 client_route_ok
echo "    PASS: Octavia updates (member weight/removal/restore, health monitor) converged and traffic stayed healthy"

log "deleting Octavia load balancer through the driver"
driver_out=$(run_driver delete)
echo "    ${driver_out}"
out=$(rest_call GET "/api/v1/vips/default/${vip_name}" rest-client "" "")
status=$(rest_status "$out")
[ "$status" = "404" ] || fail "Octavia VIP still present after delete: ${status}"
wait_until "lb03 VPP removes Octavia VIP" 60 vpp_lacks_vip "$LB3" "$VIP_ADDRESS"
wait_until "lb04 VPP removes Octavia VIP" 60 vpp_lacks_vip "$LB4" "$VIP_ADDRESS"
wait_until "lb03 FRR removes Octavia VIP" 60 route_lacks_vip "$LB3" "$VIP_ADDRESS"
wait_until "lb04 FRR removes Octavia VIP" 60 route_lacks_vip "$LB4" "$VIP_ADDRESS"
wait_until "client BGP withdraws Octavia VIP" 60 client_bgp_lacks_vip
wait_until "client traffic fails after Octavia VIP delete" 30 client_route_fails
echo "    PASS: Octavia delete removed Controller VIP and VPP/FRR/BGP state without Kubernetes"

log "all v0.22.0 Octavia/REST acceptance checks passed"
