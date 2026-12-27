# IPv6 と Dual Stack の対応範囲 (v0.12.0)

[English](./ipv6-dual-stack.md) | [日本語](./ipv6-dual-stack.ja.md)

このドキュメントは arca-lb の IPv6 および dual-stack の対応範囲を定義します。

## 対応マトリクス

| 機能 | IPv4 | IPv6 | 状態 / 備考 |
| --- | --- | --- | --- |
| VirtualIP `spec.address` | 対応 | 対応 | CRD は IPv4/IPv6 を受理。CEL と Go validation でアドレスファミリを検証 |
| Backend アドレス | 対応 | 対応 | encap との整合が必要: GRE4/L3DSR/NAT4 は IPv4 backend、GRE6/NAT6 は IPv6 backend |
| `encapType` | GRE4, L3DSR, NAT4 | GRE6, NAT6 | L3DSR/NAT4 は validation で IPv4 専用 |
| ヘルスチェック（HTTP/HTTPS/TCP/Ping/TLS-HELLO） | 検証済み | API/validation 対応 | ラボ E2E は IPv4 のみ。IPv6 probe 経路は対象環境で検証が必要 |
| FRR static route | `ip route <vip>/32 Null0` | `ipv6 route <vip>/128 Null0` | Agent routing は両方実装 |
| VPP LB データプレーン | Proxmox ラボで検証済み | API/validation あり | VPP 25.10 は IPv6 VIP/backend API を持つが、現在の IPv4 ラボでは E2E 未検証 |
| Octavia driver | 対応 | GRE6/NAT6 で対応 | driver がアドレスファミリを検証し、不整合な encap/member を拒否 |
| 単一 VIP の dual-stack | N/A | N/A | 非対応: 1 つの VirtualIP は 1 つのアドレスファミリのみ |

## Dual-stack 構成モデル

Dual-stack サービスは、同じ port/protocol を持つ **2 つの VirtualIP リソース**
（IPv4 用と IPv6 用）で表現します。

```yaml
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip-v4
spec:
  address: 203.0.113.10
  port: 80
  protocol: TCP
  encapType: GRE4
  backends:
    - address: 10.0.1.1
---
apiVersion: arca.io/v1alpha1
kind: VirtualIP
metadata:
  name: web-vip-v6
spec:
  address: 2001:db8::10
  port: 80
  protocol: TCP
  encapType: GRE6
  backends:
    - address: 2001:db8:1::1
```

両 VIP は同じ Agent/FRR プロセスを共有し、経路はそれぞれ `/32` と `/128` の
static route として投入されます。backend には対応する IPv4/IPv6 loopback アドレスと
GRE6 トンネルが必要です。

## 検証と制約

- CRD CEL は IPv6 VIP と GRE4/L3DSR/NAT4 の組み合わせ、IPv4 VIP と GRE6/NAT6 の
  組み合わせを拒否し、backend アドレスファミリも `encapType` と照合します。
- `monitorAddress` は個別のファミリ制約を持たないため、backend/ターゲットと
  同じファミリにしてください。
- arca-lb 自体は Kubernetes の dual-stack service CIDR を必要としません（Agent の
  Kubernetes API 接続はクラスタの IP ファミリを使用）。
- Proxmox ラボ検証は IPv4 のみです。本番 IPv6 利用前に IPv6 対応ラボ（GRE6/NAT6
  backend トンネル、IPv6 loopback VIP、IPv6 client route）で E2E smoke test を
  実施し、FRR `ipv6 route` と VPP LB IPv6 フローを確認してください。 v0.23.0 の P1 IPv6/デュアルスタック疎通・経路撤回ラボ実行は保留で、
  結果を記録するまで IPv6 データプレーンの組み合わせは未検証・正式サポート外です。
- Octavia の IPv6 対応も同じ規則です。GRE6/NAT6 は IPv6 VIP/member を要求し、
  L3DSR/NAT4 は IPv4 を要求します。
