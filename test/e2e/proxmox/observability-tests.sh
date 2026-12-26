#!/usr/bin/env bash
# Verify v0.10.0 observability on the Proxmox lab: Agent metrics,
# per-VIP traffic/backend flows, VPP interface drops, ConfigInSync condition,
# and Kubernetes Events on condition changes.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
BE1="${BE1:-192.168.1.44}"
BE2="${BE2:-192.168.1.45}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
LB1_DATA_IP="${LB1_DATA_IP:-10.80.0.21}"
LB2_DATA_IP="${LB2_DATA_IP:-10.80.0.22}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_backend() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_client() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"
}

lb1_metrics() {
  run_lb "$LB1" "curl -sf http://127.0.0.1:9090/metrics"
}
vip_healthy_2() {
  [ "$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.healthyBackends}' 2>/dev/null)" = "2" ]
}
vip_serving_false() {
  [ "$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.conditions[?(@.type=="Serving")].status}' 2>/dev/null)" = "False" ]
}
vip_serving_and_route_true() {
  local s r
  s="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.conditions[?(@.type=="Serving")].status}' 2>/dev/null)"
  r="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.conditions[?(@.type=="RouteAdvertised")].status}' 2>/dev/null)"
  [ "$s" = "True" ] && [ "$r" = "True" ]
}
lb1_serving_zero() {
  local m
  m="$(lb1_metrics)"
  grep -q '^arca_lb_vip_serving{vip="default/web-vip-gre4"} 0$' <<<"$m"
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

restore_all() {
  set +e
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy" >/dev/null 2>&1
  done
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 nexthop via ${LB1_DATA_IP} dev ens19 nexthop via ${LB2_DATA_IP} dev ens19" >/dev/null 2>&1
}
trap restore_all EXIT

echo "==> preparing lab state"
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy"
done
run_client "sudo ip route replace ${VIP_ADDRESS}/32 nexthop via ${LB1_DATA_IP} dev ens19 nexthop via ${LB2_DATA_IP} dev ens19"
wait_until "VIP healthy in Kubernetes" 30 vip_healthy_2

echo "==> 1. Agent metrics expose VIP/backend/reconcile/VPP observability"
for _ in $(seq 1 5); do
  run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
done
metrics_check() {
  local m
  m="$(lb1_metrics)"
  grep -q '^arca_lb_vip_serving{vip="default/web-vip-gre4"} 1$' <<<"$m" &&
    grep -q '^arca_lb_vip_route_advertised{vip="default/web-vip-gre4"} 1$' <<<"$m" &&
    grep -q '^arca_lb_vip_config_mismatch{vip="default/web-vip-gre4"} 0$' <<<"$m" &&
    grep -q '^arca_lb_backend_up{backend="10.80.0.11",vip="default/web-vip-gre4"} 1$' <<<"$m" &&
    grep -q '^arca_lb_backend_up{backend="10.80.0.12",vip="default/web-vip-gre4"} 1$' <<<"$m" &&
    grep -q '^arca_lb_vip_packets_total{.*kind="existing_session".*vip="default/web-vip-gre4"} ' <<<"$m" &&
    grep -q '^arca_lb_vip_backend_flows{backend="10.80.0.11",vip="default/web-vip-gre4"} ' <<<"$m" &&
    grep -q '^arca_lb_vip_backend_flows{backend="10.80.0.12",vip="default/web-vip-gre4"} ' <<<"$m" &&
    grep -q '^arca_lb_vpp_interface_drops_total{interface="host-ens19"} ' <<<"$m" &&
    grep -q '^arca_lb_config_propagation_seconds_count{vip="default/web-vip-gre4"} ' <<<"$m" &&
    grep -q '^arca_healthcheck_probe_duration_seconds_count{backend="10.80.0.11".*vip="default/web-vip-gre4"} ' <<<"$m"
}
wait_until "Agent metrics contain VIP, backend, traffic, flow, VPP drop, and propagation series" 40 metrics_check
echo "    PASS: metrics endpoint exposes all v0.10.0 observability signals"

echo "==> 2. ConfigInSync condition is reported"
config_in_sync_true() {
  [ "$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.conditions[?(@.type=="ConfigInSync")].status}')" = "True" ]
}
wait_until "VirtualIP ConfigInSync=True" 30 config_in_sync_true

echo "==> 3. Condition changes emit Kubernetes Events and update metrics"
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo touch /tmp/arcalb-unhealthy"
done
wait_until "VIP reports Serving=False" 30 vip_serving_false
wait_until "Agent metric arca_lb_vip_serving=0" 40 lb1_serving_zero
event_check() {
  local events
  events="$(kubectl get events -A --field-selector involvedObject.kind=VirtualIP --sort-by=.lastTimestamp 2>/dev/null)"
  grep -q 'ServingChanged' <<<"$events"
}
wait_until "ServingChanged Kubernetes Event emitted" 30 event_check
echo "    PASS: Serving=False condition, metric transition, and ServingChanged event observed"

for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy"
done
wait_until "VIP recovers to Serving=True and route advertised" 45 vip_serving_and_route_true
wait_until "Agent metrics recover serving=1 route=1" 40 metrics_check

echo "==> 4. Diagnostic bundle script collects expected files"
bundle="/tmp/arcalb-diagnostics-test.tar.gz"
rm -f "$bundle"
./scripts/collect-diagnostics.sh "$bundle" >/dev/null
listing="$(tar -tzf "$bundle")"
grep -q './vips/virtualips.yaml' <<<"$listing"
grep -q './events/events.txt' <<<"$listing"
grep -q './agents/' <<<"$listing"
grep -q './metrics/' <<<"$listing"
rm -f "$bundle"
echo "    PASS: diagnostic bundle contains VirtualIP status, events, agent logs, and metrics"

echo "all Proxmox observability tests passed"
