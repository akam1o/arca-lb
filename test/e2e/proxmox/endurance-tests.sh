#!/usr/bin/env bash
# v0.11.0 endurance/soak test for the Proxmox lab.
# Runs continuous HTTP traffic through the GRE4 VIP while sampling Agent
# CPU, RSS, goroutine count, open FDs, failures, VIP state, and pod restarts.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
VIP_PORT="${VIP_PORT:-80}"
DURATION_SECONDS="${DURATION_SECONDS:-600}"
SAMPLE_INTERVAL="${SAMPLE_INTERVAL:-30}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-endurance-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
MAX_RSS_GROWTH_MB="${MAX_RSS_GROWTH_MB:-32}"
MAX_GOROUTINE_GROWTH="${MAX_GOROUTINE_GROWTH:-50}"
MAX_FD_GROWTH="${MAX_FD_GROWTH:-20}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
SSH_OPTS=("${SSH_OPTS[@]}")
mkdir -p "$RESULTS_DIR"
CSV="$RESULTS_DIR/endurance-${RESULT_LABEL}.csv"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
echo "timestamp,elapsed_s,cpu_seconds,rss_mb,goroutines,open_fds,failures,mismatch_sum,serving_sum,route_sum,reconnects,health_probes,vip_healthy" >"$CSV"

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
run_client() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"; }

agent_sample() {
  run_lb "$LB1" "curl -sf http://127.0.0.1:9090/metrics" | python3 -c '
import sys
vals = {
  "process_cpu_seconds_total": 0.0,
  "process_resident_memory_bytes": 0.0,
  "go_goroutines": 0.0,
  "process_open_fds": 0.0,
  "arca_lb_failures_total": 0.0,
  "arca_lb_vip_config_mismatch": 0.0,
  "arca_lb_vip_serving": 0.0,
  "arca_lb_vip_route_advertised": 0.0,
  "arca_lb_vpp_reconnects_total": 0.0,
  "arca_healthcheck_probes_total": 0.0,
}
for line in sys.stdin:
  if not line or line.startswith("#"):
    continue
  parts = line.rsplit(" ", 1)
  if len(parts) != 2:
    continue
  name = parts[0].split("{", 1)[0]
  if name in vals:
    try:
      vals[name] += float(parts[1])
    except ValueError:
      pass
print(" ".join(str(vals[k]) for k in [
  "process_cpu_seconds_total", "process_resident_memory_bytes", "go_goroutines",
  "process_open_fds", "arca_lb_failures_total", "arca_lb_vip_config_mismatch",
  "arca_lb_vip_serving", "arca_lb_vip_route_advertised", "arca_lb_vpp_reconnects_total",
  "arca_healthcheck_probes_total",
]))
'
}

vip_healthy_count() {
  kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.healthyBackends}' 2>/dev/null || echo 0
}

pod_restarts() {
  local total=0 count
  count=$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent -o json 2>/dev/null | python3 -c 'import json,sys; print(sum(c.get("restartCount",0) for p in json.load(sys.stdin)["items"] for c in p.get("status",{}).get("containerStatuses",[])))' 2>/dev/null || echo 0)
  total=$((total + count))
  count=$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator -o json 2>/dev/null | python3 -c 'import json,sys; print(sum(c.get("restartCount",0) for p in json.load(sys.stdin)["items"] for c in p.get("status",{}).get("containerStatuses",[])))' 2>/dev/null || echo 0)
  total=$((total + count))
  printf '%s\n' "$total"
}

if ! run_client "command -v wrk >/dev/null 2>&1"; then
  run_client "sudo DEBIAN_FRONTEND=noninteractive apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq wrk >/dev/null 2>&1" >/dev/null
fi

restarts_before="$(pod_restarts)"
start_epoch=$(date +%s)
run_client "wrk -t2 -c20 -d${DURATION_SECONDS}s --latency http://${VIP_ADDRESS}:${VIP_PORT}/ > /tmp/arcalb-endurance-wrk.log 2>&1" >/dev/null 2>&1 &
wrk_pid=$!

echo "==> endurance run started (${DURATION_SECONDS}s, sample every ${SAMPLE_INTERVAL}s)" | tee "$SUMMARY"
while true; do
  now=$(date +%s)
  elapsed=$(( now - start_epoch ))
  read -r cpu rss goroutines fds failures mismatch serving route reconnects probes <<<"$(agent_sample)"
  healthy="$(vip_healthy_count)"
  rss_mb=$(python3 -c "print(f'{float(\"$rss\")/(1024*1024):.3f}')")
  printf '%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s,%s\n' \
    "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$elapsed" "$cpu" "$rss_mb" "$goroutines" "$fds" \
    "$failures" "$mismatch" "$serving" "$route" "$reconnects" "$probes" "$healthy" >>"$CSV"
  if [ "$elapsed" -ge "$DURATION_SECONDS" ]; then
    break
  fi
  sleep "$SAMPLE_INTERVAL"
done
wait "$wrk_pid" || true
restarts_after="$(pod_restarts)"

wrk_out="$(run_client "cat /tmp/arcalb-endurance-wrk.log" 2>/dev/null || true)"
printf '%s\n' "$wrk_out" >"$RESULTS_DIR/wrk-${RESULT_LABEL}.txt"
wrk_failures=$(printf '%s\n' "$wrk_out" | awk '/Non-2xx or 3xx responses:/{print $5}' | tail -1)
wrk_failures=${wrk_failures:-0}
wrk_rps=$(printf '%s\n' "$wrk_out" | awk '/Requests\/sec:/{print $2}' | tail -1)
wrk_rps=${wrk_rps:-0}

python3 - "$CSV" "$SUMMARY" "$RESULT_LABEL" "$restarts_before" "$restarts_after" "$wrk_failures" "$wrk_rps" "$MAX_RSS_GROWTH_MB" "$MAX_GOROUTINE_GROWTH" "$MAX_FD_GROWTH" <<'PY'
import csv, sys
csv_path, summary_path, label = sys.argv[1], sys.argv[2], sys.argv[3]
restarts_before, restarts_after = int(sys.argv[4]), int(sys.argv[5])
wrk_failures = int(float(sys.argv[6]))
wrk_rps = sys.argv[7]
max_rss_growth = float(sys.argv[8])
max_goroutine_growth = float(sys.argv[9])
max_fd_growth = float(sys.argv[10])
rows = list(csv.DictReader(open(csv_path)))
if len(rows) < 2:
    raise SystemExit("not enough samples")
def col(name):
    return [float(r[name]) for r in rows]
rss = col("rss_mb")
goroutines = col("goroutines")
fds = col("open_fds")
failures = col("failures")
mismatch = col("mismatch_sum")
serving = col("serving_sum")
route = col("route_sum")
healthy = col("vip_healthy")
rss_growth = rss[-1] - rss[0]
goroutine_growth = goroutines[-1] - goroutines[0]
fd_growth = fds[-1] - fds[0]
failures_delta = failures[-1] - failures[0]
ok = (
    restarts_after == restarts_before
    and failures_delta == 0
    and max(mismatch) == 0
    and min(serving) >= 1
    and min(route) >= 1
    and min(healthy) >= 2
    and wrk_failures == 0
    and rss_growth <= max_rss_growth
    and goroutine_growth <= max_goroutine_growth
    and fd_growth <= max_fd_growth
)
lines = [
    f"RESULT phase=endurance label={label} duration_s={rows[-1]['elapsed_s']} samples={len(rows)} wrk_requests_per_s={wrk_rps} wrk_failures={wrk_failures}",
    f"RESULT endurance_resources label={label} rss_start_mb={rss[0]:.1f} rss_end_mb={rss[-1]:.1f} rss_max_mb={max(rss):.1f} rss_growth_mb={rss_growth:.1f} goroutines_start={goroutines[0]:.0f} goroutines_end={goroutines[-1]:.0f} goroutines_max={max(goroutines):.0f} goroutine_growth={goroutine_growth:.0f} open_fds_start={fds[0]:.0f} open_fds_end={fds[-1]:.0f} fd_growth={fd_growth:.0f} failures_delta={failures_delta:.0f} mismatch_max={max(mismatch):.0f} min_serving={min(serving):.0f} min_route={min(route):.0f} min_vip_healthy={min(healthy):.0f} restarts_before={restarts_before} restarts_after={restarts_after}",
    f"RESULT endurance_status label={label} result={'PASS' if ok else 'FAIL'} thresholds_rss_growth_mb={max_rss_growth:.0f} thresholds_goroutine_growth={max_goroutine_growth:.0f} thresholds_fd_growth={max_fd_growth:.0f}",
]
with open(summary_path, "a") as f:
    for line in lines:
        print(line)
        f.write(line + "\n")
sys.exit(0 if ok else 1)
PY
