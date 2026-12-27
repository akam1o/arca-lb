#!/usr/bin/env bash
# Collect an arca-lb diagnostic bundle for Kubernetes and/or systemd deployments.
#
# Usage:
#   scripts/collect-diagnostics.sh [options] [output.tar.gz]
#
# Options:
#   --mode auto|kubernetes|systemd|all  Collection mode (default: auto)
#   --systemd-host HOST                 Systemd host (localhost or user@host); repeatable
#   --controller-endpoint HOST:PORT     Controller gRPC endpoint for local doctor/config checks
#   --controller-cert FILE              Management client certificate
#   --controller-key FILE               Management client key
#   --controller-ca FILE                Controller CA bundle
#   --arcalbctl PATH                    arcalbctl binary (default: arcalbctl)
#   --controller-config FILE            Local Controller config to validate
#   --agent-config FILE                 Local Agent config to validate
set -euo pipefail

OUT=""
MODE="auto"
SYSTEMD_HOSTS=()
CONTROLLER_ENDPOINT="${CONTROLLER_ENDPOINT:-}"
CONTROLLER_CERT="${CONTROLLER_CERT:-}"
CONTROLLER_KEY="${CONTROLLER_KEY:-}"
CONTROLLER_CA="${CONTROLLER_CA:-}"
ARCA_LBCTL="${ARCA_LBCTL:-arcalbctl}"
REMOTE_ARCA_LBCTL="${REMOTE_ARCA_LBCTL:-arcalbctl}"
CONTROLLER_CONFIG=""
AGENT_CONFIG=""

usage() {
  sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
}

while [ $# -gt 0 ]; do
  case "$1" in
    --mode) MODE="${2:-}"; shift 2 ;;
    --systemd-host) SYSTEMD_HOSTS+=("${2:-}"); shift 2 ;;
    --controller-endpoint) CONTROLLER_ENDPOINT="${2:-}"; shift 2 ;;
    --controller-cert) CONTROLLER_CERT="${2:-}"; shift 2 ;;
    --controller-key) CONTROLLER_KEY="${2:-}"; shift 2 ;;
    --controller-ca) CONTROLLER_CA="${2:-}"; shift 2 ;;
    --arcalbctl) ARCA_LBCTL="${2:-}"; shift 2 ;;
    --controller-config) CONTROLLER_CONFIG="${2:-}"; shift 2 ;;
    --agent-config) AGENT_CONFIG="${2:-}"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "error: unknown option $1" >&2; exit 1 ;;
    *)
      if [ -z "$OUT" ]; then OUT="$1"; else echo "error: unexpected argument $1" >&2; exit 1; fi
      shift
      ;;
  esac
done
OUT="${OUT:-arcalb-diagnostics-$(date -u +%Y%m%dT%H%M%SZ).tar.gz}"
case "$MODE" in
  auto|kubernetes|systemd|all) ;;
  *) echo "error: --mode must be auto, kubernetes, systemd or all" >&2; exit 1 ;;
esac

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/operator" "$TMP/agents" "$TMP/vips" "$TMP/events" "$TMP/metrics" "$TMP/systemd" "$TMP/controller"

k8s_available() {
  command -v kubectl >/dev/null 2>&1 && kubectl --request-timeout=5s get nodes >/dev/null 2>&1
}

systemd_local_available() {
  command -v systemctl >/dev/null 2>&1 || return 1
  systemctl cat arcalb-controller.service >/dev/null 2>&1 || \
    systemctl cat arcalb-agent.service >/dev/null 2>&1 || \
    [ -d /etc/arca-lb ]
}

DO_K8S=0
DO_SYSTEMD=0
case "$MODE" in
  kubernetes) DO_K8S=1 ;;
  systemd) DO_SYSTEMD=1 ;;
  all) DO_K8S=1; DO_SYSTEMD=1 ;;
  auto)
    if k8s_available; then DO_K8S=1; fi
    if [ "${#SYSTEMD_HOSTS[@]}" -gt 0 ] || systemd_local_available; then DO_SYSTEMD=1; fi
    ;;
esac
if [ "$DO_SYSTEMD" = "1" ] && [ "${#SYSTEMD_HOSTS[@]}" -eq 0 ]; then
  SYSTEMD_HOSTS=(localhost)
fi
if [ "$DO_K8S" = "0" ] && [ "$DO_SYSTEMD" = "0" ]; then
  echo "error: no Kubernetes cluster or systemd arca-lb deployment detected (use --mode/--systemd-host)" >&2
  exit 1
fi

redact_config() {
  awk '
    {
      line = $0
      if (match(line, /^[[:space:]]*[A-Za-z0-9_]+[[:space:]]*:/)) {
        key = line
        sub(/:.*/, "", key)
        gsub(/^[[:space:]]+/, "", key)
        gsub(/[[:space:]]+$/, "", key)
        lk = tolower(key)
        if (lk == "password" || lk == "passwd" || lk == "dsn" || lk == "token" || lk == "secret" || lk == "apikey" || lk == "api_key") {
          match(line, /^[[:space:]]*/)
          indent = substr(line, 1, RLENGTH)
          print indent key ": \"[REDACTED]\""
          next
        }
      }
      print line
    }
  ' "$1"
}

host_run() {
  local host="$1" script="$2"
  if [ "$host" = "localhost" ] || [ "$host" = "$(hostname)" ]; then
    if [ "$(id -u)" -eq 0 ]; then
      printf '%s\n' "$script" | bash -s
    else
      printf '%s\n' "$script" | sudo -n bash -s
    fi
  else
    printf '%s\n' "$script" | ssh -o BatchMode=yes -o StrictHostKeyChecking=no -o ConnectTimeout=10 "$host" \
      'if [ "$(id -u)" -eq 0 ]; then bash -s; else sudo -n bash -s; fi'
  fi
}

collect_kubernetes() {
  echo "==> collecting Kubernetes cluster and node state"
  kubectl get nodes -o wide >"$TMP/nodes.txt" 2>&1 || true
  kubectl get pods -n arca-lb-system -o wide >"$TMP/pods.txt" 2>&1 || true
  kubectl get deployment,daemonset -n arca-lb-system -o yaml >"$TMP/workloads.yaml" 2>&1 || true

  echo "==> collecting VirtualIP status and conditions"
  kubectl get virtualips -A -o yaml >"$TMP/vips/virtualips.yaml" 2>&1 || true
  for vip in $(kubectl get virtualips -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' 2>/dev/null); do
    ns="${vip%%/*}"
    name="${vip#*/}"
    kubectl describe virtualip "$name" -n "$ns" >"$TMP/vips/${ns}_${name}.describe.txt" 2>&1 || true
  done

  echo "==> collecting events"
  kubectl get events -A --sort-by=.lastTimestamp >"$TMP/events/events.txt" 2>&1 || true
  kubectl get events -A --field-selector involvedObject.kind=VirtualIP -o yaml >"$TMP/events/virtualip-events.yaml" 2>&1 || true

  echo "==> collecting operator logs"
  kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --tail=2000 --since=1h >"$TMP/operator/logs.txt" 2>&1 || true

  echo "==> collecting agent logs and metrics"
  for pod in $(kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
    node="$(kubectl get pod -n arca-lb-system "$pod" -o jsonpath='{.spec.nodeName}' 2>/dev/null || echo unknown)"
    kubectl logs -n arca-lb-system "$pod" --tail=2000 --since=1h >"$TMP/agents/${node}_${pod}.log" 2>&1 || true
    kubectl logs -n arca-lb-system "$pod" --previous --tail=500 >"$TMP/agents/${node}_${pod}.previous.log" 2>&1 || true
    kubectl exec -n arca-lb-system "$pod" -- wget -qO- http://127.0.0.1:9090/metrics >"$TMP/metrics/${node}_${pod}.prom" 2>/dev/null || true
  done
}

collect_systemd_host() {
  local host="$1"
  local safe; safe="$(printf '%s' "$host" | tr '@:/' '___')"
  local dir="$TMP/systemd/$safe"
  mkdir -p "$dir"
  echo "==> collecting systemd host $host"

  host_run "$host" 'hostname; date -u; uname -a; echo "--- addresses ---"; ip -br addr 2>/dev/null || true; echo "--- routes ---"; ip route 2>/dev/null || true' >"$dir/host.txt" 2>&1 || true

  host_run "$host" '
    for unit in arcalb-controller arcalb-controller-b arcalb-agent vpp frr k3s-agent; do
      echo "=== $unit ==="
      systemctl show "$unit" -p Id,LoadState,ActiveState,SubState,MainPID,NRestarts,ExecMainStatus,FragmentPath,ActiveEnterTimestamp,InactiveEnterTimestamp 2>&1 || true
      systemctl status "$unit" --no-pager 2>&1 | head -80 || true
    done
  ' >"$dir/units.txt" 2>&1 || true

  host_run "$host" '
    for unit in arcalb-controller arcalb-controller-b arcalb-agent vpp frr; do
      echo "=== $unit ==="
      journalctl -u "$unit" -n 2000 --since "1 hour ago" --no-pager 2>&1 || true
    done
  ' >"$dir/journal.txt" 2>&1 || true

  for cfg in /etc/arca-lb/controller.yaml /etc/arca-lb/controller-b.yaml /etc/arca-lb/agent.yaml; do
    local base; base="$(basename "$cfg")"
    if host_run "$host" "test -r '$cfg'" >/dev/null 2>&1; then
      host_run "$host" "cat '$cfg'" >"$dir/${base}.raw" 2>/dev/null || true
      if [ -s "$dir/${base}.raw" ]; then
        redact_config "$dir/${base}.raw" >"$dir/${base}"
      fi
      rm -f "$dir/${base}.raw"
    fi
  done

  host_run "$host" '
    echo "--- agent /status ---"
    curl -fsS --max-time 3 http://127.0.0.1:9090/status 2>&1 || true
    echo
    echo "--- agent /metrics ---"
    curl -fsS --max-time 3 http://127.0.0.1:9090/metrics 2>&1 || true
  ' >"$dir/agent-http.txt" 2>&1 || true

  host_run "$host" '
    for port in 19100 19101; do
      echo "--- controller metrics :$port ---"
      curl -fsS --max-time 3 "http://127.0.0.1:${port}/metrics" 2>&1 || true
      echo
    done
  ' >"$dir/controller-metrics.txt" 2>&1 || true

  host_run "$host" '
    if command -v vppctl >/dev/null 2>&1; then
      echo "=== vpp lb vips ==="
      vppctl show lb vips verbose 2>&1 || true
      echo "=== vpp interface ==="
      vppctl show interface 2>&1 || true
      echo "=== vpp errors ==="
      vppctl show errors 2>&1 || true
    fi
    if command -v vtysh >/dev/null 2>&1; then
      echo "=== frr routes ==="
      vtysh -c "show ip route" 2>&1 || true
      echo "=== frr bgp summary ==="
      vtysh -c "show bgp summary" 2>&1 || true
    fi
  ' >"$dir/dataplane.txt" 2>&1 || true

  if host_run "$host" "command -v '$REMOTE_ARCA_LBCTL' >/dev/null 2>&1" >/dev/null 2>&1; then
    for pair in "controller:/etc/arca-lb/controller.yaml" "controller-b:/etc/arca-lb/controller-b.yaml" "agent:/etc/arca-lb/agent.yaml"; do
      local name="${pair%%:*}" cfg="${pair#*:}"
      if host_run "$host" "test -r '$cfg'" >/dev/null 2>&1; then
        host_run "$host" "'$REMOTE_ARCA_LBCTL' config validate --${name%-b}-config '$cfg' 2>&1 || true" >"$dir/config-validate-${name}.json" 2>&1 || true
      fi
    done
    if host_run "$host" "test -r /etc/arca-lb/operator/client.crt && test -r /etc/arca-lb/operator/client.key && test -r /etc/arca-lb/operator/ca.crt" >/dev/null 2>&1; then
      host_run "$host" "'$REMOTE_ARCA_LBCTL' --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt doctor 2>&1 || true" >"$dir/doctor.json" 2>&1 || true
      host_run "$host" "'$REMOTE_ARCA_LBCTL' --endpoint 127.0.0.1:9443 --cert /etc/arca-lb/operator/client.crt --key /etc/arca-lb/operator/client.key --ca /etc/arca-lb/operator/ca.crt vip list --status 2>&1 || true" >"$dir/vip-status.json" 2>&1 || true
    fi
  fi
}

collect_systemd() {
  for host in "${SYSTEMD_HOSTS[@]}"; do
    collect_systemd_host "$host"
  done
}

collect_local_controller_tools() {
  if [ -n "$CONTROLLER_CONFIG" ] || [ -n "$AGENT_CONFIG" ]; then
    if ! command -v "$ARCA_LBCTL" >/dev/null 2>&1; then
      echo "error: $ARCA_LBCTL is required for --controller-config/--agent-config validation" >&2
      exit 1
    fi
    if [ -n "$CONTROLLER_CONFIG" ]; then
      "$ARCA_LBCTL" config validate --controller-config "$CONTROLLER_CONFIG" >"$TMP/controller/config-validate-controller.json" 2>&1 || true
    fi
    if [ -n "$AGENT_CONFIG" ]; then
      "$ARCA_LBCTL" config validate --agent-config "$AGENT_CONFIG" >"$TMP/controller/config-validate-agent.json" 2>&1 || true
    fi
  fi
  if [ -n "$CONTROLLER_ENDPOINT" ] && [ -n "$CONTROLLER_CERT" ] && [ -n "$CONTROLLER_KEY" ] && [ -n "$CONTROLLER_CA" ]; then
    if ! command -v "$ARCA_LBCTL" >/dev/null 2>&1; then
      echo "error: $ARCA_LBCTL is required for controller doctor checks" >&2
      exit 1
    fi
    "$ARCA_LBCTL" --endpoint "$CONTROLLER_ENDPOINT" --cert "$CONTROLLER_CERT" --key "$CONTROLLER_KEY" --ca "$CONTROLLER_CA" doctor >"$TMP/controller/doctor.json" 2>&1 || true
    "$ARCA_LBCTL" --endpoint "$CONTROLLER_ENDPOINT" --cert "$CONTROLLER_CERT" --key "$CONTROLLER_KEY" --ca "$CONTROLLER_CA" vip list --status >"$TMP/controller/vip-status.json" 2>&1 || true
  fi
}

if [ "$DO_K8S" = "1" ]; then
  command -v kubectl >/dev/null 2>&1 || { echo "error: kubectl is required for kubernetes diagnostics" >&2; exit 1; }
  collect_kubernetes
fi
if [ "$DO_SYSTEMD" = "1" ]; then
  collect_systemd
fi
collect_local_controller_tools

tar -czf "$OUT" -C "$TMP" .
echo "diagnostic bundle written to $OUT"
