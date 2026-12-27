# arca-lb インストール手順

このドキュメントでは、arca-lb のインストール手順を説明します。

## 必要要件

### Operator

- **Kubernetes**: 1.28 以上（クラスター）
- **kubectl**: 対象クラスターに設定済み
- **controller-gen**: CRD 生成用（開発時のみ）

### Agent

- **Kubernetes**: 1.28 以上（VirtualIP CRD の監視用）
- **VPP**: 25.10（推奨、実行時。`govpp v0.13.0` の binapi は VPP 25.10 向けに生成されています）
- **FRRouting**: 10.x（`mgmtd` 付き。ノード上の実行時、BGP 経路広報を使用する場合。Agent イメージ内の FRR クライアントツールと互換なホスト FRR が必要です）

### ビルドツール

- **Go**: 1.27.5 以上（ソースからビルドする場合）
- **Docker**: 20.10 以上（オプション、コンテナイメージ用）

## インストール方法

### 方法 1: Kubernetes (推奨)

#### 1. バイナリのビルド（またはビルド済みイメージを使用）

```bash
git clone https://github.com/akam1o/arca-lb.git
cd arca-lb
make build
```

#### 2. CRD の生成とインストール

```bash
make manifests
kubectl apply -f config/crd/bases/
```

CRD が登録されたことを確認：

```bash
kubectl get crd virtualips.arca.io
```

#### 3. Operator のデプロイ

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
```

Operator が稼働していることを確認：

```bash
kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator
```

#### 4. Agent のデプロイ (DaemonSet)

Agent DaemonSet を適用する前に、すべての LB ノードへ FRR をインストールして起動してください。DaemonSet はノードの `/run/frr` をマウントし、`vtysh` 経由で VIP の static route を追加・削除します。BGP peer と static route の再配送は、ノード上の FRR 設定で行います。

```bash
kubectl apply -f config/agent/
```

同梱の `config/agent/daemonset.yaml` は本番向けマニフェストであり、ノードローカル FRR を必須とします。開発用途や経路広報を意図的に無効化したデータプレーンのみの検証では、代わりに no-FRR マニフェストを使用してください。

```bash
kubectl apply -f config/agent-no-frr/
```

各 LB ノードで Agent が稼働していることを確認：

```bash
kubectl get pods -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent
```

#### 5. VirtualIP の作成

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
```

確認：

```bash
kubectl get vip
```

### 方法 1b: Helm Chart（HA Operator、推奨）

Chart は GHCR OCI（`oci://ghcr.io/akam1o/charts/arca-lb`）で公開し、
`deploy/helm/arca-lb/` にも配置しています。

```bash
helm install arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
  --version 0.27.0 \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag=v0.27.0 \
  --set agent.image.tag=v0.27.0
```

成果物の署名/チェックサム検証から初回 VIP 作成、通信確認、削除までの手順は
[Kubernetes クイックスタート](./quickstart-kubernetes.ja.md) と
[systemd クイックスタート](./quickstart-systemd.ja.md) を参照してください。

chart は VirtualIP CRD（`crds/arca.io_virtualips.yaml`）、RBAC、ServiceAccount、
Agent ConfigMap/DaemonSet、Operator Deployment、Operator PodDisruptionBudget
（`minAvailable: 1`）を導入します。既定値は高可用 Operator（`replicas: 2`、
leader election 有効、preferred pod anti-affinity）と強化 Agent（`privileged: false`、
read-only root filesystem、全 capability drop）を提供します。Operator 用
NetworkPolicy は `networkPolicy.enabled=true` と環境別 CIDR で有効化できます。

中央 Controller が管理するリモート Kubernetes クラスタには、`operator.enabled=false`、`agent.source=controller`、`--skip-crds` で Agent のみを導入できます。詳細は [複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。

ローカル検証:

```bash
./test/helm/chart-test.sh
```

同等の HA Operator 構成（2 replica + leader election）は Proxmox ラボの
`test/e2e/proxmox/ha-operator-tests.sh` で検証しました。leader Operator Pod を
削除すると leader Lease が standby に移動し、VIP 通信を継続したまま約 15 秒で
status reconcile が復旧しました。

### 方法 2: Docker イメージのビルド

#### 1. イメージのビルド

```bash
make docker
```

または、個別にビルド：

```bash
docker build -f deploy/docker/Dockerfile.operator -t arcalb-operator:latest .
docker build -f deploy/docker/Dockerfile.agent -t arcalb-agent:latest .
```

#### 2. レジストリにプッシュしてマニフェストを更新

`config/manager/` と `config/agent/` のマニフェストを、ご自身のイメージレジストリを参照するように編集してください。

Agent イメージには既定の設定ファイルを含めていません。Kubernetes マニフェスト外で実行する場合は、設定ファイルをマウントして明示的に渡してください：

```bash
docker run --rm \
  -v "$PWD/deploy/config/agent.yaml:/etc/arca-lb/agent.yaml:ro" \
  arcalb-agent:latest \
  --config=/etc/arca-lb/agent.yaml
```

### 方法 3: Kubernetes 外で Agent を実行

Agent は kubeconfig ファイルを使用して、クラスター外から K8s API Server に接続できます：

```bash
./bin/arcalb-agent --config /path/to/agent.yaml
```

kubeconfig を指定する Agent 設定：

```yaml
kubernetes:
  kubeconfig: "/path/to/kubeconfig"
  namespace: "default"
```

**注意**: VPP ソケットへのアクセスに特権が必要な場合、Agent は `sudo` が必要です。

## 初期設定

### Agent の設定

1. 設定ファイルのコピー

```bash
cp deploy/config/agent.example.yaml deploy/config/agent.yaml
```

2. 設定ファイルの編集

`deploy/config/agent.yaml` を編集して、データプレーン（VPP ソケットパス）、ルーティング（FRR 設定）、Kubernetes 接続設定を指定します。完全なリファレンスは[設定ガイド](./configuration.ja.md)を参照してください。

## 動作確認

### Operator の確認

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --tail=20
```

### Agent の確認

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --tail=20
```

メトリクスが有効な場合：

```bash
# Agent のメトリクスポートにポートフォワード
kubectl port-forward -n arca-lb-system ds/arca-lb-agent 9090:9090
curl http://localhost:9090/metrics
```

### VirtualIP の作成と確認

```bash
# VIP の作成
kubectl apply -f - <<EOF
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: test-vip
spec:
  address: 203.0.113.100
  port: 80
  protocol: TCP
  encapType: L3DSR
  dscp: 10
  backends:
    - address: 10.0.1.1
      weight: 1
EOF

# ステータスの確認
kubectl get vip test-vip -o yaml

# クリーンアップ
kubectl delete vip test-vip
```

## アップグレードとロールバック

### Helm によるアップグレード

1. リリースノートを確認し、先に CRD を更新します（Helm は `crds/` 配下を自動更新
   しません）。

   ```bash
   kubectl apply -f deploy/helm/arca-lb/crds/
   ```

2. 新しいイメージタグで release を upgrade します。

   ```bash
   helm upgrade arca-lb deploy/helm/arca-lb \
     --namespace arca-lb-system \
     --set operator.image.tag=v0.12.0 \
     --set agent.image.tag=v0.12.0 \
     --wait
   ```

3. Operator/Agent の rollout、VIP の status/conditions、通信を確認します。Operator の
   ローリング更新は PDB と leader election で保護され、Agent DaemonSet の rollout は
   Agent Pod 入れ替え後も VPP 状態を維持します。

### Manifest によるアップグレード

RBAC、CRD、Operator、Agent の順に更新 manifest を適用し、rollout を待ちます。

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/crd/bases/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system
```

### ロールバック

- Helm: `helm history arca-lb -n arca-lb-system` の後
  `helm rollback arca-lb <revision> -n arca-lb-system --wait`。
- Manifest: 前バージョンの manifest とイメージタグを再適用。
- CRD/API ロールバック: v0.12.0 は `arca.io/v1alpha1` を維持します。将来 storage
  version を変更するリリースでは、ロールバック前に文書化された conversion/migration
  手順に従ってください。VirtualIP オブジェクトはデータプレーンの source of truth の
  ため削除しないでください。

## 次のステップ

- [設定ガイド](./configuration.ja.md) を参照して、詳細な設定を確認します
- [API リファレンス](./api.ja.md) を参照して、VirtualIP CRD スキーマを確認します
