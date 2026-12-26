#!/usr/bin/env bash
# v0.14.0 stale route withdrawal test on Agent restart.
# Creates temporary VIPs, stops LB1 Agent runtime, deletes the VIPs from
# Kubernetes while LB1 is down, then restarts LB1 and measures how long the
# Agent takes to clean stale retained VPP VIPs and FRR routes from its local
# store before becoming Ready.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB1_NODE="${LB1_NODE:-arcalb-lb01}"
VIP_COUNT="${VIP_COUNT:-50}"
STALE_TIMEOUT="${STALE_TIMEOUT:-180}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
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
      echo "error: timeout waiting for $description (${timeout}s)" >&2
      return 1
    fi
    sleep 1
  done
}

lb1_agent_pod() {
  kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent \
    --field-selector "spec.nodeName=${LB1_NODE}" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null
}

lb1_agent_ready() {
  local pod
  pod="$(lb1_agent_pod)"
  [ -n "$pod" ] && [ "$(kubectl get pod -n arca-lb-system "$pod" -o jsonpath='{.status.containerStatuses[0].ready}' 2>/dev/null)" = "true" ]
}

stop_lb1_agent_runtime() {
  run_lb "$LB1" "sudo systemctl stop k3s-agent" >/dev/null
  local pod
  pod="$(lb1_agent_pod || true)"
  if [ -n "$pod" ]; then
    kubectl delete pod -n arca-lb-system "$pod" --grace-period=0 --force >/dev/null 2>&1 || true
  fi
  run_lb "$LB1" "for c in \$(sudo crictl ps --name agent -q 2>/dev/null); do sudo crictl stop \$c >/dev/null 2>&1 || true; done" >/dev/null
  sleep 1
}

restore_all() {
  set +e
  kubectl delete virtualips -l arcalb-perf=stale-restart --ignore-not-found --wait=false >/dev/null 2>&1
  run_lb "$LB1" "systemctl is-active --quiet k3s-agent || sudo systemctl start k3s-agent" >/dev/null 2>&1
  for _ in $(seq 1 60); do
    if lb1_agent_ready; then break; fi
    sleep 2
  done
}
trap restore_all EXIT

generate_stale_manifests() {
  local out="$1"
  python3 - "$VIP_COUNT" >"$out" <<'PY'
import sys
count = int(sys.argv[1])
for i in range(count):
    addr = f"10.91.{(i // 250) % 250}.{(i % 250) + 1}"
    print("---")
    print("apiVersion: arca.io/v1alpha1")
    print("kind: VirtualIP")
    print("metadata:")
    print(f"  name: stale-restart-{i:04d}")
    print("  namespace: default")
    print("  labels:")
    print("    arcalb-perf: stale-restart")
    print("spec:")
    print(f"  address: {addr}")
    print("  port: 80")
    print("  protocol: TCP")
    print("  encapType: GRE4")
    print("  backends:")
    print("    - address: 10.80.0.11")
    print("      weight: 1")
    print("    - address: 10.80.0.12")
    print("      weight: 1")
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

stale_vips_converged() {
  kubectl get virtualips -l arcalb-perf=stale-restart -o json 2>/dev/null | python3 -c '
import json, sys
want = int(sys.argv[1])
try:
    items = json.load(sys.stdin).get("items", [])
except Exception:
    sys.exit(1)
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
' "$VIP_COUNT"
}

stale_routes_ready_lb1() {
  local count
  count=$(run_lb "$LB1" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -c '10\.91\.' || true)
  [ "$count" -ge "$VIP_COUNT" ]
}

stale_cleanup_done() {
  local routes vpp
  routes=$(run_lb "$LB1" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -c '10\.91\.' || true)
  vpp=$(run_lb "$LB1" "sudo vppctl show lb vips verbose" 2>/dev/null | grep '10\.91\.' | grep -vc 'removed' || true)
  [ "$routes" = "0" ] && [ "$vpp" = "0" ]
}

stale_empty() {
  local count
  count=$(kubectl get virtualips -l arcalb-perf=stale-restart -o json 2>/dev/null | python3 -c 'import json,sys; print(len(json.load(sys.stdin).get("items",[])))' 2>/dev/null || echo 1)
  [ "$count" = "0" ]
}

echo "==> creating ${VIP_COUNT} temporary VIPs and waiting for LB1 routes"
manifest="$(mktemp)"
trap 'rm -f "$manifest"; restore_all' EXIT
generate_stale_manifests "$manifest"
kubectl apply -f "$manifest" >/dev/null
wait_until "temporary VIPs converge (${VIP_COUNT})" "$STALE_TIMEOUT" stale_vips_converged
wait_until "LB1 has ${VIP_COUNT} temporary FRR routes" "$STALE_TIMEOUT" stale_routes_ready_lb1
wait_until "LB1 Agent ready before stop" 60 lb1_agent_ready

echo "==> stopping LB1 Agent runtime and deleting VIPs from Kubernetes"
stop_lb1_agent_runtime
kubectl delete -f "$manifest" >/dev/null
wait_until "temporary VIPs deleted from Kubernetes while LB1 is down" "$STALE_TIMEOUT" stale_empty

echo "==> restarting LB1 Agent and measuring stale route withdrawal time"
start=$(date +%s)
run_lb "$LB1" "sudo systemctl start k3s-agent" >/dev/null
wait_until "LB1 Agent ready and stale routes/VPP VIPs cleaned" "$STALE_TIMEOUT" stale_cleanup_done
wait_until "LB1 Agent pod ready" 60 lb1_agent_ready
elapsed=$(( $(date +%s) - start ))
routes_remaining=$(run_lb "$LB1" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -c '10\.91\.' || true)
vpp_remaining=$(run_lb "$LB1" "sudo vppctl show lb vips verbose" 2>/dev/null | grep '10\.91\.' | grep -vc 'removed' || true)
echo "RESULT phase=stale_restart count=${VIP_COUNT} elapsed_s=${elapsed} routes_remaining=${routes_remaining} vpp_remaining=${vpp_remaining}"
if [ "$routes_remaining" != "0" ] || [ "$vpp_remaining" != "0" ]; then
  echo "error: stale routes or VPP VIPs remain after cleanup" >&2
  exit 1
fi
echo "all Proxmox stale route restart tests passed"
