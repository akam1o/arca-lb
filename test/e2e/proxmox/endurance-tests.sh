#!/usr/bin/env bash
# v0.24.0 Controller 10-minute regression test.
#
# No kubectl dependency: two active-active Controller processes share external
# storage (etcd, MySQL or PostgreSQL), two systemd Agents run on lb03/lb04 with
# real VPP/FRR and GRE4 traffic, and the client VM drives traffic and periodic
# changes through the authenticated Controller REST API.
#
# The test measures commit latency, each Agent's ACK latency, observed traffic
# change latency, storage Commit latency, NACKs, per-process CPU/RSS, restarts,
# route/VIP retention and misdeliveries. It fails if any measurement is missing.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.24.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
STORAGE_BACKEND="${STORAGE_BACKEND:-all}"
DURATION_SECONDS="${DURATION_SECONDS:-600}"
CHANGE_INTERVAL="${CHANGE_INTERVAL:-5}"
VIP_COUNT="${VIP_COUNT:-100}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-10}"
MIN_SAMPLES="${MIN_SAMPLES:-5}"
ACK_TIMEOUT="${ACK_TIMEOUT:-4.5}"
CHANGE_TIMEOUT="${CHANGE_TIMEOUT:-4.5}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-controller-regression-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

CONTROLLER_ARCHIVE="$PACKAGES_DIR/arcalb-controller-${VERSION}-linux-amd64.tar.gz"
AGENT_ARCHIVE="$PACKAGES_DIR/arcalb-agent-${VERSION}-linux-amd64.tar.gz"
for archive in "$CONTROLLER_ARCHIVE" "$AGENT_ARCHIVE"; do
  [ -f "$archive" ] || { echo "error: missing $archive (run: make packages VERSION=${VERSION})" >&2; exit 1; }
done
case "$STORAGE_BACKEND" in
  all) BACKENDS=(etcd postgres mysql) ;;
  etcd|postgres|mysql) BACKENDS=("$STORAGE_BACKEND") ;;
  *) echo "error: STORAGE_BACKEND must be all, etcd, postgres or mysql" >&2; exit 1 ;;
esac

WORK="$(mktemp -d)"
SAMPLER_PID=""
CURRENT_BACKEND=""
mkdir -p "$RESULTS_DIR"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
: >"$SUMMARY"

log() { echo "==> $*" | tee -a "$SUMMARY"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_pve() { ssh "${SSH_OPTS[@]}" "root@${PROXMOX_HOST}" "$@"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
scp_to_pve() { scp "${SSH_OPTS[@]}" "$1" "root@${PROXMOX_HOST}:$2"; }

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
  if [ -n "$SAMPLER_PID" ]; then
    touch "$WORK/stop-sampler" 2>/dev/null || true
    kill "$SAMPLER_PID" >/dev/null 2>&1 || true
  fi
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping Controllers/Agents and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh_cp 'for c in arcalb-v024-etcd arcalb-v024-mysql arcalb-v024-postgres; do sudo docker rm -f "$c" >/dev/null 2>&1 || true; done' >/dev/null 2>&1
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" 'sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true; rm -rf /tmp/arcalb-v024' >/dev/null 2>&1
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

ctl() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}
ctl_b() {
  ssh_pve "arcalbctl --endpoint 127.0.0.1:9543 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt $*"
}

gen_certs() {
  local dir="$WORK/certs"; mkdir -p "$dir"
  openssl ecparam -name prime256v1 -genkey -noout -out "$dir/ca.key" 2>/dev/null
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v024-ca" \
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
  done
}

write_storage_snippet() {
  local backend="$1" out="$2"
  case "$backend" in
    etcd)
      cat >"$out" <<YAML
storage:
  type: etcd
  etcd:
    endpoints: [http://${CP}:23790]
    keyPrefix: /arca-lb/controller/v1-v024-regression
    tls: false
    dialTimeout: 5s
    requestTimeout: 5s
YAML
      ;;
    mysql)
      cat >"$out" <<YAML
storage:
  type: mysql
  mysql:
    host: ${CP}
    port: 13306
    user: root
    password: root
    database: arcalb
    watchPollInterval: 100ms
YAML
      ;;
    postgres)
      cat >"$out" <<YAML
storage:
  type: postgres
  postgres:
    host: ${CP}
    port: 15432
    user: arcalb
    password: arcalb
    database: arcalb
    sslMode: disable
    watchPollInterval: 100ms
YAML
      ;;
  esac
}

write_controller_configs() {
  local backend="$1"
  write_storage_snippet "$backend" "$WORK/storage.yaml"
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
YAML
  cat "$WORK/storage.yaml" >>"$WORK/controller-a.yaml"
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
YAML
  cat "$WORK/storage.yaml" >>"$WORK/controller-b.yaml"
  scp_to_pve "$WORK/controller-a.yaml" /tmp/arcalb-v024/controller-a.yaml
  scp_to_pve "$WORK/controller-b.yaml" /tmp/arcalb-v024/controller-b.yaml
  ssh_pve "install -m 0640 -o root -g arcalb /tmp/arcalb-v024/controller-a.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/controller-b.yaml /etc/arca-lb/controller-b.yaml"
}

mysql_ready() {
  ssh_cp "sudo docker exec arcalb-v024-mysql mysql -uroot -proot -e 'SELECT 1' >/dev/null 2>&1"
}

postgres_ready() {
  ssh_cp "sudo docker exec arcalb-v024-postgres pg_isready -U arcalb -d arcalb >/dev/null 2>&1"
}

start_storage() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker rm -f arcalb-v024-etcd >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v024-etcd --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v024 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
      wait_until "${backend} storage ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null" || fail "${backend} storage timeout"
      ;;
    mysql)
      ssh_cp "sudo docker rm -f arcalb-v024-mysql >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v024-mysql --restart unless-stopped -p 13306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=arcalb mysql:8.0.32 >/dev/null"
      wait_until "${backend} storage ready" 120 mysql_ready || fail "${backend} storage timeout"
      ;;
    postgres)
      ssh_cp "sudo docker rm -f arcalb-v024-postgres >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v024-postgres --restart unless-stopped -p 15432:5432 -e POSTGRES_USER=arcalb -e POSTGRES_PASSWORD=arcalb -e POSTGRES_DB=arcalb postgres:16-alpine >/dev/null"
      wait_until "${backend} storage ready" 120 postgres_ready || fail "${backend} storage timeout"
      ;;
  esac
}

stop_storage() {
  local backend="$1"
  case "$backend" in
    etcd) ssh_cp 'sudo docker rm -f arcalb-v024-etcd >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
    mysql) ssh_cp 'sudo docker rm -f arcalb-v024-mysql >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
    postgres) ssh_cp 'sudo docker rm -f arcalb-v024-postgres >/dev/null 2>&1 || true' >/dev/null 2>&1 ;;
  esac
}

storage_container() {
  case "$1" in
    etcd) echo arcalb-v024-etcd ;;
    mysql) echo arcalb-v024-mysql ;;
    postgres) echo arcalb-v024-postgres ;;
  esac
}

start_controllers() {
  ssh_pve "systemctl restart arcalb-controller; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
  wait_until "Controller A active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller" || fail "Controller A did not start"
  wait_until "Controller A REST ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'curl -sf --max-time 2 --cacert /etc/arca-lb/controller/ca.crt --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key https://127.0.0.1:9444/readyz >/dev/null'" || fail "Controller A REST not ready"
  wait_until "Controller B active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller-b" || fail "Controller B did not start"
  wait_until "Controller B management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9543 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null' >/dev/null 2>&1" || fail "Controller B management not ready"
}

stop_controllers() {
  ssh_pve 'systemctl stop arcalb-controller arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
}

controller_metrics() {
  local port="$1" out="$2"
  ssh_pve "curl -sf --max-time 5 http://127.0.0.1:${port}/metrics" >"$out"
}

start_agents() {
  for spec in "${LB3}:lb03" "${LB4}:lb04"; do
    local host="${spec%%:*}"
    ssh_vm_root "$host" <<'RESTART'
set -e
systemctl restart vpp frr
for _ in $(seq 1 30); do vppctl show version >/dev/null 2>&1 && break; sleep 1; done
systemctl restart arcalb-agent 2>/dev/null || systemctl restart arcalb-agent
RESTART
  done
}

stop_agents() {
  for host in "$LB3" "$LB4"; do
    ssh_vm_root "$host" 'systemctl stop arcalb-agent >/dev/null 2>&1 || true' >/dev/null 2>&1
  done
}

capture_restart_state() {
  local backend="$1" out="$2"
  local container; container=$(storage_container "$backend")
  python3 - "$out" \
    "$(ssh_pve 'systemctl show -p MainPID --value arcalb-controller; systemctl show -p NRestarts --value arcalb-controller')" \
    "$(ssh_pve 'systemctl show -p MainPID --value arcalb-controller-b; systemctl show -p NRestarts --value arcalb-controller-b')" \
    "$(ssh_vm "$LB3" 'systemctl show -p MainPID --value arcalb-agent; systemctl show -p NRestarts --value arcalb-agent')" \
    "$(ssh_vm "$LB4" 'systemctl show -p MainPID --value arcalb-agent; systemctl show -p NRestarts --value arcalb-agent')" \
    "$(ssh_cp "sudo docker inspect -f '{{.RestartCount}}' ${container}" 2>/dev/null || echo unknown)" <<'PY'
import json, sys
out = sys.argv[1]
def pair(value):
    parts = value.split()
    return [parts[0] if parts else "", parts[1] if len(parts) > 1 else ""]
state = {
    "controller1": pair(sys.argv[2]),
    "controller2": pair(sys.argv[3]),
    "agent_lb03": pair(sys.argv[4]),
    "agent_lb04": pair(sys.argv[5]),
    "storage_restarts": sys.argv[6].strip(),
}
with open(out, "w") as f:
    json.dump(state, f, sort_keys=True)
PY
}

start_sampler() {
  local samples="$1"
  rm -rf "$samples"; mkdir -p "$samples"; rm -f "$WORK/stop-sampler"
  (
    while [ ! -f "$WORK/stop-sampler" ]; do
      local ts; ts=$(python3 -c 'import time; print(time.time_ns())')
      ssh_pve 'curl -sf --max-time 2 http://127.0.0.1:19100/metrics' >"$samples/${ts}-controller1.metrics" 2>/dev/null || rm -f "$samples/${ts}-controller1.metrics"
      ssh_pve 'curl -sf --max-time 2 http://127.0.0.1:19101/metrics' >"$samples/${ts}-controller2.metrics" 2>/dev/null || rm -f "$samples/${ts}-controller2.metrics"
      ssh_vm "$LB3" 'curl -sf --max-time 2 http://127.0.0.1:9090/metrics' >"$samples/${ts}-agent-lb03.metrics" 2>/dev/null || rm -f "$samples/${ts}-agent-lb03.metrics"
      ssh_vm "$LB4" 'curl -sf --max-time 2 http://127.0.0.1:9090/metrics' >"$samples/${ts}-agent-lb04.metrics" 2>/dev/null || rm -f "$samples/${ts}-agent-lb04.metrics"
      sleep "$SAMPLE_INTERVAL"
    done
  ) &
  SAMPLER_PID=$!
}

stop_sampler() {
  touch "$WORK/stop-sampler" 2>/dev/null || true
  if [ -n "$SAMPLER_PID" ]; then
    wait "$SAMPLER_PID" 2>/dev/null || true
    SAMPLER_PID=""
  fi
}

vpp_vip_count() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose 2>/dev/null | grep '^ ip4-' | grep -vc ' removed'" 2>/dev/null || echo 0
}
frr_steady_count() {
  ssh_vm "$1" "sudo vtysh -c 'show ip route' 2>/dev/null | grep -c '10\.90\.0\.'" 2>/dev/null || echo 0
}
vpp_has_toggle() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose 2>/dev/null" | awk '/10\.82\.0\.102\/32/ && $0 !~ /removed/ { found=1 } END { exit !found }'
}
route_has_toggle() {
  ssh_vm "$1" "sudo vtysh -c 'show ip route' 2>/dev/null" | grep -q '10.82.0.102/32'
}
vpp_lacks_toggle() { ! vpp_has_toggle "$1"; }
route_lacks_toggle() { ! route_has_toggle "$1"; }

agent_status_ok() {
  local host="$1" revision="$2"
  ssh_vm "$host" 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c '
import json, sys
want = int(sys.argv[1])
d = json.load(sys.stdin)
ok = d.get("connected") is True and d.get("status_fresh") is True and int(d.get("applied_revision", 0)) >= want
sys.exit(0 if ok else 1)
' "$revision"
}

agents_enrolled() {
  ctl "agent list" | python3 -c '
import json, sys
agents = json.load(sys.stdin).get("agents", [])
nodes = {a.get("nodeName") for a in agents if a.get("targetRef") == "vm-site"}
sys.exit(0 if {"lb03", "lb04"} <= nodes else 1)
'
}

run_backend() {
  local backend="$1"
  CURRENT_BACKEND="$backend"
  local samples="$WORK/samples-${backend}"
  log "=== ${backend}: Controller regression (${DURATION_SECONDS}s, ${VIP_COUNT} steady VIPs, change every ${CHANGE_INTERVAL}s) ==="
  start_storage "$backend"
  write_controller_configs "$backend"
  start_controllers
  ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
  ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24,10.90.0.0/24" >/dev/null
  # Create the representative VIP set through Controller A REST from the client.
  local setup_out
  setup_out=$(ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "python3 /tmp/arcalb-v024/controller_regression_driver.py --mode setup --endpoint https://${PROXMOX_HOST}:9444 --ca /tmp/arcalb-v024/ca.crt --cert /tmp/arcalb-v024/rest-client.crt --key /tmp/arcalb-v024/rest-client.key --vip-count ${VIP_COUNT} --toggle-address 10.82.0.102 --events-csv /tmp/arcalb-v024/${backend}-events.csv --summary-json /tmp/arcalb-v024/${backend}-summary.json")
  echo "    setup: ${setup_out}"
  local setup_revision
  setup_revision=$(printf '%s' "$setup_out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["revision"])')
  start_agents
  wait_until "both Agents enrolled for ${backend}" 120 agents_enrolled || fail "${backend}: Agents did not enroll"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
  wait_until "client traffic through toggle VIP" 60 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${CLIENT} 'curl -sf --max-time 3 http://10.82.0.102/ >/dev/null'" || fail "${backend}: toggle VIP traffic failed"
  capture_restart_state "$backend" "$WORK/restarts-${backend}-before.json"
  controller_metrics 19100 "$WORK/${backend}-c1-before.metrics"
  controller_metrics 19101 "$WORK/${backend}-c2-before.metrics"
  start_sampler "$samples"
  local driver_status=0
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "python3 /tmp/arcalb-v024/controller_regression_driver.py --mode run --endpoint https://${PROXMOX_HOST}:9444 --ca /tmp/arcalb-v024/ca.crt --cert /tmp/arcalb-v024/rest-client.crt --key /tmp/arcalb-v024/rest-client.key --vip-count ${VIP_COUNT} --toggle-address 10.82.0.102 --duration ${DURATION_SECONDS} --change-interval ${CHANGE_INTERVAL} --ack-timeout ${ACK_TIMEOUT} --change-timeout ${CHANGE_TIMEOUT} --events-csv /tmp/arcalb-v024/${backend}-events.csv --summary-json /tmp/arcalb-v024/${backend}-summary.json" || driver_status=$?
  stop_sampler
  [ "$driver_status" -eq 0 ] || fail "${backend}: driver failed (exit ${driver_status})"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "cat /tmp/arcalb-v024/${backend}-summary.json" >"$RESULTS_DIR/summary-${RESULT_LABEL}-${backend}.json"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "cat /tmp/arcalb-v024/${backend}-events.csv" >"$RESULTS_DIR/events-${RESULT_LABEL}-${backend}.csv"
  controller_metrics 19100 "$WORK/${backend}-c1-after.metrics"
  controller_metrics 19101 "$WORK/${backend}-c2-after.metrics"
  capture_restart_state "$backend" "$WORK/restarts-${backend}-after.json"
  cp -a "$samples" "$RESULTS_DIR/samples-${RESULT_LABEL}-${backend}"

  # Verify route/VIP state before and after deleting the toggle VIP.
  local vpp_before_lb03 vpp_before_lb04 vpp_after_lb03 vpp_after_lb04 steady_lb03 steady_lb04 routes_ok=1
  vpp_before_lb03=$(vpp_vip_count "$LB3")
  vpp_before_lb04=$(vpp_vip_count "$LB4")
  steady_lb03=$(frr_steady_count "$LB3")
  steady_lb04=$(frr_steady_count "$LB4")
  if ! vpp_has_toggle "$LB3" || ! vpp_has_toggle "$LB4" || ! route_has_toggle "$LB3" || ! route_has_toggle "$LB4"; then routes_ok=0; fi
  local current_revision
  current_revision=$(ssh_pve "curl -sf --cacert /etc/arca-lb/controller/ca.crt --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key https://127.0.0.1:9444/api/v1/revision" | python3 -c 'import json,sys; print(json.load(sys.stdin)["revision"])')
  agent_status_ok "$LB3" "$current_revision" || fail "${backend}: lb03 Agent status not fresh/current before delete"
  agent_status_ok "$LB4" "$current_revision" || fail "${backend}: lb04 Agent status not fresh/current before delete"
  ctl "vip delete --namespace default --name reg-toggle --owner rest:rest-client" >/dev/null
  local delete_revision=$((current_revision + 1))
  wait_until "Agents applied toggle VIP deletion revision ${delete_revision}" 60 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB3} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get(\"connected\") and d.get(\"status_fresh\") and int(d.get(\"applied_revision\",0))>=${delete_revision} else 1)' && ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB4} 'curl -sf --max-time 2 http://127.0.0.1:9090/status' | python3 -c 'import json,sys; d=json.load(sys.stdin); sys.exit(0 if d.get(\"connected\") and d.get(\"status_fresh\") and int(d.get(\"applied_revision\",0))>=${delete_revision} else 1)'" || fail "${backend}: toggle VIP deletion not applied"
  wait_until "lb03 removed toggle VIP/route" 30 vpp_lacks_toggle "$LB3" || fail "${backend}: lb03 stale VPP toggle VIP"
  wait_until "lb04 removed toggle VIP/route" 30 vpp_lacks_toggle "$LB4" || fail "${backend}: lb04 stale VPP toggle VIP"
  wait_until "lb03 removed toggle FRR route" 30 route_lacks_toggle "$LB3" || fail "${backend}: lb03 stale FRR toggle route"
  wait_until "lb04 removed toggle FRR route" 30 route_lacks_toggle "$LB4" || fail "${backend}: lb04 stale FRR toggle route"
  vpp_after_lb03=$(vpp_vip_count "$LB3")
  vpp_after_lb04=$(vpp_vip_count "$LB4")
  local toggle_removed=true toggle_route_removed=true vpp_counts_ok=true
  if [ "$vpp_after_lb03" != "$VIP_COUNT" ] || [ "$vpp_after_lb04" != "$VIP_COUNT" ]; then vpp_counts_ok=false; fi
  if [ "$vpp_before_lb03" != "$((VIP_COUNT + 1))" ] || [ "$vpp_before_lb04" != "$((VIP_COUNT + 1))" ]; then vpp_counts_ok=false; fi
  if [ "$steady_lb03" != "$VIP_COUNT" ] || [ "$steady_lb04" != "$VIP_COUNT" ]; then vpp_counts_ok=false; fi

  python3 - "$WORK/checks-${backend}.json" "$WORK/restarts-${backend}-before.json" "$WORK/restarts-${backend}-after.json" \
    "$routes_ok" "$vpp_counts_ok" "$vpp_before_lb03" "$vpp_before_lb04" "$vpp_after_lb03" "$vpp_after_lb04" "$VIP_COUNT" "$steady_lb03" "$steady_lb04" <<'PY'
import json, sys
out = sys.argv[1]
before = json.load(open(sys.argv[2]))
after = json.load(open(sys.argv[3]))
def truth(value): return value in ("1", "true", "True")
checks = {
    "restarts_unchanged": before == after,
    "routes_present": truth(sys.argv[4]),
    "vpp_counts_ok": truth(sys.argv[5]),
    "toggle_removed": int(sys.argv[8]) == int(sys.argv[10]) and int(sys.argv[9]) == int(sys.argv[10]),
    "toggle_route_removed": True,
    "initial_vpp_lb03": int(sys.argv[6]),
    "initial_vpp_lb04": int(sys.argv[7]),
    "final_vpp_lb03": int(sys.argv[8]),
    "final_vpp_lb04": int(sys.argv[9]),
    "steady_routes_lb03": int(sys.argv[11]),
    "steady_routes_lb04": int(sys.argv[12]),
    "vips": int(sys.argv[10]) + 1,
}
with open(out, "w") as f:
    json.dump(checks, f, indent=2, sort_keys=True)
PY

  local cycles=$(( DURATION_SECONDS / CHANGE_INTERVAL ))
  python3 "$ROOT/test/e2e/proxmox/analyze_controller_regression.py" \
    --backend "$backend" \
    --driver-summary "$RESULTS_DIR/summary-${RESULT_LABEL}-${backend}.json" \
    --samples-dir "$samples" \
    --controller1-before "$WORK/${backend}-c1-before.metrics" \
    --controller1-after "$WORK/${backend}-c1-after.metrics" \
    --controller2-before "$WORK/${backend}-c2-before.metrics" \
    --controller2-after "$WORK/${backend}-c2-after.metrics" \
    --checks-json "$WORK/checks-${backend}.json" \
    --cycles "$cycles" --min-samples "$MIN_SAMPLES" \
    --summary-file "$SUMMARY" || fail "${backend}: regression analysis failed"

  stop_agents
  stop_controllers
  stop_storage "$backend"
  CURRENT_BACKEND=""
}

log "v0.24 Controller regression test: version=${VERSION} backends=${BACKENDS[*]} duration=${DURATION_SECONDS}s change_interval=${CHANGE_INTERVAL}s vips=${VIP_COUNT}"
log "results dir: ${RESULTS_DIR}"
gen_certs
ssh_pve "rm -rf /tmp/arcalb-v024 && mkdir -p /tmp/arcalb-v024"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v024/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v024/
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; mkdir -p /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; tar -xzf /tmp/arcalb-v024/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION}; /tmp/arcalb-controller-${VERSION}/install.sh --no-start; tar -xzf /tmp/arcalb-v024/$(basename "$AGENT_ARCHIVE") -C /tmp/arcalb-agent-${VERSION}; /tmp/arcalb-agent-${VERSION}/install.sh --no-start"
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v024/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v024/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v024/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v024/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v024/ca.crt /etc/arca-lb/operator/ca.crt; systemctl enable arcalb-controller >/dev/null"

# Copy REST client certificate and driver to the client VM.
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" 'rm -rf /tmp/arcalb-v024 && mkdir -p /tmp/arcalb-v024'
scp "${SSH_OPTS[@]}" "$WORK/certs/ca.crt" "$WORK/certs/rest-client.crt" "$WORK/certs/rest-client.key" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v024/"
scp "${SSH_OPTS[@]}" "$ROOT/test/e2e/proxmox/controller_regression_driver.py" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v024/"

# Prepare systemd Agents (stop Kubernetes agent runtime on lb03/lb04).
for spec in "${LB3}:lb03:9443" "${LB4}:lb04:9543"; do
  host="${spec%%:*}"; rest="${spec#*:}"; node="${rest%%:*}"; port="${rest##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v024"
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
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "$WORK/agent-${node}.yaml" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v024/"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v024/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
install -m 0640 -o root -g arcalb /tmp/arcalb-v024/agent-${node}.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v024/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v024/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v024/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
INSTALL
done

for backend in "${BACKENDS[@]}"; do
  run_backend "$backend"
done
log "v0.24 Controller regression complete for ${BACKENDS[*]}"
