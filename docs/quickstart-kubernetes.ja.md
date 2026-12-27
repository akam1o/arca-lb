# Kubernetes クイックスタート（v1.0.0）

[English](./quickstart-kubernetes.md) | [日本語](./quickstart-kubernetes.ja.md)

このクイックスタートは候補版リリース成果物を検証し、新規 Kubernetes 環境で
成果物検証から初回 VIP 作成、通信確認、削除までを案内します。新規導入で推奨する
中央 Controller 構成は [新規導入で推奨する Controller モード](#新規導入で推奨する-controller-モード)
と [複数 LB クラスタ](./multi-cluster.ja.md) を参照してください。

## 前提条件

- Kubernetes 1.28 以上、`kubectl`、Helm 3.19 以上。
- LB ノードに VPP 25.10 と FRR 10.x（[バックエンドサーバー設定](./backend-setup.ja.md) 参照）。
- 署名検証用 `cosign`、SBOM 確認用 `trivy`（任意）。
- LB ノードから到達可能な HTTP バックエンドと、VIP アドレスへ到達できるクライアント
  （または LB ノード経由の経路）。

## 1. リリース成果物の検証

リリースタグ（正式版は `v1.0.0`、リリース候補は `v1.0.0-rc.1`）を設定し、
チェックサムマニフェスト・署名・証明書をダウンロードします。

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

残りのリリース成果物（または必要な chart/バイナリ/パッケージ）をダウンロードし、
チェックサムを検証します。

```bash
gh release download "$VERSION"
sha256sum -c "arcalb-${VERSION}-checksums.txt"
```

Operator・Controller・Agent イメージの署名と SBOM を確認します。

```bash
for component in operator controller agent; do
  cosign verify \
    --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    "ghcr.io/akam1o/arca-lb-${component}:${VERSION}"
done
trivy sbom "arca-lb-operator-${VERSION}.cdx.json"
```

## 2. Chart のインストール

Chart は GHCR OCI で公開され、リリースにも添付されます。OCI chart を使用します
（RC タグは `1.0.0-rc.1` のような完全な Helm バージョンを使用します）。

```bash
helm install arca-lb "oci://ghcr.io/akam1o/charts/arca-lb" \
  --version "${VERSION#v}" \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag="${VERSION}" \
  --set agent.image.tag="${VERSION}"
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system --timeout=120s
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system --timeout=120s
```

既定値は Kubernetes Direct ソース（`agent.source=kubernetes`、Operator +
DaemonSet Agent）です。既存の Kubernetes Direct 環境は既定値を変更せずに
更新・切り戻しできます。

## 3. 初回 VirtualIP の作成

到達可能な HTTP バックエンド 2 台で VirtualIP を作成します（アドレスは環境に
合わせて変更）。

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

## 4. 通信確認

クライアントから（VIP を LB ノード経由でルーティングするか BGP 経由で）確認します。

```bash
curl -sf --max-time 3 http://203.0.113.100/healthz
curl -sf --max-time 3 http://203.0.113.100/
```

必要に応じて LB ノードで VPP/FRR を確認します。

```bash
sudo vppctl show lb vips verbose
sudo vtysh -c "show ip route" | grep 203.0.113.100
```

## 5. VirtualIP 削除とクリーンアップ確認

```bash
kubectl delete virtualip quickstart-vip --timeout=60s
kubectl get virtualip quickstart-vip 2>/dev/null || echo "VIP deleted"
```

LB ノードの VPP/FRR から VIP が消え、通信できなくなったことを確認します。
収束しない場合は `scripts/collect-diagnostics.sh --mode kubernetes` を使用します。

## 新規導入で推奨する Controller モード

新規導入では中央 Active-Active Controller と systemd またはリモート Kubernetes
Agent（`agent.source=controller`）を推奨します。リモート Kubernetes クラスタには
同じ chart で Agent のみを導入します。

```bash
helm install arca-lb "oci://ghcr.io/akam1o/charts/arca-lb" \
  --version "${VERSION#v}" --namespace arca-lb-system --create-namespace \
  --skip-crds --set operator.enabled=false --set agent.source=controller \
  --set agent.controller.endpoint=controller.example.test:9443 \
  --set agent.controller.targetRef=tokyo-k8s \
  --set agent.image.tag="${VERSION}"
```

Controller 展開と診断は [Controller、ストレージインターフェース、専用 etcd](./controller-v2.ja.md)、
[複数 LB クラスタ](./multi-cluster.ja.md)、
[CLI 診断・設定検証・計画停止](./planned-shutdown.ja.md) を参照してください。
