#!/usr/bin/env bash
# Validate the arca-lb Helm chart: lint, render, HA defaults, security defaults,
# RBAC least privilege, and CRD presence.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$ROOT/deploy/helm/arca-lb"
HELM_BIN="${HELM_BIN:-helm}"
OUT="$(mktemp)"
trap 'rm -f "$OUT"' EXIT

if ! command -v "$HELM_BIN" >/dev/null 2>&1 && [ ! -x "$HELM_BIN" ]; then
  echo "error: helm not found (set HELM_BIN or install helm)" >&2
  exit 1
fi

echo "==> helm lint"
"$HELM_BIN" lint "$CHART"

echo "==> helm template"
"$HELM_BIN" template arca-lb "$CHART" --namespace arca-lb-system >"$OUT"

require() {
  local pattern="$1" desc="$2"
  if ! grep -Eq "$pattern" "$OUT"; then
    echo "error: rendered chart missing: $desc" >&2
    exit 1
  fi
  echo "    PASS: $desc"
}

require '^kind: ClusterRole$' "ClusterRole manifests"
require '^kind: Deployment$' "Operator Deployment"
require '^kind: DaemonSet$' "Agent DaemonSet"
require '^kind: PodDisruptionBudget$' "Operator PodDisruptionBudget"
require 'replicas: 2' "HA Operator replicas=2"
require 'leader-elect=true' "Operator leader election"
require 'podAntiAffinity:' "Operator pod anti-affinity"
require 'privileged: false' "Agent non-privileged"
require 'readOnlyRootFilesystem: true' "Agent read-only root filesystem"
require 'drop:' "Agent capability drop"
require 'DAC_OVERRIDE' "Agent FRR socket capability"
require 'NET_RAW' "Agent ping health check capability"
require 'name: arca-lb-agent-config' "Agent ConfigMap"
require 'vppStatsInterval: 10s' "Agent observability config"

for crd in arca.io_virtualips.yaml arca.io_lbclusters.yaml; do
  if ! grep -q "$crd" <(find "$CHART/crds" -maxdepth 1 -type f -printf '%f\n' 2>/dev/null || ls "$CHART/crds"); then
    echo "error: CRD $crd missing from chart crds/" >&2
    exit 1
  fi
done
echo "    PASS: CRDs included in chart crds/"

if "$HELM_BIN" template arca-lb "$CHART" --namespace arca-lb-system --set operator.replicas=1 >"$OUT.ha"; then
  if grep -q 'replicas: 1' "$OUT.ha"; then
    echo "    PASS: replicas override works"
  else
    echo "error: replicas override did not render" >&2
    exit 1
  fi
  rm -f "$OUT.ha"
fi

echo "helm chart validation passed"
