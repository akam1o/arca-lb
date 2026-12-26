#!/usr/bin/env bash
# v0.15.0 multi-LB-cluster placement, isolation and failure tests.
#
# Topology: two LB clusters of two nodes each on the Proxmox lab:
#   default  = arcalb-lb01 (192.168.1.42), arcalb-lb02 (192.168.1.43)
#   internal = arcalb-lb03 (192.168.1.47), arcalb-lb04 (192.168.1.48)
# Requires ENABLE_MULTI_CLUSTER=1 provisioning (lb03/lb04, backend tunnels and
# client BGP peers). Covers concurrent VIP CRUD, foreign VPP/BGP isolation,
# placement rejection, immutable clusterRef, cluster deletion protection,
# migration withdrawal/cleanup, and traffic/status isolation during total
# failure and recovery of the internal cluster.
set -euo pipefail

SSH_USER="${SSH_USER:-ubuntu}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
VIP_COUNT="${VIP_COUNT:-10}"
TIMEOUT="${TIMEOUT:-180}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)

if [ -z "${KUBECONFIG:-}" ]; then
  echo "error: set KUBECONFIG to the lab kubeconfig" >&2
  exit 1
fi

run_lb() {
  local host="$1"; shift
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"
}
run_client() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "$@"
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

log() { echo "==> $*"; }

vpp_has_vip() {
  local host="$1" vip="$2"
  run_lb "$host" "sudo vppctl show lb vips verbose" 2>/dev/null | awk -v vip="$vip" '
    /^ ip[46]-/ {
      found = (index($0, vip) > 0 && $0 !~ / removed/)
      next
    }
    found { exit 0 }
    END { if (!found) exit 1 }
  '
}

route_has_vip() {
  local host="$1" vip="$2"
  run_lb "$host" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -q "${vip}/32"
}

vip_healthy() {
  local name="$1" ns="${2:-default}"
  kubectl get virtualip "$name" -n "$ns" -o json 2>/dev/null | python3 -c '
import json, sys
vip = json.load(sys.stdin)
gen = vip["metadata"].get("generation", 0)
st = vip.get("status", {})
if st.get("observedGeneration") != gen:
    sys.exit(1)
conds = {c.get("type"): c.get("status") for c in st.get("conditions", [])}
for t in ("Ready", "DataPlaneReady", "Serving", "RouteAdvertised", "ConfigInSync"):
    if conds.get(t) != "True":
        sys.exit(1)
total = st.get("totalBackends", 0)
healthy = st.get("healthyBackends", 0)
if total < 1 or healthy != total:
    sys.exit(1)
'
}

vip_absent() {
  local vip="$1" host
  for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
    if vpp_has_vip "$host" "$vip" || route_has_vip "$host" "$vip"; then
      return 1
    fi
  done
  return 0
}

vip_only_on() {
  local vip="$1"; shift
  local host
  for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
    if [[ " $* " == *" $host "* ]]; then
      if ! vpp_has_vip "$host" "$vip" || ! route_has_vip "$host" "$vip"; then
        return 1
      fi
    else
      if vpp_has_vip "$host" "$vip" || route_has_vip "$host" "$vip"; then
        return 1
      fi
    fi
  done
  return 0
}

cluster_active() {
  local name="$1"
  kubectl get lbcluster "$name" -o json 2>/dev/null | python3 -c '
import json, sys
c = json.load(sys.stdin)
st = c.get("status", {})
if not st.get("active"):
    sys.exit(1)
if st.get("readyNodes", 0) != st.get("totalNodes", 0) or st.get("totalNodes", 0) == 0:
    sys.exit(1)
'
}

wait_cluster_active() {
  local name="$1"
  wait_until "LBCluster ${name} active with ready nodes" "$TIMEOUT" cluster_active "$name"
}

wait_vip_healthy() {
  local name="$1" ns="${2:-default}"
  wait_until "VirtualIP ${ns}/${name} healthy" "$TIMEOUT" vip_healthy "$name" "$ns"
}

wait_vip_absent() {
  local vip="$1"
  wait_until "no VPP/FRR state for ${vip} on all LB nodes" "$TIMEOUT" vip_absent "$vip"
}

client_has_route() {
  local vip="$1"
  run_client "sudo vtysh -c 'show ip route ${vip}'" 2>/dev/null | grep -q "$vip"
}

client_bgp_lacks_route() {
  local vip="$1"
  ! run_client "sudo vtysh -c 'show ip bgp ${vip}'" 2>/dev/null | grep -q "65000"
}

internal_traffic_fails() {
  ! run_client "curl -sf --max-time 2 http://10.82.0.102/ >/dev/null"
}

apply_clusters() {
  cat <<'YAML' | kubectl apply -f - >/dev/null
apiVersion: arca.io/v1alpha1
kind: LBCluster
metadata:
  name: default
spec:
  nodes:
    - arcalb-lb01
    - arcalb-lb02
  allowedNamespaces:
    - default
  vipRanges:
    - 10.80.0.0/24
    - 10.82.0.0/24
---
apiVersion: arca.io/v1alpha1
kind: LBCluster
metadata:
  name: internal
spec:
  nodes:
    - arcalb-lb03
    - arcalb-lb04
  allowedNamespaces:
    - default
  vipRanges:
    - 10.82.0.0/24
YAML
}

vip_manifest() {
  local name="$1" address="$2" cluster="$3" backend2="${4:-10.80.0.12}" weight="${5:-1}"
  cat <<EOF
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: ${name}
  namespace: default
  labels:
    arcalb-perf: multicluster
spec:
  clusterRef: ${cluster}
  address: ${address}
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: 10.80.0.11
      weight: ${weight}
    - address: ${backend2}
      weight: 1
  healthCheck:
    type: http
    intervalSeconds: 2
    timeoutSeconds: 1
    riseCount: 1
    fallCount: 2
    http:
      port: 80
      path: /healthz
      method: GET
      expectedCodes: [200]
EOF
}

cleanup() {
  set +e
  kubectl delete virtualips -l arcalb-perf=multicluster --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete virtualip migration-source migration-destination placement-unknown placement-ns placement-range placement-conflict -n default --ignore-not-found --wait=false >/dev/null 2>&1
  kubectl delete namespace other --ignore-not-found --wait=false >/dev/null 2>&1
  run_lb "$LB3" "systemctl is-active --quiet k3s-agent || sudo systemctl start k3s-agent; systemctl is-active --quiet frr || sudo systemctl start frr; systemctl is-active --quiet vpp || sudo systemctl start vpp" >/dev/null 2>&1
  run_lb "$LB4" "systemctl is-active --quiet k3s-agent || sudo systemctl start k3s-agent; systemctl is-active --quiet frr || sudo systemctl start frr; systemctl is-active --quiet vpp || sudo systemctl start vpp" >/dev/null 2>&1
  run_client "sudo ip route del 10.82.0.102/32" >/dev/null 2>&1 || true
}
trap cleanup EXIT

log "creating LBCluster default (lb01/lb02) and internal (lb03/lb04)"
apply_clusters
wait_cluster_active default
wait_cluster_active internal
kubectl get lbclusters

log "existing default-cluster VIPs remain healthy"
wait_vip_healthy web-vip
wait_vip_healthy web-vip-gre4

log "concurrent create/update/delete across both clusters (${VIP_COUNT} VIPs per cluster)"
work="$(mktemp -d)"
trap 'rm -rf "$work"; cleanup' EXIT
for i in $(seq 1 "$VIP_COUNT"); do
  vip_manifest "mc-default-$i" "10.80.0.$((120 + i))" default >"$work/default-$i.yaml"
  vip_manifest "mc-internal-$i" "10.82.0.$((120 + i))" internal >"$work/internal-$i.yaml"
done

log "create phase"
( for i in $(seq 1 "$VIP_COUNT"); do kubectl apply -f "$work/default-$i.yaml" >/dev/null; done ) &
pid_default=$!
( for i in $(seq 1 "$VIP_COUNT"); do kubectl apply -f "$work/internal-$i.yaml" >/dev/null; done ) &
pid_internal=$!
wait "$pid_default" "$pid_internal"
for i in $(seq 1 "$VIP_COUNT"); do
  wait_vip_healthy "mc-default-$i"
  wait_vip_healthy "mc-internal-$i"
  wait_until "mc-default-$i only on default nodes" 30 vip_only_on "10.80.0.$((120 + i))" "$LB1" "$LB2"
  wait_until "mc-internal-$i only on internal nodes" 30 vip_only_on "10.82.0.$((120 + i))" "$LB3" "$LB4"
done

log "update phase"
for i in $(seq 1 "$VIP_COUNT"); do
  vip_manifest "mc-default-$i" "10.80.0.$((120 + i))" default 10.80.0.12 2 >"$work/default-$i.yaml"
  vip_manifest "mc-internal-$i" "10.82.0.$((120 + i))" internal 10.80.0.12 2 >"$work/internal-$i.yaml"
done
( for i in $(seq 1 "$VIP_COUNT"); do kubectl apply -f "$work/default-$i.yaml" >/dev/null; done ) &
pid_default=$!
( for i in $(seq 1 "$VIP_COUNT"); do kubectl apply -f "$work/internal-$i.yaml" >/dev/null; done ) &
pid_internal=$!
wait "$pid_default" "$pid_internal"
for i in $(seq 1 "$VIP_COUNT"); do
  wait_vip_healthy "mc-default-$i"
  wait_vip_healthy "mc-internal-$i"
done

log "delete phase"
( for i in $(seq 1 "$VIP_COUNT"); do kubectl delete -f "$work/default-$i.yaml" --wait=false >/dev/null; done ) &
pid_default=$!
( for i in $(seq 1 "$VIP_COUNT"); do kubectl delete -f "$work/internal-$i.yaml" --wait=false >/dev/null; done ) &
pid_internal=$!
wait "$pid_default" "$pid_internal"
for i in $(seq 1 "$VIP_COUNT"); do
  wait_vip_absent "10.80.0.$((120 + i))"
  wait_vip_absent "10.82.0.$((120 + i))"
done
echo "    PASS: concurrent create/update/delete isolated to owning clusters"

log "traffic and routes for default and internal VIPs"
vip_manifest internal-gre4 10.82.0.102 internal | kubectl apply -f - >/dev/null
wait_vip_healthy internal-gre4
wait_until "internal VIP route only on lb03/lb04" 60 vip_only_on 10.82.0.102 "$LB3" "$LB4"
wait_until "default VIP route only on lb01/lb02" 60 vip_only_on 10.80.0.102 "$LB1" "$LB2"
wait_until "client has BGP route to internal VIP" 60 client_has_route 10.82.0.102
# The lab peers BGP over the management network, so install the data-plane ECMP
# route to the internal LB VPP addresses explicitly (same pattern as 10.80.0.102).
run_client "sudo ip route replace 10.82.0.102/32 nexthop via 10.80.0.23 dev ens19 nexthop via 10.80.0.24 dev ens19"
wait_until "client HTTP through 10.80.0.102" 60 run_client "curl -sf --max-time 3 http://10.80.0.102/ >/dev/null"
wait_until "client HTTP through 10.82.0.102" 60 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null"
echo "    PASS: default and internal traffic/routes are healthy and isolated"

log "reject invalid placement (controller status; webhook disabled in lab)"
kubectl create namespace other >/dev/null 2>&1 || true
vip_manifest placement-unknown 10.83.0.10 missing | kubectl apply -f - >/dev/null
vip_manifest placement-ns 10.82.0.10 internal | sed 's/namespace: default/namespace: other/' | kubectl apply -f - >/dev/null
vip_manifest placement-range 10.83.0.11 internal | kubectl apply -f - >/dev/null
vip_manifest placement-conflict 10.82.0.102 default | kubectl apply -f - >/dev/null
wait_until "unknown cluster rejected" 30 bash -c "[ \"\$(kubectl get virtualip placement-unknown -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].reason}')\" = UnknownCluster ]"
wait_until "unauthorized namespace rejected" 30 bash -c "[ \"\$(kubectl get virtualip placement-ns -n other -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].reason}')\" = NamespaceNotAllowed ]"
wait_until "out-of-range address rejected" 30 bash -c "[ \"\$(kubectl get virtualip placement-range -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].reason}')\" = AddressOutOfRange ]"
wait_until "cross-cluster address conflict rejected" 30 bash -c "[ \"\$(kubectl get virtualip placement-conflict -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].reason}')\" = AddressConflict ]"
for vip in 10.83.0.10 10.83.0.11; do
  for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
    if vpp_has_vip "$host" "$vip" || route_has_vip "$host" "$vip"; then
      echo "error: invalid VIP ${vip} programmed on ${host}" >&2
      exit 1
    fi
  done
done
kubectl delete virtualip placement-unknown placement-range placement-conflict --ignore-not-found >/dev/null 2>&1 || true
kubectl delete virtualip placement-ns -n other --ignore-not-found >/dev/null 2>&1 || true
kubectl delete namespace other --ignore-not-found >/dev/null 2>&1 || true
echo "    PASS: invalid placements are rejected without dataplane programming"

log "direct clusterRef reassignment is rejected"
if kubectl patch virtualip internal-gre4 --type=merge -p '{"spec":{"clusterRef":"default"}}' >/tmp/mc-patch.out 2>&1; then
  echo "error: clusterRef patch unexpectedly succeeded" >&2
  exit 1
fi
if ! grep -qiE "immutable|clusterRef" /tmp/mc-patch.out; then
  cat /tmp/mc-patch.out >&2
  echo "error: clusterRef patch was not rejected for immutability" >&2
  exit 1
fi
echo "    PASS: clusterRef is immutable"

log "migration: withdraw/cleanup in source cluster before advertising in destination"
vip_manifest migration-source 10.82.0.150 default | kubectl apply -f - >/dev/null
wait_vip_healthy migration-source
wait_until "migration source only on default nodes" 60 vip_only_on 10.82.0.150 "$LB1" "$LB2"
kubectl delete virtualip migration-source --wait=false >/dev/null
wait_vip_absent 10.82.0.150
vip_manifest migration-destination 10.82.0.150 internal | kubectl apply -f - >/dev/null
wait_vip_healthy migration-destination
wait_until "migration destination only on internal nodes" 60 vip_only_on 10.82.0.150 "$LB3" "$LB4"
kubectl delete virtualip migration-destination --wait=false >/dev/null
wait_vip_absent 10.82.0.150
echo "    PASS: migration withdrew source routes/VPP before advertising destination"

log "total internal cluster failure: default traffic/routes/status stay healthy"
for host in "$LB3" "$LB4"; do
  run_lb "$host" "sudo systemctl stop frr k3s-agent vpp" >/dev/null
done
wait_until "internal VIP route withdrawn from client BGP" 60 client_bgp_lacks_route 10.82.0.102
wait_until "internal VIP traffic fails during outage" 30 internal_traffic_fails
sleep 10
wait_until "default VIP traffic during internal outage" 30 run_client "curl -sf --max-time 3 http://10.80.0.102/ >/dev/null"
wait_vip_healthy web-vip-gre4
wait_until "default VIP routes remain on lb01/lb02" 30 vip_only_on 10.80.0.102 "$LB1" "$LB2"
wait_cluster_active default
echo "    PASS: default cluster unaffected by total internal failure"

log "internal cluster recovery restores routes, traffic and status"
for host in "$LB3" "$LB4"; do
  run_lb "$host" "sudo systemctl start vpp frr k3s-agent" >/dev/null
done
wait_until "lb03 Agent pod ready" 180 bash -c "kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector spec.nodeName=arcalb-lb03 -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -q true"
wait_until "lb04 Agent pod ready" 180 bash -c "kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --field-selector spec.nodeName=arcalb-lb04 -o jsonpath='{.items[0].status.containerStatuses[0].ready}' | grep -q true"
wait_cluster_active internal
wait_vip_healthy internal-gre4
wait_until "internal VIP route restored only on internal nodes" 90 vip_only_on 10.82.0.102 "$LB3" "$LB4"
wait_until "client HTTP through internal VIP after recovery" 90 run_client "curl -sf --max-time 3 http://10.82.0.102/ >/dev/null"
wait_until "default VIP still healthy after internal recovery" 30 vip_healthy web-vip-gre4
echo "    PASS: internal recovery restored traffic/routes/status without affecting default"

log "reject deletion of in-use LBCluster"
kubectl delete lbcluster internal --wait=false >/dev/null 2>&1 || true
sleep 3
if ! kubectl get lbcluster internal >/dev/null 2>&1; then
  echo "error: in-use LBCluster internal was deleted" >&2
  exit 1
fi
if ! kubectl get lbcluster internal -o jsonpath='{.metadata.deletionTimestamp}' | grep -q .; then
  echo "error: expected deletionTimestamp on in-use LBCluster" >&2
  exit 1
fi
wait_vip_healthy internal-gre4
echo "    PASS: in-use LBCluster deletion is blocked by finalizer"
kubectl delete virtualip internal-gre4 --wait=false >/dev/null
wait_vip_absent 10.82.0.102
wait_until "LBCluster internal deleted after VIPs removed" 60 bash -c "! kubectl get lbcluster internal >/dev/null 2>&1"
echo "    PASS: unused LBCluster deletion completes"

log "all Proxmox multi-cluster tests passed"
