#!/usr/bin/env bash
# v0.25.0 recovery-under-load, monitoring and restore/restart acceptance test.
#
# Uses the representative v0.24 configuration (100 steady VIPs + one toggle
# VIP, two active-active Controllers, two systemd Agents with real VPP/FRR)
# and runs per storage backend:
#   - single Controller outage (A and B directions)
#   - total Controller outage
#   - storage outage
#   - WAN partition between one Agent and its Controller
#   - backup restore + Agent restart, stale distribution prevention,
#     deleted VIP retention and no advertisement before synchronization
#
# Existing keep-alive connections and new connections are probed separately.
# Controller/Agent metrics and alert-rule conditions are evaluated to identify
# affected nodes and confirm recovery.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
VERSION="${VERSION:-v0.25.0-rc1}"
PACKAGES_DIR="${PACKAGES_DIR:-$ROOT/dist/packages}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
STORAGE_BACKEND="${STORAGE_BACKEND:-all}"
VIP_COUNT="${VIP_COUNT:-100}"
CONV_LIMIT="${CONV_LIMIT:-15}"
STORAGE_CONV_LIMIT="${STORAGE_CONV_LIMIT:-30}"
STORAGE_HOLD="${STORAGE_HOLD:-35}"
STALE_HOLD="${STALE_HOLD:-45}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-v025-recovery-$(date -u +%Y%m%dT%H%M%SZ)}"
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

remove_partition_rules() {
  ssh_vm_root "$LB4" <<'RULES' >/dev/null 2>&1 || true
while iptables -D OUTPUT -d 192.168.1.11 -p tcp --dport 9543 -j REJECT --reject-with tcp-reset 2>/dev/null; do :; done
while iptables -D INPUT -s 192.168.1.11 -p tcp --sport 9543 -j REJECT --reject-with tcp-reset 2>/dev/null; do :; done
RULES
}

cleanup() {
  local code=$?
  set +e
  if [ -n "$PROBE_PID" ]; then
    run_client "pkill -TERM -f recovery_traffic_probe.py >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
    kill "$PROBE_PID" >/dev/null 2>&1 || true
  fi
  remove_partition_rules
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: stopping Controllers/Agents and restoring k3s-agent on VM nodes"
    ssh_pve 'systemctl disable --now arcalb-controller >/dev/null 2>&1 || true; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
    for host in "$LB3" "$LB4"; do
      ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo systemctl disable --now arcalb-agent >/dev/null 2>&1 || true; sudo systemctl enable --now k3s-agent >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true' >/dev/null 2>&1
    done
    ssh_cp 'for c in arcalb-v025-etcd arcalb-v025-mysql arcalb-v025-postgres; do sudo docker rm -v -f "$c" >/dev/null 2>&1 || true; done; sudo rm -rf /tmp/arcalb-v025' >/dev/null 2>&1
    run_client 'sudo ip route del 10.82.0.102/32 >/dev/null 2>&1 || true; pkill -f recovery_traffic_probe.py >/dev/null 2>&1 || true; rm -rf /tmp/arcalb-v025' >/dev/null 2>&1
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
  openssl req -x509 -new -key "$dir/ca.key" -sha256 -days 30 -subj "/CN=arca-lb-v025-ca" \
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
    keyPrefix: /arca-lb/controller/v1-v025-recovery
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
  scp_to_pve "$WORK/controller-a.yaml" /tmp/arcalb-v025/controller-a.yaml
  scp_to_pve "$WORK/controller-b.yaml" /tmp/arcalb-v025/controller-b.yaml
  ssh_pve "install -m 0640 -o root -g arcalb /tmp/arcalb-v025/controller-a.yaml /etc/arca-lb/controller.yaml; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/controller-b.yaml /etc/arca-lb/controller-b.yaml"
}

mysql_ready() { ssh_cp "sudo docker exec arcalb-v025-mysql mysql -uroot -proot -e 'SELECT 1' >/dev/null 2>&1"; }
postgres_ready() { ssh_cp "sudo docker exec arcalb-v025-postgres pg_isready -U arcalb -d arcalb >/dev/null 2>&1"; }

storage_container() {
  case "$1" in
    etcd) echo arcalb-v025-etcd ;;
    mysql) echo arcalb-v025-mysql ;;
    postgres) echo arcalb-v025-postgres ;;
  esac
}

wait_storage_ready() {
  local backend="$1"
  case "$backend" in
    etcd) wait_until "etcd storage ready" 60 bash -c "curl -sf --max-time 2 http://${CP}:23790/version >/dev/null" ;;
    mysql) wait_until "mysql storage ready" 120 mysql_ready ;;
    postgres) wait_until "postgres storage ready" 120 postgres_ready ;;
  esac
}

start_storage_fresh() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker rm -v -f arcalb-v025-etcd >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v025-etcd --restart unless-stopped -p 23790:2379 quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v025 --data-dir /etcd-data --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker rm -v -f arcalb-v025-mysql >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v025-mysql --restart unless-stopped -p 13306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=arcalb mysql:8.0.32 >/dev/null"
      ;;
    postgres)
      ssh_cp "sudo docker rm -v -f arcalb-v025-postgres >/dev/null 2>&1 || true; sudo docker run -d --name arcalb-v025-postgres --restart unless-stopped -p 15432:5432 -e POSTGRES_USER=arcalb -e POSTGRES_PASSWORD=arcalb -e POSTGRES_DB=arcalb postgres:16-alpine >/dev/null"
      ;;
  esac
  wait_storage_ready "$backend" || fail "${backend}: storage timeout"
}

stop_storage_runtime() { ssh_cp "sudo docker stop $(storage_container "$1") >/dev/null"; }
start_storage_runtime() {
  local backend="$1"
  ssh_cp "sudo docker start $(storage_container "$backend") >/dev/null"
  wait_storage_ready "$backend" || fail "${backend}: storage did not restart"
}

start_controllers() {
  ssh_pve "systemctl restart arcalb-controller; systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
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
stop_controller_a() { ssh_pve "systemctl stop arcalb-controller"; }
start_controller_b() {
  ssh_pve "systemctl stop arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true; systemd-run --unit=arcalb-controller-b --collect --property=Restart=no /usr/local/bin/arcalb-controller-v2 --config=/etc/arca-lb/controller-b.yaml >/dev/null"
  wait_until "Controller B active" 60 ssh_pve "systemctl is-active --quiet arcalb-controller-b" || fail "Controller B did not start"
  wait_until "Controller B management ready" 60 bash -c "ssh ${SSH_OPTS[*]} root@${PROXMOX_HOST} 'arcalbctl --endpoint 127.0.0.1:9543 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt agent list >/dev/null' >/dev/null 2>&1" || fail "Controller B management not ready"
}
stop_controller_b() { ssh_pve "systemctl stop arcalb-controller-b >/dev/null 2>&1 || true"; }
stop_controllers() {
  ssh_pve 'systemctl stop arcalb-controller arcalb-controller-b >/dev/null 2>&1 || true; systemctl reset-failed arcalb-controller-b >/dev/null 2>&1 || true' >/dev/null 2>&1
}

controller_metrics() {
  local port="$1" out="$2"
  ssh_pve "curl -sf --max-time 5 http://127.0.0.1:${port}/metrics || true" >"$out"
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

stop_agents() {
  for host in "$LB3" "$LB4"; do
    ssh_vm_root "$host" 'systemctl stop arcalb-agent >/dev/null 2>&1 || true' >/dev/null 2>&1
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
vpp_lacks_ip() { ! vpp_has_ip "$1" "$2"; }
route_lacks_ip() { ! route_has_ip "$1" "$2"; }
both_agents_lack_ip() {
  local addr="$1"
  vpp_lacks_ip "$LB3" "$addr" && route_lacks_ip "$LB3" "$addr" && vpp_lacks_ip "$LB4" "$addr" && route_lacks_ip "$LB4" "$addr"
}

agent_status_json() { ssh_vm "$1" 'curl -sf --max-time 2 http://127.0.0.1:9090/status'; }
agent_ok_rev() {
  local host="$1" want="$2"
  agent_status_json "$host" | python3 -c '
import json, sys
d = json.load(sys.stdin)
ok = d.get("connected") is True and d.get("status_fresh") is True and int(d.get("applied_revision", 0)) >= int(sys.argv[1])
sys.exit(0 if ok else 1)
' "$want"
}
agent_fresh() {
  agent_status_json "$1" | python3 -c '
import json, sys
d = json.load(sys.stdin)
sys.exit(0 if d.get("connected") is True and d.get("status_fresh") is True else 1)
'
}
agent_not_fresh() { ! agent_fresh "$1"; }
agent_rev() {
  agent_status_json "$1" | python3 -c 'import json,sys; print(int(json.load(sys.stdin).get("applied_revision", 0)))'
}
both_agents_ok_rev() {
  local want="$1"
  agent_ok_rev "$LB3" "$want" && agent_ok_rev "$LB4" "$want"
}
agents_enrolled() {
  ctl "agent list" | python3 -c '
import json, sys
agents = json.load(sys.stdin).get("agents", [])
nodes = {a.get("nodeName") for a in agents if a.get("targetRef") == "vm-site"}
sys.exit(0 if {"lb03", "lb04"} <= nodes else 1)
'
}
agent_uuid() {
  local node="$1"
  ctl "agent list" | jq -r --arg n "$node" '.agents[] | select(.nodeName == $n) | .agentUuid' | head -n1
}
agent_report_applied_rev() {
  local uuid="$1" rev="$2"
  ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$rev" '.found == true and .report.status == "APPLY_STATUS_APPLIED" and ((.report.revision | tonumber) == $rev)' >/dev/null
}
agent_report_blocked() {
  local uuid="$1" rev="$2"
  ctl "report get --uuid ${uuid}" | jq -e --argjson rev "$rev" '.found == true and .report.status == "APPLY_STATUS_FAILED" and ((.report.revision | tonumber) == $rev) and (.report.error | contains("restore reconciliation required"))' >/dev/null
}

toggle_update() {
  local include_b2="$1" use_b="${2:-0}"
  local backends="10.80.0.11:1"
  if [ "$include_b2" = "1" ]; then backends="10.80.0.11:1,10.80.0.12:1"; fi
  local cmd="vip upsert --namespace default --name reg-toggle --cluster vm-edge --owner rest:rest-client --address 10.82.0.102 --port 80 --protocol TCP --encap GRE4 --backends ${backends}"
  if [ "$use_b" = "1" ]; then ctl_b "$cmd"; else ctl "$cmd"; fi
}
parse_revision() { python3 -c 'import json,sys; d=json.load(sys.stdin); print(int(d.get("revision", 0)))'; }
parse_new_revision() { python3 -c 'import json,sys; d=json.load(sys.stdin); print(int(d.get("newRevision", 0)))'; }
both_agents_not_fresh() { agent_not_fresh "$LB3" && agent_not_fresh "$LB4"; }

start_probe() {
  local name="$1" max_duration="$2"
  local ready="/tmp/arcalb-v025/${name}.ready"
  local out="/tmp/arcalb-v025/${name}.json"
  run_client "rm -f '${ready}' '${out}'; python3 /tmp/arcalb-v025/recovery_traffic_probe.py --duration ${max_duration} --ready-file '${ready}' --output '${out}' >/tmp/arcalb-v025/${name}.log 2>&1 & echo \$! > /tmp/arcalb-v025/${name}.pid; wait \$!" &
  PROBE_PID=$!
  wait_until "${name} traffic probe ready" 20 run_client "test -f '${ready}'" || fail "${name}: probe did not start"
}

finish_probe() {
  local name="$1" label="$2"
  run_client "kill -TERM \$(cat /tmp/arcalb-v025/${name}.pid) >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
  wait "$PROBE_PID" 2>/dev/null || true
  PROBE_PID=""
  local file="$RESULTS_DIR/probe-${RESULT_LABEL}-${label}.json"
  run_client "cat /tmp/arcalb-v025/${name}.json" >"$file"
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

scrape_all() {
  local prefix="$1"
  controller_metrics 19100 "${prefix}-c1.metrics"
  controller_metrics 19101 "${prefix}-c2.metrics"
  ssh_vm "$LB3" 'curl -sf --max-time 2 http://127.0.0.1:9090/metrics' >"${prefix}-lb03.metrics" 2>/dev/null || true
  ssh_vm "$LB4" 'curl -sf --max-time 2 http://127.0.0.1:9090/metrics' >"${prefix}-lb04.metrics" 2>/dev/null || true
}

run_alert_eval() {
  local out="$1" c1="$2" c2="$3" a3="$4" a4="$5" before1="${6:-}" before2="${7:-}"
  local args=(--metrics "controller1=${c1}" --metrics "controller2=${c2}"
              --agent-metrics "lb03=${a3}" --agent-metrics "lb04=${a4}"
              --output "${out}")
  if [ -n "$before1" ]; then args+=(--before "controller1=${before1}"); fi
  if [ -n "$before2" ]; then args+=(--before "controller2=${before2}"); fi
  python3 "$ROOT/test/e2e/proxmox/controller_alert_eval.py" "${args[@]}" >/dev/null
}

has_alert() {
  python3 - "$1" "$2" "$3" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
want, node = sys.argv[2], sys.argv[3]
for a in d.get("alerts", []):
    if a.get("alert") == want and (not node or node in a.get("labels", {}).values()):
        sys.exit(0)
sys.exit(1)
PY
}
lacks_alert() { ! has_alert "$@"; }

storage_down_alerts() {
  scrape_all "$WORK/alert-storage"
  run_alert_eval "$WORK/alerts-storage.json" "$WORK/alert-storage-c1.metrics" "$WORK/alert-storage-c2.metrics" "$WORK/alert-storage-lb03.metrics" "$WORK/alert-storage-lb04.metrics"
  has_alert "$WORK/alerts-storage.json" ArcaLBControllerStorageDown controller1 && has_alert "$WORK/alerts-storage.json" ArcaLBControllerStorageDown controller2
}

storage_up_clear() {
  scrape_all "$WORK/alert-storage-up"
  run_alert_eval "$WORK/alerts-storage-up.json" "$WORK/alert-storage-up-c1.metrics" "$WORK/alert-storage-up-c2.metrics" "$WORK/alert-storage-up-lb03.metrics" "$WORK/alert-storage-up-lb04.metrics"
  lacks_alert "$WORK/alerts-storage-up.json" ArcaLBControllerStorageDown controller1 && lacks_alert "$WORK/alerts-storage-up.json" ArcaLBControllerStorageDown controller2
}

agent_disconnected_alert() {
  local host="$1" node="$2"
  scrape_all "$WORK/alert-agent"
  run_alert_eval "$WORK/alerts-agent.json" "$WORK/alert-agent-c1.metrics" "$WORK/alert-agent-c2.metrics" "$WORK/alert-agent-lb03.metrics" "$WORK/alert-agent-lb04.metrics"
  has_alert "$WORK/alerts-agent.json" ArcaLBAgentControllerDisconnected "$node"
}

stale_alert_lb04() {
  scrape_all "$WORK/alert-stale"
  run_alert_eval "$WORK/alerts-stale.json" "$WORK/alert-stale-c1.metrics" "$WORK/alert-stale-c2.metrics" "$WORK/alert-stale-lb03.metrics" "$WORK/alert-stale-lb04.metrics"
  has_alert "$WORK/alerts-stale.json" ArcaLBAgentSyncStale lb04 && lacks_alert "$WORK/alerts-stale.json" ArcaLBAgentSyncStale lb03
}

partition_alert_clear() {
  scrape_all "$WORK/alert-partition-after"
  run_alert_eval "$WORK/alerts-partition-after.json" "$WORK/alert-partition-after-c1.metrics" "$WORK/alert-partition-after-c2.metrics" "$WORK/alert-partition-after-lb03.metrics" "$WORK/alert-partition-after-lb04.metrics"
  lacks_alert "$WORK/alerts-partition-after.json" ArcaLBAgentControllerDisconnected lb04 && lacks_alert "$WORK/alerts-partition-after.json" ArcaLBAgentSyncStale lb04
}

backup_storage() {
  local backend="$1"
  case "$backend" in
    etcd)
      ssh_cp "sudo docker exec arcalb-v025-etcd etcdctl --endpoints=http://127.0.0.1:2379 snapshot save /etcd-data/arcalb-backup.db >/dev/null 2>&1 && sudo docker cp arcalb-v025-etcd:/etcd-data/arcalb-backup.db /tmp/arcalb-v025/backup-etcd.db >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker exec arcalb-v025-mysql mysqldump -uroot -proot --single-transaction --routines arcalb" >"$WORK/backup-${backend}.sql"
      ;;
    postgres)
      ssh_cp "sudo docker exec arcalb-v025-postgres pg_dump -U arcalb arcalb" >"$WORK/backup-${backend}.sql"
      ;;
  esac
}

restore_storage() {
  local backend="$1"
  local container; container=$(storage_container "$backend")
  ssh_cp "sudo docker stop ${container} >/dev/null 2>&1 || true; sudo docker rm -v -f ${container} >/dev/null 2>&1 || true"
  case "$backend" in
    etcd)
      ssh_cp "sudo rm -rf /tmp/arcalb-v025/etcd-restore && mkdir -p /tmp/arcalb-v025/etcd-restore && sudo docker run --rm -v /tmp/arcalb-v025/etcd-restore:/etcd-data -v /tmp/arcalb-v025:/backup quay.io/coreos/etcd:v3.5.17 etcdctl snapshot restore /backup/backup-etcd.db --name arcalb-v025 --data-dir /etcd-data --initial-cluster arcalb-v025=http://127.0.0.1:2380 --initial-advertise-peer-urls http://127.0.0.1:2380 >/dev/null && sudo docker run -d --name arcalb-v025-etcd --restart unless-stopped -p 23790:2379 -v /tmp/arcalb-v025/etcd-restore:/etcd-data quay.io/coreos/etcd:v3.5.17 /usr/local/bin/etcd --name arcalb-v025 --data-dir /etcd-data --initial-advertise-peer-urls http://127.0.0.1:2380 --initial-cluster arcalb-v025=http://127.0.0.1:2380 --advertise-client-urls http://0.0.0.0:2379 --listen-client-urls http://0.0.0.0:2379 >/dev/null"
      ;;
    mysql)
      ssh_cp "sudo docker run -d --name arcalb-v025-mysql --restart unless-stopped -p 13306:3306 -e MYSQL_ROOT_PASSWORD=root -e MYSQL_DATABASE=arcalb mysql:8.0.32 >/dev/null"
      wait_until "mysql restored container ready" 120 mysql_ready || fail "mysql restore container timeout"
      ssh_cp "sudo docker exec -i arcalb-v025-mysql mysql -uroot -proot arcalb" <"$WORK/backup-${backend}.sql"
      ;;
    postgres)
      ssh_cp "sudo docker run -d --name arcalb-v025-postgres --restart unless-stopped -p 15432:5432 -e POSTGRES_USER=arcalb -e POSTGRES_PASSWORD=arcalb -e POSTGRES_DB=arcalb postgres:16-alpine >/dev/null"
      wait_until "postgres restored container ready" 120 postgres_ready || fail "postgres restore container timeout"
      ssh_cp "sudo docker exec -i arcalb-v025-postgres psql -U arcalb -d arcalb -v ON_ERROR_STOP=1" <"$WORK/backup-${backend}.sql" >/dev/null
      ;;
  esac
  wait_storage_ready "$backend" || fail "${backend}: restored storage not ready"
}

run_backend() {
  local backend="$1"
  log "=== ${backend}: v0.25 recovery-under-load and restore tests ==="
  start_storage_fresh "$backend"
  write_controller_configs "$backend"
  start_controllers
  ctl "target upsert --name vm-site --type VM --region lab" >/dev/null
  ctl "cluster upsert --name vm-edge --target vm-site --nodes lb03,lb04 --allowed-namespaces default --vip-ranges 10.82.0.0/24,10.90.0.0/24" >/dev/null
  local setup_out
  setup_out=$(run_client "python3 /tmp/arcalb-v025/controller_regression_driver.py --mode setup --endpoint https://${PROXMOX_HOST}:9444 --ca /tmp/arcalb-v025/ca.crt --cert /tmp/arcalb-v025/rest-client.crt --key /tmp/arcalb-v025/rest-client.key --vip-count ${VIP_COUNT} --toggle-address 10.82.0.102 --events-csv /tmp/arcalb-v025/${backend}-events.csv --summary-json /tmp/arcalb-v025/${backend}-summary.json")
  local setup_revision
  setup_revision=$(printf '%s' "$setup_out" | parse_revision)
  start_agents
  wait_until "both Agents enrolled for ${backend}" 120 agents_enrolled || fail "${backend}: Agents did not enroll"
  run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
  wait_until "client traffic through toggle VIP" 60 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "${backend}: toggle VIP traffic failed"
  local initial_rev
  initial_rev=$(toggle_update 1 0 | parse_revision)
  wait_until "both Agents applied representative config revision ${initial_rev}" "$CONV_LIMIT" both_agents_ok_rev "$initial_rev" || fail "${backend}: initial convergence failed"
  log "    conditions: vips=${VIP_COUNT}+1 change_interval=scenario-driven convergence_limit=${CONV_LIMIT}s storage_recovery_limit=${STORAGE_CONV_LIMIT}s storage_hold=${STORAGE_HOLD}s stale_hold=${STALE_HOLD}s"

  # --- Single Controller A outage -----------------------------------------
  log "--- ${backend}: single Controller A outage ---"
  local t0; t0=$(date +%s)
  start_probe single-a 90
  stop_controller_a
  wait_until "lb03 disconnected from Controller A" "$CONV_LIMIT" agent_not_fresh "$LB3" || fail "${backend}: lb03 did not detect Controller A outage"
  local rev_a
  rev_a=$(toggle_update 0 1 | parse_revision)
  wait_until "lb04 applied revision ${rev_a} via Controller B" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev_a" || fail "${backend}: lb04 did not apply change during Controller A outage"
  wait_until "Agent alert identifies lb03 disconnected during Controller A outage" "$CONV_LIMIT" agent_disconnected_alert "$LB3" lb03 || fail "${backend}: disconnected alert did not identify lb03"
  if agent_ok_rev "$LB3" "$rev_a"; then fail "${backend}: lb03 unexpectedly applied revision while Controller A down"; fi
  local t_restart; t_restart=$(date +%s)
  start_controller_a
  wait_until "lb03 converged to revision ${rev_a} after Controller A restart" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev_a" || fail "${backend}: lb03 did not converge after Controller A restart"
  local t_converged; t_converged=$(date +%s)
  result "single_controller_a_outage backend=${backend} result=PASS detection_s=$((t_restart - t0)) recovery_s=$((t_converged - t_restart))"
  finish_probe single-a "${backend}-single-controller-a"

  # --- Single Controller B outage -----------------------------------------
  log "--- ${backend}: single Controller B outage ---"
  t0=$(date +%s)
  start_probe single-b 90
  stop_controller_b
  wait_until "lb04 disconnected from Controller B" "$CONV_LIMIT" agent_not_fresh "$LB4" || fail "${backend}: lb04 did not detect Controller B outage"
  local rev_b
  rev_b=$(toggle_update 1 0 | parse_revision)
  wait_until "lb03 applied revision ${rev_b} via Controller A" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev_b" || fail "${backend}: lb03 did not apply change during Controller B outage"
  wait_until "Agent alert identifies lb04 disconnected during Controller B outage" "$CONV_LIMIT" agent_disconnected_alert "$LB4" lb04 || fail "${backend}: disconnected alert did not identify lb04"
  if agent_ok_rev "$LB4" "$rev_b"; then fail "${backend}: lb04 unexpectedly applied revision while Controller B down"; fi
  t_restart=$(date +%s)
  start_controller_b
  wait_until "lb04 converged to revision ${rev_b} after Controller B restart" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev_b" || fail "${backend}: lb04 did not converge after Controller B restart"
  t_converged=$(date +%s)
  result "single_controller_b_outage backend=${backend} result=PASS detection_s=$((t_restart - t0)) recovery_s=$((t_converged - t_restart))"
  finish_probe single-b "${backend}-single-controller-b"

  # --- Total Controller outage --------------------------------------------
  log "--- ${backend}: total Controller outage ---"
  t0=$(date +%s)
  start_probe total 90
  stop_controllers
  wait_until "both Agents disconnected from Controllers" "$CONV_LIMIT" both_agents_not_fresh || fail "${backend}: Agents did not detect total Controller outage"
  if toggle_update 0 0 >"$WORK/${backend}-total-commit.out" 2>&1; then fail "${backend}: commit succeeded during total Controller outage"; fi
  wait_until_disconnected_both() {
    scrape_all "$WORK/alert-total"
    run_alert_eval "$WORK/alerts-total.json" "$WORK/alert-total-c1.metrics" "$WORK/alert-total-c2.metrics" "$WORK/alert-total-lb03.metrics" "$WORK/alert-total-lb04.metrics"
    has_alert "$WORK/alerts-total.json" ArcaLBAgentControllerDisconnected lb03 && has_alert "$WORK/alerts-total.json" ArcaLBAgentControllerDisconnected lb04
  }
  wait_until "Agent alerts identify both disconnected Agents" "$CONV_LIMIT" wait_until_disconnected_both || fail "${backend}: disconnected alerts did not identify both Agents"
  local rev_before_total; rev_before_total=$(agent_rev "$LB3")
  t_restart=$(date +%s)
  start_controllers
  wait_until "both Agents reconnected at revision ${rev_before_total}" "$CONV_LIMIT" both_agents_ok_rev "$rev_before_total" || fail "${backend}: Agents did not reconnect after total outage"
  local rev_total
  rev_total=$(toggle_update 1 0 | parse_revision)
  wait_until "both Agents applied revision ${rev_total} after total outage" "$CONV_LIMIT" both_agents_ok_rev "$rev_total" || fail "${backend}: convergence failed after total outage"
  t_converged=$(date +%s)
  result "total_controller_outage backend=${backend} result=PASS detection_s=$((t_restart - t0)) recovery_s=$((t_converged - t_restart))"
  finish_probe total "${backend}-total-controller"

  # --- Storage outage ------------------------------------------------------
  log "--- ${backend}: storage outage ---"
  scrape_all "$WORK/storage-before"
  t0=$(date +%s)
  start_probe storage 120
  stop_storage_runtime "$backend"
  wait_until "storage outage alert identifies both Controllers" "$CONV_LIMIT" storage_down_alerts || fail "${backend}: storage down alert did not identify Controllers"
  if toggle_update 0 0 >"$WORK/${backend}-storage-commit.out" 2>&1; then fail "${backend}: commit succeeded during storage outage"; fi
  sleep "$STORAGE_HOLD"
  scrape_all "$WORK/storage-down"
  run_alert_eval "$WORK/alerts-storage-down.json" "$WORK/storage-down-c1.metrics" "$WORK/storage-down-c2.metrics" "$WORK/storage-down-lb03.metrics" "$WORK/storage-down-lb04.metrics"
  has_alert "$WORK/alerts-storage-down.json" ArcaLBControllerStorageDown controller1 || fail "${backend}: storage down alert not held for controller1"
  has_alert "$WORK/alerts-storage-down.json" ArcaLBControllerStorageDown controller2 || fail "${backend}: storage down alert not held for controller2"
  t_restart=$(date +%s)
  start_storage_runtime "$backend"
  wait_until "storage outage alert clears on both Controllers" "$STORAGE_CONV_LIMIT" storage_up_clear || fail "${backend}: storage alert did not clear"
  local rev_storage
  rev_storage=$(toggle_update 1 0 | parse_revision)
  wait_until "both Agents applied revision ${rev_storage} after storage recovery" "$STORAGE_CONV_LIMIT" both_agents_ok_rev "$rev_storage" || fail "${backend}: convergence failed after storage recovery"
  t_converged=$(date +%s)
  scrape_all "$WORK/storage-after"
  run_alert_eval "$WORK/alerts-storage-after.json" "$WORK/storage-after-c1.metrics" "$WORK/storage-after-c2.metrics" "$WORK/storage-after-lb03.metrics" "$WORK/storage-after-lb04.metrics" "$WORK/storage-before-c1.metrics" "$WORK/storage-before-c2.metrics"
  has_alert "$WORK/alerts-storage-after.json" ArcaLBControllerStorageErrors controller1 || fail "${backend}: storage error alert did not fire for controller1"
  lacks_alert "$WORK/alerts-storage-after.json" ArcaLBControllerStorageDown controller1 || fail "${backend}: storage down alert did not clear for controller1"
  result "storage_outage backend=${backend} result=PASS hold_s=${STORAGE_HOLD} recovery_s=$((t_converged - t_restart))"
  finish_probe storage "${backend}-storage"

  # --- WAN partition -------------------------------------------------------
  log "--- ${backend}: WAN partition (lb04 -> Controllers) ---"
  t0=$(date +%s)
  start_probe partition 150
  ssh_vm_root "$LB4" <<'RULES'
set -e
iptables -I OUTPUT -d 192.168.1.11 -p tcp --dport 9543 -j REJECT --reject-with tcp-reset
iptables -I INPUT -s 192.168.1.11 -p tcp --sport 9543 -j REJECT --reject-with tcp-reset
RULES
  wait_until "lb04 disconnected by WAN partition" "$CONV_LIMIT" agent_not_fresh "$LB4" || fail "${backend}: lb04 did not detect WAN partition"
  local rev_partition
  rev_partition=$(toggle_update 0 0 | parse_revision)
  wait_until "lb03 applied revision ${rev_partition} during lb04 partition" "$CONV_LIMIT" agent_ok_rev "$LB3" "$rev_partition" || fail "${backend}: lb03 did not apply during partition"
  if agent_ok_rev "$LB4" "$rev_partition"; then fail "${backend}: lb04 applied revision during partition"; fi
  wait_until "stale sync alert identifies lb04 only" 20 stale_alert_lb04 || fail "${backend}: stale alert did not identify lb04"
  local remaining=$(( STALE_HOLD - ($(date +%s) - t0) ))
  if [ "$remaining" -gt 0 ]; then sleep "$remaining"; fi
  wait_until "stale sync alert still identifies lb04 after hold" 10 stale_alert_lb04 || fail "${backend}: stale alert did not persist"
  local t_recover; t_recover=$(date +%s)
  remove_partition_rules
  wait_until "lb04 converged to revision ${rev_partition} after WAN recovery" "$CONV_LIMIT" agent_ok_rev "$LB4" "$rev_partition" || fail "${backend}: lb04 did not converge after partition"
  local t_partition_done; t_partition_done=$(date +%s)
  wait_until "lb04 disconnected/stale alerts clear after recovery" "$CONV_LIMIT" partition_alert_clear || fail "${backend}: lb04 alerts did not clear"
  result "wan_partition backend=${backend} result=PASS hold_s=$((t_recover - t0)) recovery_s=$((t_partition_done - t_recover))"
  finish_probe partition "${backend}-wan-partition"

  # --- Backup restore + Agent restart -------------------------------------
  log "--- ${backend}: backup restore + Agent restart ---"
  local rev_del_create; rev_del_create=$(ctl "vip upsert --namespace default --name reg-deleted --cluster vm-edge --owner rest:rest-client --address 10.90.0.101 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1,10.80.0.12:1" | parse_revision)
  wait_until "both Agents applied reg-deleted creation" "$CONV_LIMIT" both_agents_ok_rev "$rev_del_create" || fail "${backend}: reg-deleted creation not applied"
  local rev_del_delete; rev_del_delete=$(ctl "vip delete --namespace default --name reg-deleted --owner rest:rest-client" | parse_revision)
  wait_until "both Agents applied reg-deleted deletion" "$CONV_LIMIT" both_agents_ok_rev "$rev_del_delete" || fail "${backend}: reg-deleted deletion not applied"
  wait_until "reg-deleted removed from VPP/FRR on both Agents" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.101 || fail "${backend}: reg-deleted not removed before backup"
  local backup_rev="$rev_del_delete"
  backup_storage "$backend"
  local post_rev; post_rev=$(ctl "vip upsert --namespace default --name reg-post --cluster vm-edge --owner rest:rest-client --address 10.90.0.102 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" | parse_revision)
  [ "$post_rev" -gt "$backup_rev" ] || fail "${backend}: post-backup revision did not advance"
  wait_until "both Agents applied post-backup VIP revision ${post_rev}" "$CONV_LIMIT" both_agents_ok_rev "$post_rev" || fail "${backend}: post-backup VIP not applied"
  local uuid_lb03 uuid_lb04; uuid_lb03=$(agent_uuid lb03); uuid_lb04=$(agent_uuid lb04)
  [ -n "$uuid_lb03" ] && [ -n "$uuid_lb04" ] || fail "${backend}: missing Agent UUIDs"

  stop_controllers
  local restore_start; restore_start=$(date +%s)
  restore_storage "$backend"
  start_controllers
  wait_until "lb03 restore-blocked report at revision ${post_rev}" "$CONV_LIMIT" agent_report_blocked "$uuid_lb03" "$post_rev" || fail "${backend}: lb03 restore block not reported"
  wait_until "lb04 restore-blocked report at revision ${post_rev}" "$CONV_LIMIT" agent_report_blocked "$uuid_lb04" "$post_rev" || fail "${backend}: lb04 restore block not reported"
  [ "$(agent_rev "$LB3")" = "$post_rev" ] || fail "${backend}: lb03 applied stale snapshot"
  [ "$(agent_rev "$LB4")" = "$post_rev" ] || fail "${backend}: lb04 applied stale snapshot"
  scrape_all "$WORK/restore-blocked"
  run_alert_eval "$WORK/alerts-restore-blocked.json" "$WORK/restore-blocked-c1.metrics" "$WORK/restore-blocked-c2.metrics" "$WORK/restore-blocked-lb03.metrics" "$WORK/restore-blocked-lb04.metrics"
  has_alert "$WORK/alerts-restore-blocked.json" ArcaLBAgentNACK lb03 || fail "${backend}: NACK alert did not identify lb03"
  has_alert "$WORK/alerts-restore-blocked.json" ArcaLBAgentNACK lb04 || fail "${backend}: NACK alert did not identify lb04"
  local reconcile; reconcile=$(ctl "restore reconcile")
  local new_rev; new_rev=$(printf '%s' "$reconcile" | parse_new_revision)
  printf '%s' "$reconcile" | jq -e --argjson old "$post_rev" '.forceSnapshot == true and ((.newRevision | tonumber) > $old)' >/dev/null || fail "${backend}: reconcile response unexpected: ${reconcile}"
  wait_until "both Agents applied reconciled revision ${new_rev}" "$CONV_LIMIT" both_agents_ok_rev "$new_rev" || fail "${backend}: reconcile convergence failed"
  local restore_recovery=$(( $(date +%s) - restore_start ))
  ctl "vip list" | jq -e --argjson n "$VIP_COUNT" '([.vips[].name] | index("reg-deleted")) == null and ([.vips[].name] | index("reg-post")) == null and ([.vips[].name] | map(select(startswith("reg-steady-"))) | length) == $n and ([.vips[].name] | index("reg-toggle")) != null' >/dev/null || fail "${backend}: restored VIP set unexpected"
  wait_until "restored config removed post-backup VIP from VPP/FRR" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.102 || fail "${backend}: stale post-backup VIP remained"
  result "restore_reconcile backend=${backend} result=PASS backup_rev=${backup_rev} max_observed_rev=${post_rev} new_rev=${new_rev} recovery_s=${restore_recovery}"

  local rev_after; rev_after=$(ctl "vip upsert --namespace default --name reg-after --cluster vm-edge --owner rest:rest-client --address 10.90.0.103 --port 80 --protocol TCP --encap GRE4 --backends 10.80.0.11:1" | parse_revision)
  wait_until "both Agents applied reg-after revision ${rev_after}" "$CONV_LIMIT" both_agents_ok_rev "$rev_after" || fail "${backend}: reg-after creation not applied"
  local final_rev; final_rev=$(ctl "vip delete --namespace default --name reg-after --owner rest:rest-client" | parse_revision)
  wait_until "both Agents applied reg-after deletion revision ${final_rev}" "$CONV_LIMIT" both_agents_ok_rev "$final_rev" || fail "${backend}: reg-after deletion not applied"
  wait_until "reg-after stays deleted from VPP/FRR" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.103 || fail "${backend}: reg-after not removed"

  # Restart lb04 with no retained VPP/FRR state while Controllers are down,
  # with traffic pinned to lb03 so existing/new connections stay observable.
  run_client "sudo ip route replace 10.82.0.102/32 via 10.80.0.23 dev ens19" >/dev/null
  wait_until "traffic pinned to lb03" 30 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "${backend}: lb03 pinned traffic failed"
  start_probe restart 120
  stop_controllers
  wait_until "lb03 not fresh while Controllers down" "$CONV_LIMIT" agent_not_fresh "$LB3" || fail "${backend}: lb03 did not observe Controller outage"
  ssh_vm_root "$LB4" <<'CLEAR'
set -e
systemctl stop arcalb-agent
systemctl restart vpp frr
for _ in $(seq 1 30); do vppctl show version >/dev/null 2>&1 && break; sleep 1; done
systemctl start arcalb-agent
CLEAR
  sleep 3
  local vpp_empty frr_empty
  vpp_empty=$(vpp_vip_count "$LB4")
  frr_empty=$(frr_steady_count "$LB4")
  [ "$vpp_empty" = "0" ] || fail "${backend}: restarted lb04 advertised ${vpp_empty} VIPs before synchronization"
  [ "$frr_empty" = "0" ] || fail "${backend}: restarted lb04 advertised ${frr_empty} routes before synchronization"
  log "    PASS: restarted lb04 advertised no VIPs/routes before synchronization"
  local t_restart_agents; t_restart_agents=$(date +%s)
  start_controllers
  wait_until "restarted lb04 synchronized to revision ${final_rev}" "$CONV_LIMIT" agent_ok_rev "$LB4" "$final_rev" || fail "${backend}: restarted lb04 did not synchronize"
  wait_until "lb03 reconnected at revision ${final_rev}" "$CONV_LIMIT" agent_ok_rev "$LB3" "$final_rev" || fail "${backend}: lb03 did not reconnect"
  lb04_state_ready() {
    [ "$(vpp_vip_count "$LB4")" = "$((VIP_COUNT + 1))" ] && [ "$(frr_steady_count "$LB4")" = "$VIP_COUNT" ]
  }
  wait_until "restarted lb04 has ${VIP_COUNT} steady routes and $((VIP_COUNT + 1)) VIPs" "$CONV_LIMIT" lb04_state_ready || fail "${backend}: restarted lb04 VPP/FRR state incomplete"
  local t_restart_done; t_restart_done=$(date +%s)
  local vpp_lb04 frr_lb04
  vpp_lb04=$(vpp_vip_count "$LB4")
  frr_lb04=$(frr_steady_count "$LB4")
  wait_until "deleted VIP 10.90.0.101 absent on both Agents after restart" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.101 || fail "${backend}: deleted VIP 10.90.0.101 reappeared after restart"
  wait_until "deleted VIP 10.90.0.102 absent on both Agents after restart" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.102 || fail "${backend}: deleted VIP 10.90.0.102 reappeared after restart"
  wait_until "deleted VIP 10.90.0.103 absent on both Agents after restart" "$CONV_LIMIT" both_agents_lack_ip 10.90.0.103 || fail "${backend}: deleted VIP 10.90.0.103 reappeared after restart"
  run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19" >/dev/null
  wait_until "traffic through both Agents after restart" 30 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null" || fail "${backend}: traffic after restart failed"
  result "restore_agent_restart backend=${backend} result=PASS pre_sync_vips=${vpp_empty} pre_sync_routes=${frr_empty} sync_s=$((t_restart_done - t_restart_agents)) vips=${vpp_lb04} routes=${frr_lb04}"
  finish_probe restart "${backend}-restore-restart"

  stop_agents
  stop_controllers
  ssh_cp "for c in $(storage_container "$backend"); do sudo docker rm -v -f \"\$c\" >/dev/null 2>&1 || true; done" >/dev/null 2>&1 || true
}

log "v0.25 recovery-under-load test: version=${VERSION} backends=${BACKENDS[*]} vips=${VIP_COUNT} conv_limit=${CONV_LIMIT}s storage_recovery_limit=${STORAGE_CONV_LIMIT}s storage_hold=${STORAGE_HOLD}s stale_hold=${STALE_HOLD}s"
log "results dir: ${RESULTS_DIR}"
gen_certs
ssh_pve "rm -rf /tmp/arcalb-v025 && mkdir -p /tmp/arcalb-v025"
ssh_cp "rm -rf /tmp/arcalb-v025 && mkdir -p /tmp/arcalb-v025"
scp_to_pve "$CONTROLLER_ARCHIVE" /tmp/arcalb-v025/
scp_to_pve "$AGENT_ARCHIVE" /tmp/arcalb-v025/
ssh_pve "rm -rf /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; mkdir -p /tmp/arcalb-controller-${VERSION} /tmp/arcalb-agent-${VERSION}; tar -xzf /tmp/arcalb-v025/$(basename "$CONTROLLER_ARCHIVE") -C /tmp/arcalb-controller-${VERSION}; /tmp/arcalb-controller-${VERSION}/install.sh --no-start; tar -xzf /tmp/arcalb-v025/$(basename "$AGENT_ARCHIVE") -C /tmp/arcalb-agent-${VERSION}; /tmp/arcalb-agent-${VERSION}/install.sh --no-start"
for name in ca server; do scp_to_pve "$WORK/certs/${name}.crt" "/tmp/arcalb-v025/${name}.crt"; done
scp_to_pve "$WORK/certs/server.key" /tmp/arcalb-v025/server.key
scp_to_pve "$WORK/certs/operator.crt" /tmp/arcalb-v025/operator.crt
scp_to_pve "$WORK/certs/operator.key" /tmp/arcalb-v025/operator.key
ssh_pve "install -d -m 0750 -o root -g arcalb /etc/arca-lb/controller /etc/arca-lb/operator; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/ca.crt /etc/arca-lb/controller/ca.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/server.crt /etc/arca-lb/controller/server.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/server.key /etc/arca-lb/controller/server.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/operator.crt /etc/arca-lb/operator/client.crt; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/operator.key /etc/arca-lb/operator/client.key; install -m 0640 -o root -g arcalb /tmp/arcalb-v025/ca.crt /etc/arca-lb/operator/ca.crt; systemctl enable arcalb-controller >/dev/null"

run_client 'rm -rf /tmp/arcalb-v025 && mkdir -p /tmp/arcalb-v025'
scp "${SSH_OPTS[@]}" "$WORK/certs/ca.crt" "$WORK/certs/rest-client.crt" "$WORK/certs/rest-client.key" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v025/"
scp "${SSH_OPTS[@]}" "$ROOT/test/e2e/proxmox/controller_regression_driver.py" "$ROOT/test/e2e/proxmox/recovery_traffic_probe.py" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v025/"

for spec in "${LB3}:lb03:9443" "${LB4}:lb04:9543"; do
  host="${spec%%:*}"; rest="${spec#*:}"; node="${rest%%:*}"; port="${rest##*:}"
  ssh_vm "$host" "mkdir -p /tmp/arcalb-v025"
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
  scp "${SSH_OPTS[@]}" "$AGENT_ARCHIVE" "$WORK/agent-${node}.yaml" "$WORK/certs/${node}.crt" "$WORK/certs/${node}.key" "$WORK/certs/ca.crt" "${SSH_USER}@${host}:/tmp/arcalb-v025/"
  ssh_vm_root "$host" "$node" "$(basename "$AGENT_ARCHIVE")" "$VERSION" <<'INSTALL'
set -e
node=$1; archive=$2; version=$3
rm -rf "/tmp/arcalb-agent-${version}"; mkdir -p "/tmp/arcalb-agent-${version}"
tar -xzf "/tmp/arcalb-v025/${archive}" -C "/tmp/arcalb-agent-${version}"
"/tmp/arcalb-agent-${version}/install.sh" --no-start
systemctl disable --now k3s-agent >/dev/null 2>&1 || systemctl disable --now k3s-agent
pkill -f '^/app/arcalb-agent' >/dev/null 2>&1 || true
for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ':9090 ' || break; sleep 1; done
install -m 0640 -o root -g arcalb /tmp/arcalb-v025/agent-${node}.yaml /etc/arca-lb/agent.yaml
install -m 0640 -o root -g arcalb /tmp/arcalb-v025/ca.crt /etc/arca-lb/agent/ca.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v025/${node}.crt /etc/arca-lb/agent/${node}.crt
install -m 0640 -o root -g arcalb /tmp/arcalb-v025/${node}.key /etc/arca-lb/agent/${node}.key
systemctl enable arcalb-agent >/dev/null
INSTALL
done

for backend in "${BACKENDS[@]}"; do
  run_backend "$backend"
done
log "v0.25 recovery-under-load complete for ${BACKENDS[*]}"
