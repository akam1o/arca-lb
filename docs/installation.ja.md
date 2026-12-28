# arca-lb インストールガイド

[English](./installation.md) | [日本語](./installation.ja.md)

このドキュメントでは、ベアメタル・VM および Kubernetes 環境における arca-lb v1.0.0 のインストール、アップグレード、ロールバック手順の概要を説明します。

成果物の署名・チェックサム検証から初回 VIP 作成、通信確認、削除までを一通り試す場合は、以下のクイックスタートから始めてください。

- [systemd クイックスタート](./quickstart-systemd.ja.md)（ベアメタル・VM 向け Controller v2 + systemd Agent、新規導入の推奨構成）
- [Kubernetes クイックスタート](./quickstart-kubernetes.ja.md)（Kubernetes 向け Helm OCI 導入）

## 必要要件

### Controller v2（Controller モード）

- **ストレージバックエンド**: 専用 etcd 3.5.x、PostgreSQL 16、または MySQL 8.0
- **TLS/mTLS 証明書**: CA、Controller サーバー証明書、管理クライアント証明書、Agent ごとのクライアント証明書（詳細は [Agent 証明書管理](./agent-certificates.ja.md) を参照）

### Agent（LB ノード）

- **VPP**: 25.10（`govpp v0.13.0` の binapi と一致）
- **FRRouting**: 10.x（`mgmtd` 付き。BGP 経路広報を使う場合に必要、ルーティング無効時は任意）
- **バックエンドサーバー**: L3DSR または GRE4 向けの設定済み（詳細は [バックエンドサーバー設定ガイド](./backend-setup.ja.md) を参照）

### Kubernetes（Operator / DaemonSet 構成）

- **Kubernetes**: 1.28 以上と `kubectl`
- **Helm**: 3.19 以上（Helm OCI 導入時）

### ソースからのビルド

- **Go**: 1.27.5 以上
- **Docker**: 20.10 以上（任意、コンテナイメージビルド時）

## インストール方法

### 方法 1: ベアメタル・VM 向け systemd パッケージ（Controller モード、推奨）

GitHub Releases から署名済みの v1.0.0 systemd パッケージ（`arcalb-controller-v1.0.0-linux-amd64.tar.gz` と `arcalb-agent-v1.0.0-linux-amd64.tar.gz`）をダウンロードして検証するか、リポジトリから `VERSION=v1.0.0 make packages` でビルドします。

各アーカイブにはバイナリ、systemd ユニットファイル、設定例、`install.sh` が含まれています。

```bash
# Controller ホスト
mkdir -p /tmp/arcalb-controller
tar -xzf arcalb-controller-v1.0.0-linux-amd64.tar.gz -C /tmp/arcalb-controller
sudo /tmp/arcalb-controller/install.sh

# LB ノード (Agent)
mkdir -p /tmp/arcalb-agent
tar -xzf arcalb-agent-v1.0.0-linux-amd64.tar.gz -C /tmp/arcalb-agent
sudo /tmp/arcalb-agent/install.sh
```

サービス起動前に設定ファイルを検証します。

```bash
arcalbctl config validate --controller-config /etc/arca-lb/controller.yaml
arcalbctl config validate --agent-config /etc/arca-lb/agent.yaml
```

ストレージ（etcd / PostgreSQL / MySQL）・証明書・target 認可・動作確認の詳細は [systemd クイックスタート](./quickstart-systemd.ja.md) と [ベアメタル・VM への展開](./bare-metal-vm.ja.md) を参照してください。

### 方法 2: Kubernetes 向け Helm OCI Chart（Kubernetes での推奨）

Helm Chart は GHCR OCI（`oci://ghcr.io/akam1o/charts/arca-lb`）で公開しており、リポジトリ内の `deploy/helm/arca-lb/` にも配置しています。

```bash
helm install arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
  --version 1.0.0 \
  --namespace arca-lb-system --create-namespace \
  --set operator.image.tag=v1.0.0 \
  --set agent.image.tag=v1.0.0
```

Chart は `VirtualIP` / `LBCluster` の両 CRD（`crds/arca.io_virtualips.yaml`、`crds/arca.io_lbclusters.yaml`）、RBAC、ServiceAccount、Agent ConfigMap/DaemonSet、Operator Deployment、Operator PodDisruptionBudget（`minAvailable: 1`）を導入します。既定値では高可用 Operator（`replicas: 2`、Leader Election 有効、preferred pod anti-affinity）と非特権の強化 Agent（`privileged: false`、読み取り専用ルート FS、全 capability drop）が構成されます。

- **Kubernetes での Controller モード**: Operator に `--controller-endpoint` を設定し、Agent に `agent.source=controller` を指定して中央 Controller v2 に接続します。詳細は [Kubernetes クイックスタート](./quickstart-kubernetes.ja.md#新規導入で推奨する-controller-モード) を参照してください。
- **リモート Kubernetes クラスタ（Agent のみ）**: `operator.enabled=false`、`agent.source=controller`、`--skip-crds` で Agent のみを導入します。詳細は [複数 Kubernetes クラスタの横断管理](./multi-k8s.ja.md) を参照してください。
- **NetworkPolicy**: 任意の Operator 用 NetworkPolicy は `networkPolicy.enabled=true` と環境別 CIDR で有効化できます。

リポジトリのクローン環境で Chart を検証するには次を実行します。

```bash
./test/helm/chart-test.sh
```

### 方法 3: Kubernetes 生マニフェスト（開発・カスタム構成向け）

ローカル開発や Helm を使わない GitOps パイプライン向けの手順です。

```bash
kubectl apply -f config/crd/bases/
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
```

`config/agent/` を適用する前に、すべての LB ノードへ FRR をインストールして起動してください（DaemonSet は `/run/frr` をマウントし `vtysh` を実行します）。FRR なしでデータプレーンのみを検証する場合は、代わりに `config/agent-no-frr/` を適用します。

```bash
kubectl apply -f config/agent-no-frr/
```

CRD と Pod の確認：

```bash
kubectl get crd virtualips.arca.io lbclusters.arca.io
kubectl get pods -n arca-lb-system
```

### 方法 4: ソースから Docker イメージをビルド

署名済み公式イメージは GHCR（`ghcr.io/akam1o/arca-lb-controller`、`ghcr.io/akam1o/arca-lb-operator`、`ghcr.io/akam1o/arca-lb-agent`）で公開しています。ソースからローカルビルドする場合は次を実行します。

```bash
docker build -f deploy/docker/Dockerfile.controller -t arcalb-controller:latest .
docker build -f deploy/docker/Dockerfile.operator -t arcalb-operator:latest .
docker build -f deploy/docker/Dockerfile.agent -t arcalb-agent:latest .
```

`make docker` は Operator と Agent のイメージをまとめてビルドします。

Agent イメージには既定の設定ファイルを含めていません。Kubernetes マニフェスト外で起動する場合は、設定ファイルをマウントして `--config` で明示指定してください。

```bash
docker run --rm \
  -v "$PWD/deploy/config/agent.yaml:/etc/arca-lb/agent.yaml:ro" \
  arcalb-agent:latest \
  --config=/etc/arca-lb/agent.yaml
```

### 方法 5: kubeconfig を使って Kubernetes 外で Agent を実行（Kubernetes Direct）

ベアメタル・VM ノードには systemd による Controller モード（方法 1）を推奨します。単体 Agent から kubeconfig 経由で Kubernetes API Server に直接接続する必要がある場合は、次のように起動します。

```bash
./bin/arcalb-agent --config /path/to/agent.yaml
```

```yaml
agent:
  source: kubernetes
kubernetes:
  kubeconfig: "/path/to/kubeconfig"
  namespace: "default"
```

## 動作確認

### Controller モード（systemd / 中央 Controller）

```bash
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  doctor
arcalbctl --endpoint 127.0.0.1:9443 \
  --cert /etc/arca-lb/controller/operator.crt \
  --key /etc/arca-lb/controller/operator.key \
  --ca /etc/arca-lb/controller/ca.crt \
  vip list --status
```

### Kubernetes

```bash
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-operator --tail=20
kubectl logs -n arca-lb-system -l app.kubernetes.io/name=arca-lb-agent --tail=20
```

Agent メトリクスが有効な場合：

```bash
kubectl port-forward -n arca-lb-system ds/arca-lb-agent 9090:9090
curl http://localhost:9090/metrics
```

サンプル `VirtualIP` の作成と確認：

```bash
kubectl apply -f config/samples/virtualip_sample.yaml
kubectl get vip
```

## アップグレードとロールバック

[互換性、バージョンスキュー、サポート対応表](./compatibility.ja.md) に定めるローリング更新順（**Controller → Operator → Agent → Octavia**）と N/N-1 スキュー範囲に従ってください。更新前に Controller ストレージをバックアップしてください（[バックアップ、リストア、照合](./backup-restore.ja.md) を参照）。

### Helm によるアップグレード

1. リリースノートを確認し、先に CRD を更新します（Helm は `crds/` 配下を自動更新しません）。

   ```bash
   kubectl apply -f deploy/helm/arca-lb/crds/
   ```

2. 対象バージョンへ Helm リリースをアップグレードします。

   ```bash
   helm upgrade arca-lb oci://ghcr.io/akam1o/charts/arca-lb \
     --version 1.0.0 \
     --namespace arca-lb-system \
     --set operator.image.tag=v1.0.0 \
     --set agent.image.tag=v1.0.0 \
     --wait
   ```

3. Operator/Agent の rollout、VIP の status/conditions、通信を確認します。Operator のローリング更新は PDB と Leader Election で保護され、Agent DaemonSet の rollout は Pod 入れ替え後も VPP 状態を維持します。

### systemd パッケージのアップグレード

Controller ホストを 1 台ずつ更新し、続けて Agent ホストを 1 台ずつ更新します。ノードごとに `arcalbctl doctor` と通信を確認してください。段階更新の詳細手順は [ベアメタル・VM への展開](./bare-metal-vm.ja.md) を参照してください。

### マニフェストによるアップグレード

RBAC、CRD、Operator、Agent の順に更新マニフェストを適用し、rollout の完了を待ちます。

```bash
kubectl apply -f config/rbac/
kubectl apply -f config/crd/bases/
kubectl apply -f config/manager/
kubectl apply -f config/agent/
kubectl rollout status deployment/arca-lb-operator -n arca-lb-system
kubectl rollout status daemonset/arca-lb-agent -n arca-lb-system
```

### ロールバック

- **Helm**: `helm history arca-lb -n arca-lb-system` でリビジョンを確認し、`helm rollback arca-lb <revision> -n arca-lb-system --wait` を実行します。
- **systemd パッケージ**: 前バージョンのパッケージを再導入してサービスを再起動します。ストレージの巻き戻しが必要な場合は [バックアップ、リストア、照合](./backup-restore.ja.md) に従ってください。
- **マニフェスト**: 前バージョンのマニフェストとイメージタグを再適用します。
- **CRD/API ロールバック**: v1.0.0 は `arca.io/v1alpha1` を唯一の served / storage バージョンとして維持します。ロールバック時に `VirtualIP` や `LBCluster` オブジェクトは削除しないでください（データプレーンの正本です）。

## 次のステップ

- [設定ガイド](./configuration.ja.md) — Controller v2、Agent、Operator、CRD の設定詳細
- [API リファレンス](./api.ja.md) — CRD スキーマと Controller REST/gRPC API
- [互換性、バージョンスキュー、サポート対応表](./compatibility.ja.md) — 対応更新経路と保守期限
