#!/usr/bin/env bash
# v0.27.0 candidate-artifact quickstart smoke test on kind.
#
# Builds the candidate Helm chart and Octavia wheel, installs the chart from
# the packaged .tgz with locally loaded candidate images, creates a VirtualIP,
# waits for Ready/Serving/RouteAdvertised, deletes it, and verifies the wheel.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER="${KIND_CLUSTER:-arcalb-quickstart}"
VERSION="${VERSION:-v0.27.0-rc1}"
TAG="${IMAGE_TAG:-$VERSION}"
PLATFORM="${IMAGE_PLATFORM:-linux/amd64}"
HELM_BIN="${HELM_BIN:-helm}"
KIND_BIN="${KIND_BIN:-kind}"
KEEP_CLUSTER="${KEEP_CLUSTER:-0}"
WORK="$(mktemp -d)"
CREATED=0

cleanup() {
  set +e
  if [ "$CREATED" = "1" ] && [ "$KEEP_CLUSTER" != "1" ]; then
    "$KIND_BIN" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

for tool in "$KIND_BIN" kubectl docker; do
  command -v "$tool" >/dev/null 2>&1 || { echo "error: $tool is required" >&2; exit 1; }
done
[ -x "$HELM_BIN" ] || command -v "$HELM_BIN" >/dev/null 2>&1 || { echo "error: helm is required" >&2; exit 1; }

echo "==> building candidate images ($PLATFORM, tag $TAG)"
docker build --platform "$PLATFORM" -f "$ROOT/deploy/docker/Dockerfile.operator" \
  -t "ghcr.io/akam1o/arca-lb-operator:$TAG" "$ROOT" >/dev/null
docker build --platform "$PLATFORM" -f "$ROOT/deploy/docker/Dockerfile.agent" \
  -t "ghcr.io/akam1o/arca-lb-agent:$TAG" "$ROOT" >/dev/null

echo "==> packaging candidate Helm chart"
CHART_VERSION="${VERSION#v}"
"$HELM_BIN" package "$ROOT/deploy/helm/arca-lb" --version "$CHART_VERSION" --app-version "$VERSION" --destination "$WORK" >/dev/null
CHART="$WORK/arca-lb-$CHART_VERSION.tgz"
(cd "$WORK" && sha256sum "arca-lb-$CHART_VERSION.tgz" > "arca-lb-$CHART_VERSION.tgz.sha256")
(cd "$WORK" && sha256sum -c "arca-lb-$CHART_VERSION.tgz.sha256" >/dev/null)

echo "==> verifying versioned Octavia wheel"
mkdir -p "$WORK/octavia"
(cd "$ROOT/octavia-driver" && uv build --out-dir "$WORK/octavia" >/dev/null)
WHEEL=$(ls "$WORK"/octavia/*.whl | head -n1)
python3 - "$WHEEL" <<'PY'
import sys, zipfile
wheel = sys.argv[1]
with zipfile.ZipFile(wheel) as zf:
    names = zf.namelist()
    assert "octavia_arca_driver/driver.py" in names, names
    assert any(n.endswith("METADATA") for n in names)
print("octavia wheel verified:", wheel)
PY

echo "==> creating kind cluster $CLUSTER"
if ! "$KIND_BIN" get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  "$KIND_BIN" create cluster --name "$CLUSTER" --wait 120s >/dev/null
  CREATED=1
else
  echo "error: kind cluster $CLUSTER already exists" >&2
  exit 1
fi
kubectl config use-context "kind-$CLUSTER" >/dev/null
"$KIND_BIN" load docker-image --name "$CLUSTER" \
  "ghcr.io/akam1o/arca-lb-operator:$TAG" "ghcr.io/akam1o/arca-lb-agent:$TAG" >/dev/null

echo "==> installing packaged candidate chart"
"$HELM_BIN" install arca-lb "$CHART" --namespace arca-lb-system --create-namespace \
  --set operator.image.tag="$TAG" --set operator.image.pullPolicy=Never \
  --set agent.image.tag="$TAG" --set agent.image.pullPolicy=Never \
  --set agent.config.dataplane.type=noop \
  --set agent.config.routing.enabled=false --set agent.config.routing.type=noop \
  --wait --timeout 180s >/dev/null
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=120s >/dev/null
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=120s >/dev/null

echo "==> creating first VirtualIP"
cat <<'YAML' | kubectl apply -f - >/dev/null
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: quickstart-vip
  namespace: default
spec:
  address: 192.0.2.100
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 192.0.2.11
      weight: 1
    - address: 192.0.2.12
      weight: 1
YAML
for condition in Ready DataPlaneReady Serving RouteAdvertised; do
  kubectl wait --for="condition=$condition" virtualip/quickstart-vip --timeout=60s >/dev/null
done
healthy="$(kubectl get virtualip quickstart-vip -o jsonpath='{.status.healthyBackends}')"
total="$(kubectl get virtualip quickstart-vip -o jsonpath='{.status.totalBackends}')"
[ "$healthy" = "2" ] && [ "$total" = "2" ] || { echo "error: VIP status $healthy/$total, want 2/2" >&2; exit 1; }

echo "==> deleting VirtualIP and verifying cleanup"
kubectl delete virtualip quickstart-vip --timeout=60s >/dev/null
if kubectl get virtualip quickstart-vip >/dev/null 2>&1; then
  echo "error: VirtualIP still exists after deletion" >&2
  exit 1
fi
echo "kind candidate quickstart passed"
