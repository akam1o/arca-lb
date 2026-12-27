# Kubernetes Quick Start (v1.0.0)

[English](./quickstart-kubernetes.md) | [日本語](./quickstart-kubernetes.ja.md)

This quick start verifies the candidate release artifacts and takes a new
Kubernetes installation from artifact verification to first VIP creation,
traffic verification and deletion. For the recommended central-Controller
model for new installations, see [Controller mode](#recommended-controller-mode-for-new-installations)
below and [Multiple LB Clusters](./multi-cluster.md).

## Prerequisites

- Kubernetes 1.28+ with `kubectl` and Helm 3.19+.
- LB nodes with VPP 25.10 and FRR 10.x (see [Backend Server Setup](./backend-setup.md)).
- `cosign` for signature verification; `trivy` (optional) for SBOM inspection.
- Backend HTTP servers reachable from LB nodes and a client that can reach the
  VIP address (or route it through the LB nodes).

## 1. Verify release artifacts

Set the release tag (`v1.0.0`, or `v1.0.0-rc.1` for a release candidate) and
download the checksum manifest, signature and certificate:

```bash
VERSION=v1.0.0
mkdir -p arcalb-release && cd arcalb-release
gh release download "$VERSION" \
  --pattern "arcalb-${VERSION}-checksums.txt*" \
  --pattern "arca-lb-*.cdx.json" \
  --pattern "arca-lb-${VERSION#v}.tgz*" \
  --pattern "octavia_arca_driver-*"
cosign verify-blob \
  --certificate "arcalb-${VERSION}-checksums.txt.pem" \
  --signature "arcalb-${VERSION}-checksums.txt.sig" \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  "arcalb-${VERSION}-checksums.txt"
```

Download the remaining release assets (or the chart/binary/packages needed)
and verify the checksums:

```bash
gh release download "$VERSION"
sha256sum -c "arcalb-${VERSION}-checksums.txt"
```

Verify the Operator, Controller and Agent image signatures and inspect SBOMs:

```bash
for component in operator controller agent; do
  cosign verify \
    --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    "ghcr.io/akam1o/arca-lb-${component}:${VERSION}"
done
trivy sbom "arca-lb-operator-${VERSION}.cdx.json"
```

## 2. Install the chart

The chart is published to GHCR OCI and is also attached to the release. Use the
OCI chart (RC tags use the full Helm version, for example `1.0.0-rc.1`):

```bash
helm install arca-lb "oci://ghcr.io/akam1o/charts/arca-lb" \
  --version "${VERSION#v}" \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag="${VERSION}" \
  --set agent.image.tag="${VERSION}"
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=120s
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=120s
```

The default chart uses the Kubernetes Direct source (`agent.source=kubernetes`,
Operator + DaemonSet Agent). Existing Kubernetes Direct installations can
upgrade/roll back with these defaults unchanged.

## 3. Create the first VirtualIP

Create a VirtualIP with two reachable HTTP backends (replace addresses with
your environment):

```bash
cat <<'YAML' | kubectl apply -f -
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: quickstart-vip
  namespace: default
spec:
  address: 203.0.113.100
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 10.0.1.11
      weight: 1
    - address: 10.0.1.12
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
YAML
kubectl wait --for=condition=Ready virtualip/quickstart-vip --timeout=60s
kubectl wait --for=condition=Serving virtualip/quickstart-vip --timeout=60s
kubectl wait --for=condition=RouteAdvertised virtualip/quickstart-vip --timeout=60s
kubectl get virtualip quickstart-vip -o yaml
```

## 4. Verify traffic

From the client (with the VIP routed through the LB nodes or via BGP):

```bash
curl -sf --max-time 3 http://203.0.113.100/healthz
curl -sf --max-time 3 http://203.0.113.100/
```

Check VPP/FRR on an LB node if needed:

```bash
sudo vppctl show lb vips verbose
sudo vtysh -c "show ip route" | grep 203.0.113.100
```

## 5. Delete the VirtualIP and verify cleanup

```bash
kubectl delete virtualip quickstart-vip --timeout=60s
kubectl get virtualip quickstart-vip 2>/dev/null || echo "VIP deleted"
```

Confirm the VIP is removed from VPP/FRR on LB nodes and traffic no longer
reaches it. Use `scripts/collect-diagnostics.sh --mode kubernetes` if anything
does not converge.

## Recommended Controller mode for new installations

For new deployments, the recommended model is a central active-active
Controller with systemd or remote Kubernetes Agents (`agent.source=controller`).
For a remote Kubernetes cluster, install only the Agent from the same chart:

```bash
helm install arca-lb "oci://ghcr.io/akam1o/charts/arca-lb" \
  --version "${VERSION#v}" --namespace arca-lb-system --create-namespace \
  --skip-crds --set operator.enabled=false --set agent.source=controller \
  --set agent.controller.endpoint=controller.example.test:9443 \
  --set agent.controller.targetRef=tokyo-k8s \
  --set agent.image.tag="${VERSION}"
```

See [Controller, Storage Interface and Dedicated etcd](./controller-v2.md),
[Multiple LB Clusters](./multi-cluster.md) and
[CLI Diagnostics, Configuration Validation and Planned Shutdowns](./planned-shutdown.md)
for Controller deployment and diagnostics.
