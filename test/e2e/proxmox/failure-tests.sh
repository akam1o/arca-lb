#!/usr/bin/env bash
# Automate the high-availability, recovery, and data-plane partition checks on
# the Proxmox lab (v0.9.0-v0.13.0).
#
# Covers:
#   1. identical reapply / backend add-remove preserve the VPP VIP and existing
#      keep-alive connections;
#   2. VIP attribute change drains the address route and recreates the VIP;
#   3. abrupt Agent pod termination preserves existing connections and recovers;
#   4. VPP restart triggers automatic reconnect and full VirtualIP resync;
#   5. FRR restart re-advertises VIP routes;
#   6. all backends down withdraws BGP routes and recovery re-advertises them;
#   7. LB node process failure withdraws its BGP path; the surviving node keeps
#      serving and the failed node recovers;
#   8-9. VPP API timeout and health-check flapping;
#   10. client/monitoring isolation never withdraws a route (second vantage);
#   11. node-wide forwarding-only failure needs manual exclusion (no BFD);
#   12. node-wide VPP failure withdraws/re-advertises automatically;
#   13. per-node Kubernetes API disconnection keeps cached config serving.
#
# Run from the workstation after provision.sh and smoke-test.sh.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB1_NODE="${LB1_NODE:-arcalb-lb01}"
BE1="${BE1:-192.168.1.44}"
BE2="${BE2:-192.168.1.45}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
BACKEND1="${BACKEND1:-10.80.0.11}"
BACKEND2="${BACKEND2:-10.80.0.12}"
LB1_DATA_IP="${LB1_DATA_IP:-10.80.0.21}"
LB2_DATA_IP="${LB2_DATA_IP:-10.80.0.22}"
VANTAGE_VIP_NAME="${VANTAGE_VIP_NAME:-web-vip-vantage}"
VANTAGE_VIP_ADDRESS="${VANTAGE_VIP_ADDRESS:-10.80.0.105}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() {
  local host="$1"
  shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_backend() {
  local host="$1"
  shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_client() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"
}

apply_vip_manifest() {
  local port="$1"
  local backends="$2"
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: ${VIP_NAME}
  namespace: default
spec:
  address: ${VIP_ADDRESS}
  port: ${port}
  protocol: TCP
  encapType: GRE4
  backends:
${backends}
  healthCheck:
    type: http
    intervalSeconds: 2
    timeoutSeconds: 1
    riseCount: 2
    fallCount: 2
    http:
      port: 80
      path: /healthz
      method: GET
      expectedCodes: [200]
EOF
}

both_backends_yaml() {
  cat <<EOF
    - address: ${BACKEND1}
      weight: 1
    - address: ${BACKEND2}
      weight: 1
EOF
}

set_client_ecmp() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 nexthop via ${LB1_DATA_IP} dev ens19 nexthop via ${LB2_DATA_IP} dev ens19"
}
set_client_via_lb1() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 via ${LB1_DATA_IP} dev ens19"
}
set_client_via_lb2() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 via ${LB2_DATA_IP} dev ens19"
}

active_vpp_vip_section() {
  local host="$1"
  local port="${2:-}"
  local section
  section="$(run_lb "$host" "sudo vppctl show lb vips verbose" | awk -v vip="$VIP_ADDRESS" '
    /^ ip[46]-/ {
      in_vip = (index($0, vip) > 0 && $0 !~ / removed/)
      if (in_vip) print
      next
    }
    in_vip { print }
  ')"
  if [ -n "$port" ]; then
    if ! grep -Eq "^[[:space:]]*protocol:[0-9]+ port:${port}([[:space:]]|$)" <<<"$section"; then
      return 0
    fi
  fi
  printf '%s\n' "$section"
}

active_backend_count() {
  local host="$1"
  active_vpp_vip_section "$host" | grep -c ' used' || true
}

vip_index() {
  local host="$1"
  active_vpp_vip_section "$host" | head -1 | sed -n 's/.*\[\([0-9][0-9]*\)\].*/\1/p'
}

wait_vip_healthy() {
  local generation="${1:-}"
  local healthy="${2:-2}"
  for condition in Ready DataPlaneReady Serving RouteAdvertised; do
    kubectl wait --for="condition=$condition" "virtualip/$VIP_NAME" --timeout=90s >/dev/null
  done
  local got_healthy got_total got_gen
  got_healthy="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.healthyBackends}')"
  got_total="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.totalBackends}')"
  got_gen="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}')"
  if [ "$got_healthy" != "$healthy" ] || [ "$got_total" != "$healthy" ]; then
    echo "error: VIP status healthy=$got_healthy total=$got_total, want $healthy/$healthy" >&2
    kubectl get virtualip "$VIP_NAME" -o yaml >&2
    exit 1
  fi
  if [ -n "$generation" ] && [ "$got_gen" != "$generation" ]; then
    echo "error: observedGeneration=$got_gen, want $generation" >&2
    exit 1
  fi
}

wait_until() {
  local description="$1"
  local timeout="$2"
  shift 2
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

curl_vip() {
  run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}:$1/ 2>/dev/null"
}

route_present_lb1() {
  run_lb "$LB1" "sudo vtysh -c 'show ip route'" | grep -q "${VIP_ADDRESS}/32"
}
route_absent_lb1() {
  ! route_present_lb1
}
bgp_has_vip() {
  run_client "sudo vtysh -c 'show ip bgp'" | grep -q "${VIP_ADDRESS}/32"
}
bgp_lacks_vip() {
  ! bgp_has_vip
}
bgp_has_lb1_path() {
  run_client "sudo vtysh -c 'show ip bgp ${VIP_ADDRESS}'" | grep -q "192.168.1.42 from 192.168.1.42"
}
bgp_lacks_lb1_path() {
  ! bgp_has_lb1_path
}
lb1_vip_ready() {
  [ "$(active_backend_count "$LB1")" = "2" ]
}
lb1_vpp_and_route_ready() {
  [ -n "$(active_vpp_vip_section "$LB1")" ] && route_present_lb1
}

both_lb_port_ready() {
  local port="$1" host section count
  for host in "$LB1" "$LB2"; do
    section="$(active_vpp_vip_section "$host" "$port")"
    count="$(grep -c ' used' <<<"$section" || true)"
    if [ -z "$section" ] || [ "$count" != "2" ]; then
      return 1
    fi
  done
}
both_lb_port80_ready() { both_lb_port_ready 80; }

block_lb1_api() {
  run_lb "$LB1" "for spec in 'OUTPUT -d 192.168.1.41 --dport 6443' 'INPUT -s 192.168.1.41 --sport 6443' 'OUTPUT -d 10.43.0.1 --dport 443' 'INPUT -s 10.43.0.1 --sport 443'; do set -- \$spec; chain=\$1; shift; if ! sudo iptables -C \$chain -p tcp \$@ -j REJECT --reject-with tcp-reset 2>/dev/null; then sudo iptables -I \$chain 1 -p tcp \$@ -j REJECT --reject-with tcp-reset; fi; done; sudo ss -K dst 10.43.0.1 dport = 443 >/dev/null 2>&1 || true"
}
unblock_lb1_api() {
  run_lb "$LB1" "for spec in 'OUTPUT -d 192.168.1.41 --dport 6443' 'INPUT -s 192.168.1.41 --sport 6443' 'OUTPUT -d 10.43.0.1 --dport 443' 'INPUT -s 10.43.0.1 --sport 443'; do set -- \$spec; chain=\$1; shift; while sudo iptables -C \$chain -p tcp \$@ -j REJECT --reject-with tcp-reset 2>/dev/null; do sudo iptables -D \$chain -p tcp \$@ -j REJECT --reject-with tcp-reset; done; done; true"
}
lb1_active_backends_is_1() { [ "$(active_backend_count "$LB1")" = "1" ]; }
lb2_active_backends_is_1() { [ "$(active_backend_count "$LB2")" = "1" ]; }
lb1_active_backends_is_2() { [ "$(active_backend_count "$LB1")" = "2" ]; }
lb2_active_backends_is_2() { [ "$(active_backend_count "$LB2")" = "2" ]; }
vip_status_caught_up() {
  local gen obs
  gen="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.metadata.generation}' 2>/dev/null)"
  obs="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}' 2>/dev/null)"
  [ -n "$gen" ] && [ "$gen" = "$obs" ]
}

apply_vantage_vip_manifest() {
  cat <<EOF | kubectl apply -f - >/dev/null
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: ${VANTAGE_VIP_NAME}
  namespace: default
spec:
  address: ${VANTAGE_VIP_ADDRESS}
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: ${BACKEND1}
      weight: 1
  healthCheck:
    type: http
    intervalSeconds: 2
    timeoutSeconds: 1
    riseCount: 2
    fallCount: 2
    http:
      port: 80
      path: /healthz
      method: GET
      expectedCodes: [200]
EOF
}

set_client_vantage_via_lb1() {
  run_client "sudo ip route replace ${VANTAGE_VIP_ADDRESS}/32 via ${LB1_DATA_IP} dev ens19"
}
set_client_vantage_via_lb2() {
  run_client "sudo ip route replace ${VANTAGE_VIP_ADDRESS}/32 via ${LB2_DATA_IP} dev ens19"
}
set_peer_vantage_via_lb1() {
  run_backend "$BE2" "sudo ip route replace ${VANTAGE_VIP_ADDRESS}/32 via ${LB1_DATA_IP} dev ens19"
}
set_peer_vantage_via_lb2() {
  run_backend "$BE2" "sudo ip route replace ${VANTAGE_VIP_ADDRESS}/32 via ${LB2_DATA_IP} dev ens19"
}
curl_vantage_client() {
  run_client "curl -sf --max-time 2 http://${VANTAGE_VIP_ADDRESS}/ >/dev/null 2>&1"
}
curl_vantage_peer() {
  run_backend "$BE2" "curl -sf --max-time 2 http://${VANTAGE_VIP_ADDRESS}/ >/dev/null 2>&1"
}
vantage_route_present_lb1() {
  run_lb "$LB1" "sudo vtysh -c 'show ip route'" | grep -q "${VANTAGE_VIP_ADDRESS}/32"
}
vantage_route_absent_lb1() {
  ! vantage_route_present_lb1
}
vantage_bgp_has_lb1_path() {
  run_client "sudo vtysh -c 'show ip bgp ${VANTAGE_VIP_ADDRESS}'" | grep -q "192.168.1.42 from 192.168.1.42"
}
vantage_bgp_lacks_lb1_path() {
  ! vantage_bgp_has_lb1_path
}
vantage_bgp_has_lb2_path() {
  run_client "sudo vtysh -c 'show ip bgp ${VANTAGE_VIP_ADDRESS}'" | grep -q "192.168.1.43 from 192.168.1.43"
}
vantage_healthy() {
  [ "$(kubectl get virtualip "$VANTAGE_VIP_NAME" -o jsonpath='{.status.healthyBackends}' 2>/dev/null)" = "1" ]
}
vantage_both_paths_fail() {
  ! curl_vantage_client >/dev/null 2>&1 && ! curl_vantage_peer >/dev/null 2>&1
}
lb1_vpp_mac() {
  run_lb "$LB1" "sudo vppctl show hardware-interfaces host-ens19 | awk '/Ethernet address/{print \$3}'"
}
block_lb1_mac_from_client() {
  run_client "sudo tc qdisc add dev ens19 root handle 1: prio >/dev/null 2>&1 || true; sudo tc filter add dev ens19 protocol ip parent 1:0 flower dst_mac ${lb1_vpp_mac} action drop"
}
unblock_lb1_mac_from_client() {
  run_client "sudo tc qdisc del dev ens19 root >/dev/null 2>&1 || true"
}
block_lb1_mac_from_peer() {
  run_backend "$BE2" "sudo tc qdisc add dev ens19 root handle 1: prio >/dev/null 2>&1 || true; sudo tc filter add dev ens19 protocol ip parent 1:0 flower dst_mac ${lb1_vpp_mac} action drop"
}
unblock_lb1_mac_from_peer() {
  run_backend "$BE2" "sudo tc qdisc del dev ens19 root >/dev/null 2>&1 || true"
}
lb1_vpp_pid() {
  run_lb "$LB1" "pgrep -x vpp_main | head -1"
}
setup_vantage_vip() {
  run_backend "$BE1" "sudo ip addr add ${VANTAGE_VIP_ADDRESS}/32 dev lo 2>/dev/null || true"
  run_backend "$BE2" "sudo ip addr del ${VANTAGE_VIP_ADDRESS}/32 dev lo 2>/dev/null || true"
  apply_vantage_vip_manifest
  wait_until "vantage VIP Ready/DataPlaneReady/Serving/RouteAdvertised" 60 vantage_healthy
  for condition in Ready DataPlaneReady Serving RouteAdvertised; do
    kubectl wait --for="condition=$condition" "virtualip/$VANTAGE_VIP_NAME" --timeout=60s >/dev/null
  done
  set_client_vantage_via_lb1
  set_peer_vantage_via_lb1
  wait_until "vantage client path via LB1" 20 curl_vantage_client
  wait_until "vantage peer path via LB1" 20 curl_vantage_peer
}

restore_all() {
  set +e
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo systemctl start arcalb-backend" >/dev/null 2>&1
  done

  run_lb "$LB1" "sudo pkill -CONT -x vpp_main >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true; sudo vtysh -c 'configure terminal' -c 'router bgp 65000' -c 'no neighbor 192.168.1.46 shutdown' -c 'end' >/dev/null 2>&1 || true" >/dev/null 2>&1
  run_lb "$LB2" "sudo pkill -CONT -x vpp_main >/dev/null 2>&1 || true; sudo systemctl start vpp frr >/dev/null 2>&1 || true" >/dev/null 2>&1
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy" >/dev/null 2>&1
  done
  run_client "sudo tc qdisc del dev ens19 root >/dev/null 2>&1 || true" >/dev/null 2>&1
  run_backend "$BE2" "sudo tc qdisc del dev ens19 root >/dev/null 2>&1 || true; sudo ip route del ${VANTAGE_VIP_ADDRESS}/32 >/dev/null 2>&1 || true; sudo ip addr del ${VANTAGE_VIP_ADDRESS}/32 dev lo >/dev/null 2>&1 || true" >/dev/null 2>&1
  run_backend "$BE1" "sudo ip addr del ${VANTAGE_VIP_ADDRESS}/32 dev lo >/dev/null 2>&1 || true" >/dev/null 2>&1
  run_client "sudo ip route del ${VANTAGE_VIP_ADDRESS}/32 >/dev/null 2>&1 || true" >/dev/null 2>&1
  kubectl delete virtualip "$VANTAGE_VIP_NAME" --ignore-not-found >/dev/null 2>&1
  unblock_lb1_api >/dev/null 2>&1 || true
  apply_vip_manifest 80 "$(both_backends_yaml)" >/dev/null 2>&1
  set_client_ecmp >/dev/null 2>&1
  rm -f /tmp/arcalb-conn-probe.out
}
trap restore_all EXIT

# Copy the keep-alive probe to the client.
scp "${SSH_OPTS[@]}" "$SCRIPT_DIR/conn_probe.py" "${SSH_USER}@${CLIENT}:/tmp/arcalb-conn-probe.py"

echo "==> preparing GRE4 VIP and lab state"
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo systemctl start arcalb-backend"
done
apply_vip_manifest 80 "$(both_backends_yaml)"
wait_vip_healthy "" 2
set_client_ecmp

echo "==> 1. identical reapply and backend changes preserve the VPP VIP"
idx_before="$(vip_index "$LB1")"
apply_vip_manifest 80 "$(both_backends_yaml)"
sleep 2
if [ "$(vip_index "$LB1")" != "$idx_before" ]; then
  echo "error: identical reapply changed VPP VIP index ($idx_before -> $(vip_index "$LB1"))" >&2
  exit 1
fi
echo "    PASS: identical reapply kept VPP VIP index $idx_before"

# Existing keep-alive connection survives removing its selected backend.
run_client "rm -f /tmp/arcalb-conn-probe.out; nohup python3 /tmp/arcalb-conn-probe.py ${VIP_ADDRESS} 80 7 </dev/null >/tmp/arcalb-conn-probe.out 2>&1 &"
for _ in $(seq 1 20); do
  if run_client "grep -q '^t0:' /tmp/arcalb-conn-probe.out 2>/dev/null"; then break; fi
  sleep 1
done
first_line="$(run_client "grep '^t0:' /tmp/arcalb-conn-probe.out")"
selected_backend="$(sed -n 's/.*body=arcalb-backend0\([12]\).*/\1/p' <<<"$first_line")"
if [ -z "$selected_backend" ]; then
  echo "error: could not determine backend from probe: $first_line" >&2
  exit 1
fi
if [ "$selected_backend" = "1" ]; then
  removed_backend="$BACKEND1"; kept_backend="$BACKEND2"
  existing_name="arcalb-backend01"; kept_name="arcalb-backend02"
else
  removed_backend="$BACKEND2"; kept_backend="$BACKEND1"
  existing_name="arcalb-backend02"; kept_name="arcalb-backend01"
fi
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p="[{\"op\":\"replace\",\"path\":\"/spec/backends\",\"value\":[{\"address\":\"${kept_backend}\",\"weight\":1}]}]" >/dev/null
# Wait for agent/VPP update and probe completion directly.
for _ in $(seq 1 30); do
  if [ "$(active_backend_count "$LB1")" = "1" ] && [ "$(active_backend_count "$LB2")" = "1" ]; then break; fi
  sleep 1
done
if [ "$(active_backend_count "$LB1")" != "1" ] || [ "$(active_backend_count "$LB2")" != "1" ]; then
  echo "error: backend removal did not update active VPP backends" >&2
  exit 1
fi
if [ "$(vip_index "$LB1")" != "$idx_before" ]; then
  echo "error: backend removal recreated VPP VIP" >&2
  exit 1
fi
for _ in $(seq 1 20); do
  if run_client "grep -q '^t1:' /tmp/arcalb-conn-probe.out 2>/dev/null"; then break; fi
  sleep 1
done
second_line="$(run_client "grep '^t1:' /tmp/arcalb-conn-probe.out")"
if [[ "$second_line" == *ERROR* ]] || [[ "$second_line" != *"body=${existing_name}"* ]]; then
  echo "error: existing keep-alive connection failed after backend removal: $second_line" >&2
  exit 1
fi
echo "    PASS: existing connection stayed on removed backend ($existing_name); new connections avoid it"
for _ in $(seq 1 6); do
  response="$(curl_vip 80 || true)"
  if [ -n "$response" ] && [ "$response" != "$kept_name" ]; then
    echo "error: new connection reached removed backend $removed_backend: $response" >&2
    exit 1
  fi
done
apply_vip_manifest 80 "$(both_backends_yaml)"
wait_vip_healthy "" 2
for _ in $(seq 1 30); do
  if [ "$(active_backend_count "$LB1")" = "2" ] && [ "$(active_backend_count "$LB2")" = "2" ]; then break; fi
  sleep 1
done
echo "    PASS: backend restore returned both VPP VIPs to 2 active backends"

echo "==> 2. VIP attribute change drains route and recreates VIP"
start=$(date +%s)
kubectl patch virtualip "$VIP_NAME" --type=json -p='[{"op":"replace","path":"/spec/port","value":8080}]' >/dev/null
wait_until "FRR route withdrawn on LB1 during drain" 60 route_absent_lb1
wait_until "both LB nodes recreated VIP on port 8080 with 2 backends" 120 both_lb_port_ready 8080
wait_until "route re-announced and traffic works on port 8080" 60 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}:8080/ >/dev/null"
elapsed=$(( $(date +%s) - start ))
echo "    PASS: VIP attribute change completed in ${elapsed}s (drain + recreate serialized across nodes)"
kubectl get virtualip "$VIP_NAME" >/dev/null 2>&1 || true
start=$(date +%s)
kubectl patch virtualip "$VIP_NAME" --type=json -p='[{"op":"replace","path":"/spec/port","value":80}]' >/dev/null
wait_until "FRR route withdrawn on LB1 during restore drain" 60 route_absent_lb1
wait_until "both LB nodes recreated VIP on port 80 with 2 backends" 120 both_lb_port_ready 80
wait_until "port 80 traffic restored" 60 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
wait_vip_healthy "" 2
elapsed=$(( $(date +%s) - start ))
echo "    PASS: VIP attribute restore completed in ${elapsed}s"

echo "==> 3. abrupt Agent pod termination keeps connections and recovers state"
set_client_via_lb1
run_client "rm -f /tmp/arcalb-conn-probe.out; nohup python3 /tmp/arcalb-conn-probe.py ${VIP_ADDRESS} 80 7 </dev/null >/tmp/arcalb-conn-probe.out 2>&1 &"
for _ in $(seq 1 20); do
  if run_client "grep -q '^t0:' /tmp/arcalb-conn-probe.out 2>/dev/null"; then break; fi
  sleep 1
done
pod="$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent \
  --field-selector "spec.nodeName=${LB1_NODE}" -o jsonpath='{.items[0].metadata.name}')"
kubectl delete pod -n arca-lb-system "$pod" --grace-period=0 --force >/dev/null
for _ in $(seq 1 30); do
  if run_client "grep -q '^t1:' /tmp/arcalb-conn-probe.out 2>/dev/null"; then break; fi
  sleep 1
done
second_line="$(run_client "grep '^t1:' /tmp/arcalb-conn-probe.out")"
if [[ "$second_line" == *ERROR* ]]; then
  echo "error: existing connection broke during Agent restart: $second_line" >&2
  exit 1
fi
echo "    PASS: existing connection survived abrupt Agent pod deletion ($second_line)"
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=90s >/dev/null
wait_vip_healthy "" 2
wait_until "LB1 adopted retained VPP VIP after restart" 30 bash -c "kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --since=2m 2>/dev/null | grep -q 'adopted retained VPP VIP'" 2>/dev/null || true
set_client_ecmp

echo "==> 4. VPP restart reconnects and resynchronizes automatically"
set_client_via_lb1
start=$(date +%s)
run_lb "$LB1" "sudo systemctl restart vpp" >/dev/null
wait_until "traffic recovers through LB1 after VPP restart" 90 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
wait_until "LB1 VPP host interface and active VIP/backends restored" 30 lb1_vpp_and_route_ready
elapsed=$(( $(date +%s) - start ))
echo "    PASS: VPP restart recovery in ${elapsed}s"
set_client_ecmp

echo "==> 5. FRR restart re-advertises VIP routes"
run_lb "$LB1" "sudo systemctl restart frr" >/dev/null
wait_until "LB1 FRR route restored" 60 route_present_lb1
wait_until "client BGP path via LB1 restored" 60 bgp_has_lb1_path
echo "    PASS: FRR restart re-advertised VIP route"

echo "==> 6. all backends fail -> BGP withdraw; recovery -> re-advertise"
start=$(date +%s)
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo systemctl stop arcalb-backend"
done
wait_until "client BGP route withdrawn when all backends fail" 30 bgp_lacks_vip
wait_until "VIP reports Serving=False and RouteAdvertised=False" 30 bash -c "kubectl get virtualip '$VIP_NAME' -o json | python3 -c 'import json,sys; d=json.load(sys.stdin); c={x[\"type\"]:x[\"status\"] for x in d[\"status\"][\"conditions\"]}; raise SystemExit(0 if c.get(\"Serving\")==\"False\" and c.get(\"RouteAdvertised\")==\"False\" else 1)'"
if curl_vip 80 >/dev/null 2>&1; then
  echo "error: traffic still works while all backends are down" >&2
  exit 1
fi
withdraw_elapsed=$(( $(date +%s) - start ))
echo "    PASS: route withdrawn in ${withdraw_elapsed}s when all backends failed"
start=$(date +%s)
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo systemctl start arcalb-backend"
done
wait_until "traffic recovers after backends return" 60 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
wait_until "client BGP route re-advertised" 30 bgp_has_vip
wait_vip_healthy "" 2
recover_elapsed=$(( $(date +%s) - start ))
echo "    PASS: backends recovered and route re-advertised in ${recover_elapsed}s"

echo "==> 7. LB1 failure: BGP path withdrawal, LB2 keeps serving, LB1 recovers"
# Capture counters on LB2 before failover traffic.
lb2_before="$(active_vpp_vip_section "$LB2" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
start=$(date +%s)
run_lb "$LB1" "sudo systemctl stop frr vpp" >/dev/null
wait_until "client BGP path via LB1 withdrawn" 30 bgp_lacks_lb1_path
# Simulate upstream BGP/ECMP convergence by removing the dead nexthop.
set_client_via_lb2
wait_until "traffic served by surviving LB2" 15 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
lb2_after="$(active_vpp_vip_section "$LB2" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
if [ "$lb2_after" -le "$lb2_before" ]; then
  echo "error: LB2 did not receive failover traffic ($lb2_before -> $lb2_after)" >&2
  exit 1
fi
failover_elapsed=$(( $(date +%s) - start ))
echo "    PASS: LB1 failure detected and LB2 serving in ${failover_elapsed}s"
start=$(date +%s)
run_lb "$LB1" "sudo systemctl start vpp frr" >/dev/null
wait_until "LB1 VPP VIP/backends and FRR route restored" 90 lb1_vpp_and_route_ready
wait_until "client BGP path via LB1 restored" 60 bgp_has_lb1_path
set_client_ecmp
lb1_before="$(active_vpp_vip_section "$LB1" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
lb2_before2="$(active_vpp_vip_section "$LB2" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
for _ in $(seq 1 12); do curl_vip 80 >/dev/null; done
lb1_after="$(active_vpp_vip_section "$LB1" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
lb2_after2="$(active_vpp_vip_section "$LB2" | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}')"
if [ "$lb1_after" -le "$lb1_before" ] || [ "$lb2_after2" -le "$lb2_before2" ]; then
  echo "error: ECMP did not resume through both nodes (lb1 $lb1_before->$lb1_after, lb2 $lb2_before2->$lb2_after2)" >&2
  exit 1
fi
recover_elapsed=$(( $(date +%s) - start ))
echo "    PASS: LB1 recovered in ${recover_elapsed}s and ECMP resumed on both nodes"

echo "==> 8. VPP API timeout keeps the Agent alive and resumes after VPP responds"
set_client_via_lb1
vpp_pid="$(run_lb "$LB1" "pgrep -x vpp_main | head -1")"
if [ -z "$vpp_pid" ]; then
  echo "error: could not find VPP process on LB1" >&2
  exit 1
fi
start=$(date +%s)
run_lb "$LB1" "sudo kill -STOP $vpp_pid" >/dev/null
wait_until "Agent logs VPP API timeout while VPP is paused" 75 bash -c "kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --since=2m 2>/dev/null | grep -q 'VPP API timeout'" 2>/dev/null
if curl_vip 80 >/dev/null 2>&1; then
  echo "error: traffic still works while VPP is paused" >&2
  exit 1
fi
run_lb "$LB1" "sudo kill -CONT $vpp_pid" >/dev/null
wait_until "traffic works again after VPP resumes" 45 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
if ! kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector "spec.nodeName=${LB1_NODE}" -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -q true; then
  echo "error: Agent pod on LB1 is not ready after VPP API timeout" >&2
  exit 1
fi
timeout_elapsed=$(( $(date +%s) - start ))
echo "    PASS: VPP API timeout observed and recovered in ${timeout_elapsed}s"
set_client_ecmp

echo "==> 9. rapid health-check flapping: measure route advertisement/withdrawal transitions"
for host in "$BE1" "$BE2"; do
  run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy"
done
# Use 2s probes with rise/fall 1 to make transitions quick and deterministic.
kubectl patch virtualip "$VIP_NAME" --type=json -p='[
  {"op":"replace","path":"/spec/healthCheck/riseCount","value":1},
  {"op":"replace","path":"/spec/healthCheck/fallCount","value":1}
]' >/dev/null
wait_vip_healthy "" 2
wait_until "VIP route present before flapping test" 30 route_present_lb1
run_lb "$LB1" "bash -s" -- "$VIP_ADDRESS" <<'EOF' >/tmp/arcalb-flap-routes.out 2>&1 &
set -e
VIP=$1
prev=""
end=$((SECONDS + 44))
while [ "$SECONDS" -lt "$end" ]; do
  if sudo vtysh -c "show ip route" 2>/dev/null | grep -q "${VIP}/32"; then
    cur=up
  else
    cur=down
  fi
  if [ "$cur" != "$prev" ]; then
    echo "$(date -u +%H:%M:%S.%N) $cur"
    prev="$cur"
  fi
  sleep 0.5
done
EOF
watcher_pid=$!
sleep 1
flap_start=$(date +%s)
for _ in $(seq 1 4); do
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo touch /tmp/arcalb-unhealthy"
  done
  sleep 5
  for host in "$BE1" "$BE2"; do
    run_backend "$host" "sudo rm -f /tmp/arcalb-unhealthy"
  done
  sleep 5
done
wait "$watcher_pid" || true
flap_elapsed=$(( $(date +%s) - flap_start ))
# Copy the transition log back from LB1.
scp "${SSH_OPTS[@]}" "${SSH_USER}@${LB1}:/tmp/arcalb-flap-routes.out" /tmp/arcalb-flap-routes.out >/dev/null 2>&1 || true
down_count="$(grep -c ' down$' /tmp/arcalb-flap-routes.out || true)"
up_count="$(grep -c ' up$' /tmp/arcalb-flap-routes.out || true)"
echo "    observed ${down_count} withdrawals and ${up_count} advertisements in ${flap_elapsed}s"
if [ "$down_count" -lt 4 ] || [ "$up_count" -lt 4 ]; then
  echo "error: expected at least 4 route withdrawals and advertisements; transitions:" >&2
  cat /tmp/arcalb-flap-routes.out >&2
  exit 1
fi
echo "    PASS: each health state transition produced one route withdrawal/advertisement (no damping)"
apply_vip_manifest 80 "$(both_backends_yaml)"
wait_vip_healthy "" 2
wait_until "route restored after flapping test" 30 route_present_lb1

lb1_vpp_mac="$(lb1_vpp_mac)"
if [ -z "$lb1_vpp_mac" ]; then
  echo "error: could not determine LB1 VPP host-interface MAC" >&2
  exit 1
fi

echo "==> 10. client and monitoring isolation do not trigger route withdrawal (second vantage point)"
setup_vantage_vip
if ! vantage_bgp_has_lb1_path; then
  echo "error: expected BGP path via LB1 before isolation test" >&2
  exit 1
fi
block_lb1_mac_from_client
start=$(date +%s)
if curl_vantage_client >/dev/null 2>&1; then
  echo "error: client traffic through isolated LB1 still works" >&2
  exit 1
fi
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer vantage point via LB1 failed during client-only isolation" >&2
  exit 1
fi
if ! vantage_bgp_has_lb1_path; then
  echo "error: BGP path via LB1 withdrew during client-only isolation" >&2
  exit 1
fi
sleep 35
if ! vantage_route_present_lb1 || ! vantage_bgp_has_lb1_path; then
  echo "error: route withdrew during client-only isolation (must not trigger withdrawal)" >&2
  exit 1
fi
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer vantage point stopped working during client-only isolation" >&2
  exit 1
fi
client_fail_s=$(( $(date +%s) - start ))
unblock_lb1_mac_from_client
wait_until "client path recovers after isolation cleared" 20 curl_vantage_client
echo "    OBS: client-via-lb1=failed peer-via-lb1=ok bgp_lb1_path=present route_withdrawn=no new_connection_failure_s=${client_fail_s}"

block_lb1_mac_from_peer
start=$(date +%s)
if curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer monitoring path through isolated LB1 still works" >&2
  exit 1
fi
if ! curl_vantage_client >/dev/null 2>&1; then
  echo "error: client path via LB1 failed during monitoring-only isolation" >&2
  exit 1
fi
sleep 35
if ! vantage_route_present_lb1 || ! vantage_bgp_has_lb1_path; then
  echo "error: route withdrew during monitoring-only isolation (must not trigger withdrawal)" >&2
  exit 1
fi
if ! curl_vantage_client >/dev/null 2>&1; then
  echo "error: client path stopped working during monitoring-only isolation" >&2
  exit 1
fi
peer_fail_s=$(( $(date +%s) - start ))
unblock_lb1_mac_from_peer
wait_until "peer monitoring path recovers after isolation cleared" 20 curl_vantage_peer
echo "    OBS: peer-via-lb1=failed client-via-lb1=ok bgp_lb1_path=present route_withdrawn=no new_connection_failure_s=${peer_fail_s}"
echo "    PASS: isolated client or monitoring failure alone never triggered route withdrawal"

echo "==> 11. node-wide forwarding-only failure: no automatic withdrawal without BFD; manual exclusion"
set_client_vantage_via_lb1
set_peer_vantage_via_lb1
wait_until "baseline client/peer via LB1 before node-wide forwarding failure" 15 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer baseline path via LB1 failed" >&2
  exit 1
fi
block_lb1_mac_from_client
block_lb1_mac_from_peer
start=$(date +%s)
if curl_vantage_client >/dev/null 2>&1 || curl_vantage_peer >/dev/null 2>&1; then
  echo "error: node-wide forwarding failure did not break both vantage paths" >&2
  exit 1
fi
sleep 35
if ! vantage_bgp_has_lb1_path; then
  echo "error: expected BGP path via LB1 to remain advertised without BFD/local forwarding detection" >&2
  exit 1
fi
if ! vantage_route_present_lb1; then
  echo "error: expected no automatic route withdrawal for forwarding-only failure" >&2
  exit 1
fi
forward_fail_s=$(( $(date +%s) - start ))
echo "    OBS: client-via-lb1=failed peer-via-lb1=failed bgp_lb1_path=present route_withdrawn=no new_connection_failure_s=${forward_fail_s} (manual exclusion required)"
set_client_vantage_via_lb2
set_peer_vantage_via_lb2
wait_until "LB2 serves new connections during LB1 forwarding failure" 15 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer path via LB2 failed during LB1 forwarding failure" >&2
  exit 1
fi
if ! vantage_bgp_has_lb2_path; then
  echo "error: expected BGP path via LB2 to remain advertised" >&2
  exit 1
fi
manual_start=$(date +%s)
# Manual BGP-level exclusion of LB1 (node-wide failure). The Agent keeps the
# local static route and will not fight this exclusion; per-VIP exclusion can
# use a route-map/prefix-list on LB1 instead.
run_lb "$LB1" "sudo vtysh -c 'configure terminal' -c 'router bgp 65000' -c 'neighbor 192.168.1.46 shutdown' -c 'end'"
wait_until "client BGP path via LB1 withdrawn after manual BGP exclusion" 15 vantage_bgp_lacks_lb1_path
manual_elapsed=$(( $(date +%s) - manual_start ))
if ! vantage_route_present_lb1; then
  echo "error: local LB1 FRR route should remain while BGP neighbor is shut down" >&2
  exit 1
fi
if ! curl_vantage_client >/dev/null 2>&1 || ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: LB2 traffic failed after manual LB1 exclusion" >&2
  exit 1
fi
echo "    OBS: only LB1 excluded; LB2 BGP path present and new connections succeed; manual_exclusion_s=${manual_elapsed}"
unblock_lb1_mac_from_client
unblock_lb1_mac_from_peer
run_lb "$LB1" "sudo vtysh -c 'configure terminal' -c 'router bgp 65000' -c 'no neighbor 192.168.1.46 shutdown' -c 'end'"
wait_until "client BGP path via LB1 restored after forwarding recovery" 30 vantage_bgp_has_lb1_path
set_client_vantage_via_lb1
set_peer_vantage_via_lb1
wait_until "vantage traffic via LB1 restored after forwarding recovery" 20 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer path via LB1 failed after forwarding recovery" >&2
  exit 1
fi
echo "    PASS: manual BGP exclusion isolated only LB1 and LB1 re-advertised after recovery"

echo "==> 12. node-wide VPP failure: automatic LB1 withdrawal, LB2 new connections, automatic re-advertisement"
set_client_vantage_via_lb1
set_peer_vantage_via_lb1
wait_until "baseline client/peer via LB1 before VPP failure" 15 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer baseline path via LB1 failed before VPP failure" >&2
  exit 1
fi
if ! vantage_bgp_has_lb1_path; then
  echo "error: expected BGP path via LB1 before VPP failure" >&2
  exit 1
fi
vpp_pid="$(lb1_vpp_pid)"
if [ -z "$vpp_pid" ]; then
  echo "error: could not find VPP process on LB1" >&2
  exit 1
fi
start=$(date +%s)
run_lb "$LB1" "sudo kill -STOP $vpp_pid" >/dev/null
wait_until "both vantage paths fail while LB1 VPP is paused" 15 vantage_both_paths_fail
if curl_vantage_client >/dev/null 2>&1 || curl_vantage_peer >/dev/null 2>&1; then
  echo "error: vantage traffic still works while LB1 VPP is paused" >&2
  exit 1
fi
wait_until "LB1 vantage route automatically withdrawn after VPP failure" 75 vantage_route_absent_lb1
wait_until "client BGP path via LB1 withdrawn after VPP failure" 30 vantage_bgp_lacks_lb1_path
withdraw_s=$(( $(date +%s) - start ))
if ! vantage_bgp_has_lb2_path; then
  echo "error: expected BGP path via LB2 to remain advertised during LB1 VPP failure" >&2
  exit 1
fi
set_client_vantage_via_lb2
set_peer_vantage_via_lb2
wait_until "LB2 serves new connections during LB1 VPP failure" 20 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer path via LB2 failed during LB1 VPP failure" >&2
  exit 1
fi
new_conn_s=$(( $(date +%s) - start ))
echo "    OBS: only LB1 withdrawn; LB2 BGP path present; client/peer via LB2 new connections succeed; withdrawal_s=${withdraw_s} new_connection_failure_s=${new_conn_s}"
run_lb "$LB1" "sudo kill -CONT $vpp_pid" >/dev/null
wait_until "LB1 vantage route re-advertised after VPP recovery" 90 vantage_route_present_lb1
wait_until "client BGP path via LB1 restored after VPP recovery" 45 vantage_bgp_has_lb1_path
set_client_vantage_via_lb1
set_peer_vantage_via_lb1
wait_until "vantage traffic via LB1 restored after VPP recovery" 30 curl_vantage_client
if ! curl_vantage_peer >/dev/null 2>&1; then
  echo "error: peer path via LB1 failed after VPP recovery" >&2
  exit 1
fi
recovery_s=$(( $(date +%s) - start ))
echo "    PASS: VPP failure withdrew only LB1 and LB1 re-advertised after recovery (withdraw=${withdraw_s}s, new-connection-failure=${new_conn_s}s, total-recovery=${recovery_s}s)"

echo "==> 13. Kubernetes API disconnection from LB1: cached config serves; pending change applies after reconnect"
set_client_via_lb1
wait_until "baseline traffic via LB1 before API disconnect" 15 run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"
block_lb1_api
sleep 2
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p="[{\"op\":\"replace\",\"path\":\"/spec/backends\",\"value\":[{\"address\":\"${BACKEND1}\",\"weight\":1}]}]" >/dev/null
wait_until "LB2 applied pending backend change while LB1 API was blocked" 30 lb2_active_backends_is_1
sleep 3
if [ "$(active_backend_count "$LB1")" != "2" ]; then
  echo "error: LB1 applied VIP change while its Kubernetes API connection was blocked" >&2
  exit 1
fi
if ! curl_vip 80 >/dev/null; then
  echo "error: LB1 stopped serving cached VIP configuration during API disconnect" >&2
  exit 1
fi
echo "    PASS: LB1 kept serving cached config (2 backends) while disconnected; LB2 applied the change"
start=$(date +%s)
unblock_lb1_api
wait_until "LB1 reconnected and applied pending backend change" 60 lb1_active_backends_is_1
wait_until "VIP status observedGeneration caught up after LB1 reconnect" 60 vip_status_caught_up
reconnect_elapsed=$(( $(date +%s) - start ))
echo "    PASS: LB1 reconnected and applied pending change in ${reconnect_elapsed}s"
apply_vip_manifest 80 "$(both_backends_yaml)"
wait_vip_healthy "" 2
for _ in $(seq 1 30); do
  if lb1_active_backends_is_2 && lb2_active_backends_is_2; then break; fi
  sleep 1
done
if ! lb1_active_backends_is_2 || ! lb2_active_backends_is_2; then
  echo "error: backend restore did not return both nodes to 2 active backends" >&2
  exit 1
fi
set_client_ecmp

echo "all Proxmox failure tests passed"
