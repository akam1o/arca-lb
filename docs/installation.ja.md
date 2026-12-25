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

## 次のステップ

- [設定ガイド](./configuration.ja.md) を参照して、詳細な設定を確認します
- [API リファレンス](./api.ja.md) を参照して、VirtualIP CRD スキーマを確認します
