#!/usr/bin/env bash
# Chaos checks for the Proxmox lab: local Agent DB corruption and disk
# exhaustion on an LB node's Agent store filesystem.
#
# WARNING: this script temporarily stops k3s-agent on LB1 and mounts a small
# tmpfs over /var/lib/arca-lb on LB1. It restores the original DB and runtime
# on exit. Run only on the disposable lab VMs.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB1_NODE="${LB1_NODE:-arcalb-lb01}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_NAME="${VIP_NAME:-web-vip-gre4}"
VIP_ADDRESS="${VIP_ADDRESS:-10.80.0.102}"
BACKEND1="${BACKEND1:-10.80.0.11}"
BACKEND2="${BACKEND2:-10.80.0.12}"
LB1_DATA_IP="${LB1_DATA_IP:-10.80.0.21}"
LB2_DATA_IP="${LB2_DATA_IP:-10.80.0.22}"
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
run_cp() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"
}
run_client() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"
}

apply_vip_manifest() {
  local port="$1"
  local weight1="${2:-1}"
  local weight2="${3:-1}"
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
    - address: ${BACKEND1}
      weight: ${weight1}
    - address: ${BACKEND2}
      weight: ${weight2}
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

set_client_via_lb1() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 via ${LB1_DATA_IP} dev ens19"
}
set_client_via_lb2() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 via ${LB2_DATA_IP} dev ens19"
}
set_client_ecmp() {
  run_client "sudo ip route replace ${VIP_ADDRESS}/32 nexthop via ${LB1_DATA_IP} dev ens19 nexthop via ${LB2_DATA_IP} dev ens19"
}
route_present_lb1() {
  run_lb "$LB1" "sudo vtysh -c 'show ip route'" | grep -q "${VIP_ADDRESS}/32"
}
curl_vip() {
  run_client "curl -sf --max-time 2 http://${VIP_ADDRESS}:$1/ >/dev/null 2>&1"
}
wait_until() {
  local description="$1" timeout="$2"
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
  run_lb "$LB1" "for c in \$(sudo crictl ps --name agent -q 2>/dev/null); do sudo crictl stop \$c >/dev/null 2>&1 || true; done"
  sleep 1
}

lb1_node_ready() {
  [ "$(kubectl get node "$LB1_NODE" --no-headers 2>/dev/null | awk '{print $2}')" = "Ready" ]
}

lb1_node_and_agent_ready() {
  lb1_node_ready || return 1
  lb1_agent_ready
}

start_lb1_k3s_agent() {
  run_lb "$LB1" "sudo systemctl start k3s-agent" >/dev/null
  wait_until "LB1 node Ready" 90 lb1_node_ready
}

start_lb1_agent_runtime() {
  start_lb1_k3s_agent
  wait_until "LB1 Agent pod Ready" 90 lb1_agent_ready
}

lb1_agent_store_error_logged() {
  local pod
  pod="$(lb1_agent_pod || true)"
  [ -n "$pod" ] || return 1
  if kubectl logs -n arca-lb-system "$pod" --tail=100 2>/dev/null | grep -q 'failed to open local store'; then
    return 0
  fi
  kubectl logs -n arca-lb-system "$pod" --previous --tail=100 2>/dev/null | grep -q 'failed to open local store'
}

restore_all() {
  set +e
  if run_lb "$LB1" "! mountpoint -q /var/lib/arca-lb && systemctl is-active --quiet k3s-agent && [ ! -f /tmp/arcalb-agent-db.bak ]" >/dev/null 2>&1 && run_cp "systemctl is-active --quiet k3s" >/dev/null 2>&1; then
    return 0
  fi
  stop_lb1_agent_runtime >/dev/null 2>&1
  run_lb "$LB1" "if mountpoint -q /var/lib/arca-lb; then sudo umount /var/lib/arca-lb; fi" >/dev/null 2>&1
  run_lb "$LB1" "if [ -f /tmp/arcalb-agent-db.bak ]; then sudo cp -a /tmp/arcalb-agent-db.bak /var/lib/arca-lb/agent.db; sudo rm -f /tmp/arcalb-agent-db.bak; fi" >/dev/null 2>&1
  run_lb "$LB1" "sudo systemctl start k3s-agent" >/dev/null 2>&1
  run_cp "sudo systemctl start k3s" >/dev/null 2>&1
  apply_vip_manifest 80 1 1 >/dev/null 2>&1
  set_client_ecmp >/dev/null 2>&1
}
trap restore_all EXIT

echo "==> preparing lab state"
apply_vip_manifest 80 1 1
set_client_via_lb1
wait_until "baseline VIP traffic via LB1" 30 curl_vip 80
wait_until "LB1 Agent pod Ready" 30 lb1_agent_ready

echo "==> 1. local Agent DB corruption: delete agent.db and restart Agent"
start=$(date +%s)
stop_lb1_agent_runtime
run_lb "$LB1" "sudo rm -f /var/lib/arca-lb/agent.db"
start_lb1_agent_runtime
wait_until "VIP traffic via LB1 after DB deletion" 60 curl_vip 80
wait_until "LB1 FRR route restored after DB deletion" 60 route_present_lb1
recover=$(( $(date +%s) - start ))
echo "    PASS: Agent rebuilt local state from Kubernetes/VPP in ${recover}s"

echo "==> 2. disk exhaustion on Agent store filesystem (tmpfs 256k)"
start=$(date +%s)
stop_lb1_agent_runtime
run_lb "$LB1" "sudo rm -f /tmp/arcalb-agent-db.bak; sudo cp -a /var/lib/arca-lb/agent.db /tmp/arcalb-agent-db.bak 2>/dev/null || true; sudo mount -t tmpfs -o size=256k tmpfs /var/lib/arca-lb"
# Fill the store filesystem before the Agent starts so store.Open cannot create agent.db.
run_lb "$LB1" "sudo dd if=/dev/zero of=/var/lib/arca-lb/fill bs=1k 2>/dev/null || true"
usage="$(run_lb "$LB1" "df -P /var/lib/arca-lb | awk 'NR==2 {print \$5}'")"
if [ "$usage" != "100%" ]; then
  echo "error: store filesystem is not full (usage=$usage)" >&2
  exit 1
fi
start_lb1_k3s_agent
wait_until "Agent logs failed to open local store on full filesystem" 60 lb1_agent_store_error_logged
if ! curl_vip 80; then
  echo "error: traffic via LB1 failed while Agent store was full" >&2
  exit 1
fi
echo "    PASS: full Agent store prevented startup while VPP traffic kept working"
run_lb "$LB1" "sudo rm -f /var/lib/arca-lb/fill"
wait_until "Agent pod becomes Ready after freeing store space" 90 lb1_agent_ready
wait_until "VIP traffic via LB1 after Agent recovery" 60 curl_vip 80
wait_until "LB1 FRR route present after Agent recovery" 30 route_present_lb1
elapsed=$(( $(date +%s) - start ))
echo "    PASS: disk-exhaustion recovery completed in ${elapsed}s"

# Restore original store and runtime before the exit trap runs.
stop_lb1_agent_runtime
run_lb "$LB1" "sudo umount /var/lib/arca-lb && sudo cp -a /tmp/arcalb-agent-db.bak /var/lib/arca-lb/agent.db 2>/dev/null || true; sudo rm -f /tmp/arcalb-agent-db.bak"
start_lb1_agent_runtime
wait_until "VIP traffic via LB1 after store restore" 60 curl_vip 80
set_client_ecmp

echo "==> 3. Operator outage: traffic continues; status resumes after Operator returns"
start=$(date +%s)
kubectl scale deployment/arca-lb-operator -n arca-lb-system --replicas=0 >/dev/null
operator_absent() {
  [ "$(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --no-headers 2>/dev/null | wc -l | tr -d ' ')" = "0" ]
}
wait_until "Operator pods stopped" 30 operator_absent
if ! curl_vip 80; then
  echo "error: VIP traffic failed while Operator was stopped" >&2
  exit 1
fi
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p='[{"op":"replace","path":"/spec/backends/0/weight","value":2}]' >/dev/null
if ! curl_vip 80; then
  echo "error: VIP traffic failed after VIP update while Operator was stopped" >&2
  exit 1
fi
echo "    PASS: VIP traffic continued during Operator outage"
kubectl scale deployment/arca-lb-operator -n arca-lb-system --replicas=2 >/dev/null
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=90s >/dev/null
apply_vip_manifest 80 1 1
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
active_backend_count() {
  local host="$1"
  active_vpp_vip_section "$host" | grep -c ' used' || true
}
both_lb_backends_is() {
  local want="$1"
  [ "$(active_backend_count "$LB1")" = "$want" ] && [ "$(active_backend_count "$LB2")" = "$want" ]
}
vip_status_caught_up() {
  local gen obs
  gen="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.metadata.generation}' 2>/dev/null)"
  obs="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}' 2>/dev/null)"
  [ -n "$gen" ] && [ "$gen" = "$obs" ]
}
wait_until "VIP status observedGeneration catches up after Operator recovery" 60 vip_status_caught_up
if ! curl_vip 80; then
  echo "error: VIP traffic failed after Operator recovery" >&2
  exit 1
fi
elapsed=$(( $(date +%s) - start ))
echo "    PASS: Operator outage recovery completed in ${elapsed}s"

vip_status_caught_up() {
  local gen obs
  gen="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.metadata.generation}' 2>/dev/null)"
  obs="$(kubectl get virtualip "$VIP_NAME" -o jsonpath='{.status.observedGeneration}' 2>/dev/null)"
  [ -n "$gen" ] && [ "$gen" = "$obs" ]
}
api_ready() {
  kubectl --request-timeout=3s get nodes >/dev/null 2>&1
}
api_unreachable() {
  ! kubectl --request-timeout=2s get nodes >/dev/null 2>&1
}
all_agents_ready() {
  local status
  status="$(kubectl get daemonset arca-lb-agent -n arca-lb-system -o jsonpath='{.status.numberReady}/{.status.desiredNumberScheduled}' 2>/dev/null)"
  [ "$status" = "2/2" ]
}
operator_ready() {
  local status
  status="$(kubectl get deployment arca-lb-operator -n arca-lb-system -o jsonpath='{.status.availableReplicas}' 2>/dev/null)"
  [ "$status" = "2" ]
}

echo "==> 4. Kubernetes API server outage: traffic continues; cluster recovers"
start=$(date +%s)
run_cp "sudo systemctl stop k3s" >/dev/null
wait_until "Kubernetes API unreachable" 30 api_unreachable
set_client_via_lb1
if ! curl_vip 80; then
  echo "error: VIP traffic via LB1 failed during Kubernetes API outage" >&2
  exit 1
fi
set_client_via_lb2
if ! curl_vip 80; then
  echo "error: VIP traffic via LB2 failed during Kubernetes API outage" >&2
  exit 1
fi
set_client_ecmp
echo "    PASS: VIP traffic via both LB nodes continued during Kubernetes API outage"
run_cp "sudo systemctl start k3s" >/dev/null
wait_until "Kubernetes API recovered" 90 api_ready
wait_until "Operator ready after API recovery" 60 operator_ready
wait_until "Agent DaemonSet ready after API recovery" 60 all_agents_ready
wait_until "VIP status observedGeneration caught up after API recovery" 60 vip_status_caught_up
# Verify both Agents actually resume receiving VirtualIP updates after recovery.
kubectl patch virtualip "$VIP_NAME" --type=json \
  -p="[{\"op\":\"replace\",\"path\":\"/spec/backends\",\"value\":[{\"address\":\"${BACKEND1}\",\"weight\":1}]}]" >/dev/null
wait_until "both Agents applied a VIP change after API recovery" 120 both_lb_backends_is 1
apply_vip_manifest 80 1 1 >/dev/null
wait_until "both Agents restored both backends after API recovery" 120 both_lb_backends_is 2
wait_until "VIP status observedGeneration caught up after post-recovery change" 60 vip_status_caught_up
if ! curl_vip 80; then
  echo "error: VIP traffic failed after Kubernetes API recovery" >&2
  exit 1
fi
elapsed=$(( $(date +%s) - start ))
echo "    PASS: Kubernetes API outage recovery completed in ${elapsed}s"

echo "all Proxmox chaos tests passed"
