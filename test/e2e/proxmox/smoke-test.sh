#!/usr/bin/env bash
# Verify the full VirtualIP lifecycle (create, update backends, delete) on the
# Proxmox E2E lab: Kubernetes status, VPP LB state, FRR/BGP route, GRE4 data
# plane traffic, and ECMP across both LB nodes.
#
# Run from the workstation that provisioned the lab. Requires kubectl and SSH
# access to the lab VMs.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
BACKEND1="${BACKEND1:-10.80.0.11}"
BACKEND2="${BACKEND2:-10.80.0.12}"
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
run_client() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"
}

wait_vip() {
  local generation="$1" healthy="$2"
  for condition in Ready DataPlaneReady Serving RouteAdvertised; do
    kubectl wait --for="condition=$condition" "virtualip/$VIP_NAME" --timeout=90s >/dev/null
  done
  local got_gen got_healthy got_total
  got_gen="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}')"
  got_healthy="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.healthyBackends}')"
  got_total="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.totalBackends}')"
  if [ "$got_gen" != "$generation" ] || [ "$got_healthy" != "$healthy" ] || [ "$got_total" != "$healthy" ]; then
    echo "error: VIP status generation=$got_gen healthy=$got_healthy total=$got_total, want gen=$generation $healthy/$healthy" >&2
    kubectl get virtualip "$VIP_NAME" -o yaml >&2
    exit 1
  fi
}

active_vpp_vip_section() {
  local host="$1"
  run_lb "$host" "sudo vppctl show lb vips verbose" | awk -v vip="$VIP_ADDRESS" '
    /^ ip[46]-/ {
      in_vip = (index($0, vip) > 0 && $0 !~ / removed/)
      if (in_vip) print
      next
    }
    in_vip { print }
  '
}

assert_vpp_vip() {
  local host="$1" expect_backends="$2"
  local section
  section="$(active_vpp_vip_section "$host")"
  if ! grep -q "ip4-gre4 .* ${VIP_ADDRESS}/32" <<<"$section"; then
    echo "error: $host VPP missing active GRE4 VIP $VIP_ADDRESS" >&2
    run_lb "$host" "sudo vppctl show lb vips verbose" >&2 || true
    exit 1
  fi
  local used_count
  used_count="$(grep -c ' used' <<<"$section" || true)"
  if [ "$used_count" != "$expect_backends" ]; then
    echo "error: $host VPP active backend count is ${used_count}, want ${expect_backends}" >&2
    echo "$section" >&2
    exit 1
  fi
}

assert_frr_route() {
  local host="$1" expect="$2"
  local out
  out="$(run_lb "$host" "sudo vtysh -c 'show ip route'")"
  if [ "$expect" = "present" ]; then
    grep -q "${VIP_ADDRESS}/32" <<<"$out" || { echo "error: $host FRR missing route $VIP_ADDRESS" >&2; echo "$out" >&2; exit 1; }
  else
    if grep -q "${VIP_ADDRESS}/32" <<<"$out"; then
      echo "error: $host FRR still has route $VIP_ADDRESS" >&2
      echo "$out" >&2
      exit 1
    fi
  fi
}

lb_counter() {
  local host="$1"
  active_vpp_vip_section "$host" \
    | awk '/packet from existing sessions:/ {gsub(/[^0-9]/,"",$0); print; exit}'
}

echo "==> creating GRE4 VIP $VIP_NAME ($VIP_ADDRESS)"
kubectl delete virtualip "$VIP_NAME" --ignore-not-found --timeout=60s >/dev/null
cat <<EOF | kubectl apply -f -
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: ${VIP_NAME}
  namespace: default
spec:
  address: ${VIP_ADDRESS}
  port: 80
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
    riseCount: 2
    fallCount: 2
    http:
      port: 80
      path: /healthz
      method: GET
      expectedCodes: [200]
EOF

wait_vip 1 2
assert_vpp_vip "$LB1" 2
assert_vpp_vip "$LB2" 2
assert_frr_route "$LB1" present
assert_frr_route "$LB2" present
run_client "sudo vtysh -c 'show ip bgp'" | grep -q "${VIP_ADDRESS}/32" || {
  echo "error: client BGP table missing $VIP_ADDRESS" >&2
  exit 1
}

echo "==> verifying GRE4 traffic and ECMP across both LB nodes"
c1_before="$(lb_counter "$LB1")"; c2_before="$(lb_counter "$LB2")"
responses="$(run_client "for i in \$(seq 1 24); do curl -s --max-time 2 http://${VIP_ADDRESS}/; done")"
if [ -z "$responses" ]; then
  echo "error: no HTTP response from VIP $VIP_ADDRESS" >&2
  exit 1
fi
if ! grep -q '^arcalb-backend0[12]$' <<<"$responses"; then
  echo "error: unexpected backend responses: $responses" >&2
  exit 1
fi
c1_after="$(lb_counter "$LB1")"; c2_after="$(lb_counter "$LB2")"
if [ "$c1_after" -le "$c1_before" ] || [ "$c2_after" -le "$c2_before" ]; then
  echo "error: ECMP did not send traffic through both LB nodes (lb1 $c1_before->$c1_after, lb2 $c2_before->$c2_after)" >&2
  exit 1
fi

echo "==> updating VIP: remove $BACKEND2"
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p="[{\"op\":\"replace\",\"path\":\"/spec/backends\",\"value\":[{\"address\":\"${BACKEND1}\",\"weight\":1}]}]" >/dev/null
wait_vip 2 1
assert_vpp_vip "$LB1" 1
assert_vpp_vip "$LB2" 1
responses="$(run_client "for i in \$(seq 1 6); do curl -s --max-time 2 http://${VIP_ADDRESS}/; done")"
if [ -n "$(grep -v '^arcalb-backend01$' <<<"$responses")" ] || [ -z "$responses" ]; then
  echo "error: traffic still reaches removed backend: $responses" >&2
  exit 1
fi

echo "==> updating VIP: restore $BACKEND2"
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p="[{\"op\":\"replace\",\"path\":\"/spec/backends\",\"value\":[{\"address\":\"${BACKEND1}\",\"weight\":1},{\"address\":\"${BACKEND2}\",\"weight\":1}]}]" >/dev/null
wait_vip 3 2
assert_vpp_vip "$LB1" 2
assert_vpp_vip "$LB2" 2
run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null"

echo "==> deleting VIP"
kubectl delete virtualip "$VIP_NAME" --timeout=60s >/dev/null
if kubectl get virtualip "$VIP_NAME" >/dev/null 2>&1; then
  echo "error: VIP still exists after delete" >&2
  exit 1
fi
if [ -n "$(active_vpp_vip_section "$LB1")" ] || [ -n "$(active_vpp_vip_section "$LB2")" ]; then
  echo "error: VPP still has active VIP $VIP_ADDRESS after delete" >&2
  exit 1
fi
assert_frr_route "$LB1" absent
assert_frr_route "$LB2" absent
if run_client "sudo vtysh -c 'show ip bgp'" | grep -q "${VIP_ADDRESS}/32"; then
  echo "error: client BGP still has route $VIP_ADDRESS" >&2
  exit 1
fi
if run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}/ >/dev/null 2>&1"; then
  echo "error: VIP still serves traffic after delete" >&2
  exit 1
fi

echo "proxmox lab smoke test passed"
