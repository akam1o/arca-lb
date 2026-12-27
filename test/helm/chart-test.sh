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

echo "==> helm template (legacy v0.12.0 values compatibility)"
"$HELM_BIN" template arca-lb "$CHART" --namespace arca-lb-system \
  -f "$ROOT/test/helm/legacy-values-v0.12.yaml" >"$OUT.legacy"
grep -q 'image: ghcr.io/akam1o/arca-lb-operator:v0.12.0' "$OUT.legacy" || { echo "error: legacy operator image value not preserved" >&2; exit 1; }
grep -q 'image: ghcr.io/akam1o/arca-lb-agent:v0.12.0' "$OUT.legacy" || { echo "error: legacy agent image value not preserved" >&2; exit 1; }
grep -q 'name: arca-lb-agent-config' "$OUT.legacy" || { echo "error: legacy agent config missing" >&2; exit 1; }
echo "    PASS: legacy v0.12.0 Helm values still render"
rm -f "$OUT.legacy"

echo "==> helm template (remote Agent-only, Controller source)"
"$HELM_BIN" template arca-lb "$CHART" --namespace arca-lb-system \
  --set operator.enabled=false \
  --set agent.source=controller \
  --set agent.controller.endpoint=controller.example.test:9443 \
  --set agent.controller.targetRef=tokyo-k8s >"$OUT.remote"
if grep -Eq '^kind: Deployment$' "$OUT.remote"; then
  echo "error: Agent-only render includes Operator Deployment" >&2
  exit 1
fi
if grep -Eq '^kind: ClusterRole$' "$OUT.remote"; then
  echo "error: Controller-source Agent render includes Kubernetes ClusterRole" >&2
  exit 1
fi
if grep -Eq '^kind: PodDisruptionBudget$' "$OUT.remote"; then
  echo "error: Agent-only render includes Operator PodDisruptionBudget" >&2
  exit 1
fi
for pattern in \
  '^kind: DaemonSet$' \
  '^kind: ConfigMap$' \
  'name: arca-lb-agent-config' \
  'source: controller' \
  'targetRef: tokyo-k8s' \
  'endpoint: controller.example.test:9443' \
  'certFile: /etc/arca-lb/agent-certs/client.crt' \
  'statusFreshness: 30s' \
  'path: /etc/arca-lb/agent-certs' \
  'type: Directory' \
  'automountServiceAccountToken: false' \
  'mountPath: /etc/arca-lb/agent-certs'; do
  if ! grep -Eq "$pattern" "$OUT.remote"; then
    echo "error: Agent-only render missing: $pattern" >&2
    exit 1
  fi
done
echo "    PASS: Agent-only Controller-source render has no Operator or Kubernetes RBAC"
rm -f "$OUT.remote"

echo "helm chart validation passed"
