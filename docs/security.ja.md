# セキュリティ強化

[English](./security.md) | [日本語](./security.ja.md)

このドキュメントは v0.12.0 の arca-lb のセキュリティ方針（最小権限 RBAC、
コンテナ強化、VPP/FRR ソケットアクセス、NetworkPolicy 例、SBOM、署名済み
イメージ、検証コマンド）を説明します。脆弱性報告は
[SECURITY.md](../SECURITY.md) を参照してください。

## 最小権限 RBAC

Operator / Agent の ClusterRole は `config/rbac/role.yaml` と Helm chart
（`deploy/helm/arca-lb/templates/rbac.yaml`）で定義されています。

| コンポーネント | リソース | Verb | 理由 |
| --- | --- | --- | --- |
| Operator | `arca.io/virtualips` | get, list, watch, update | reconcile と finalizer 管理 |
| Operator | `arca.io/virtualips/status` | get, update | Ready と集約 status の更新 |
| Operator | `arca.io/virtualips/finalizers` | update | 削除保護の cleanup |
| Operator | `arca.io/lbclusters` | get, list, watch, update | LBCluster reconcile と finalizer |
| Operator | `arca.io/lbclusters/status` | get, update, patch | クラスタの Ready と集計 |
| Operator | `arca.io/lbclusters/finalizers` | update | VIP 参照中のクラスタ削除をブロック |
| Operator | `pods`, `nodes` | get, list, watch | Agent capability ゲートとノード Ready |
| Operator | `coordination.k8s.io/leases` | get, list, watch, create, update, patch, delete | leader election と Agent capability Lease |
| Operator | `events` | create, patch | Condition 変化 Event |
| Agent | `arca.io/virtualips` | get, list, watch | informer watch |
| Agent | `arca.io/virtualips/status` | get, update | Agent 別の health/status 観測 |
| Agent | `arca.io/lbclusters` | get, list, watch | クラスタ所属と配置フィルタ |
| Agent | `coordination.k8s.io/leases` | get, create, update | 破壊的 rollout の直列化と capability Lease 公開 |
| Agent | `events` | create, patch | Condition 変化 Event |

`config/rbac/role_test.go` で、Agent が status に対する `create`/`patch`/`delete`、
lease に対する `delete`/`patch`、events に対する read/delete verb を持たないことを
検証しています。ワイルドカード verb/resource は追加しないでください。

## コンテナ強化

### Operator

- 非 root UID/GID 1000 で実行。
- `allowPrivilegeEscalation: false`、`readOnlyRootFilesystem: true`。
- 全 Linux capability を drop、`RuntimeDefault` seccomp。
- metrics は既定で `127.0.0.1:8080` に bind。health probe の `:8081` のみ公開。

### Agent

同梱の Agent DaemonSet と Helm chart は以下で実行します。

```yaml
securityContext:
  privileged: false
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities:
    drop: ["ALL"]
    add: ["DAC_OVERRIDE", "NET_RAW"]
```

Pod レベルの `seccompProfile: RuntimeDefault` と `/tmp` 用の書き込み可能な
`emptyDir` も設定します。Agent はノードローカルの VPP/FRR ソケットがホストの
グループ（`vpp`、`frr`、`frrvty`）所有のためコンテナ内 root UID で実行されます。
`DAC_OVERRIDE` はホスト group ID に依存せず FRR vty ソケットを開くために必要で、
`NET_RAW` は ICMP `ping` ヘルスチェック専用です。それ以外の capability はすべて drop
し、権限昇格も無効化しています。ホスト GID が固定できる環境では `DAC_OVERRIDE` を
一致する `supplementalGroups` に置き換え、ping ヘルスチェックを使わない場合は
`NET_RAW` を外せます。

ホストパスはデータプレーンに必要なノードローカルのランタイムディレクトリのみです。

- `/run/vpp`（VPP API/CLI ソケット。VPP 再起動でソケット inode が再作成される
  ためディレクトリ mount）
- `/run/frr`（FRR `vtysh` ソケット）
- `/var/lib/arca-lb`（bbolt ローカル状態。Kubernetes Direct モードのみで使用し、ステートレスな `agent.source: controller` 構成では使用しません）

Agent イメージには FRR クライアントツール（`vtysh`）と `iputils` を含みますが、
VPP/FRR デーモンは含みません。

### VPP API ソケットアクセス

Agent は各 LB ノードの VPP API/CLI ソケットと FRR vty ソケットへの read/write
アクセスが必要です。VPP 再起動でソケット inode が変わるため、個別ファイルではなく
ディレクトリを hostPath mount しています。ノードのアクセス権を root/vpp/frr
グループに限定し、Agent Pod は専用 LB ノードにのみスケジュールしてください
（例: ノードラベル/taint と Helm の `agent.nodeSelector`）。

## NetworkPolicy の例

`deploy/kubernetes/networkpolicy-examples.yaml` に以下を用意しています。

- Operator の health probe `:8081` と Kubernetes API/DNS への egress のみ許可する
  NetworkPolicy
- テナント namespace の default-deny ingress 例

**重要:** Agent は `hostNetwork: true` のため Kubernetes NetworkPolicy は適用
されません。Agent の通信はノード firewall、security group、専用 LB ノードネットワーク
で制限してください。例の CIDR（`10.43.0.0/16`、`192.168.1.0/24`）は環境に合わせて
変更してください。Helm chart では `networkPolicy.enabled=true` で Operator 用
ポリシーを描画できます。

## SBOM・署名済みイメージ・署名済みリリース成果物（v1.0.0）

リリースビルド（`.github/workflows/build.yml`）は以下を生成・添付します。

- Operator・Controller・Agent の Trivy CycloneDX SBOM:
  `arca-lb-operator-<version>.cdx.json`、
  `arca-lb-controller-<version>.cdx.json`、
  `arca-lb-agent-<version>.cdx.json`
- GHCR に push した Operator・Controller・Agent イメージタグへの keyless
  Sigstore Cosign 署名（GitHub Actions OIDC、transparency log）
- イメージ、バイナリ、systemd パッケージ、Helm chart、Octavia パッケージの
  SHA-256 チェックサム
- Cosign で keyless 署名したリリース全体の `arcalb-<version>-checksums.txt`
  マニフェスト（`.sig`、`.pem`）
- `oci://ghcr.io/akam1o/charts` へ公開しリリースにも添付する Helm chart
  `arca-lb-<chart-version>.tgz`
- バージョン付き Octavia Python wheel/sdist
  （`octavia_arca_driver-<version>-py3-none-any.whl`、
  `octavia_arca_driver-<version>.tar.gz`）

タグ push は **draft** GitHub Release を作成します。成果物ジョブは `--clobber`
でアップロードし（再実行安全）、`release-verify` ジョブが全成果物をダウンロード
してチェックサムマニフェストを生成・署名し、必須成果物、SBOM JSON、イメージ署名、
OCI Helm chart を検証してからリリースを公開します。`-` を含む RC タグは
プレリリースとして公開されます。必須成果物が欠ける場合、正式版の公開はブロック
され、失敗したジョブは draft のまま残ります。

リリースイメージの署名検証:

```bash
cosign verify \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  ghcr.io/akam1o/arca-lb-agent:v1.0.0
# arca-lb-operator と arca-lb-controller も同様
```

チェックサムマニフェストと成果物の検証:

```bash
cosign verify-blob \
  --certificate arcalb-v1.0.0-checksums.txt.pem \
  --signature arcalb-v1.0.0-checksums.txt.sig \
  --certificate-identity-regexp 'https://github.com/akam1o/arca-lb/.github/workflows/build.yml@refs/tags/v.*' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  arcalb-v1.0.0-checksums.txt
sha256sum -c arcalb-v1.0.0-checksums.txt
```

SBOM の確認:

```bash
trivy sbom arca-lb-agent-v1.0.0.cdx.json
```

バージョン付き Octavia パッケージと OCI Helm chart の導入:

```bash
pip install octavia_arca_driver-1.0.0-py3-none-any.whl
helm pull oci://ghcr.io/akam1o/charts/arca-lb --version 1.0.0
```

### v1.0.0 セキュリティ再確認

- `go run golang.org/x/vuln/cmd/govulncheck@v1.3.0 ./...` と CI Trivy スキャンが
  PASS（Operator・Controller・Agent イメージに修正可能な CRITICAL/HIGH なし）。
- RBAC テスト（`config/rbac/role_test.go`）と Helm RBAC レンダリングで
  Operator/Agent の最小権限を確認。Controller v2 は Kubernetes API RBAC を持ちません。
- VPP/FRR ソケット権限と hostPath は `/run/vpp`、`/run/frr`、`/var/lib/arca-lb`
  に限定し、Agent capability は `DAC_OVERRIDE` と `NET_RAW` のみを維持。
- 証明書更新・失効、target 認可、証明書更新時の既存/新規接続失敗 0 件を
  v1.0.0-rc.1 で v0.23 セキュリティ試験・v0.26 計画停止試験により再確認。
- リリース成果物の順序、プレリリース/正式公開、チェックサム/署名マニフェスト、
  Helm OCI push、Controller イメージ署名/SBOM、バージョン付き Octavia パッケージを
  v1.0.0-rc.1 と v1.0.0 のリリースワークフローで検証。対象バージョン・バックポート・
  EOL 方針は [SECURITY.md](../SECURITY.md) を参照。

## 脆弱性報告と対応

非公開の GitHub Security Advisory による報告窓口、サポートバージョン、対応目標、
開示プロセス、対象外項目は [SECURITY.md](../SECURITY.md) を参照してください。

## Agent 証明書の更新と失効（v0.23.0）

Agent 登録はリーフ証明書の SHA-256 フィンガープリントを記録します。同じ
識別子で証明書を更新するとフィンガープリントが更新され旧証明書は失効します。
登録を失効させると墓標が作成され、再接続と既存ストリームが拒否されます。
target 単位の認可（`authorization.targetPolicies`）で管理/REST 識別子を展開先
target に制限できます。詳細は
[Agent 登録、証明書更新、失効、ノード廃止](./agent-certificates.ja.md) と
[バックアップ、リストア、照合](./backup-restore.ja.md) を参照してください。
