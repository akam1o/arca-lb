#!/usr/bin/env bash
# v0.26.0 Kubernetes node drain, graceful Agent pod restart and diagnostics test.
#
# Uses the existing cluster A (CRD source Operator + DaemonSet Agent) and the
# original web-vip-gre4 VIP. It drains lb01, verifies DaemonSet Agent keeps
# serving and VPP/FRR state is retained, then performs a graceful Agent pod
# restart with existing/new connection probes and verifies the Kubernetes
# diagnostic bundle.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
RESULTS_DIR="${RESULTS_DIR:-/tmp/arcalb-v026-k8s-$(date -u +%Y%m%dT%H%M%SZ)}"
RESULT_LABEL="${RESULT_LABEL:-current}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
NODE="${NODE:-arcalb-lb01}"
CONV_LIMIT="${CONV_LIMIT:-20}"
mkdir -p "$RESULTS_DIR"
SUMMARY="$RESULTS_DIR/summary-${RESULT_LABEL}.txt"
: >"$SUMMARY"
WORK="$(mktemp -d)"
PROBE_PID=""

log() { echo "==> $*" | tee -a "$SUMMARY"; }
result() { echo "RESULT $*" | tee -a "$SUMMARY"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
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
    run_client "kill -TERM \$(cat /tmp/arcalb-v026-k8s/probe.pid 2>/dev/null) >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
    kill "$PROBE_PID" >/dev/null 2>&1 || true
  fi
  if [ -n "${KUBECONFIG:-}" ] && [ -f "${KUBECONFIG:-}" ]; then
    kubectl uncordon "$NODE" >/dev/null 2>&1 || true
  fi
  run_client 'rm -rf /tmp/arcalb-v026-k8s' >/dev/null 2>&1 || true
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

ssh_cp "sudo cat /etc/rancher/k3s/k3s.yaml" | sed "s|https://127.0.0.1:6443|https://${CP}:6443|" >"$WORK/kubeconfig"
export KUBECONFIG="$WORK/kubeconfig"
command -v kubectl >/dev/null 2>&1 || fail "kubectl is required"
kubectl get nodes >/dev/null || fail "cluster A unreachable"

agent_pod() {
  kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent \
    --field-selector "spec.nodeName=$NODE" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}
vpp_has_vip() {
  ssh_vm "$LB1" "sudo vppctl show lb vips verbose 2>/dev/null" | awk -v ip="$VIP_ADDRESS/32" '$0 ~ ip && $0 !~ /removed/ { found=1 } END { exit !found }'
}
route_has_vip() {
  ssh_vm "$LB1" "sudo vtysh -c 'show ip route' 2>/dev/null" | grep -q "${VIP_ADDRESS}/32"
}
traffic_ok() { run_client "curl -sf --max-time 3 http://${VIP_ADDRESS}/ >/dev/null"; }

start_probe() {
  local name="$1"
  local ready="/tmp/arcalb-v026-k8s/${name}.ready"
  local out="/tmp/arcalb-v026-k8s/${name}.json"
  run_client "rm -f '${ready}' '${out}'; python3 /tmp/arcalb-v026-k8s/recovery_traffic_probe.py --host ${VIP_ADDRESS} --duration 180 --ready-file '${ready}' --output '${out}' >/tmp/arcalb-v026-k8s/${name}.log 2>&1 & echo \$! > /tmp/arcalb-v026-k8s/probe.pid; wait \$!" &
  PROBE_PID=$!
  wait_until "${name} traffic probe ready" 20 run_client "test -f '${ready}'" || fail "${name}: probe did not start"
}

finish_probe() {
  local name="$1" label="$2"
  run_client "kill -TERM \$(cat /tmp/arcalb-v026-k8s/probe.pid) >/dev/null 2>&1 || true" >/dev/null 2>&1 || true
  wait "$PROBE_PID" 2>/dev/null || true
  PROBE_PID=""
  local file="$RESULTS_DIR/probe-${RESULT_LABEL}-${label}.json"
  run_client "cat /tmp/arcalb-v026-k8s/${name}.json" >"$file"
  python3 - "$file" "$label" <<'PY' | tee -a "$SUMMARY"
import json, sys
d = json.load(open(sys.argv[1]))
ok = d.get("new_requests", 0) > 0 and d.get("existing_requests", 0) > 0 and d.get("new_failures", 1) == 0 and d.get("existing_failures", 1) == 0
print(f"RESULT traffic scenario={sys.argv[2]} result={'PASS' if ok else 'FAIL'} new_requests={d.get('new_requests')} new_failures={d.get('new_failures')} existing_requests={d.get('existing_requests')} existing_failures={d.get('existing_failures')}")
if not ok:
    print("failure samples:", json.dumps(d.get("failure_samples", [])))
    sys.exit(1)
PY
}

log "v0.26 Kubernetes drain test: node=${NODE} vip=${VIP_ADDRESS}"
run_client 'rm -rf /tmp/arcalb-v026-k8s && mkdir -p /tmp/arcalb-v026-k8s'
scp "${SSH_OPTS[@]}" "$ROOT/test/e2e/proxmox/recovery_traffic_probe.py" "${SSH_USER}@${CLIENT}:/tmp/arcalb-v026-k8s/"
run_client "sudo ip route replace ${VIP_ADDRESS}/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19" >/dev/null
wait_until "baseline traffic through web-vip-gre4" 30 traffic_ok || fail "baseline traffic failed"
pod_before="$(agent_pod)"
[ -n "$pod_before" ] || fail "no Agent pod found on ${NODE}"
wait_until "${NODE} VPP/FRR has web-vip-gre4" 30 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vppctl show lb vips verbose 2>/dev/null' | grep -q '${VIP_ADDRESS}/32' && ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vtysh -c \"show ip route\" 2>/dev/null' | grep -q '${VIP_ADDRESS}/32'" || fail "baseline VPP/FRR state missing"

log "--- Kubernetes node drain ${NODE} ---"
start_probe drain
drain_start=$(date +%s)
kubectl drain "$NODE" --ignore-daemonsets --delete-emptydir-data --force --timeout=120s >/dev/null
wait_until "Operator ready after node drain" 120 kubectl wait --for=condition=Available deployment/arca-lb-operator -n arca-lb-system --timeout=1s >/dev/null 2>&1 || true
[ "$(agent_pod)" = "$pod_before" ] || fail "DaemonSet Agent pod changed during drain"
vpp_has_vip || fail "VPP VIP withdrawn during drain"
route_has_vip || fail "FRR route withdrawn during drain"
kubectl get node "$NODE" -o jsonpath='{.spec.unschedulable}' | grep -q true || fail "node not marked unschedulable"
drain_end=$(date +%s)
result "kubernetes_node_drain node=${NODE} result=PASS drain_s=$((drain_end - drain_start)) agent_pod_preserved=true"
kubectl uncordon "$NODE" >/dev/null
wait_until "node uncordoned" 30 bash -c "! kubectl get node ${NODE} -o jsonpath='{.spec.unschedulable}' | grep -q true"
finish_probe drain "${RESULT_LABEL}-k8s-drain"

log "--- graceful Agent pod restart on ${NODE} ---"
start_probe restart
restart_start=$(date +%s)
kubectl delete pod "$pod_before" -n arca-lb-system --grace-period=30 --wait=false >/dev/null
wait_until "new Agent pod ready on ${NODE}" 120 bash -c "
  pod=\$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector spec.nodeName=${NODE} -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)
  [ -n \"\$pod\" ] && [ \"\$pod\" != \"${pod_before}\" ] && kubectl wait --for=condition=Ready \"pod/\$pod\" -n arca-lb-system --timeout=1s >/dev/null 2>&1
" || fail "new Agent pod did not become ready"
wait_until "VPP/FRR state retained through Agent pod restart" 30 bash -c "ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vppctl show lb vips verbose 2>/dev/null' | grep -q '${VIP_ADDRESS}/32' && ssh ${SSH_OPTS[*]} ${SSH_USER}@${LB1} 'sudo vtysh -c \"show ip route\" 2>/dev/null' | grep -q '${VIP_ADDRESS}/32'" || fail "VPP/FRR state missing after Agent restart"
wait_until "traffic after Agent pod restart" 30 traffic_ok || fail "traffic failed after Agent pod restart"
restart_end=$(date +%s)
result "kubernetes_agent_pod_restart node=${NODE} result=PASS recovery_s=$((restart_end - restart_start))"
finish_probe restart "${RESULT_LABEL}-k8s-agent-restart"

log "--- Kubernetes diagnostic bundle ---"
bundle="$RESULTS_DIR/diagnostics-${RESULT_LABEL}-kubernetes.tar.gz"
"$ROOT/scripts/collect-diagnostics.sh" --mode kubernetes "$bundle" >/dev/null
listing=$(tar -tzf "$bundle")
grep -q './vips/virtualips.yaml' <<<"$listing" || fail "kubernetes bundle missing VirtualIPs"
grep -q './events/events.txt' <<<"$listing" || fail "kubernetes bundle missing events"
grep -q './agents/' <<<"$listing" || fail "kubernetes bundle missing Agent logs"
grep -q './metrics/' <<<"$listing" || fail "kubernetes bundle missing metrics"
result "diagnostic_bundle_kubernetes result=PASS"
log "v0.26 Kubernetes drain test complete"
