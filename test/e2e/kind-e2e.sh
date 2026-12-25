#!/usr/bin/env bash
# End-to-end smoke test for the v2 Operator + Agent on a kind cluster.
#
# This test exercises the CRD/Operator/Agent control loop without VPP or FRR by
# running the Agent with the noop data plane. It verifies VirtualIP creation,
# status conditions, backend updates, and deletion.
#
# Usage:
#   test/e2e/kind-e2e.sh
#
# Environment variables:
#   KIND_CLUSTER       kind cluster name (default: arcalb-e2e)
#   IMAGE_TAG          image tag used for locally built images (default: e2e)
#   IMAGE_PLATFORM     docker build platform (default: linux/amd64)
#   KEEP_CLUSTER       set to 1 to leave the kind cluster running (default: 0)
#   REUSE_CLUSTER      set to 1 to reuse an existing kind cluster (default: 0)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER="${KIND_CLUSTER:-arcalb-e2e}"
TAG="${IMAGE_TAG:-e2e}"
PLATFORM="${IMAGE_PLATFORM:-linux/amd64}"
KEEP_CLUSTER="${KEEP_CLUSTER:-0}"
REUSE_CLUSTER="${REUSE_CLUSTER:-0}"

for tool in kind kubectl docker; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "error: $tool is required" >&2
    exit 1
  fi
done

CREATED_CLUSTER=0
cleanup() {
  set +e
  kubectl delete -f "$ROOT/config/agent-no-frr/daemonset.yaml" --ignore-not-found >/dev/null 2>&1
  if [ "$CREATED_CLUSTER" = "1" ] && [ "$KEEP_CLUSTER" != "1" ]; then
    kind delete cluster --name "$CLUSTER" >/dev/null 2>&1
  fi
}
trap cleanup EXIT

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "==> creating kind cluster $CLUSTER"
  kind create cluster --name "$CLUSTER" --wait 120s
  CREATED_CLUSTER=1
elif [ "$REUSE_CLUSTER" != "1" ]; then
  echo "error: kind cluster $CLUSTER already exists (set REUSE_CLUSTER=1 to reuse it)" >&2
  exit 1
fi

kubectl config use-context "kind-$CLUSTER" >/dev/null

echo "==> building images ($PLATFORM)"
docker build --platform "$PLATFORM" -f "$ROOT/deploy/docker/Dockerfile.operator" \
  -t "arcalb-operator:$TAG" "$ROOT"
docker build --platform "$PLATFORM" -f "$ROOT/deploy/docker/Dockerfile.agent" \
  -t "arcalb-agent:$TAG" "$ROOT"
kind load docker-image --name "$CLUSTER" "arcalb-operator:$TAG" "arcalb-agent:$TAG"

echo "==> deploying CRD, RBAC, Operator, and noop Agent"
kubectl apply -f "$ROOT/config/crd/bases/"
kubectl apply -f "$ROOT/config/rbac/"

sed "s|image: arcalb-operator:latest|image: arcalb-operator:$TAG\n          imagePullPolicy: Never|" \
  "$ROOT/config/manager/manager.yaml" | kubectl apply -f -

# Use the no-FRR manifest and switch the Agent data plane to noop so the test
# needs only Kubernetes (no VPP socket or FRR runtime on the kind node).
sed \
  -e "s|image: arcalb-agent:latest|image: arcalb-agent:$TAG\n          imagePullPolicy: Never|" \
  -e 's|type: vpp|type: noop|' \
  "$ROOT/config/agent-no-frr/daemonset.yaml" | kubectl apply -f -

kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=120s
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=120s

wait_vip_conditions() {
  local name="$1"
  local generation="$2"
  for condition in Ready DataPlaneReady Serving RouteAdvertised; do
    kubectl wait --for="condition=$condition" "virtualip/$name" --timeout=60s >/dev/null
  done
  local observed
  observed="$(kubectl get virtualip "$name" -o jsonpath='{.status.observedGeneration}')"
  if [ "$observed" != "$generation" ]; then
    echo "error: observedGeneration=$observed, want $generation" >&2
    kubectl get virtualip "$name" -o yaml >&2
    exit 1
  fi
}

echo "==> creating VirtualIP"
cat <<'EOF' | kubectl apply -f -
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: e2e-vip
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
EOF

wait_vip_conditions e2e-vip 1
healthy="$(kubectl get virtualip e2e-vip -o jsonpath='{.status.healthyBackends}')"
total="$(kubectl get virtualip e2e-vip -o jsonpath='{.status.totalBackends}')"
if [ "$healthy" != "2" ] || [ "$total" != "2" ]; then
  echo "error: create status healthyBackends=$healthy totalBackends=$total, want 2/2" >&2
  kubectl get virtualip e2e-vip -o yaml >&2
  exit 1
fi

echo "==> updating VirtualIP backends"
kubectl patch virtualip e2e-vip --type=json \
  -p='[{"op":"replace","path":"/spec/backends","value":[{"address":"192.0.2.11","weight":1}]}]' >/dev/null
wait_vip_conditions e2e-vip 2
healthy="$(kubectl get virtualip e2e-vip -o jsonpath='{.status.healthyBackends}')"
total="$(kubectl get virtualip e2e-vip -o jsonpath='{.status.totalBackends}')"
if [ "$healthy" != "1" ] || [ "$total" != "1" ]; then
  echo "error: update status healthyBackends=$healthy totalBackends=$total, want 1/1" >&2
  kubectl get virtualip e2e-vip -o yaml >&2
  exit 1
fi

echo "==> deleting VirtualIP"
kubectl delete virtualip e2e-vip --timeout=60s >/dev/null
if kubectl get virtualip e2e-vip >/dev/null 2>&1; then
  echo "error: VirtualIP e2e-vip still exists after deletion" >&2
  exit 1
fi

echo "kind E2E passed"
