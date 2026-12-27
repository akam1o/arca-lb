#!/usr/bin/env bash
# v0.23.0 sequential Helm upgrade/rollback compatibility test from v0.12.0.
# Uses the existing Proxmox lab cluster A (k3s) and its default LBCluster/VIPs,
# stops the original CRD-source workloads, installs Helm release v0.12.0, then
# upgrades sequentially through each release to v0.23.0-rc1. At every step it
# rolls back to the previous release and verifies CRD/VIP retention, routes and
# traffic continuity, then returns to the new release for the next step.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
LEGACY_IMAGE_TAG="${LEGACY_IMAGE_TAG:-v0.15.0-lab}"
NEW_IMAGE_TAG="${NEW_IMAGE_TAG:-v0.23.0-rc1}"
PROXMOX_HOST="${PROXMOX_HOST:-192.168.1.11}"
CP="${CP:-192.168.1.41}"
LB1="${LB1:-192.168.1.42}"
LB2="${LB2:-192.168.1.43}"
LB3="${LB3:-192.168.1.47}"
LB4="${LB4:-192.168.1.48}"
CLIENT="${CLIENT:-192.168.1.46}"
SSH_USER="${SSH_USER:-ubuntu}"
HELM_BIN="${HELM_BIN:-helm}"
KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
KEEP_LAB="${KEEP_LAB:-0}"
SSH_OPTS=(-o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10)
VERSIONS=(v0.12.0 v0.13.0 v0.14.0 v0.15.0 v0.16.0 v0.17.0 v0.18.0 v0.19.0 v0.20.0 v0.21.0 v0.22.0 "$NEW_IMAGE_TAG")

WORK="$(mktemp -d)"
KUBECONFIG_A="$WORK/kubeconfig-a"
log() { echo "==> $*"; }
fail() { echo "error: $*" >&2; exit 1; }
ssh_vm() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$@"; }
ssh_vm_cmd() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" "$*"; }
ssh_vm_root() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' -- "$@"; }
ssh_vm_root_cmd() { local host="$1"; shift; ssh "${SSH_OPTS[@]}" "${SSH_USER}@${host}" 'sudo bash -s' <<<"$*"; }
ssh_cp() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CP}" "$@"; }
kubectl_a() { "$KUBECTL_BIN" --kubeconfig "$KUBECONFIG_A" "$@"; }
helm_a() { KUBECONFIG="$KUBECONFIG_A" "$HELM_BIN" "$@"; }

wait_until() {
  local description="$1" timeout="$2"; shift 2
  local start; start=$(date +%s)
  while true; do
    if "$@"; then echo "    PASS: $description ($(( $(date +%s) - start ))s)"; return 0; fi
    if [ $(( $(date +%s) - start )) -ge "$timeout" ]; then fail "timeout waiting for $description (${timeout}s)"; fi
    sleep 1
  done
}

cleanup() {
  local code=$?
  set +e
  if [ "$KEEP_LAB" != "1" ]; then
    echo "==> cleanup: restoring cluster A original CRD-source workloads"
    if [ -f "$KUBECONFIG_A" ]; then
      helm_a uninstall arca-lb -n arca-lb-system >/dev/null 2>&1 || true
      kubectl_a delete deployment arca-lb-operator -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
      kubectl_a delete daemonset arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
      kubectl_a apply -f "$ROOT/config/crd/bases/" >/dev/null 2>&1 || true
      kubectl_a apply -f "$ROOT/config/rbac/" >/dev/null 2>&1 || true
      sed "s|image: arcalb-operator:latest|image: arcalb-operator:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" "$ROOT/config/manager/manager.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
      sed "s|image: arcalb-agent:latest|image: arcalb-agent:${LEGACY_IMAGE_TAG}\n          imagePullPolicy: IfNotPresent|" "$ROOT/config/agent/daemonset.yaml" | kubectl_a apply -f - >/dev/null 2>&1 || true
      for _ in $(seq 1 90); do
        ready=$(kubectl_a get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --no-headers 2>/dev/null | grep -c ' Running ' || true)
        [ "$ready" -ge 4 ] && break
        sleep 2
      done
    fi
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" 'pkill -f /tmp/arcalb-probe.sh >/dev/null 2>&1 || true; rm -f /tmp/arcalb-probe.sh /tmp/arcalb-probe.log /tmp/arcalb-probe.pid' >/dev/null 2>&1 || true
    ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT

workloads_ready() {
  local dep_desired dep_avail ds_desired ds_avail
  dep_desired=$(kubectl_a -n arca-lb-system get deploy arca-lb-operator -o jsonpath='{.spec.replicas}' 2>/dev/null || true)
  dep_avail=$(kubectl_a -n arca-lb-system get deploy arca-lb-operator -o jsonpath='{.status.availableReplicas}' 2>/dev/null || true)
  ds_desired=$(kubectl_a -n arca-lb-system get ds arca-lb-agent -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null || true)
  ds_avail=$(kubectl_a -n arca-lb-system get ds arca-lb-agent -o jsonpath='{.status.numberAvailable}' 2>/dev/null || true)
  [ -n "$dep_desired" ] && [ "$dep_desired" != "0" ] && [ "$dep_avail" = "$dep_desired" ] && [ -n "$ds_desired" ] && [ "$ds_desired" != "0" ] && [ "$ds_avail" = "$ds_desired" ]
}
client_curl_ok() { ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "curl -sf --max-time 3 http://10.80.0.102/ >/dev/null"; }
vpp_has_vip() {
  ssh_vm "$1" "sudo vppctl show lb vips verbose" 2>/dev/null | awk -v vip="$2" '
    /^ ip[46]-/ { found = (index($0, vip) > 0 && $0 !~ /removed/); next }
    found { exit 0 }
    END { if (!found) exit 1 }
  '
}
route_has_vip() { ssh_vm "$1" "sudo vtysh -c 'show ip route'" 2>/dev/null | grep -q "${2}/32"; }

VIP_UID=""
CLUSTER_UID=""

check_retention() {
  local label="$1"
  [ "$(kubectl_a get vip web-vip-gre4 -o jsonpath='{.metadata.uid}')" = "$VIP_UID" ] || fail "${label}: VirtualIP UID changed"
  [ "$(kubectl_a get lbcluster default -o jsonpath='{.metadata.uid}')" = "$CLUSTER_UID" ] || fail "${label}: LBCluster UID changed"
  kubectl_a get crd virtualips.arca.io lbclusters.arca.io >/dev/null || fail "${label}: CRDs missing"
  vpp_has_vip "$LB1" 10.80.0.102 || fail "${label}: lb01 VPP missing VIP"
  vpp_has_vip "$LB2" 10.80.0.102 || fail "${label}: lb02 VPP missing VIP"
  route_has_vip "$LB1" 10.80.0.102 || fail "${label}: lb01 FRR route missing"
  route_has_vip "$LB2" 10.80.0.102 || fail "${label}: lb02 FRR route missing"
}

probe_start() {
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" 'rm -f /tmp/arcalb-probe.log; nohup bash /tmp/arcalb-probe.sh >/tmp/arcalb-probe.log 2>&1 & echo $! >/tmp/arcalb-probe.pid'
}
probe_stop() {
  local label="$1"
  ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" 'kill $(cat /tmp/arcalb-probe.pid) 2>/dev/null || true; sleep 0.3; cat /tmp/arcalb-probe.log' >"$WORK/probe-${label}.log" 2>&1 || true
  python3 - "$WORK/probe-${label}.log" "$label" <<'PY' | tee -a "$WORK/probe-summary.log"
import sys
path, label = sys.argv[1], sys.argv[2]
rows = []
for line in open(path):
    parts = line.split()
    if len(parts) == 2 and parts[1] in ("ok", "fail"):
        rows.append((int(parts[0]), parts[1] == "ok"))
failures = sum(1 for _, ok in rows if not ok)
max_gap = 0
last_ok = None
first_fail = None
for ts, ok in rows:
    if ok:
        if first_fail is not None and last_ok is not None:
            max_gap = max(max_gap, (ts - last_ok) / 1e6)
        first_fail = None
        last_ok = ts
    else:
        if first_fail is None:
            first_fail = ts
if first_fail is not None and last_ok is not None:
    max_gap = max(max_gap, (rows[-1][0] - last_ok) / 1e6)
print(f"    PROBE {label}: samples={len(rows)} failures={failures} max_gap_ms={max_gap:.0f}")
PY
}

chart_for() {
  local ver="$1"
  if [ "$ver" = "$NEW_IMAGE_TAG" ]; then
    echo "$ROOT/deploy/helm/arca-lb"
    return
  fi
  local dir="$WORK/charts/$ver"
  mkdir -p "$dir"
  git -C "$ROOT" archive "$ver" deploy/helm/arca-lb | tar -x -C "$dir"
  echo "$dir/deploy/helm/arca-lb"
}

image_repo_for() {
  if [ "$1" = "$NEW_IMAGE_TAG" ]; then echo "arcalb"; else echo "ghcr.io/akam1o/arca-lb"; fi
}

helm_upgrade_to() {
  local ver="$1"
  local chart repo tag
  chart="$(chart_for "$ver")"
  repo="$(image_repo_for "$ver")"
  tag="$ver"
  log "Helm upgrade/install -> ${ver}"
  probe_start
  helm_a upgrade --install arca-lb "$chart" -n arca-lb-system --skip-crds \
    --set operator.image.repository="${repo}-operator" \
    --set operator.image.tag="$tag" \
    --set operator.image.pullPolicy=IfNotPresent \
    --set agent.image.repository="${repo}-agent" \
    --set agent.image.tag="$tag" \
    --set agent.image.pullPolicy=IfNotPresent \
    --wait --timeout 4m >/dev/null
  wait_until "${ver} workloads ready" 240 workloads_ready
  wait_until "${ver} traffic ready" 180 client_curl_ok
  check_retention "$ver"
  probe_stop "upgrade-${ver}"
  echo "    PASS: ${ver} retained CRDs, VIP/LBCluster UIDs, routes and traffic"
}

helm_rollback_previous() {
  local label="$1"
  log "Helm rollback -> previous revision (${label})"
  probe_start
  helm_a rollback arca-lb -n arca-lb-system --wait --timeout 4m >/dev/null
  wait_until "${label} rollback workloads ready" 240 workloads_ready
  wait_until "${label} rollback traffic ready" 180 client_curl_ok
  check_retention "${label}-rollback"
  probe_stop "rollback-${label}"
  echo "    PASS: rollback from ${label} retained CRDs, VIP/LBCluster UIDs, routes and traffic"
}

build_new_images() {
  log "building local Operator/Agent images ${NEW_IMAGE_TAG} on ${CP}"
  local src="$WORK/src.tar.gz"
  COPYFILE_DISABLE=1 tar --no-xattrs --exclude=.git --exclude=.gocache --exclude=.gomodcache --exclude=.gotmp --exclude=bin --exclude=dist --exclude='octavia-driver/.venv' -czf "$src" -C "$ROOT" .
  scp "${SSH_OPTS[@]}" "$src" "${SSH_USER}@${CP}:/tmp/arcalb-v023-upgrade-src.tar.gz"
  ssh_vm_root "$CP" "$NEW_IMAGE_TAG" <<'BUILD'
set -e
tag=$1
src="$(mktemp -d /tmp/arcalb-v023-upgrade-src.XXXXXX)"
tar --no-same-owner -xzf /tmp/arcalb-v023-upgrade-src.tar.gz -C "$src"
cd "$src"
docker build -f deploy/docker/Dockerfile.operator -t "arcalb-operator:${tag}" . >/dev/null
docker build -f deploy/docker/Dockerfile.agent -t "arcalb-agent:${tag}" . >/dev/null
docker save "arcalb-operator:${tag}" "arcalb-agent:${tag}" | gzip >/tmp/arcalb-v023-images.tar.gz
rm -rf "$src"
BUILD
  for host in "$CP" "$LB1" "$LB2" "$LB3" "$LB4"; do
    if [ "$host" = "$CP" ]; then
      ssh_vm_root_cmd "$CP" 'k3s ctr images import /tmp/arcalb-v023-images.tar.gz >/dev/null' >/dev/null
    else
      scp "${SSH_OPTS[@]}" "${SSH_USER}@${CP}:/tmp/arcalb-v023-images.tar.gz" "${SSH_USER}@${host}:/tmp/arcalb-v023-images.tar.gz"
      ssh_vm_root_cmd "$host" 'k3s ctr images import /tmp/arcalb-v023-images.tar.gz >/dev/null' >/dev/null
    fi
  done
}

log "collecting cluster A kubeconfig and preparing probe"
ssh_cp 'sudo cat /etc/rancher/k3s/k3s.yaml' | sed "s|https://127.0.0.1:6443|https://${CP}:6443|" >"$KUBECONFIG_A"
wait_until "cluster A nodes ready" 60 bash -c "'$KUBECTL_BIN' --kubeconfig '$KUBECONFIG_A' get nodes --no-headers | grep -c ' Ready ' | grep -q '^[3-9]'"
cat >"$WORK/probe.sh" <<'PROBE'
#!/usr/bin/env bash
while true; do
  ts=$(date +%s%N)
  if curl -sf --max-time 1 http://10.80.0.102/ >/dev/null; then echo "$ts ok"; else echo "$ts fail"; fi
  sleep 0.2
done
PROBE
scp "${SSH_OPTS[@]}" "$WORK/probe.sh" "${SSH_USER}@${CLIENT}:/tmp/arcalb-probe.sh"
VIP_UID="$(kubectl_a get vip web-vip-gre4 -o jsonpath='{.metadata.uid}')"
CLUSTER_UID="$(kubectl_a get lbcluster default -o jsonpath='{.metadata.uid}')"
[ -n "$VIP_UID" ] && [ -n "$CLUSTER_UID" ] || fail "existing VIP/LBCluster not found"

log "stopping original CRD-source workloads (keeping CRDs and VIPs)"
kubectl_a delete daemonset arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete deployment arca-lb-operator -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-agent -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
kubectl_a wait --for=delete pod -l app.kubernetes.io/name=arca-lb-operator -n arca-lb-system --timeout=60s >/dev/null 2>&1 || true
kubectl_a delete configmap arca-lb-agent-config -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete serviceaccount arca-lb-operator arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete serviceaccount arca-lb-operator arca-lb-agent -n arca-lb-system --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete clusterrolebinding arca-lb-operator arca-lb-agent --ignore-not-found >/dev/null 2>&1 || true
kubectl_a delete clusterrole arca-lb-operator arca-lb-agent --ignore-not-found >/dev/null 2>&1 || true
for host in "$LB1" "$LB2" "$LB3" "$LB4"; do
  ssh_vm_root_cmd "$host" 'pkill -f "^/app/arcalb-agent" >/dev/null 2>&1 || true; for _ in $(seq 1 20); do ss -ltn 2>/dev/null | grep -q ":9090 " || break; sleep 1; done' >/dev/null 2>&1 || true
done
ssh "${SSH_OPTS[@]}" "${SSH_USER}@${CLIENT}" "sudo ip route replace 10.80.0.102/32 nexthop via 10.80.0.21 dev ens19 nexthop via 10.80.0.22 dev ens19" >/dev/null
build_new_images

helm_upgrade_to "${VERSIONS[0]}"
for ((i=1; i<${#VERSIONS[@]}; i++)); do
  prev="${VERSIONS[$((i-1))]}"
  next="${VERSIONS[$i]}"
  helm_upgrade_to "$next"
  helm_rollback_previous "$next"
  # Return to the new release before the next sequential step.
  log "re-applying ${next} after rollback verification"
  probe_start
  local_chart="$(chart_for "$next")"
  repo="$(image_repo_for "$next")"
  helm_a upgrade arca-lb "$local_chart" -n arca-lb-system --skip-crds \
    --set operator.image.repository="${repo}-operator" \
    --set operator.image.tag="$next" \
    --set operator.image.pullPolicy=IfNotPresent \
    --set agent.image.repository="${repo}-agent" \
    --set agent.image.tag="$next" \
    --set agent.image.pullPolicy=IfNotPresent \
    --wait --timeout 4m >/dev/null
  wait_until "${next} re-applied workloads ready" 240 workloads_ready
  wait_until "${next} re-applied traffic ready" 180 client_curl_ok
  check_retention "${next}-reapply"
  probe_stop "reapply-${next}"
done

last_version="${VERSIONS[${#VERSIONS[@]}-1]}"
log "sequential Helm upgrade/rollback checks passed from ${VERSIONS[0]} through ${last_version}"
log "probe summary:"
cat "$WORK/probe-summary.log"
