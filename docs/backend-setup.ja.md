# バックエンドサーバー設定ガイド

[English](./backend-setup.md) | [日本語](./backend-setup.ja.md)

このドキュメントでは、arca-lb のバックエンドサーバーの設定方法を説明します。

## 概要

arca-lb は複数のカプセル化方式をサポートしています。バックエンドサーバーの設定は、VirtualIP の `encapType` 設定（CRD、Controller REST API、または `arcalbctl` で指定）によって異なります：

- **GRE4/GRE6**: GRE カプセル化を使用します。バックエンドに LB ノードごとの GRE トンネルを設定し（下記参照）、MTU を調整します。
- **DSCP（L3DSR）**: DSCP マーキングによる Direct Server Return 方式です。LB は宛先を実サーバー IP に書き換えて DSCP を設定するため、バックエンドは DSCP から VIP を復元して宛先を VIP に戻し、VIP を送信元として応答する必要があります。ARP 無効化と RP Filter 無効化も行います。
- **NAT4/NAT6**: NAT 方式です。LB ノードで `lb conf ip4-src-address <LB data IP>` と、バックエンド側インターフェースへの `lb set interface nat4 in <interface>`（戻り経路機能）の有効化が必要です。

このドキュメントでは、L3DSR 方式と GRE4 方式の設定を説明します。

## GRE4 トンネル設定

GRE4 VIP では、LB がクライアントパケットを GRE で実サーバー IP へ送ります。
各バックエンドに LB ノードごとの GRE トンネルを作成します（管理 IP ではなく
LB の VPP データプレーンアドレスを使用します）。

```bash
# backend01 (10.80.0.11)、LB の VPP アドレスが 10.80.0.21 / 10.80.0.22 の場合
modprobe ip_gre
ip tunnel add arca-lb01 mode gre local 10.80.0.11 remote 10.80.0.21 ttl 64
ip link set arca-lb01 up
ip tunnel add arca-lb02 mode gre local 10.80.0.11 remote 10.80.0.22 ttl 64
ip link set arca-lb02 up

# デカプセル化されたパケットをローカルに配送し、VIP を送信元として応答するため
# VIP を loopback にも設定します（下記参照）
ip addr add 10.80.0.100/32 dev lo
```

## Loopback IP 設定

VIP を loopback インターフェースに設定します。

### Linux (systemd-networkd)

```bash
# /etc/systemd/network/lo-vip.network
[Match]
Name=lo

[Network]
Address=192.168.1.100/32
```

### Linux (NetworkManager)

```bash
# nmcli connection modify lo +ipv4.addresses 192.168.1.100/32
# nmcli connection up lo
```

### Linux (ifconfig)

```bash
# ifconfig lo:0 192.168.1.100 netmask 255.255.255.255 up
```

### Linux (ip コマンド)

```bash
# ip addr add 192.168.1.100/32 dev lo
```

## ARP 設定

**L3DSR 方式の場合のみ必要**: VIP の ARP 応答を無効化します（L3DSR ではバックエンドが ARP に応答しない必要があるため）。

### Linux

```bash
# ARP 応答を無効化
echo 1 > /proc/sys/net/ipv4/conf/lo/arp_ignore
echo 2 > /proc/sys/net/ipv4/conf/lo/arp_announce

# 永続化（/etc/sysctl.conf）
net.ipv4.conf.lo.arp_ignore = 1
net.ipv4.conf.lo.arp_announce = 2
```

## RP Filter 設定

**L3DSR 方式の場合のみ必要**: Reverse Path Filtering を無効化します（L3DSR では非対称ルーティングが発生するため）。

### Linux

```bash
# RP Filter を無効化
echo 0 > /proc/sys/net/ipv4/conf/lo/rp_filter
echo 0 > /proc/sys/net/ipv4/conf/all/rp_filter
echo 0 > /proc/sys/net/ipv4/conf/default/rp_filter

# 永続化（/etc/sysctl.conf）
net.ipv4.conf.lo.rp_filter = 0
net.ipv4.conf.all.rp_filter = 0
net.ipv4.conf.default.rp_filter = 0
```

## L3DSR の宛先書き換え

L3DSR 方式では、バックエンドに到着するパケットの宛先は実サーバー IP で、
VIP は DSCP フィールドにエンコードされています。バックエンドは DSCP 値から
VIP を復元し、ローカル配送前に宛先アドレスを VIP へ書き換える必要があります。
これを行わないと TCP スタックは実サーバー IP を送信元に応答し、クライアントに
拒否されます。バックエンドのデータプレーンで stateless な DSCP-to-VIP
書き換えを実装するか、GRE4/NAT4 を使用してください。

## MTU 設定

**GRE4/GRE6 方式の場合のみ必要**: GRE カプセル化に対応するため、MTU を調整します。GRE ヘッダーは約 24 バイトのオーバーヘッドがあるため、MTU を 1450 に設定することを推奨します。

### Linux

```bash
# MTU を 1450 に設定（GRE4 ヘッダー 24 バイトを考慮）
ip link set dev eth0 mtu 1450

# 永続化（/etc/network/interfaces または NetworkManager）
```

## OS 別設定例

### Ubuntu/Debian

```bash
# /etc/network/interfaces
auto lo
iface lo inet loopback
    up ip addr add 192.168.1.100/32 dev lo
    up sysctl -w net.ipv4.conf.lo.arp_ignore=1
    up sysctl -w net.ipv4.conf.lo.arp_announce=2
    up sysctl -w net.ipv4.conf.lo.rp_filter=0
```

### CentOS/RHEL

```bash
# /etc/sysconfig/network-scripts/ifcfg-lo:0
DEVICE=lo:0
IPADDR=192.168.1.100
NETMASK=255.255.255.255
ONBOOT=yes

# /etc/sysctl.conf
net.ipv4.conf.lo.arp_ignore = 1
net.ipv4.conf.lo.arp_announce = 2
net.ipv4.conf.lo.rp_filter = 0
```

### systemd-networkd

```bash
# /etc/systemd/network/lo-vip.network
[Match]
Name=lo

[Network]
Address=192.168.1.100/32

[Link]
MTU=1500
```

## 設定の確認

### Loopback IP の確認

```bash
ip addr show lo
# または
ifconfig lo
```

### ARP 設定の確認

```bash
cat /proc/sys/net/ipv4/conf/lo/arp_ignore
cat /proc/sys/net/ipv4/conf/lo/arp_announce
```

### RP Filter 設定の確認

```bash
cat /proc/sys/net/ipv4/conf/lo/rp_filter
```

### MTU 設定の確認

```bash
ip link show eth0
# または
ifconfig eth0
```

## トラブルシューティング

### VIP にアクセスできない

1. Loopback IP が正しく設定されているか確認
2. ARP 設定が正しいか確認
3. RP Filter が無効化されているか確認

### パケットが破棄される

1. MTU 設定が適切か確認
2. ファイアウォールの設定を確認
3. ルーティングテーブルを確認

### 非対称ルーティングの問題

1. RP Filter が無効化されているか確認
2. ルーティングテーブルを確認
3. ネットワーク設定を確認

## セキュリティ考慮事項

- VIP は loopback インターフェースに設定し、外部から直接アクセスできないようにする
- ファイアウォールで適切に制限する
- ARP 応答を無効化することで、VIP のスプーフィングを防止

## 次のステップ

- [インストール手順](./installation.ja.md) を参照して、arca-lb をインストールします
- [設定ガイド](./configuration.ja.md) を参照して、詳細な設定を行います
