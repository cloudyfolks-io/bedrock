# Network reference design

This page is the network design that Bedrock and Fabric are built and tested
for: what the switches must do, the two supported host layouts, the bond
options, the MTU budget, the gateway failover timers, the BGP and BFD settings, and a
go-live checklist for the first site. Give it to the network team before the
install. `docs/install-datacenter.md` is the install procedure;
`docs/network.md` describes the network objects of the platform.

The numbers on this page come from the product defaults and from the
simulated fabric of the lab (two ToRs, LACP and active-backup bonds, MTU
9000, BGP with BFD). The simulation cannot prove throughput, NIC offloads,
real MLAG behaviour or vendor defaults: the [go-live
checklist](#go-live-checklist) covers those on the real hardware.

## What the hosts need from the network

| Area | What Bedrock and Fabric do | What the switches must do |
|---|---|---|
| Management | One L2 network for all hosts. The default route of each host is on it. k0s, etcd, the kubelet, Ceph and the Geneve overlay (UDP 6081) all use the address of this network. kube-vip announces the API VIP with ARP. | Access port or tagged VLAN on every host port, the same VLAN on both ToRs. Allow all traffic between the hosts. |
| Provider networks | One Fabric `ProviderNetwork` per provider interface on the hosts with the `fabric-gateway` role: Fabric puts the NIC or bond into an OVS bridge `br-<name>`, and makes one `Vlan` per VLAN id (0 is untagged). | 802.1Q trunk with the provider VLANs (or the native VLAN for VLAN 0) on every gateway host port, with the same interface name on each host. |
| Failover of addresses | A gateway or a VIP moves to another host and keeps its MAC (OVN gateway ports) or keeps its IP with a new MAC (kube-vip). The new holder sends gratuitous ARP. | Accept MAC moves of many MACs at once (no MAC-move err-disable, no port-security MAC limit). Accept gratuitous ARP for existing entries. See [ARP and MAC tables](#arp-and-mac-tables). |
| BGP mode | The FRR agent `fabric-frr` on each gateway node peers with `network.bgp.peers` on the transit VLAN, advertises the elastic IP /32s with the next hop of the VPC gateway port, and installs no learned route. | eBGP on the transit VLAN, accept a third-party next hop on the shared subnet, GR helper, BFD, a prefix filter for /32s from the cluster range, a max-prefix limit. See [BGP and BFD](#bgp-and-bfd). |
| MTU | The pod MTU is the NIC MTU minus 100 (Geneve). Guests get `network.mtu`. | The same IP MTU on every host port, VLAN and ToR-to-ToR link. See [MTU budget](#mtu-budget). |
| Not needed | No DHCP relay, no PXE, no LLDP, no multicast or IGMP snooping on the underlay (Geneve is unicast), no STP from the hosts (bonds and OVS bridges send no BPDU). | Edge ports with BPDU guard are safe. |

## Host layouts

Two layouts are supported. Pick one per site and use it on every host.

### Two bonds

```
eno1 + eno2 -> bond0            management (access or tagged), default route
eno3 + eno4 -> bond1            provider trunk: VLANs of the provider networks
```

```yaml
spec:
  network:
    managementInterface: bond0
    fabric:
      providerNetworks:
        - {name: public, interface: bond1, vlan: 100, cidr: 192.0.2.0/24, gateway: 192.0.2.1}
        - {name: services, interface: bond1, vlan: 200, cidr: 203.0.112.0/22, gateway: 203.0.112.1, role: services}
```

Management, etcd, Ceph and the overlay never pass through OVS. A restart of
`ovs-ovn` (every Fabric upgrade restarts it on each host, one host at a time)
touches only the provider networks of that host. This is the recommended
layout.

### One bond with VLANs

```
eno1 + eno2 -> bond0            trunk: management VLAN 10 and the provider VLANs
bond0.10                         management interface, default route
```

```yaml
spec:
  network:
    managementInterface: bond0.10
    fabric:
      providerNetworks:
        - {name: public, interface: bond0, vlan: 100, cidr: 192.0.2.0/24, gateway: 192.0.2.1, vlanInterfaces: [bond0.10]}
        - {name: services, interface: bond0, vlan: 200, cidr: 203.0.112.0/22, gateway: 203.0.112.1, role: services, vlanInterfaces: [bond0.10]}
```

Fabric puts `bond0` into the OVS bridge on each gateway host. `bond0.10`
stays a kernel VLAN device with the management address and the default
route, as netplan made it: Linux delivers a frame tagged 10 to `bond0.10`
before the OVS bridge of `bond0` sees it, and sends from `bond0.10` straight
out of `bond0`. So the management network, etcd, Ceph, the overlay and the
API VIP never pass through OVS, also on a gateway host:

- A restart of `ovs-ovn` (every Fabric upgrade restarts it on each host) does
  not touch the management network of the host.
- The management address keeps the MAC of `bond0`; nothing moves when Fabric
  starts.
- A reboot needs no step from Bedrock or Fabric: netplan creates `bond0` and
  `bond0.10` with the address before k0s starts, and OVS adds `bond0` to the
  bridge later.
- kube-vip announces the VIP on `bond0.10`, and the API server, etcd and the
  kubelet advertise the address of `bond0.10`, as with any
  `managementInterface`.

`vlanInterfaces` declares the management VLAN interface to Bedrock: `bedrock
init` accepts it as the management interface, and no provider network may
use its VLAN id (the kernel would take that VLAN before OVS). Bedrock does
not write the list to the Fabric `ProviderNetwork`: Fabric v1.2.7 moved the
addresses of a listed interface to an OVS internal port tagged 10, which
never receives a frame while `bond0.10` exists, and the host lost its
management network as soon as `bond0` joined the bridge (simnet finding
F-1bond). Fabric v1.2.9, which Bedrock pins, keeps listed interfaces as kernel
devices too, and puts back the addresses that an earlier version moved.

Costs of this layout:

- Management, storage and the provider networks share the links of one bond:
  a fault of the bond, or a switch port that drops a VLAN, takes all of them.
  Size the bond for Ceph and the provider traffic together.
- Do not create other VLAN interfaces of `bond0` with the VLAN id of a
  provider network on a gateway host: the kernel takes that VLAN, and the
  provider network gets no traffic on that host.
- A planned move of a gateway port (an upgrade drains its host) can cut the
  router port of a VPC for about 8 s with Layer-2 elastic IPs. See
  [Planned gateway moves](#planned-gateway-moves).
- Qualify the layout on the simulated fabric (the one-bond scenarios of S1-B)
  before you run production on it; until then it has passed only the kernel
  check below.

Bond `bond0` must carry no address itself in this layout.

What S1-B must verify live on the one-bond layout: the install of three
controllers with `managementInterface: bond0.10` (the join of the second and
third host through the VIP); no management loss while Fabric puts `bond0`
into `br-<name>`; an `ovs-ovn` restart and a Fabric upgrade on the VIP holder
and on the gateway host with no loss of ping, etcd member or Ceph OSD; a
reboot of a gateway host (the management address back on `bond0.10` without
any step, the VIP and the gateway ports back); the scenarios of layout two
(member and ToR failures, gateway hard stop, uplink loss) on the one bond;
and, from a host upgraded from a Fabric that made a `kv10-` internal port,
that the port is gone and the address is on `bond0.10`. A kernel check on the
lab (Ubuntu 24.04 kernel, Fabric OVS) already showed it with a veth pair in
place of the bond: the host VLAN answered with its parent in OVS and with
the parent out of OVS; an internal port tagged with the same VLAN got no
reply while the kernel VLAN device existed (up or down) or was recreated,
and got replies only once the device was deleted.

### Management and provider interfaces

Fabric takes a provider interface into an OVS bridge. `bedrock init` refuses
a management interface that would go with it:

- the management interface is a provider interface;
- the management interface sits on a provider interface (a VLAN interface of
  it, or another device on top of it) and is not in its `vlanInterfaces`;
- the management interface is under a provider interface (its VLAN parent,
  or a member of the provider bond).

Config validation sees the names (`bond0.10` sits on `bond0`). The preflight
check `management-provider` also reads `/sys/class/net/<name>/lower_*` on the
host, so it sees bond members and VLAN interfaces with other names. The only
exception is the one-bond layout above, where the management interface is a
kernel VLAN interface of the provider bond that OVS does not take.

A VLAN interface of the provider bond that is not the management interface,
for example a tenant leg, is not touched by this check.

## Bonds

Bedrock creates no bond: the OS does (netplan, NetworkManager, or the Host
`nmstate` field, which needs NetworkManager). Use the same bond options on
every host.

| Option | LACP to an MLAG pair (recommended) | Active-backup to two independent ToRs |
|---|---|---|
| Mode | `802.3ad` | `active-backup` |
| Link failure detection | `lacp_rate fast` (LACPDU every second, member out after 3 s of silence), `miimon 100` | `miimon 100` |
| Fail-back | not needed: both members forward | `primary_reselect failure` (stay on the new member), or `updelay` at least the forwarding delay of the switch port |
| Gratuitous ARP on failover | not needed | `num_grat_arp 3` and `num_unsol_na 3` |
| Hash | `xmit_hash_policy layer3+4` | not used |
| Switch side | One LACP port channel across the MLAG pair, `lacp rate fast`, no LACP fallback needed (no PXE) | Two access or trunk ports, the VLANs on both ToRs and on the inter-switch link |
| Silent link failure (carrier up, no traffic) | Detected by LACP in 3 s | Not detected: the host blackholes for the whole fault |
| Measured on the simulated fabric (S0) | member cut: no loss; member back: at most 170 ms | member cut: 90 ms |

Example (netplan, LACP):

```yaml
network:
  bonds:
    bond0:
      interfaces: [eno1, eno2]
      mtu: 9000
      parameters: {mode: 802.3ad, lacp-rate: fast, mii-monitor-interval: 100, transmit-hash-policy: layer3+4}
  vlans:
    bond0.10: {id: 10, link: bond0, mtu: 9000, addresses: [172.31.10.11/24], routes: [{to: default, via: 172.31.10.1}]}
```

Use 802.3ad with `lacp_rate fast` wherever the switches form an MLAG pair:
it is the only option that detects a member that keeps its carrier but stops
forwarding. Use active-backup with `miimon 100` only when the ToRs are
independent, and accept that limit; ARP monitoring (`arp_interval 1000`,
`arp_ip_target` the management gateway, `arp_validate all`) detects it, but
it replaces `miimon` (the kernel runs one of the two) and makes every
failover depend on the gateway answering ARP.

Do not use `primary_reselect always` (the default) with active-backup: the
bond moves back to the primary member the moment its carrier returns, with a
single gratuitous ARP, while the switch port may not forward yet and the
other ToR still has the host MAC on the old port. Traffic blackholes until
the MAC tables age out. `primary_reselect failure`, or an `updelay` of at
least the forwarding delay of the switch port, and three gratuitous ARPs and
unsolicited neighbour advertisements avoid it.

Fabric (v1.2.9 and later) watches the carrier of the provider interface of each
gateway node and moves the external gateways off a node that lost it; the
alert `FabricProviderUplinkDown` reports it. A bond loses carrier only when
the bond takes out its last member, which needs `miimon` (or LACP): a bond
without link monitoring keeps carrier on a dead member and Fabric does not
move the gateways.

## MTU budget

| Layer | MTU | Note |
|---|---|---|
| Switch ports and inter-switch links | 9216 (L2) | At least 9014; the same on every port and VLAN |
| Host NICs, bonds, VLAN interfaces, OVS bridges | 9000 | The same on every host |
| Geneve overhead | 100 bytes | Fabric subtracts it |
| Pod MTU (`spec.network.podMTU`) | empty: 8900 | Ceph and live migration ride the overlay, so they gain from it |
| Guest MTU (`network.mtu`) | 1500 | Safe for guests that talk to the internet. A Subnet `mtu` above the underlay MTU minus 100 is refused (`MTUExceedsUnderlay`). Empty: the guest interface gets the pod MTU (8900), and so does DHCP (Fabric v1.2.9 and later; v1.2.7 offered 1400 by DHCP) |

Rules:

- Keep the NIC MTU equal on all hosts, or set `spec.network.podMTU`
  explicitly. With different NIC MTUs and an empty `podMTU`, the pod MTU
  differs per node and large packets between nodes are lost.
- A switch port with a smaller MTU than the host loses large Geneve packets
  without an error: small packets (ping, etcd heartbeats) work, Ceph and
  large transfers stall. `bedrock init` and `bedrock join` probe the path:
  see [Path MTU check](#path-mtu-check).

### Path MTU check

The preflight check `path-mtu` sends ping with "don't fragment" at the MTU of
the management interface (payload = MTU - 28 bytes) to the API VIP on
`bedrock join` and to the default gateway on `bedrock init`, from the
management interface. It is fatal when that size does not pass but a small
ping does: some device on the path has a smaller MTU than the host. Fix the
MTU of the switch ports, or lower the host MTU, then run the command again.
When the target does not answer ping at all, the check warns and does not
block. The check proves the path to one target only; the go-live checklist
proves every host pair.

## ARP and MAC tables

| Event | What moves | What the switch sees |
|---|---|---|
| API VIP failover (kube-vip, lease 15 s) | The VIP moves to another controller with that controller's MAC | Gratuitous ARP for the VIP from the new holder |
| L2 gateway failover (OVN, BFD between chassis) | The gateway port keeps its MAC and moves to another gateway host | MAC move of `#VPCs x #tenant provider networks` MACs to another port at once |
| Live migration | Nothing on the provider network (NAT is centralized) | Nothing |

Requirements:

- Accept gratuitous ARP that updates an existing entry (often off by default
  on routers: "arp accept gratuitous" / "ip arp gratuitous update").
- Keep the ARP timeout of the router on the management and provider VLANs at
  or below the MAC ageing time, and both short enough for the failover you
  accept: a switch that ignores gratuitous ARP keeps the old entry until it
  expires. Vendor defaults of 4 hours are too long; 300 s or less is a
  common choice.
- No MAC-move dampening or err-disable on host ports, no port-security MAC
  limit below the number of gateway MACs per port.
- Storm control must not police the burst of gratuitous ARP after a gateway
  failover (one per gateway port).

API VIP failover: kube-vip renews its lease every 2 s and holds the VIP while
a renewal succeeds within 10 s (lease 15 s, renew deadline 10 s, retry 2 s).
After a hard loss of the holder (power, kernel, a cut of its management
links) another controller takes the lease when it runs out: up to about 15 s
plus the retry and the gratuitous ARP, 19 to 20 s measured on the simulated
fabric (S1-B). External clients, kubeconfigs and joins use the VIP and wait
that long. In-cluster clients do not depend on the VIP: the `kubernetes`
Service lists the management address of each controller, so pods, the
operator and Velero keep the API through the other controllers. Planned
restarts (upgrades) move the lease before they stop the holder: 0.2 s.
Details in [kube-vip leases](network.md#kube-vip-leases).

## Gateway failover

The external gateway of a VPC (its router port on a provider network) runs on
one gateway host at a time. The Geneve tunnels between the hosts run BFD;
when the active gateway host stops answering, the next gateway host claims
the port, sends gratuitous ARP and keeps the MAC.

| Phase | Default | Setting |
|---|---|---|
| Tunnel BFD detects the dead host | about 3 s: multiplier 3 x 1000 ms (OVS defaults; the transmit interval is 100 ms) | `network.tunnel-bfd-detect-multiplier`, `network.tunnel-bfd-receive-interval-ms`, `network.tunnel-bfd-transmit-interval-ms` (Fabric v1.2.9) |
| The new gateway notices that its OVN SB server died with the host, when it was on that host, and commits its claim (to a new SB leader when the leader died too) | up to 2 s, plus the election when the SB leader died | Fabric chart `ovsOvn.ovnRemoteProbeInterval`, 1000 ms in Bedrock; `central.electionTimer`, 1000 ms in Bedrock (Fabric v1.2.9) |
| Claim, gratuitous ARP, ToR MAC move | about 1 s | none |

Measured on the simulated fabric: about 2 s with tunnel BFD 300 ms x 3 and
3.9 s with the defaults; in the worst case (the dead host held the SB leader
and the SB session of the new gateway) 3.6 to 4.3 s with the 1 s probe and a
1 s election timer, against 7.4 to 13 s with 5 s for both. With a 2 s election
timer one run in two took 8.1 s: the claim reached a follower that forwarded it
to the dead leader, and raft fails such a command only after two election
timers. The new gateway forwards only after its claim is committed, so the SB
session and the election, not BFD, set the worst case. Elastic IPs with distributed NAT on other hosts lose nothing.

### Planned gateway moves

An upgrade drains each gateway host in turn, and its gateway ports move to
another gateway host and back. OVN moves a port at once: the old chassis
releases it and the new one claims it in the same millisecond. What remains
is the time the outside network takes to learn the new place of the
router port's MAC.

- **Known limitation: one-bond layout with Layer-2 elastic IPs
  (`eipMode: l2`).** The router port of a VPC (its external gateway address)
  can be unreachable from outside for about 8 s at each planned move: the
  ToRs learn the MAC on the new host's port only from the gratuitous ARPs of
  the new chassis, and the first one can come too early or get lost. The
  simulated fabric (S1-C) measured 8.2 s and 8.1 s at the two moves of one
  upgrade, and 1.1 s for the same moves in another upgrade. The elastic IPs
  of the VMs (distributed NAT on their own hosts) lost at most 1.2 s. A
  later Fabric release fixes it (a gratuitous ARP again once the flows of
  the new chassis are in place). Until then, expect one gap of up to about
  8 s for traffic to the router port at each gateway move in an upgrade
  window.
- **Two bonds, and BGP elastic IPs.** Planned moves stay under 1.5 s
  (S1-B: at most 1.4 s with routed /32s; no MAC table to relearn).

The unplanned failover of the table above (a gateway host that stops) is not
affected: 3.8 s on the one-bond layout in S1-C.

The tunnel BFD Settings go to the Fabric controller flags `--tunnel-bfd-*`,
which set the `NB_Global` options `bfd-min-rx`, `bfd-min-tx` and `bfd-mult`;
`ovn-controller` writes them to every tunnel interface. Detection takes about
the multiplier times the larger of the receive and transmit intervals.
Empty keeps the OVS default. The intervals take 100 to 60000 ms and the
multiplier 2 to 255. They are values of the Fabric release: a change reaches
the cluster at the next upgrade run and restarts the Fabric controller; the
hosts apply it to their tunnels without a restart. Fabric v1.2.9, which
Bedrock pins, renders them; the Fabric v1.2.7 chart ignored them and kept the
OVS defaults.

Shorter timers shorten the failover but run in `ovs-vswitchd` on every host:
a busy or briefly stalled host then counts as dead and moves its gateway
ports for nothing (each move is a gratuitous ARP burst and a short loss for
the VPCs on it). 300 ms x 3 (about 1 s) is a reasonable floor on quiet
hosts; keep the default where hosts are loaded. Measure it on the site (the
go-live checklist step 9) before production.

## BGP and BFD

Used only with `network.eip-mode: bgp`.

| Setting | Default | Note |
|---|---|---|
| `network.bgp.local-asn` | none | The cluster ASN (private, for example 65010) |
| `network.bgp.peers` | none | `<ToR address>@<ASN>` on the transit VLAN, one per ToR |
| `network.bgp.transit-network` | none | The provider network of the transit VLAN |
| `network.bgp.router-id` | empty | Must stay empty (a value is refused): each gateway node uses its InternalIP. To choose the id of a node, set the Node annotation `fabric.cloudyfolks.io/bgp_router_id` (Fabric v1.2.9), a different address on each gateway node |
| `network.bgp.hold-time` / `keepalive-time` | `9s` / `3s` | Without BFD the hold time is the detection time |
| `network.bgp.graceful-restart` | `true` | The ToR must be a GR helper: it keeps the routes while `fabric-frr` restarts |
| `network.bgp.bfd` | `true` | BFD on every peer |
| `network.bgp.bfd-detect-multiplier` | empty (3) | Packets lost before BFD declares the peer down |
| `network.bgp.bfd-receive-interval-ms` / `bfd-transmit-interval-ms` | empty (300) | Detection time = multiplier x the slower interval of both sides: 0.9 s by default |
| `network.bgp.password-secret` | empty | Name of a Secret in `bedrock-system` with the key `password`: TCP-MD5 password of every peer. One word without spaces, at most 80 bytes |

Switch side:

- eBGP to each gateway node on the transit VLAN, with the same password and
  matching BFD timers. Software BFD on hosts is reliable at 300 ms x 3;
  shorter intervals need a quiet host.
- Accept a next hop that is not the peer address (third-party next hop on
  the shared transit subnet): the next hop is the VPC gateway port.
- A redundant first-hop gateway on the transit VLAN (VRRP, or the anycast
  gateway of an MLAG or EVPN pair), and that address as the `gateway` of the
  transit provider network. The VPCs learn no route from the peers: their
  default route goes to this gateway. With the address of one ToR there, the
  loss of that ToR cuts the traffic of every elastic IP until it returns
  (more than 60 s in the lab) although BGP moves the inbound routes in under
  a second. The operator warns (`BGPNotConfigured` event on
  `network.provider-networks`) when the gateway is a peer address.
- Prefix filter: accept only /32s from the elastic IP ranges, never the load
  balancer plane (`network.load-balancer.cidr`), with a max-prefix limit.
- ECMP from the ToRs to the spine; the hosts do no ECMP (one chassis per
  elastic IP).
- The alerts `FabricBGPPeerDown` and `FabricBGPNodeIsolated`
  (`docs/alerts.md`) watch the sessions.

Measured on the simulated fabric (S1-B: mode I active-backup bonds, layout
`two`, BGP with BFD 300 ms x 3, transit gateway on VRRP with 200 ms adverts,
tunnel BFD 300 ms x 3, three hosts):

| Event | Elastic IP loss |
|---|---|
| BFD to one ToR lost, BGP to the other stays | none (0.1 s) |
| `clear bgp` on a ToR; `fabric-frr` restart (graceful restart) | 0.1 s; 0.2 s |
| ToR down / back (VRRP adverts 200 ms) | 1.1 s / 1.7 s (4.2 s / 0.1 s with 1 s adverts) |
| Spine down 60 s | east-west none; external back 3.9 s after the spine starts (its BGP start) |
| Gateway host lost | 1.9 to 2.0 s |
| Gateway host lost that also held the OVN SB leader, with the new gateway's SB session on it (worst case) | 3.6 to 4.3 s with the 1 s remote probe and 1 s election timer (8.1 s once with a 2 s timer; 7.4 to 13 s with 5 s for both) |
| The lost gateway host returns | 1.1 to 1.3 s, one planned move after its hold lifts |
| Gateway node loses both BGP sessions (`bgp-isolated`) | 11.8 s, then 1.1 s on its return |
| Upgrade restarts `ovs-ovn` on the gateway node (gateway hold) | 1.2 to 2.7 s away, 1.2 s back |
| Services-plane LoadBalancer VIP, holder lost / planned move | up to 1.1 s / 1.1 s |
| API VIP (kube-vip 15/10/2 s), holder lost / planned move | 19 to 20 s (11.8 s with 10/7/1, which lost the lease under etcd stalls of 7 to 13 s in S1-C) / 1.2 s |
| Whole fabric down 150 s, then back | API 8 to 9 s, ovn-central 3/3 Ready 17 to 31 s, no manual step |

A gateway node that returns keeps the hold label until it has been Ready
for 30 s, its `ovn-controller` is connected and the BFD of every Geneve
tunnel is up; the gateways then move back in one planned move.

## Storage and migration networks

Ceph replication and live migration ride the Geneve overlay on the
management network. A dedicated storage or migration VLAN is not supported
in this release: `bedrock init` refuses `spec.network.storageVlan` and
`spec.network.migrationVlan`, and the Settings `storage.network` and
`migration.network` accept only an empty value. Size the management bonds
for Ceph traffic (2 x 25 GbE is a common choice) and use MTU 9000.

## Firewall ports

Allow all traffic between the hosts on the management network. The ports in
use are listed in `docs/install-datacenter.md#firewall`.

## Go-live checklist

The lab simulation proves the logic of each failover, not the behaviour of
the real switches. Do these on the first real site, with the network team,
before tenants use it (about half a day). Record each result.

1. **Cabling and bonds.** On each host, `cat /proc/net/bonding/bond*`: every
   member up, LACP partner MAC and aggregator id the same on all members
   (LACP), or the active member on ToR-A (active-backup).
2. **MTU, every pair.** From each host to every other host, on every VLAN
   that carries host traffic: `ping -M do -s 8972 -c 3 <peer>` passes and
   `ping -M do -s 8973 <peer>` fails with "message too long" locally (not a
   timeout). Then from a pod on each node to a pod on every other node:
   `ping -M do -s 8872`.
3. **Throughput.** `iperf3` host to host and pod to pod across ToRs, 30 s,
   at least 80 % of line rate; Ceph `rados bench` after the install.
4. **Pull one cable per host** (one bond member), on the VIP holder and on
   the active gateway host: VM, VIP and elastic IP pings lose at most 1 s;
   no etcd leader change; no Ceph OSD down.
5. **Silent failure.** Shut a member on the switch side only (carrier may
   stay up on some optics): with LACP the bond takes it out within 3 s; with
   active-backup and `miimon` record that the host loses traffic until the
   port is back (the known limit). Bring the member back: with
   active-backup the bond must not fail back before the switch port
   forwards (`primary_reselect failure` or `updelay`).
6. **Reload one ToR.** All pings recover within 2 to 4 s; etcd keeps its
   quorum; Ceph marks no OSD down; with BGP, routes converge on the other ToR
   within 2 s. Watch the ToR boot: ports must not come up before routing and
   MLAG are ready, or the hosts blackhole traffic for that time.
7. **BGP.** `clear bgp` on one ToR: elastic IPs reachable through the other
   ToR within 1 s. Delete the `fabric-frr` pod on the active chassis: the ToR
   keeps the routes (GR helper), loss at most 1 s. Check that the ToR sees
   only /32s and never the load balancer plane, and that each gateway node
   has its own router id.
8. **VIP failover.** Stop the VIP holder (power off): the API answers again
   through the VIP within 25 s. Capture on the ToR: gratuitous ARP from the
   new holder within 1 s of the takeover, and the router's ARP entry updated
   by it, not by expiry.
9. **Gateway failover.** Stop the active gateway host, and in a second run
   only its `ovs-ovn` pod: an external client reaches an elastic IP again
   within 10 s; the ToR MAC table shows the gateway MAC on the new port.
10. **Provider uplink loss.** Shut the provider trunk of the active gateway
    host on the switch: the elastic IPs move to another gateway within 10 s.
11. **One-bond layout only.** Restart `ovs-ovn` on one gateway host: ping to
    its management address, its etcd member and its OSDs lose nothing (the
    management VLAN does not pass through OVS). Reboot it: the management
    address comes back on `bond0.10` and the host rejoins without a step.
12. **Alerts.** During steps 4 to 10 the expected alerts fire and clear;
    `FabricBGPPeerDown` fires when a session stays down for 2 minutes and
    `FabricProviderUplinkDown` during step 10.
13. **Bulk traffic beside etcd.** Bulk transfers (bundle copies, image
    pulls) must use a separate link, or a QoS class below the management
    VLAN, so that they cannot starve the management VLAN that carries etcd
    and the API. Copy a release bundle to a controller the way an upgrade
    will, and pull a large image on another one, while you watch the etcd
    peer round trip (`etcd_network_peer_round_trip_time_seconds`, p99 below
    10 ms), the k0s journal (no `rejected connection on peer endpoint`, no
    leader change) and an API probe through the VIP and through the
    `kubernetes` Service: no gap. In the lab, a bundle download over the
    shared links made the in-cluster API fail for about 28 s.
14. **One-bond layout with Layer-2 elastic IPs only.** Move a gateway port
    as an upgrade does (drain its host) and record the gap of the router
    port from outside; see [Planned gateway moves](#planned-gateway-moves).
