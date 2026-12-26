#!/usr/bin/env bash
# Collect an arca-lb diagnostic bundle using kubectl only.
# Usage: scripts/collect-diagnostics.sh [output.tar.gz]
set -euo pipefail

OUT="${1:-arcalb-diagnostics-$(date -u +%Y%m%dT%H%M%SZ).tar.gz}"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$TMP/operator" "$TMP/agents" "$TMP/vips" "$TMP/events" "$TMP/metrics"

command -v kubectl >/dev/null 2>&1 || { echo "error: kubectl is required" >&2; exit 1; }

echo "==> collecting cluster and node state"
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

tar -czf "$OUT" -C "$TMP" .
echo "diagnostic bundle written to $OUT"
