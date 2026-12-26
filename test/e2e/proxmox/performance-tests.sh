#!/usr/bin/env bash
# v0.11.0-v0.14.0 performance and scalability tests for the Proxmox lab.
#
# Modes:
#   RUN_BULK=1 (default): create/update/delete VIP_COUNT VirtualIPs and measure
#     convergence, Agent CPU/RSS/goroutines, and Kubernetes API request load.
#   RUN_TRAFFIC=1 (default): start a lightweight Go HTTP server on the backends,
#     create a temporary GRE4 VIP, and measure throughput, packet sizes,
#     connection rate, and latency percentiles with wrk/ab.
#
# Results are written to RESULTS_DIR (default /tmp/arcalb-perf-<timestamp>).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SSH_USER="${SSH_USER:-ubuntu}"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
BE1="${BE1:-192.168.1.44}"
BE2="${BE2:-192.168.1.45}"
CLIENT="${CLIENT:-192.168.1.46}"
LB1_DATA_IP="${LB1_DATA_IP:-10.80.0.21}"
LB2_DATA_IP="${LB2_DATA_IP:-10.80.0.22}"
BACKEND1="${BACKEND1:-10.80.0.11}"
BACKEND2="${BACKEND2:-10.80.0.12}"

VIP_COUNT="${VIP_COUNT:-100}"
BACKENDS_PER_VIP="${BACKENDS_PER_VIP:-2}"
BULK_TIMEOUT="${BULK_TIMEOUT:-600}"
BULK_CYCLES="${BULK_CYCLES:-1}"
BULK_MAX_CONVERGENCE="${BULK_MAX_CONVERGENCE:-120}"
BULK_ENFORCE="${BULK_ENFORCE:-1}"
BULK_PHASES="${BULK_PHASES:-create update delete}"
BULK_TTL_HOLD_SECONDS="${BULK_TTL_HOLD_SECONDS:-0}"
RUN_BULK="${RUN_BULK:-1}"
RUN_TRAFFIC="${RUN_TRAFFIC:-1}"
LOAD_DURATION="${LOAD_DURATION:-5}"
TRAFFIC_PAYLOAD_SIZES="${TRAFFIC_PAYLOAD_SIZES:-64 1024 65536}"
TRAFFIC_CONCURRENCY="${TRAFFIC_CONCURRENCY:-50}"

PERF_VIP_NAME="${PERF_VIP_NAME:-perf-vip-http}"
PERF_VIP_ADDRESS="${PERF_VIP_ADDRESS:-10.80.0.104}"
PERF_VIP_PORT="${PERF_VIP_PORT:-8081}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-perf-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
SSH_OPTS=("${SSH_OPTS[@]}")
mkdir -p "$RESULTS_DIR"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
: >"$SUMMARY"

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
run_backend() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
run_client() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"; }

log() {
  printf '%s\n' "$*" | tee -a "$SUMMARY"
}
log_section() {
  printf '\n==> %s\n' "$*" | tee -a "$SUMMARY"
}

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start
  start=$(date +%s)
  while true; do
    if "$@"; then
      log "    PASS: $description ($(( $(date +%s) - start ))s)"
      return 0
    fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then
      echo "error: timeout waiting for $description (${timeout}s)" >&2
      return 1
    fi
    sleep 1
  done
}

cleanup() {
  set +e
  kubectl delete virtualip "$PERF_VIP_NAME" --ignore-not-found >/dev/null 2>&1
  kubectl delete virtualips -l arcalb-perf=bulk --ignore-not-found --wait=false >/dev/null 2>&1
  run_client "sudo ip route del ${PERF_VIP_ADDRESS}/32 >/dev/null 2>&1 || true" >/dev/null 2>&1
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo systemctl stop arcalb-perf-server.service >/dev/null 2>&1 || true; sudo ip addr del ${PERF_VIP_ADDRESS}/32 dev lo >/dev/null 2>&1 || true" >/dev/null 2>&1
  done
}
trap cleanup EXIT

agent_metrics_line() {
  run_lb "$LB1" "curl -sf http://127.0.0.1:9090/metrics" | python3 -c '
import sys
want = {
  "process_cpu_seconds_total": 0.0,
  "process_resident_memory_bytes": 0.0,
  "go_goroutines": 0.0,
  "process_open_fds": 0.0,
  "arca_lb_failures_total": 0.0,
  "arca_lb_vip_config_mismatch": 0.0,
  "arca_lb_vip_serving": 0.0,
  "arca_lb_vip_route_advertised": 0.0,
}
for line in sys.stdin:
  if not line or line.startswith("#"):
    continue
  parts = line.rsplit(" ", 1)
  if len(parts) != 2:
    continue
  name = parts[0].split("{", 1)[0]
  if name in want:
    try:
      value = float(parts[1])
    except ValueError:
      continue
    if name in ("arca_lb_vip_serving", "arca_lb_vip_route_advertised"):
      want[name] += value
    else:
      want[name] += value
print(" ".join(f"{want[k]:.6f}" for k in [
  "process_cpu_seconds_total", "process_resident_memory_bytes", "go_goroutines",
  "process_open_fds", "arca_lb_failures_total", "arca_lb_vip_config_mismatch",
]))
'
}

api_metrics_line() {
  kubectl get --raw /metrics 2>/dev/null | python3 -c '
import sys
total = 0.0
vips = 0.0
status_writes = 0.0
for line in sys.stdin:
  if not line.startswith("apiserver_request_total{"):
    continue
  parts = line.rsplit(" ", 1)
  if len(parts) != 2:
    continue
  try:
    value = float(parts[1])
  except ValueError:
    continue
  total += value
  if "resource=\"virtualips\"" in parts[0]:
    vips += value
    if "subresource=\"status\"" in parts[0] and ("verb=\"PUT\"" in parts[0] or "verb=\"PATCH\"" in parts[0]):
      status_writes += value
print(f"{total:.6f} {vips:.6f} {status_writes:.6f}")
'
}

agent_restart_info() {
  kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent -o json 2>/dev/null | python3 -c '
import json, sys
try:
    items = json.load(sys.stdin).get("items", [])
except Exception:
    print("0 unknown")
    sys.exit(0)
restarts = 0
reasons = []
for pod in items:
    for cs in pod.get("status", {}).get("containerStatuses", []):
        restarts += int(cs.get("restartCount", 0))
        last = (cs.get("lastState") or {}).get("terminated") or {}
        if last.get("reason"):
            reasons.append(last.get("reason"))
print(restarts, ",".join(reasons) if reasons else "none")
'
}

start_agent_sampler() {
  local phase="$1"
  SAMPLER_FILE="$RESULTS_DIR/sampler-${RESULT_LABEL}-${phase}.txt"
  : >"$SAMPLER_FILE"
  (
    while true; do
      value=$(run_lb "$LB1" "curl -sf http://127.0.0.1:9090/metrics | awk '/^process_resident_memory_bytes /{printf \"%.0f\", \$2}'" 2>/dev/null || true)
      [ -n "$value" ] && echo "$value" >>"$SAMPLER_FILE"
      sleep 5
    done
  ) &
  SAMPLER_PID=$!
}

stop_agent_sampler() {
  kill "$SAMPLER_PID" >/dev/null 2>&1 || true
  wait "$SAMPLER_PID" 2>/dev/null || true
  PEAK_RSS_MB=$(python3 - "$SAMPLER_FILE" <<'PY'
import sys
try:
    vals = [float(x.strip()) for x in open(sys.argv[1]) if x.strip()]
except Exception:
    vals = []
print(f"{max(vals)/(1024*1024):.1f}" if vals else "0.0")
PY
)
}

collect_environment() {
  local envfile="$RESULTS_DIR/environment-${RESULT_LABEL}.txt"
  {
    echo "timestamp=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "label=${RESULT_LABEL}"
    echo "vip_count=${VIP_COUNT} backends_per_vip=${BACKENDS_PER_VIP} traffic_concurrency=${TRAFFIC_CONCURRENCY} load_duration=${LOAD_DURATION}"
    echo "--- LB1 cpu/memory ---"
    run_lb "$LB1" "nproc; lscpu | grep -E 'Model name|CPU\(s\)|Thread|Core|Socket|NUMA'; free -h; grep -i huge /proc/meminfo"
    echo "--- LB1 numa ---"
    run_lb "$LB1" "numactl --hardware 2>/dev/null || true"
    echo "--- LB1 VPP ---"
    run_lb "$LB1" "vppctl show version 2>/dev/null | head -3; vppctl show threads 2>/dev/null | head -12; vppctl show plugins 2>/dev/null | grep -i dpdk || echo 'dpdk plugin: not loaded'"
    echo "--- cluster ---"
    kubectl version 2>/dev/null | head -4 || true
    kubectl get nodes -o wide
  } >"$envfile" 2>&1
  log "Environment saved to $envfile"
  log "  LB cores: $(run_lb "$LB1" 'nproc' 2>/dev/null || echo unknown)"
  log "  NUMA nodes: $(run_lb "$LB1" "numactl --hardware 2>/dev/null | sed -n 's/^available: \\([0-9]*\\) nodes.*/\\1/p'" 2>/dev/null || echo unknown)"
  log "  HugePages_Total: $(run_lb "$LB1" "awk '/HugePages_Total/{print \$2}' /proc/meminfo" 2>/dev/null || echo unknown)"
  log "  DPDK plugin: $(run_lb "$LB1" "vppctl show plugins 2>/dev/null | grep -ci dpdk || true" 2>/dev/null || echo unknown)"
}

generate_bulk_manifests() {
  local weight="$1" out="$2"
  python3 - "$VIP_COUNT" "$BACKENDS_PER_VIP" "$weight" "$BACKEND1" "$BACKEND2" >"$out" <<'PY'
import sys
count = int(sys.argv[1])
backends_per_vip = int(sys.argv[2])
weight = int(sys.argv[3])
backend_addrs = [sys.argv[4], sys.argv[5]][:backends_per_vip]
if not backend_addrs:
    raise SystemExit("at least one backend required")
for i in range(count):
    addr = f"10.90.{(i // 250) % 250}.{(i % 250) + 1}"
    print("---")
    print("apiVersion: arca.io/v1alpha1")
    print("kind: VirtualIP")
    print("metadata:")
    print(f"  name: perf-bulk-{i:04d}")
    print("  namespace: default")
    print("  labels:")
    print("    arcalb-perf: bulk")
    print("spec:")
    print(f"  address: {addr}")
    print("  port: 80")
    print("  protocol: TCP")
    print("  encapType: GRE4")
    print("  backends:")
    for be in backend_addrs:
        print(f"    - address: {be}")
        print(f"      weight: {weight}")
    print("  healthCheck:")
    print("    type: tcp")
    print("    intervalSeconds: 5")
    print("    timeoutSeconds: 1")
    print("    riseCount: 1")
    print("    fallCount: 2")
    print("    tcp:")
    print("      port: 80")
PY
}

bulk_converged() {
  local want="$1"
  kubectl get virtualips -l arcalb-perf=bulk -o json 2>/dev/null | python3 -c '
import json, sys
want = int(sys.argv[1])
try:
    data = json.load(sys.stdin)
except Exception:
    sys.exit(1)
items = data.get("items", [])
if len(items) != want:
    sys.exit(1)
for vip in items:
    gen = vip["metadata"].get("generation", 0)
    st = vip.get("status", {})
    if st.get("observedGeneration") != gen:
        sys.exit(1)
    conds = {c.get("type"): c.get("status") for c in st.get("conditions", [])}
    for t in ("Ready", "DataPlaneReady", "Serving", "RouteAdvertised", "ConfigInSync"):
        if conds.get(t) != "True":
            sys.exit(1)
' "$want"
}

observations_fresh() {
  kubectl get virtualips -l arcalb-perf=bulk -o json 2>/dev/null | python3 -c '
import datetime, json, sys
items = json.load(sys.stdin).get("items", [])
if not items:
    sys.exit(1)
now = datetime.datetime.now(datetime.timezone.utc)
for vip in items:
    gen = vip["metadata"].get("generation", 0)
    st = vip.get("status", {})
    if st.get("observedGeneration") != gen:
        sys.exit(1)
    conds = {c.get("type"): c.get("status") for c in st.get("conditions", [])}
    if conds.get("ConfigInSync") != "True":
        sys.exit(1)
    agents = st.get("agentStatuses", [])
    if not agents:
        sys.exit(1)
    for agent in agents:
        if agent.get("observedGeneration") != gen:
            sys.exit(1)
        raw = agent.get("lastUpdateTime")
        ttl = int(agent.get("ttlSeconds") or 120)
        if not raw:
            sys.exit(1)
        ts = datetime.datetime.fromisoformat(raw.replace("Z", "+00:00"))
        if (now - ts).total_seconds() > ttl:
            sys.exit(1)
'
}

bulk_empty() {
  local count
  count=$(kubectl get virtualips -l arcalb-perf=bulk -o json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items",[])))' 2>/dev/null || echo 1)
  [ "$count" = "0" ]
}

emit_delta() {
  local phase="$1" elapsed="$2" before_agent="$3" after_agent="$4" before_api="$5" after_api="$6" peak_rss="$7" restarts_before="$8" restarts_after="$9" restart_reasons="${10}"
  python3 - "$phase" "$elapsed" "$before_agent" "$after_agent" "$before_api" "$after_api" "$VIP_COUNT" "$BACKENDS_PER_VIP" "$RESULT_LABEL" "$peak_rss" "$restarts_before" "$restarts_after" "$restart_reasons" <<'PY' | tee -a "$SUMMARY"
import sys
phase, elapsed = sys.argv[1], float(sys.argv[2])
b = list(map(float, sys.argv[3].split()))
a = list(map(float, sys.argv[4].split()))
api_b = list(map(float, sys.argv[5].split()))
api_a = list(map(float, sys.argv[6].split()))
vips, be = int(sys.argv[7]), int(sys.argv[8])
label = sys.argv[9]
peak_rss = float(sys.argv[10])
restarts_before, restarts_after = int(sys.argv[11]), int(sys.argv[12])
restart_reasons = sys.argv[13]
elapsed = max(elapsed, 0.001)
cpu_cores = (a[0] - b[0]) / elapsed
rss_mb = a[1] / (1024 * 1024)
rss_delta_mb = (a[1] - b[1]) / (1024 * 1024)
goroutines = a[2]
goroutines_delta = a[2] - b[2]
fds = a[3]
failures_delta = a[4] - b[4]
mismatch = a[5]
api_total_rate = (api_a[0] - api_b[0]) / elapsed
api_vip_rate = (api_a[1] - api_b[1]) / elapsed
api_status_writes = api_a[2] - api_b[2]
api_status_write_rate = api_status_writes / elapsed
print(f"RESULT phase={phase} label={label} vips={vips} backends={vips*be} elapsed_s={elapsed:.2f} agent_cpu_cores={cpu_cores:.3f} agent_rss_mb={rss_mb:.1f} agent_peak_rss_mb={peak_rss:.1f} agent_rss_delta_mb={rss_delta_mb:.1f} goroutines={goroutines:.0f} goroutines_delta={goroutines_delta:.0f} open_fds={fds:.0f} failures_delta={failures_delta:.0f} mismatch_series_sum={mismatch:.0f} api_requests_per_s={api_total_rate:.1f} api_virtualip_requests_per_s={api_vip_rate:.1f} api_status_writes={api_status_writes:.0f} api_status_writes_per_s={api_status_write_rate:.2f} restarts_before={restarts_before} restarts_after={restarts_after} restart_reasons={restart_reasons}")
PY
}

run_bulk_phase() {
  local phase="$1" cycle="$2" manifest="$3" timeout="$4"
  local before_agent after_agent before_api after_api start elapsed peak_rss="0.0"
  local restarts_before restarts_after restart_reasons_before restart_reasons_after
  read -r restarts_before restart_reasons_before <<<"$(agent_restart_info)"
  before_agent="$(agent_metrics_line)"
  before_api="$(api_metrics_line)"
  start_agent_sampler "${phase}-c${cycle}"
  start=$(date +%s)
  if [ "$phase" = "delete" ]; then
    kubectl delete -f "$manifest" >/dev/null
    wait_until "bulk VIP delete convergence (cycle ${cycle}, ${VIP_COUNT} VIPs)" "$timeout" bulk_empty
  else
    kubectl apply -f "$manifest" >/dev/null
    wait_until "bulk VIP ${phase} convergence (cycle ${cycle}, ${VIP_COUNT} VIPs)" "$timeout" bulk_converged "$VIP_COUNT"
  fi
  elapsed=$(( $(date +%s) - start ))
  stop_agent_sampler
  peak_rss="$PEAK_RSS_MB"
  after_agent="$(agent_metrics_line)"
  after_api="$(api_metrics_line)"
  read -r restarts_after restart_reasons_after <<<"$(agent_restart_info)"
  if [ "$BULK_ENFORCE" = "1" ] && [ "$elapsed" -gt "$BULK_MAX_CONVERGENCE" ]; then
    echo "error: ${phase} convergence ${elapsed}s exceeded ${BULK_MAX_CONVERGENCE}s" >&2
    exit 1
  fi
  if [ "$BULK_ENFORCE" = "1" ] && [ "$restarts_after" != "$restarts_before" ]; then
    echo "error: Agent restarted during ${phase} (${restarts_before} -> ${restarts_after}, reasons=${restart_reasons_after})" >&2
    exit 1
  fi
  emit_delta "${phase}-cycle${cycle}" "$elapsed" "$before_agent" "$after_agent" "$before_api" "$after_api" "$peak_rss" "$restarts_before" "$restarts_after" "$restart_reasons_after"
}

run_bulk_tests() {
  log_section "control-plane bulk test (VIP_COUNT=${VIP_COUNT}, BACKENDS_PER_VIP=${BACKENDS_PER_VIP}, CYCLES=${BULK_CYCLES})"
  local manifest1="$RESULTS_DIR/bulk-create.yaml"
  local manifest2="$RESULTS_DIR/bulk-update.yaml"
  generate_bulk_manifests 1 "$manifest1"
  generate_bulk_manifests 2 "$manifest2"

  local cycle
  for cycle in $(seq 1 "$BULK_CYCLES"); do
    log "--- cycle ${cycle}/${BULK_CYCLES} ---"
    if [[ " $BULK_PHASES " == *" create "* ]]; then
      run_bulk_phase create "$cycle" "$manifest1" "$BULK_TIMEOUT"
      if [ "$cycle" = "1" ] && [ "$BULK_TTL_HOLD_SECONDS" -gt 0 ]; then
        log "--- holding ${BULK_TTL_HOLD_SECONDS}s to verify observations stay within TTL ---"
        sleep "$BULK_TTL_HOLD_SECONDS"
        wait_until "all agent observations remain fresh within TTL after ${BULK_TTL_HOLD_SECONDS}s" 30 observations_fresh
      fi
    fi
    if [[ " $BULK_PHASES " == *" update "* ]]; then
      run_bulk_phase update "$cycle" "$manifest2" "$BULK_TIMEOUT"
    fi
    if [[ " $BULK_PHASES " == *" delete "* ]]; then
      run_bulk_phase delete "$cycle" "$manifest2" "$BULK_TIMEOUT"
    fi
  done
}

find_go() {
  if command -v go >/dev/null 2>&1; then command -v go; return; fi
  local candidate
  candidate=$(ls -d "$HOME"/.local/share/mise/installs/go/*/bin/go 2>/dev/null | sort -V | tail -1 || true)
  if [ -n "$candidate" ]; then printf '%s\n' "$candidate"; return; fi
  return 1
}

perf_vip_healthy() {
  [ "$(kubectl get virtualip "$PERF_VIP_NAME" -o jsonpath='{.status.healthyBackends}' 2>/dev/null)" = "2" ]
}

perf_vip_works() {
  run_client "curl -sf --max-time 2 http://${PERF_VIP_ADDRESS}:${PERF_VIP_PORT}/bytes/16 >/dev/null"
}

setup_perf_traffic() {
  local go_bin perf_bin
  go_bin="$(find_go)" || { echo "error: go is required to build perf-server" >&2; exit 1; }
  perf_bin="$RESULTS_DIR/arcalb-perf-server"
  (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$go_bin" build -o "$perf_bin" ./test/e2e/proxmox/perf-server)

  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo ip addr add ${PERF_VIP_ADDRESS}/32 dev lo 2>/dev/null || true" >/dev/null
    scp -q "${SSH_OPTS[@]}" "$perf_bin" "${SSH_USER}@${host}:/tmp/arcalb-perf-server"
    run_backend "$host" "sudo chmod +x /tmp/arcalb-perf-server; sudo systemctl stop arcalb-perf-server.service >/dev/null 2>&1 || true; sudo systemctl reset-failed arcalb-perf-server.service >/dev/null 2>&1 || true; sudo systemd-run --unit=arcalb-perf-server --collect /tmp/arcalb-perf-server -addr :${PERF_VIP_PORT} >/dev/null 2>&1" >/dev/null
  done
  for tool in wrk ab; do
    if ! run_client "command -v $tool >/dev/null 2>&1"; then
      run_client "sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq $([ "$tool" = "ab" ] && echo apache2-utils || echo "$tool") >/dev/null 2>&1" >/dev/null
    fi
  done
  local create_start
  create_start=$(date +%s)
  cat <<YAML | kubectl apply -f - >/dev/null
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: ${PERF_VIP_NAME}
  namespace: default
spec:
  address: ${PERF_VIP_ADDRESS}
  port: ${PERF_VIP_PORT}
  protocol: TCP
  encapType: GRE4
  backends:
    - address: ${BACKEND1}
      weight: 1
    - address: ${BACKEND2}
      weight: 1
  healthCheck:
    type: http
    intervalSeconds: 2
    timeoutSeconds: 1
    riseCount: 1
    fallCount: 2
    http:
      port: ${PERF_VIP_PORT}
      path: /healthz
      method: GET
      expectedCodes: [200]
YAML
  run_client "sudo ip route replace ${PERF_VIP_ADDRESS}/32 nexthop via ${LB1_DATA_IP} dev ens19 nexthop via ${LB2_DATA_IP} dev ens19" >/dev/null
  wait_until "perf VIP healthy in Kubernetes" 30 perf_vip_healthy
  wait_until "perf VIP traffic works" 15 perf_vip_works
  local create_elapsed
  create_elapsed=$(( $(date +%s) - create_start ))
  log "RESULT phase=vip_create_to_traffic label=${RESULT_LABEL} vip=${PERF_VIP_NAME} backends=2 elapsed_s=${create_elapsed}"
}

run_traffic_tests() {
  log_section "data-plane traffic test (wrk/ab via ${PERF_VIP_ADDRESS}:${PERF_VIP_PORT}, concurrency=${TRAFFIC_CONCURRENCY})"
  setup_perf_traffic
  local p wrk_out ab_out rps transfer p50 p95 p99 cps
  for p in $TRAFFIC_PAYLOAD_SIZES; do
    wrk_out="$RESULTS_DIR/wrk-bytes-${p}.txt"
    run_client "wrk -t2 -c${TRAFFIC_CONCURRENCY} -d${LOAD_DURATION}s --latency http://${PERF_VIP_ADDRESS}:${PERF_VIP_PORT}/bytes/${p}" >"$wrk_out" 2>&1
    rps=$(awk '/Requests\/sec:/{print $2}' "$wrk_out" | tail -1)
    transfer=$(awk '/Transfer\/sec:/{print $2}' "$wrk_out" | tail -1)
    log "RESULT phase=traffic_wrk label=${RESULT_LABEL} payload_bytes=${p} concurrency=${TRAFFIC_CONCURRENCY} duration_s=${LOAD_DURATION} requests_per_s=${rps:-0} transfer_per_s=${transfer:-unknown}"
    if [ "$p" = "64" ]; then
      ab_out="$RESULTS_DIR/ab-bytes-64.txt"
      run_client "ab -k -n 20000 -c ${TRAFFIC_CONCURRENCY} http://${PERF_VIP_ADDRESS}:${PERF_VIP_PORT}/bytes/64" >"$ab_out" 2>&1
      p50=$(awk '$1=="50%" {print $2}' "$ab_out" | tail -1)
      p95=$(awk '$1=="95%" {print $2}' "$ab_out" | tail -1)
      p99=$(awk '$1=="99%" {print $2}' "$ab_out" | tail -1)
      log "RESULT phase=traffic_latency label=${RESULT_LABEL} payload_bytes=64 concurrency=${TRAFFIC_CONCURRENCY} p50_ms=${p50:-0} p95_ms=${p95:-0} p99_ms=${p99:-0}"
      local cps_out="$RESULTS_DIR/wrk-connection-close.txt"
      run_client "wrk -t2 -c${TRAFFIC_CONCURRENCY} -d${LOAD_DURATION}s --latency -H 'Connection: close' http://${PERF_VIP_ADDRESS}:${PERF_VIP_PORT}/bytes/64" >"$cps_out" 2>&1
      cps=$(awk '/Requests\/sec:/{print $2}' "$cps_out" | tail -1)
      log "RESULT phase=connections label=${RESULT_LABEL} concurrency=${TRAFFIC_CONCURRENCY} duration_s=${LOAD_DURATION} new_connections_per_s=${cps:-0}"
    fi
  done
}

collect_environment
if [ "$RUN_TRAFFIC" = "1" ]; then
  run_traffic_tests
fi
if [ "$RUN_BULK" = "1" ]; then
  run_bulk_tests
fi
log "performance tests complete; results in ${RESULTS_DIR}"
