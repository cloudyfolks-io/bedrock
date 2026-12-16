# Network reference design

This page is the network design that Bedrock and Fabric are built and tested
for: what the switches must do, the two supported host layouts, the bond
options, the MTU budget, the failover timers, the BGP and BFD settings, and a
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

Fabric puts `bond0` into the OVS bridge on each gateway host. Because
`bond0.10` is in `vlanInterfaces`, Fabric moves its addresses and routes to an
OVS internal port tagged with VLAN 10, so the host keeps its management
address. Costs of this layout:

- The management traffic of a gateway host passes through OVS. A restart of
  `ovs-ovn` on the host, for example during a Fabric upgrade, also interrupts
  its management network (etcd, Ceph, the API) for the time OVS needs to come
  back. The upgrade restarts one host at a time, so quorum holds, but plan
  the upgrade window for it.
- The management address moves to an interface with another MAC when Fabric
  starts. Peers learn the new MAC from ARP; switches must accept the move.
- Hosts without the `fabric-gateway` role keep the address on `bond0.10`.
- Qualify the layout on the simulated fabric (scenario S1-26, one-bond
  variant) before you run production on it.

Bond `bond0` must carry no address itself in this layout.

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
exception is the one-bond layout above.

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

Fabric (v1.2.8) watches the carrier of the provider interface of each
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
| Guest MTU (`network.mtu`) | 1500 | Safe for guests that talk to the internet. A Subnet `mtu` above the underlay MTU minus 100 is refused (`MTUExceedsUnderlay`) |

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

## BGP and BFD

Used only with `network.eip-mode: bgp`.

| Setting | Default | Note |
|---|---|---|
| `network.bgp.local-asn` | none | The cluster ASN (private, for example 65010) |
| `network.bgp.peers` | none | `<ToR address>@<ASN>` on the transit VLAN, one per ToR |
| `network.bgp.transit-network` | none | The provider network of the transit VLAN |
| `network.bgp.router-id` | empty | Must stay empty (a value is refused): each gateway node uses its InternalIP. To choose the id of a node, set the Node annotation `fabric.cloudyfolks.io/bgp_router_id` (Fabric v1.2.8), a different address on each gateway node |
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
- Prefix filter: accept only /32s from the elastic IP ranges, never the load
  balancer plane (`network.load-balancer.cidr`), with a max-prefix limit.
- ECMP from the ToRs to the spine; the hosts do no ECMP (one chassis per
  elastic IP).
- The alerts `FabricBGPPeerDown` and `FabricBGPNodeIsolated`
  (`docs/alerts.md`) watch the sessions.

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
11. **One-bond layout only.** Restart `ovs-ovn` on one gateway host and
    measure the management outage of that host (etcd member, ping to its
    management address); it must stay below the etcd and Ceph timeouts.
12. **Alerts.** During steps 4 to 10 the expected alerts fire and clear;
    `FabricBGPPeerDown` fires when a session stays down for 2 minutes and
    `FabricProviderUplinkDown` during step 10.
