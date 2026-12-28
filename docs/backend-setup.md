# Backend Server Setup Guide

[English](./backend-setup.md) | [日本語](./backend-setup.ja.md)

This document explains how to configure backend servers for arca-lb.

## Overview

arca-lb supports multiple encapsulation methods. Backend configuration depends on the VirtualIP `encapType` setting (configured via CRD, Controller REST API, or `arcalbctl`):

- **GRE4/GRE6**: Uses GRE encapsulation. Configure one GRE tunnel per LB node on the backend (see below) and adjust MTU.
- **DSCP (L3DSR)**: Direct Server Return using DSCP marking. The LB rewrites the destination to the real server IP and sets DSCP; the backend must rewrite the destination back to the VIP (DSCP-to-VIP mapping) so replies use the VIP as source. Disable ARP responses and RP filtering as described below.
- **NAT4/NAT6**: NAT-based. The LB nodes need `lb conf ip4-src-address <LB data IP>` and the `lb set interface nat4 in <interface>` return-path feature enabled on the backend-facing interface.

This guide covers L3DSR and GRE4 setups.

## GRE4 Tunnel Configuration

For a GRE4 VIP, the LB sends the client packet inside GRE to the real server's
IP. Create one GRE tunnel per LB node on every backend (using the LB VPP
data-plane addresses, not the management addresses):

```bash
# On backend01 (10.80.0.11), with LB VPP addresses 10.80.0.21 and 10.80.0.22
modprobe ip_gre
ip tunnel add arca-lb01 mode gre local 10.80.0.11 remote 10.80.0.21 ttl 64
ip link set arca-lb01 up
ip tunnel add arca-lb02 mode gre local 10.80.0.11 remote 10.80.0.22 ttl 64
ip link set arca-lb02 up

# Also configure the VIP on loopback (see below) so the decapsulated
# packet is delivered locally and replies are sourced from the VIP.
ip addr add 10.80.0.100/32 dev lo
```

## Configure Loopback IP

Configure the VIP on the loopback interface.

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

### Linux (ip command)

```bash
# ip addr add 192.168.1.100/32 dev lo
```

## ARP Configuration

**L3DSR only**: Disable ARP replies for the VIP (backends must not answer ARP in L3DSR).

### Linux

```bash
# Disable ARP replies
echo 1 > /proc/sys/net/ipv4/conf/lo/arp_ignore
echo 2 > /proc/sys/net/ipv4/conf/lo/arp_announce

# Persist (/etc/sysctl.conf)
net.ipv4.conf.lo.arp_ignore = 1
net.ipv4.conf.lo.arp_announce = 2
```

## RP Filter Configuration

**L3DSR only**: Disable Reverse Path Filtering to allow asymmetric routing.

### Linux

```bash
# Disable RP filter
echo 0 > /proc/sys/net/ipv4/conf/lo/rp_filter
echo 0 > /proc/sys/net/ipv4/conf/all/rp_filter
echo 0 > /proc/sys/net/ipv4/conf/default/rp_filter

# Persist (/etc/sysctl.conf)
net.ipv4.conf.lo.rp_filter = 0
net.ipv4.conf.all.rp_filter = 0
net.ipv4.conf.default.rp_filter = 0
```

## L3DSR Destination Rewrite

In L3DSR mode the packet arriving at the backend has the real server IP as
destination and the VIP encoded in the DSCP field. The backend must map the
DSCP value back to the VIP and rewrite the destination address before local
delivery; otherwise the TCP stack replies from the real server IP and the
client rejects the response. Use a stateless DSCP-to-VIP rewrite (or GRE4/NAT4
where applicable) on the backend data plane.

## MTU Configuration

**GRE4/GRE6 only**: Adjust MTU for GRE encapsulation. GRE headers add roughly 24 bytes of overhead; setting MTU to 1450 is recommended.

### Linux

```bash
# Set MTU to 1450 (accounts for ~24 bytes GRE4 overhead)
ip link set dev eth0 mtu 1450

# Persist (/etc/network/interfaces or NetworkManager)
```

## OS Examples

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

## Validation

### Verify loopback IP

```bash
ip addr show lo
# or
ifconfig lo
```

### Verify ARP settings

```bash
cat /proc/sys/net/ipv4/conf/lo/arp_ignore
cat /proc/sys/net/ipv4/conf/lo/arp_announce
```

### Verify RP filter settings

```bash
cat /proc/sys/net/ipv4/conf/lo/rp_filter
```

### Verify MTU

```bash
ip link show eth0
# or
ifconfig eth0
```

## Troubleshooting

### Cannot reach the VIP

1. Confirm the loopback IP is configured correctly.
2. Confirm ARP settings are correct.
3. Confirm RP filter is disabled.

### Packets are dropped

1. Check MTU settings.
2. Verify firewall rules.
3. Check the routing table.

### Asymmetric routing issues

1. Confirm RP filter is disabled.
2. Check routing tables.
3. Validate network settings.

## Security Considerations

- Configure VIPs on the loopback interface so they are not directly reachable from outside.
- Restrict access with firewall rules.
- Disabling ARP replies helps prevent VIP spoofing.

## Next Steps

- See [Installation](./installation.md) to install arca-lb
- See the [Configuration Guide](./configuration.md) for detailed settings
