#!/usr/bin/env bash
# v0.26.0 CLI diagnostics, configuration validation and planned shutdown test.
#
# Uses the representative Controller/systemd configuration on the Proxmox lab
# and verifies config validate, vip list --status, doctor, diagnostic bundle,
# graceful Controller/Agent stop/restart, certificate rotation, planned database
# maintenance and OS reboot with existing/new connection probes.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.26.0-rc1}"
ARCA_LBCTL="${ARCA_LBCTL:-$ROOT/bin/arcalbctl}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
VIP_COUNT="${VIP_COUNT:-100}"
CONV_LIMIT="${CONV_LIMIT:-20}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-v026-planned-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$PACKAGES_DIR/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  [ -f "$archive" ] || { echo "error: missing $archive (run: make packages VERSION=${VERSION})" >&2; exit 1; }
done

WORK="$(mktemp -d)"
PROBE_PID=""
mkdir -p "$RESULTS_DIR"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
: >"$SUMMARY"

log() { echo "==> $*" | tee -a "$SUMMARY"; }
result() { echo "RESULT $*" | tee -a "$SUMMARY"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }
run_client() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"; }

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then log "    PASS: $description ($(( $(date +%s) - start ))s)"; return 0; fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then return 1; fi
    sleep 1
  done
}

cleanup() {
  local code=$?
  set +e
  if [ -n "$PROBE_PID" ]; then
    run_client "kill -TERM \$(cat /tmp/arcalb-v026/probe.pid 2>/dev/null) >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
    kill "$PROBE_PID" >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping Controllers/Agents and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh_cp 'sudo docker rm -v -f arcalb-v026-etcd >/dev/null 2>&1 || true; sudo rm -rf /tmp/arcalb-v026' >/dev/null 2>&1
    ssh_pve 'rm -rf /tmp/arcalb-v026' >/dev/null 2>&1
    run_client 'sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true; pkill -f recovery_traffic_probe.py >/dev/null 2>&1 || true; rm -rf /tmp/arcalb-v026' >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}
doctor_at() {
  local port="$1"
  ssh_pve "arcalbctl --endpoint 127.0.0.1:${port} --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt doctor"
}

gen_certs() {
  local dir="$WORK/certs"; mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v026-ca" \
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
  for name in operator rest-client; do
    openssl ecparam -name prime256v1 -genkey -noout -out "$dir/${name}.key" 2>/dev/null
    openssl req -new -key "$dir/${name}.key" -subj "/CN=${name}" -out "$dir/${name}.csr" >/dev/null 2>&1
    openssl x509 -req -in "$dir/${name}.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/client.ext" -out "$dir/${name}.crt" >/dev/null 2>&1
  done
  for spec in "lb03:spiffe://vm-site/lb03" "lb04:spiffe://vm-site/lb04"; do
    local name="${spec%%:*}" san="${spec#*:}"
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
    if [ "$name" = "lb04" ]; then
      openssl ecparam -name prime256v1 -genkey -noout -out "$dir/lb04-rotated.key" 2>/dev/null
      openssl req -new -key "$dir/lb04-rotated.key" -subj "/CN=${name}" -out "$dir/lb04-rotated.csr" >/dev/null 2>&1
      openssl x509 -req -in "$dir/lb04-rotated.csr" -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial -days 30 -sha256 -extfile "$dir/agent.ext" -out "$dir/lb04-rotated.crt" >/dev/null 2>&1
    fi
  done
}

write_controller_configs() {
  cat >"$WORK/controller-a.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
rest:
  listenAddress: ":9444"
  allowedIdentities: [operator, rest-client]
metrics:
  listenAddress: "127.0.0.1:19100"
  path: /metrics
statusFreshness: 8s
log:
  level: info
  format: text
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v026-planned
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
YAML
  cat >"$WORK/controller-b.yaml" <<YAML
grpc:
  listenAddress: ":9543"
  certFile: /etc/arca-lb/controller/server.crt
  keyFile: /etc/arca-lb/controller/server.key
  clientCAFile: /etc/arca-lb/controller/ca.crt
  managementIdentities: [operator]
rest:
  listenAddress: ""
  allowedIdentities: [operator, rest-client]
metrics:
  listenAddress: "127.0.0.1:19101"
  path: /metrics
statusFreshness: 8s
log:
  level: info
  format: text
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v026-planned
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
YAML
  scp_to_pve "$WORK/controller-a.yaml" /tmp/arcalb-v026/controller-a.yaml
  scp_to_pve "$WORK/controller-b.yaml" /tmp/arcalb-v026/controller-b.yaml
  ssh_pve "install -m 0640 -o root -g arcalb /tmp/arcalb-v026/controller-a.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/controller-b.yaml /etc/arca-lb/controller-b.yaml"
}

etcd_ready() { curl -sf --max-time 2 "http://${CP}:23790/version" >/dev/null; }

start_storage() {
  ssh_cp "sudo docker rm -v -f arcalb-v026-etcd >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v026-etcd --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v026 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
  wait_until "etcd storage ready" 60 etcd_ready || fail "etcd storage timeout"
}

start_controllers() {
  ssh_pve "systemctl restart arcalb-controller; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null 2>&1 || systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
  wait_until "Controller A active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller" || fail "Controller A did not start"
  wait_until "Controller A REST ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'curl -sf --max-time 2 --cacert /etc/arca-lb/controller/ca.crt --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key https://127.0.0.1:9444/readyz >/dev/null'" || fail "Controller A REST not ready"
  wait_until "Controller B active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller-b" || fail "Controller B did not start"
  wait_until "Controller B management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9543 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null' >/dev/null 2>&1" || fail "Controller B management not ready"
}

start_controller_a() {
  ssh_pve "systemctl start arcalb-controller"
  wait_until "Controller A active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller" || fail "Controller A did not start"
  wait_until "Controller A REST ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'curl -sf --max-time 2 --cacert /etc/arca-lb/controller/ca.crt --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key https://127.0.0.1:9444/readyz >/dev/null'" || fail "Controller A REST not ready"
}
start_controller_b() {
  ssh_pve "systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
  wait_until "Controller B active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller-b" || fail "Controller B did not start"
  wait_until "Controller B management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9543 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null' >/dev/null 2>&1" || fail "Controller B management not ready"
}

start_agents() {
  for spec in "${LB3}:lb03" "${LB4}:lb04"; do
    local host="${spec%%:*}"
    ssh_vm_root "$host" <<'RESTART'
set -e
systemctl restart vpp frr
for _ in $(seq 1 30); do vppctl show version >/dev/null 2>&1 && break; sleep 1; done
systemctl restart arcalb-agent
RESTART
  done
}

vpp_vip_count() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose 2>/dev/null" 2>/dev/null | awk '/^ ip4-/ && $0 !~ /removed/ { n++ } END { print n + 0 }'
}
frr_steady_count() {
  ssh_vm "$1" "sudo vtysh -c 'show ip route' 2>/dev/null" 2>/dev/null | awk '/10\.90\.0\./ { n++ } END { print n + 0 }'
}
vpp_has_ip() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose 2>/dev/null" | awk -v ip="$2" '$0 ~ ip && $0 !~ /removed/ { found=1 } END { exit !found }'
}
route_has_ip() {
  ssh_vm "$1" "sudo vtysh -c 'show ip route' 2>/dev/null" | grep -q "$2/32"
}

agent_status_json() { ssh_vm "$1" 'curl -sf --max-time 2 http://127.0.0.1:9090/status'; }
agent_ok_rev() {
  local host="$1" want="$2"
  agent_status_json "$host" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
ok = d.get("connected") is True and d.get("status_fresh") is True and int(d.get("applied_revision", 0)) >= int(sys.argv[1])
sys.exit(0 if ok else 1)
' "$want"
}
agent_fresh() {
  agent_status_json "$1" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    sys.exit(1)
sys.exit(0 if d.get("connected") is True and d.get("status_fresh") is True else 1)
'
}
agent_not_fresh() { ! agent_fresh "$1"; }
agent_rev() { agent_status_json "$1" | python3 -c 'import json,sys
try:
    d=json.load(sys.stdin)
except Exception:
    sys.exit(1)
print(int(d.get("applied_revision", 0)))'; }
both_agents_ok_rev() { agent_ok_rev "$LB3" "$1" && agent_ok_rev "$LB4" "$1"; }
agents_enrolled() {
  ctl "agent list" | python3 -c '
import json, sys
agents = json.load(sys.stdin).get("agents", [])
nodes = {a.get("nodeName") for a in agents if a.get("targetRef") == "vm-site"}
sys.exit(0 if {"lb03", "lb04"} <= nodes else 1)
'
}
agent_uuid() { ctl "agent list" | jq -r --arg n "$1" '.agents[] | select(.nodeName == $n) | .agentUuid' | head -n1; }
agent_fingerprint() { ctl "agent list" | jq -r --arg n "$1" '.agents[] | select(.nodeName == $n) | .certFingerprint' | head -n1; }
parse_revision() { python3 -c 'import json,sys; d=json.load(sys.stdin); print(int(d.get("revision", 0)))'; }
toggle_update() {
  local backends="10.80.0.11:1,10.80.0.12:1"
  if [ "$1" = "1" ]; then backends="10.80.0.11:1"; fi
  ctl "vip upsert --namespace default --name reg-toggle --cluster vm-edge --owner rest:rest-client --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends ${backends}"
}

start_probe() {
  local name="$1" max_duration="$2"
  local ready="/tmp/arcalb-v026/${name}.ready"
  local out="/tmp/arcalb-v026/${name}.json"
  run_client "rm -f '${ready}' '${out}'; python3 /tmp/arcalb-v026/recovery_traffic_probe.py --duration ${max_duration} --ready-file '${ready}' --output '${out}' >/tmp/arcalb-v026/${name}.log 2>&1 & echo \$! > /tmp/arcalb-v026/probe.pid; wait \$!" &
  PROBE_PID=$!
  wait_until "${name} traffic probe ready" 20 run_client "test -f '${ready}'" || fail "${name}: probe did not start"
}

finish_probe() {
  local name="$1" label="$2"
  run_client "kill -TERM \$(cat /tmp/arcalb-v026/probe.pid) >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
  wait "$PROBE_PID" 2>/dev/null || true
  PROBE_PID=""
  local file="$RESULTS_DIR/probe-${RESULT_LABEL}-${label}.json"
  run_client "cat /tmp/arcalb-v026/${name}.json" >"$file"
  python3 - "$file" "$label" <<'PY' | tee -a "$SUMMARY"
import json, sys
path, label = sys.argv[1], sys.argv[2]
d = json.load(open(path))
ok = (
    d.get("new_requests", 0) > 0
    and d.get("existing_requests", 0) > 0
    and d.get("new_failures", 1) == 0
    and d.get("existing_failures", 1) == 0
)
print(
    f"RESULT traffic scenario={label} result={'PASS' if ok else 'FAIL'} "
    f"new_requests={d.get('new_requests')} new_failures={d.get('new_failures')} "
    f"existing_requests={d.get('existing_requests')} existing_failures={d.get('existing_failures')} "
    f"backends={json.dumps(d.get('backends', {}), sort_keys=True)}"
)
if not ok:
    print("traffic failure samples:", json.dumps(d.get("failure_samples", [])))
    sys.exit(1)
PY
}

assert_doctor_healthy() {
  local port="$1" out="$WORK/doctor-${port}.json"
  if ! doctor_at "$port" >"$out" 2>"$WORK/doctor-${port}.err"; then
    cat "$out" "$WORK/doctor-${port}.err" >&2
    return 1
  fi
  python3 - "$out" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
if not d.get("healthy"):
    raise SystemExit(f"doctor not healthy: {d}")
names = {c.get("name") for c in d.get("checks", [])}
for want in ("client-certificate", "ca-certificate", "controller-connectivity", "agent-sync", "virtual-ips"):
    if want not in names:
        raise SystemExit(f"doctor check missing: {want}")
PY
}

assert_doctor_unhealthy() {
  local port="$1" needle="$2" out="$WORK/doctor-unhealthy-${port}.json"
  if doctor_at "$port" >"$out" 2>"$WORK/doctor-unhealthy-${port}.err"; then
    cat "$out" >&2
    return 1
  fi
  python3 - "$out" "$needle" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
if d.get("healthy"):
    raise SystemExit("doctor unexpectedly healthy")
text = json.dumps(d)
if sys.argv[2] not in text:
    raise SystemExit(f"doctor output missing {sys.argv[2]!r}: {text}")
PY
}

log "v0.26 planned shutdown test: version=${VERSION} vips=${VIP_COUNT} conv_limit=${CONV_LIMIT}s"
log "results dir: ${RESULTS_DIR}"
gen_certs
ssh_pve "rm -rf /tmp/arcalb-v026 && mkdir -p /tmp/arcalb-v026/validate"
ssh_cp "sudo docker rm -v -f arcalb-v026-etcd >/dev/null 2>&1 || true; sudo rm -rf /tmp/arcalb-v026; mkdir -p /tmp/arcalb-v026"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v026/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v026/
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; mkdir -p /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; tar -xzf /tmp/arcalb-v026/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION}; /tmp/arcalb-controller-${VERSION}/install.sh --no-start; tar -xzf /tmp/arcalb-v026/$(basename "$AGENT_ARCHIVE") -C /tmp/arcalb-agent-${VERSION}; /tmp/arcalb-agent-${VERSION}/install.sh --no-start"
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v026/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v026/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v026/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v026/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator /etc/arca-lb/agent; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v026/ca.crt /etc/arca-lb/operator/ca.crt; systemctl enable arcalb-controller >/dev/null"

run_client 'rm -rf /tmp/arcalb-v026 && mkdir -p /tmp/arcalb-v026'
scp "${SSH_OPTS[@]}" "$WORK/certs/ca.crt" "$WORK/certs/rest-client.crt" "$WORK/certs/rest-client.key" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v026/"
scp "${SSH_OPTS[@]}" "$ROOT/test/e2e/proxmox/controller_regression_driver.py" "$ROOT/test/e2e/proxmox/recovery_traffic_probe.py" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v026/"

for spec in "${LB3}:lb03:9443" "${LB4}:lb04:9543"; do
  host="${spec%%:*}"; rest="${spec#*:}"; node="${rest%%:*}"; port="${rest##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v026"
  sed -e "s/endpoint: controller.example.test:9443/endpoint: 192.168.1.11:${port}/" \
      -e "s#/etc/arca-lb/agent/client.crt#/etc/arca-lb/agent/${node}.crt#" \
      -e "s#/etc/arca-lb/agent/client.key#/etc/arca-lb/agent/${node}.key#" \
      -e 's/targetRef: baremetal-site/targetRef: vm-site/' \
      -e 's/clusterRef: default/clusterRef: vm-edge/' \
      -e "s/nodeName: lb01/nodeName: ${node}/" -e "s/id: lb01/id: ${node}/" \
      -e "s/^  version: .*/  version: \"${VERSION}\"/" \
      -e 's/heartbeatInterval: 10s/heartbeatInterval: 2s/' -e 's/statusFreshness: 30s/statusFreshness: 8s/' \
      -e 's/reconnectMin: 1s/reconnectMin: 500ms/' -e 's/reconnectMax: 30s/reconnectMax: 3s/' \
      -e 's/format: json/format: text/' "$ROOT/deploy/config/agent-controller.example.yaml" >"$WORK/agent-${node}.yaml"
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "$WORK/agent-${node}.yaml" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v026/"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v026/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/agent-${node}.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
INSTALL
done
scp "${SSH_OPTS[@]}" "$WORK/certs/lb04-rotated.crt" "$WORK/certs/lb04-rotated.key" "${SSH_USER}@${LB4}:/tmp/arcalb-v026/"

start_storage
write_controller_configs
start_controllers
ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24,10.90.0.0/24" >/dev/null
setup_out=$(run_client "python3 /tmp/arcalb-v026/controller_regression_driver.py --mode setup --endpoint https://${PROXMOX_HOST}:9444 --ca /tmp/arcalb-v026/ca.crt --cert /tmp/arcalb-v026/rest-client.crt --key /tmp/arcalb-v026/rest-client.key --vip-count ${VIP_COUNT} --toggle-address 10.82.0.102 --events-csv /tmp/arcalb-v026/events.csv --summary-json /tmp/arcalb-v026/setup.json")
start_agents
wait_until "both Agents enrolled" 120 agents_enrolled || fail "Agents did not enroll"
run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
wait_until "client traffic through toggle VIP" 60 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "toggle VIP traffic failed"
rev=$(toggle_update 0 | parse_revision)
wait_until "both Agents applied representative config revision ${rev}" "$CONV_LIMIT" both_agents_ok_rev "$rev" || fail "initial convergence failed"
log "    conditions: vips=${VIP_COUNT}+1 convergence_limit=${CONV_LIMIT}s"

# --- config validate ---------------------------------------------------------
log "--- config validate ---"
valid_agent="$WORK/valid-agent.yaml"
cp "$WORK/agent-lb03.yaml" "$valid_agent"
cat >"$WORK/invalid-agent.yaml" <<'YAML'
agent:
  id: lb03
  source: controller
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
YAML
secret="super-secret-password-value"
cat >"$WORK/secret-controller.yaml" <<YAML
grpc:
  listenAddress: ":9443"
  certFile: server.crt
  keyFile: server.key
  clientCAFile: ca.crt
storage:
  type: ${secret}
  mysql:
    password: ${secret}
YAML
cat >"$WORK/unknown-agent.yaml" <<'YAML'
agent:
  id: lb03
  source: kubernetes
  unknownField: bad
dataplane:
  type: noop
routing:
  enabled: false
  type: noop
YAML
scp "${SSH_OPTS[@]}" "$valid_agent" "$WORK/invalid-agent.yaml" "$WORK/secret-controller.yaml" "$WORK/unknown-agent.yaml" "root@${PROXMOX_HOST}:/tmp/arcalb-v026/validate/"
if ! ssh_pve "arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml" >"$WORK/validate-controller.json" 2>"$WORK/validate-controller.err"; then
  cat "$WORK/validate-controller.json" "$WORK/validate-controller.err" >&2
  fail "actual controller config failed validation"
fi
if ! ssh_pve "arcalbctl config validate --agent-config /tmp/arcalb-v026/validate/valid-agent.yaml" >"$WORK/validate-agent.json" 2>"$WORK/validate-agent.err"; then
  cat "$WORK/validate-agent.json" "$WORK/validate-agent.err" >&2
  fail "valid agent config failed validation"
fi
if ssh_pve "arcalbctl config validate --agent-config /tmp/arcalb-v026/validate/invalid-agent.yaml" >"$WORK/validate-invalid-agent.json" 2>"$WORK/validate-invalid-agent.err"; then
  fail "missing controller.endpoint was accepted"
fi
if ssh_pve "arcalbctl config validate --agent-config /tmp/arcalb-v026/validate/unknown-agent.yaml" >"$WORK/validate-unknown.json" 2>"$WORK/validate-unknown.err"; then
  fail "unknown agent field was accepted"
fi
if ssh_pve "arcalbctl config validate --controller-config /tmp/arcalb-v026/validate/secret-controller.yaml" >"$WORK/validate-secret.json" 2>"$WORK/validate-secret.err"; then
  fail "invalid secret controller config was accepted"
fi
python3 - "$WORK" "$secret" <<'PY'
import json, os, sys
work, secret = sys.argv[1], sys.argv[2]
def load(name):
    return json.load(open(os.path.join(work, name)))
for name in ("validate-controller.json", "validate-agent.json"):
    if not load(name).get("valid"):
        raise SystemExit(f"{name} should be valid")
inv = load("validate-invalid-agent.json")
if inv.get("valid") or inv["results"][0]["errors"][0].get("field") != "controller.endpoint":
    raise SystemExit(f"invalid agent result unexpected: {inv}")
unk = load("validate-unknown.json")
if unk.get("valid") or unk["results"][0]["errors"][0].get("field") != "agent.unknownField":
    raise SystemExit(f"unknown field result unexpected: {unk}")
sec = load("validate-secret.json")
err = sec["results"][0]["errors"][0]
if sec.get("valid") or err.get("field") != "storage.type" or "[REDACTED]" not in err.get("message", ""):
    raise SystemExit(f"secret validation result unexpected: {sec}")
for name in ("validate-secret.json", "validate-secret.err"):
    if secret in open(os.path.join(work, name)).read():
        raise SystemExit(f"secret leaked in {name}")
PY
log "    PASS: config validate identifies fields, redacts secrets and exits nonzero"
result "config_validate backend=etcd result=PASS"

# --- vip list --status and doctor -------------------------------------------
log "--- vip list --status and doctor ---"
ctl "vip list --status" >"$WORK/vip-status.json"
python3 - "$WORK/vip-status.json" "$rev" "$VIP_COUNT" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
vips = d.get("vips", [])
if len(vips) != int(sys.argv[3]) + 1:
    raise SystemExit(f"vip status count = {len(vips)}, want {int(sys.argv[3]) + 1}")
for vip in vips:
    if not vip.get("inSync") or int(vip.get("desiredRevision", 0)) != int(sys.argv[2]) or int(vip.get("appliedRevision", 0)) != int(sys.argv[2]):
        raise SystemExit(f"vip not in sync: {vip}")
    if vip.get("nackReasons"):
        raise SystemExit(f"unexpected NACK reasons: {vip}")
PY
wait_until "doctor healthy on both Controllers" "$CONV_LIMIT" assert_doctor_healthy 9443 || fail "doctor A unhealthy"
assert_doctor_healthy 9543 || fail "doctor B unhealthy"
log "    PASS: vip list --status exposes desired/applied revisions and doctor is healthy"
result "doctor_healthy backend=etcd result=PASS"

# --- graceful Controller A stop/start ---------------------------------------
log "--- graceful Controller A stop/start ---"
t0=$(date +%s)
start_probe controller-stop 90
stop_start=$(date +%s)
ssh_pve "systemctl stop arcalb-controller"
stop_end=$(date +%s)
stop_s=$((stop_end - stop_start))
wait_until "lb03 not fresh after Controller A stop" "$CONV_LIMIT" agent_not_fresh "$LB3" || fail "lb03 did not observe Controller A stop"
[ "$(vpp_vip_count "$LB3")" = "$((VIP_COUNT + 1))" ] || fail "lb03 VPP state not retained"
[ "$(frr_steady_count "$LB3")" = "$VIP_COUNT" ] || fail "lb03 FRR routes not retained"
[ "$(vpp_vip_count "$LB4")" = "$((VIP_COUNT + 1))" ] || fail "lb04 VPP state not retained"
wait_until "doctor identifies lb03 during Controller A stop" "$CONV_LIMIT" assert_doctor_unhealthy 9543 lb03 || fail "doctor did not identify lb03 during Controller A stop"
restart_start=$(date +%s)
start_controller_a
wait_until "lb03 reconnected after Controller A restart" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev" || fail "lb03 did not reconnect"
recover_end=$(date +%s)
assert_doctor_healthy 9443 || fail "doctor unhealthy after Controller A restart"
result "graceful_controller_stop backend=etcd result=PASS stop_s=${stop_s} recovery_s=$((recover_end - restart_start))"
finish_probe controller-stop "etcd-graceful-controller"

# --- graceful Agent stop/start ----------------------------------------------
log "--- graceful Agent stop/start (lb03) ---"
start_probe agent-stop 90
ssh_vm "$LB3" 'sudo systemctl stop arcalb-agent'
sleep 2
[ "$(vpp_vip_count "$LB3")" = "$((VIP_COUNT + 1))" ] || fail "lb03 VPP state withdrawn on Agent stop"
[ "$(frr_steady_count "$LB3")" = "$VIP_COUNT" ] || fail "lb03 FRR routes withdrawn on Agent stop"
wait_until "doctor identifies stopped lb03 Agent" "$CONV_LIMIT" assert_doctor_unhealthy 9443 lb03 || fail "doctor did not identify stopped lb03"
restart_start=$(date +%s)
ssh_vm "$LB3" 'sudo systemctl start arcalb-agent'
wait_until "lb03 Agent fresh after restart" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev" || fail "lb03 did not resync"
recover_end=$(date +%s)
assert_doctor_healthy 9443 || fail "doctor unhealthy after Agent restart"
result "graceful_agent_stop backend=etcd result=PASS recovery_s=$((recover_end - restart_start))"
finish_probe agent-stop "etcd-graceful-agent"

# --- systemd restarts --------------------------------------------------------
log "--- systemd restart Controller/Agent ---"
start_probe systemd-restart 90
restart_start=$(date +%s)
ssh_vm "$LB4" 'sudo systemctl restart arcalb-agent'
wait_until "lb04 fresh after systemd restart" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev" || fail "lb04 did not resync after restart"
ssh_pve 'systemctl restart arcalb-controller'
wait_until "Controller A REST ready after restart" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'curl -sf --max-time 2 --cacert /etc/arca-lb/controller/ca.crt --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key https://127.0.0.1:9444/readyz >/dev/null'" || fail "Controller A REST not ready after restart"
wait_until "lb03 fresh after Controller restart" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev" || fail "lb03 did not resync after Controller restart"
recover_end=$(date +%s)
result "systemd_restart backend=etcd result=PASS recovery_s=$((recover_end - restart_start))"
finish_probe systemd-restart "etcd-systemd-restart"

# --- certificate rotation during restart ------------------------------------
log "--- Agent certificate rotation ---"
uuid_before=$(agent_uuid lb04)
fp_before=$(agent_fingerprint lb04)
start_probe cert-rotation 90
ssh_vm_root "$LB4" <<'ROTATE'
set -e
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/lb04-rotated.crt /etc/arca-lb/agent/lb04.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v026/lb04-rotated.key /etc/arca-lb/agent/lb04.key
systemctl restart arcalb-agent
ROTATE
wait_until "rotated lb04 Agent fresh" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev" || fail "rotated Agent did not sync"
uuid_after=$(agent_uuid lb04)
fp_after=$(agent_fingerprint lb04)
[ "$uuid_after" = "$uuid_before" ] || fail "certificate rotation changed Agent UUID"
[ "$fp_after" != "$fp_before" ] || fail "certificate rotation did not change fingerprint"
assert_doctor_healthy 9443 || fail "doctor unhealthy after certificate rotation"
result "certificate_rotation backend=etcd result=PASS uuid_preserved=true fingerprint_changed=true"
finish_probe cert-rotation "etcd-cert-rotation"

# --- planned database maintenance ------------------------------------------
log "--- planned etcd maintenance ---"
start_probe db-maintenance 90
maint_start=$(date +%s)
ssh_cp 'sudo docker stop arcalb-v026-etcd >/dev/null'
wait_until "storage operation unavailable during maintenance" 30 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt vip upsert --namespace default --name reg-toggle --cluster vm-edge --owner rest:rest-client --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1' >/dev/null 2>&1 && exit 1 || exit 0"
ssh_cp 'sudo docker start arcalb-v026-etcd >/dev/null'
wait_until "etcd ready after maintenance" 60 etcd_ready || fail "etcd did not return"
rev_after_maint=$(toggle_update 0 | parse_revision)
wait_until "both Agents applied revision ${rev_after_maint} after maintenance" "$CONV_LIMIT" both_agents_ok_rev "$rev_after_maint" || fail "convergence failed after maintenance"
maint_end=$(date +%s)
rev="$rev_after_maint"
assert_doctor_healthy 9443 || fail "doctor unhealthy after maintenance"
result "planned_db_maintenance backend=etcd result=PASS maintenance_s=$((maint_end - maint_start))"
finish_probe db-maintenance "etcd-db-maintenance"

# --- OS reboot lb04 with traffic pinned to lb03 ------------------------------
log "--- OS reboot lb04 ---"
run_client "sudo ip route replace 10.82.0.102/32 via 10.80.0.23 dev ens19" >/dev/null
wait_until "traffic pinned to lb03" 30 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "lb03 pinned traffic failed"
start_probe os-reboot 180
boot_before=$(ssh_vm "$LB4" 'cat /proc/sys/kernel/random/boot_id')
reboot_start=$(date +%s)
ssh_vm "$LB4" 'sudo systemctl reboot' >/dev/null 2>&1 || true
sleep 8
wait_until "lb04 returns after reboot with new boot_id" 180 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB4} 'cat /proc/sys/kernel/random/boot_id' 2>/dev/null | grep -vq '^${boot_before}$'" || fail "lb04 did not reboot"
boot_end=$(date +%s)
wait_until "lb04 vpp/frr/agent active after reboot" 120 ssh_vm "$LB4" "systemctl is-active --quiet vpp && systemctl is-active --quiet frr && systemctl is-active --quiet arcalb-agent" || fail "lb04 services not active"
wait_until "lb04 Agent fresh after reboot" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev" || fail "lb04 did not resync after reboot"
wait_until "lb04 VPP/FRR restored after reboot" 60 bash -c "[ \$(ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB4} 'sudo vppctl show lb vips verbose 2>/dev/null' | grep '^ ip4-' | grep -vc ' removed') -ge $((VIP_COUNT + 1)) ] && ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB4} 'sudo vtysh -c \"show ip route\" 2>/dev/null' | grep -q '10.82.0.102/32'" || fail "lb04 VPP/FRR not restored"
run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
wait_until "traffic through both Agents after reboot" 30 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "traffic after reboot failed"
recover_end=$(date +%s)
assert_doctor_healthy 9443 || fail "doctor unhealthy after reboot"
result "os_reboot backend=etcd result=PASS boot_s=$((boot_end - reboot_start)) recovery_s=$((recover_end - reboot_start))"
finish_probe os-reboot "etcd-os-reboot"

# --- systemd diagnostic bundle ----------------------------------------------
log "--- systemd diagnostic bundle ---"
bundle="$RESULTS_DIR/diagnostics-${RESULT_LABEL}-systemd.tar.gz"
[ -x "$ARCA_LBCTL" ] || fail "local arcalbctl not built at ${ARCA_LBCTL} (run make build)"
"$ROOT/scripts/collect-diagnostics.sh" --mode systemd --arcalbctl "$ARCA_LBCTL" \
  --systemd-host "root@${PROXMOX_HOST}" --systemd-host "${SSH_USER}@${LB3}" --systemd-host "${SSH_USER}@${LB4}" \
  --controller-endpoint "${PROXMOX_HOST}:9443" \
  --controller-cert "$WORK/certs/operator.crt" --controller-key "$WORK/certs/operator.key" --controller-ca "$WORK/certs/ca.crt" \
  "$bundle" >/dev/null
listing=$(tar -tzf "$bundle")
grep -q './systemd/root_192.168.1.11/units.txt' <<<"$listing" || fail "systemd bundle missing controller units"
grep -q './systemd/ubuntu_192.168.1.47/agent-http.txt' <<<"$listing" || fail "systemd bundle missing agent status"
grep -q './systemd/root_192.168.1.11/config-validate-controller.json' <<<"$listing" || fail "systemd bundle missing config validation"
grep -q './systemd/root_192.168.1.11/doctor.json' <<<"$listing" || fail "systemd bundle missing doctor output"
grep -q './controller/doctor.json' <<<"$listing" || fail "systemd bundle missing local doctor output"
grep -q './controller/vip-status.json' <<<"$listing" || fail "systemd bundle missing vip status"
log "    PASS: diagnostic bundle contains systemd units, logs, status, config validation and doctor output"
result "diagnostic_bundle_systemd backend=etcd result=PASS"

log "v0.26 planned shutdown test complete"
