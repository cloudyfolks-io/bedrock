#!/usr/bin/env bash
# switch.sh: the switch plane of the simulated datacenter fabric. Runs as root on the switch machine
# (private-cloud), from the directory simnet.sh copies it to. See README section in docs/e2e.md.
#
#   switch.sh up       create or converge: ToR bridge(s), FRR routers, spine, sn-ext, cables to hosts
#   switch.sh down     remove everything up made and compare the network with the snapshot
#   switch.sh status   containers, bridges, LACP, VRRP, BGP, BFD
#   switch.sh check    baseline checks (LACP in sync, VRRP masters on ToR-A, BGP/BFD up, ECMP)
#   switch.sh heal     remove every fault and converge
#   switch.sh fault NAME ARGS...   see sw_fault
#
# Objects (all sn-*):
#   root netns   sn-g<i><c> cable tunnel (gretap+fou or vxlan), sn-w<i><c> veth patched to it
#   sn-tors      (mode L) bridge sn-br, per host bond sn-po<i><b> (802.3ad) over sn-p<i>a<b>, sn-p<i>b<b>
#   sn-tora/b    (mode I) bridge sn-br with ports sn-p<i>a*/sn-p<i>b*, ISL sn-isla/sn-islb
#   sn-tora-rt, sn-torb-rt, sn-spine   FRR containers, netns attached under the same name
#   sn-ext       netns "internet": 198.51.100.10, probes, optional egress NAT
#   sn-g<i>x1/x2, sn-w<i>x1/x2, sn-p<i>x1/x2   cables of the external peer bdrext on host SN_EXT_PEER,
#                access ports of ToR-A (sn-tors in mode L, sn-tora in mode I) in the public/services VLAN
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SN_ROLE=switch
# shellcheck source=lib.sh
. "$here/lib.sh"
SN_ENV=${SN_ENV:-$here/run.env}
[ -f "$SN_ENV" ] || SN_ENV=$here/topo.env
# shellcheck source=topo.env
. "$SN_ENV"
SN_RUN=${SN_RUN:-$here/run}
read -ra HOST_IPS <<<"$SN_HOST_IPS"
ALL_VIDS="$SN_MGMT_VLAN $SN_PROVIDER_VLANS"

sw_brns() { # SIDE (a|b): the netns of the ToR bridge of that side
  if [ "$SN_MODE" = L ]; then echo sn-tors; else echo "sn-tor$1"; fi
}
sw_bridge_namespaces() { if [ "$SN_MODE" = L ]; then echo sn-tors; else echo "sn-tora sn-torb"; fi; }

# --- containers --------------------------------------------------------------------------------
sw_state() {
  local st
  st=$(docker ps -a --filter "name=^$1\$" --format '{{.State}}' 2>/dev/null | head -n 1)
  echo "${st:-none}"
}

sw_image() {
  if ! docker image inspect "$SN_IMAGE" >/dev/null 2>&1; then
    docker pull -q "$SN_IMAGE" >/dev/null
    sn_record image "$SN_IMAGE"
  fi
}

# sw_container NAME TEMPLATE VARS...: an FRR container with no network of its own; its netns is
# attached as /run/netns/NAME so ip -n NAME can wire it. FRR starts once .wired exists.
sw_container() {
  local name=$1 tmpl=$2 dir="$SN_RUN/$1" st
  shift 2
  mkdir -p "$dir"
  (
    for kv in "$@"; do export "${kv?}"; done
    NAME=$name sn_render "$here/frr/$tmpl" >"$dir/frr.conf.new"
  )
  mv "$dir/frr.conf.new" "$dir/frr.conf"
  cp "$here/frr/daemons" "$here/frr/vtysh.conf" "$dir/"
  chmod 0755 "$dir"
  chmod 0644 "$dir/frr.conf" "$dir/daemons" "$dir/vtysh.conf"
  st=$(sw_state "$name")
  case "$st" in
    running) ;;
    none)
      rm -f "$dir/.wired"
      docker run -d --name "$name" --hostname "$name" --label sn-simnet=1 --network none --init \
        --cap-add NET_ADMIN --cap-add NET_RAW --cap-add SYS_ADMIN -v "$dir:/etc/frr" \
        --entrypoint /bin/sh "$SN_IMAGE" \
        -c 'until [ -e /etc/frr/.wired ]; do sleep 0.2; done; exec /usr/lib/frr/docker-start' >/dev/null
      sn_log "container $name" ;;
    *)
      rm -f "$dir/.wired"
      docker start "$name" >/dev/null
      sn_log "container $name started" ;;
  esac
  sn_record container "$name"
  sw_attach "$name"
}

sw_attach() {
  local name=$1 pid old
  pid=$(docker inspect -f '{{.State.Pid}}' "$name")
  [ "$pid" -gt 0 ] || sn_die "container $name has no pid"
  if ! sn_recorded attach "$name" "$pid" || ! sn_has_netns "$name"; then
    ip netns del "$name" 2>/dev/null || true
    ip netns attach "$name" "$pid"
    while read -r old; do sn_unrecord attach "$old"; done < <(sn_records attach | awk -v n="$name" '$1 == n')
    sn_record attach "$name" "$pid"
  fi
  sn_record netns "$name"
  sn_ip "$name" link set lo up
  ip netns exec "$name" sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.arp_ignore=1 \
    net.ipv4.conf.all.arp_announce=2 net.ipv6.conf.all.disable_ipv6=1 >/dev/null
}

sw_wired() { local n; for n in "$@"; do [ "$(sw_state "$n")" = running ] && touch "$SN_RUN/$n/.wired"; done; return 0; }

# sw_kill NAME: a router dies at once; deleting the attached netns drops its links.
sw_kill() {
  [ "$(sw_state "$1")" = running ] && docker kill "$1" >/dev/null
  ip netns del "$1" 2>/dev/null || true
  sn_log "container $1 killed"
}

# --- L2 ----------------------------------------------------------------------------------------
sw_bridge() {
  local ns=$1
  sn_netns_add "$ns"
  if ! sn_has_link "$ns" sn-br; then
    sn_ip "$ns" link add sn-br type bridge vlan_filtering 1 vlan_default_pvid 0 mcast_snooping 0
  fi
  sn_link_up "$ns" sn-br "$SN_MTU"
}

# sw_port_vlans NS PORT VIDS...: the port carries exactly these VLANs, tagged, with no PVID.
sw_port_vlans() {
  local ns=$1 port=$2 want cur v
  shift 2
  want=$(printf '%s\n' "$@" | sort -n | xargs)
  cur=$(sn_bridge "$ns" vlan show dev "$port" | awk 'NR > 1 { for (i = 1; i <= NF; i++) if ($i ~ /^[0-9]+$/) { print $i; break } }' | sort -n | xargs)
  if [ "$cur" != "$want" ] || sn_bridge "$ns" vlan show dev "$port" | grep -q PVID; then
    for v in $cur; do sn_bridge "$ns" vlan del dev "$port" vid "$v"; done
    for v in $want; do sn_bridge "$ns" vlan add dev "$port" vid "$v"; done
  fi
}

sw_master() { # NS DEV MASTER
  sn_ip "$1" -o link show dev "$2" | grep -q " master $3 " && return 0
  sn_ip "$1" link set dev "$2" down
  sn_ip "$1" link set dev "$2" master "$3"
}

sw_po() { # I B: the switch-side 802.3ad bond of host I bond B (mode L)
  local po="sn-po$1$2"
  if ! sn_has_link sn-tors "$po"; then
    sn_ip sn-tors link add "$po" address "02:53:ff:0$1:0$2:00" type bond mode 802.3ad lacp_rate fast \
      miimon 100 xmit_hash_policy layer2+3
  fi
  sn_ip sn-tors link set dev "$po" mtu "$SN_MTU"
  sw_master sn-tors "$po" sn-br
  # shellcheck disable=SC2046
  sw_port_vlans sn-tors "$po" $(sn_port_vids "$2")
  sn_ip sn-tors link set dev "$po" up
}

sw_cable() { # I C
  local i=$1 c=$2 ip key g w p ns
  ip=${HOST_IPS[$i]}
  key=$(sn_cable_key "$i" "$c")
  g="sn-g$i$c" w="sn-w$i$c" p="sn-p$i$c" ns=$(sw_brns "${c:0:1}")
  sn_cable_dev "$g" "$SN_SWITCH_IP" "$ip" "$key"
  if ! sn_has_link - "$w"; then
    ip link add "$w" mtu "$SN_MTU" type veth peer name "$p" mtu "$SN_MTU" netns "$ns"
  fi
  sn_record link - "$w"
  sn_link_up - "$w" "$SN_MTU"
  sn_mirred - "$g" "$w"
  if [ "$SN_MODE" = L ]; then
    sw_po "$i" "${c:1}"
    sw_master sn-tors "$p" "sn-po$i${c:1}"
  else
    sn_ip "$ns" link set dev "$p" mtu "$SN_MTU"
    sw_master "$ns" "$p" sn-br
    # shellcheck disable=SC2046
    sw_port_vlans "$ns" "$p" $(sn_port_vids "${c:1}")
  fi
  sn_ip "$ns" link set dev "$p" up
}

# sw_port_access NS PORT VID: the port is an access port of VID (untagged, PVID) and carries nothing else.
sw_port_access() {
  local ns=$1 port=$2 vid=$3 cur v
  cur=$(sn_bridge "$ns" vlan show dev "$port" | awk 'NR > 1 { for (i = 1; i <= NF; i++) if ($i ~ /^[0-9]+$/) { print $i; break } }' | xargs)
  if [ "$cur" != "$vid" ] || ! sn_bridge "$ns" vlan show dev "$port" | grep -q 'PVID.*Untagged'; then
    for v in $cur; do sn_bridge "$ns" vlan del dev "$port" vid "$v"; done
    sn_bridge "$ns" vlan add dev "$port" vid "$vid" pvid untagged
  fi
}

# sw_ext_peer: the cables of the external peer of the e2e tenant suite (host side: host.sh hs_ext).
sw_ext_peer() {
  [ -n "${SN_EXT_PEER:-}" ] || return 0
  local i=$SN_EXT_PEER c vid key g w p ns
  ns=$(sw_brns a)
  [ -n "${HOST_IPS[$i]:-}" ] || sn_die "SN_EXT_PEER=$i names no host"
  while read -r c _ vid _ _; do
    key=$(sn_cable_key "$i" "$c")
    g="sn-g$i$c" w="sn-w$i$c" p="sn-p$i$c"
    sn_cable_dev "$g" "$SN_SWITCH_IP" "${HOST_IPS[$i]}" "$key"
    if ! sn_has_link - "$w"; then
      ip link add "$w" mtu "$SN_MTU" type veth peer name "$p" mtu "$SN_MTU" netns "$ns"
    fi
    sn_record link - "$w"
    sn_link_up - "$w" "$SN_MTU"
    sn_mirred - "$g" "$w"
    sn_ip "$ns" link set dev "$p" mtu "$SN_MTU"
    sw_master "$ns" "$p" sn-br
    sw_port_access "$ns" "$p" "$vid"
    sn_ip "$ns" link set dev "$p" up
  done < <(sn_ext_cables)
}

sw_isl() {
  [ "$SN_MODE" = I ] || return 0
  if ! sn_has_link sn-tora sn-isla; then
    ip link add sn-isla netns sn-tora mtu "$SN_MTU" type veth peer name sn-islb netns sn-torb mtu "$SN_MTU"
  fi
  sw_master sn-tora sn-isla sn-br
  sw_master sn-torb sn-islb sn-br
  # shellcheck disable=SC2086
  sw_port_vlans sn-tora sn-isla $ALL_VIDS
  # shellcheck disable=SC2086
  sw_port_vlans sn-torb sn-islb $ALL_VIDS
  sn_link_up sn-tora sn-isla "$SN_MTU"
  sn_link_up sn-torb sn-islb "$SN_MTU"
}

# --- L3 ----------------------------------------------------------------------------------------
sw_tor_octet() { if [ "$1" = a ]; then echo 2; else echo 3; fi; }

sw_router() { # X (a|b): container, trunk to the bridge, SVIs, VRRP macvlans
  local x=$1 rt="sn-tor$1-rt" brns port oct asn prio rid vid len prefix
  brns=$(sw_brns "$x") port="sn-rt$x" oct=$(sw_tor_octet "$x")
  if [ "$x" = a ]; then asn=$SN_TORA_ASN prio=200 rid=10.255.255.1; else asn=$SN_TORB_ASN prio=100 rid=10.255.255.2; fi
  sw_container "$rt" tor.conf.tmpl ASN="$asn" PRIO="$prio" RID="$rid" \
    SPINE_IP="10.255.0.$(( (oct - 2) * 2 + 1 ))"
  if ! sn_has_link "$brns" "$port"; then
    ip link add "$port" netns "$brns" mtu "$SN_MTU" type veth peer name sn-trunk netns "$rt" mtu "$SN_MTU"
  fi
  sw_master "$brns" "$port" sn-br
  # shellcheck disable=SC2086
  sw_port_vlans "$brns" "$port" $ALL_VIDS
  sn_link_up "$brns" "$port" "$SN_MTU"
  sn_link_up "$rt" sn-trunk "$SN_MTU"
  for vid in $ALL_VIDS; do
    case "$vid" in
      "$SN_MGMT_VLAN") prefix=$SN_MGMT_PREFIX len=$SN_MGMT_LEN ;;
      "$SN_PUB_VLAN") prefix=$SN_PUB_PREFIX len=24 ;;
      "$SN_SVC_VLAN") prefix=$SN_SVC_PREFIX len=22 ;;
      *) prefix=$SN_TRANSIT_PREFIX len=24 ;;
    esac
    sn_has_link "$rt" "sn-trunk.$vid" || sn_ip "$rt" link add link sn-trunk name "sn-trunk.$vid" type vlan id "$vid"
    sn_link_up "$rt" "sn-trunk.$vid" "$SN_MTU"
    sn_ip "$rt" addr replace "$prefix.$oct/$len" dev "sn-trunk.$vid"
    # VRRP virtual MAC 00:00:5e:00:01:<vrid>; FRR vrrpd keeps it protodown while Backup. The transit
    # VLAN has its VRRP gateway too: in bgp EIP mode it is the next hop of the default route of the VPCs.
    if ! sn_has_link "$rt" "sn-vr$vid"; then
      sn_ip "$rt" link add link "sn-trunk.$vid" name "sn-vr$vid" type macvlan mode bridge
      sn_ip "$rt" link set dev "sn-vr$vid" address "00:00:5e:00:01:$(printf %02x "$vid")"
    fi
    sn_ip "$rt" addr replace "$prefix.1/$len" dev "sn-vr$vid"
    sn_link_up "$rt" "sn-vr$vid" "$SN_MTU"
  done
}

sw_spine() {
  sw_container sn-spine spine.conf.tmpl
}

sw_spine_link() { # X: /31 between the spine and ToR router X
  local x=$1 rt="sn-tor$1-rt" n
  [ "$(sw_state sn-spine)" = running ] && [ "$(sw_state "$rt")" = running ] || return 0
  if [ "$x" = a ]; then n=0; else n=2; fi
  if ! sn_has_link sn-spine "sn-dn$x"; then
    ip link add "sn-dn$x" netns sn-spine type veth peer name sn-up netns "$rt"
  fi
  sn_ip sn-spine addr replace "10.255.0.$((n + 1))/31" dev "sn-dn$x"
  sn_ip "$rt" addr replace "10.255.0.$n/31" dev sn-up
  sn_link_up sn-spine "sn-dn$x"
  sn_link_up "$rt" sn-up
}

sw_ext() {
  local p
  sn_netns_add sn-ext
  ip netns exec sn-ext sysctl -qw net.ipv4.ip_forward=1 >/dev/null
  if [ "$(sw_state sn-spine)" = running ]; then
    if ! sn_has_link sn-spine sn-ext; then
      ip link add sn-ext netns sn-spine type veth peer name sn-up netns sn-ext
    fi
    sn_ip sn-spine addr replace "$SN_EXT_PREFIX.1/24" dev sn-ext
    sn_ip sn-ext addr replace "$SN_EXT_PREFIX.10/24" dev sn-up
    sn_link_up sn-spine sn-ext
    sn_link_up sn-ext sn-up
    for p in "$SN_MGMT_PREFIX.0/$SN_MGMT_LEN" "$SN_PUB_PREFIX.0/24" "$SN_SVC_PREFIX.0/22" "$SN_TRANSIT_PREFIX.0/24" 10.255.0.0/24; do
      sn_ip sn-ext route replace "$p" via "$SN_EXT_PREFIX.1"
    done
  fi
  [ "$SN_EGRESS" = 1 ] || return 0
  if ! sn_has_link - sn-egress; then
    ip link add sn-egress type veth peer name sn-egw netns sn-ext
  fi
  sn_record link - sn-egress
  ip addr replace 10.254.0.1/30 dev sn-egress
  sn_link_up - sn-egress
  sn_ip sn-ext addr replace 10.254.0.2/30 dev sn-egw
  sn_link_up sn-ext sn-egw
  sn_ip sn-ext route replace default via 10.254.0.1
  sn_will_load nft_masq
  sn_will_load xt_comment
  ip netns exec sn-ext nft -f - <<EOF
table ip sn_nat
delete table ip sn_nat
table ip sn_nat {
  chain post {
    type nat hook postrouting priority srcnat; policy accept;
    oifname "sn-egw" masquerade
  }
}
EOF
  iptables -C DOCKER-USER -i sn-egress -m comment --comment sn-egress -j ACCEPT 2>/dev/null ||
    iptables -I DOCKER-USER -i sn-egress -m comment --comment sn-egress -j ACCEPT
  iptables -C DOCKER-USER -o sn-egress -m comment --comment sn-egress -j ACCEPT 2>/dev/null ||
    iptables -I DOCKER-USER -o sn-egress -m comment --comment sn-egress -j ACCEPT
  iptables -t nat -C POSTROUTING -s 10.254.0.0/30 -o "$SN_UPLINK" -m comment --comment sn-egress -j MASQUERADE 2>/dev/null ||
    iptables -t nat -A POSTROUTING -s 10.254.0.0/30 -o "$SN_UPLINK" -m comment --comment sn-egress -j MASQUERADE
  sn_record iptables sn-egress
}

# --- up / down -----------------------------------------------------------------------------------
sw_up() {
  local ns i c
  sn_snapshot_before
  if [ "$SN_CABLE" = gre ]; then sn_modprobe fou; sn_modprobe ip_gre; else sn_modprobe vxlan; fi
  sn_modprobe bonding max_bonds=0
  for c in 8021q macvlan sch_ingress act_mirred cls_matchall; do sn_modprobe "$c"; done
  sn_fou_up
  sw_image
  for ns in $(sw_bridge_namespaces); do sw_bridge "$ns"; done
  sw_isl
  for i in "${!HOST_IPS[@]}"; do
    for c in $(sn_cables); do sw_cable "$i" "$c"; done
  done
  sw_ext_peer
  sw_spine
  sw_router a
  sw_router b
  sw_spine_link a
  sw_spine_link b
  sw_ext
  sw_wired sn-spine sn-tora-rt sn-torb-rt
  sn_record up "$SN_MODE" "$SN_LAYOUT" "$SN_CABLE" "$SN_MTU"
  sn_log "switch plane up: mode $SN_MODE, layout $SN_LAYOUT, cable $SN_CABLE, MTU $SN_MTU, ${#HOST_IPS[@]} hosts"
}

sw_down() {
  local name ns l rule rc=0
  for name in $( { sn_records container; docker ps -a --filter label=sn-simnet=1 --format '{{.Names}}' 2>/dev/null; } | sort -u); do
    docker rm -f "$name" >/dev/null 2>&1 && sn_log "removed container $name"
  done
  for ns in $( { sn_records netns; ip netns list 2>/dev/null | awk '$1 ~ /^sn-/ {print $1}'; } | sort -u); do
    ip netns del "$ns" 2>/dev/null && sn_log "removed netns $ns"
  done
  while read -r _ l; do
    if [ -n "$l" ]; then ip link del dev "$l" 2>/dev/null || true; fi
  done < <(sn_records link)
  sn_sweep_links -
  for l in $(sn_records fou); do ip fou del port "$l" 2>/dev/null || true; done
  if command -v iptables >/dev/null 2>&1; then
    while read -r rule; do
      [ -n "$rule" ] || continue
      # shellcheck disable=SC2086
      iptables ${rule/-A /-D } 2>/dev/null || true
    done < <(iptables -S DOCKER-USER 2>/dev/null | grep -F 'sn-egress' || true)
    while read -r rule; do
      [ -n "$rule" ] || continue
      # shellcheck disable=SC2086
      iptables -t nat ${rule/-A /-D } 2>/dev/null || true
    done < <(iptables -t nat -S POSTROUTING 2>/dev/null | grep -F 'sn-egress' || true)
  fi
  nft delete table inet sn_fault 2>/dev/null || true
  for l in $(sn_records image); do
    if [ "${SN_KEEP_IMAGE:-0}" != 1 ]; then docker rmi "$l" >/dev/null 2>&1 && sn_log "removed image $l"; fi
  done
  sn_unload_modules
  rm -rf "$SN_RUN"
  rm -f "$SN_STATE"
  sn_compare || rc=$?
  return "$rc"
}

# --- status and checks -----------------------------------------------------------------------------
sw_vtysh() { docker exec "$1" vtysh -c "$2"; }

sw_status() {
  local ns name po
  docker ps -a --filter label=sn-simnet=1 --format '{{.Names}} {{.Status}}'
  for ns in $(sw_bridge_namespaces); do
    sn_has_netns "$ns" || continue
    echo "== bridge $ns"
    sn_bridge "$ns" link show | awk '{ n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); s = "?"; m = "-"
        for (i = 3; i < NF; i++) { if ($i == "state") s = $(i+1); if ($i == "master") m = $(i+1) }
        print n, "master", m, s }'
  done
  if [ "$SN_MODE" = L ] && sn_has_netns sn-tors; then
    for po in $(sn_ip sn-tors -o link show type bond | awk '{n = $2; sub(/:$/, "", n); print n}'); do
      echo "== LACP $po"
      sn_ip sn-tors -d -o link show master "$po" | grep -oE '^[0-9]+: [^:@]+|mii_status [A-Z]+|ad_actor_oper_port_state [0-9]+|ad_partner_oper_port_state [0-9]+' | paste -sd' ' - || true
    done
  fi
  for name in sn-tora-rt sn-torb-rt sn-spine; do
    [ "$(sw_state "$name")" = running ] || { echo "== $name not running"; continue; }
    echo "== $name"
    sw_vtysh "$name" 'show bgp summary' | grep -E '^[0-9]|^\*?[a-z]|Neighbor' || true
    sw_vtysh "$name" 'show bfd peers brief' | tail -n +2 || true
    [ "$name" = sn-spine ] || sw_vtysh "$name" 'show vrrp summary' || true
  done
}

# sw_lacp_ok: every switch-side 802.3ad member is in sync, collecting and distributing, both ways.
sw_lacp_ok() {
  local out bad
  out=$(sn_ip sn-tors -d -o link show 2>/dev/null | awk '/bond_slave/ {
      n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); a = p = -1
      for (i = 1; i < NF; i++) { if ($i == "ad_actor_oper_port_state") a = $(i+1); if ($i == "ad_partner_oper_port_state") p = $(i+1) }
      print n, a, p }')
  [ -n "$out" ] || { echo "FAIL lacp: no bond members"; return 1; }
  bad=$(echo "$out" | awk '{ ok = (int($2 / 8) % 8 == 7) && (int($3 / 8) % 8 == 7); if (!ok) print }')
  if [ -n "$bad" ]; then echo "FAIL lacp: not in sync: $(echo "$bad" | paste -sd, -)"; return 1; fi
  echo "PASS lacp: $(echo "$out" | wc -l) members in sync, collecting and distributing"
}

# sw_no_bpdu: hosts send no STP BPDU, LLDP or CDP frame within SN_BPDU_WAIT seconds.
sw_no_bpdu() {
  local ns n total=0
  sn_will_load ib_core
  for ns in $(sw_bridge_namespaces); do
    n=$(timeout "${SN_BPDU_WAIT:-5}" ip netns exec "$ns" tcpdump -i any -nn -l \
      'ether dst 01:80:c2:00:00:00 or ether dst 01:80:c2:00:00:0e or ether dst 01:00:0c:cc:cc:cc' 2>/dev/null | wc -l) || true
    total=$((total + n))
  done
  if [ "$total" = 0 ]; then echo "PASS bpdu: no STP, LLDP or CDP frames in ${SN_BPDU_WAIT:-5} s"; else echo "FAIL bpdu: $total STP/LLDP/CDP frames"; return 1; fi
}

sw_check() {
  local rc=0
  if [ "$SN_MODE" = L ]; then sw_lacp_ok || rc=1; fi
  # shellcheck disable=SC2016
  local py='import json, sys
kind, arg = sys.argv[1], sys.argv[2]
data = json.load(sys.stdin)
if kind == "vrrp":
    states = sorted("%s:%s" % (v.get("vrid"), v.get("v4", {}).get("status")) for v in data)
    want = arg
    ok = states and all(s.endswith(":" + want) for s in states)
    print(("PASS" if ok else "FAIL"), "vrrp", " ".join(states))
elif kind == "bgp":
    peers = data.get("ipv4Unicast", {}).get("peers", {})
    est = [p for p, v in peers.items() if v.get("state") == "Established"]
    ok = len(est) >= int(arg)
    print(("PASS" if ok else "FAIL"), "bgp", "%d/%d established" % (len(est), len(peers)))
elif kind == "bfd":
    up = [p.get("peer") for p in data if p.get("status") == "up"]
    ok = len(up) >= int(arg)
    print(("PASS" if ok else "FAIL"), "bfd", "%d/%d up" % (len(up), len(data)))
elif kind == "ecmp":
    routes = next(iter(data.values()), [])
    hops = [n for r in routes if r.get("selected") for n in r.get("nexthops", []) if n.get("active")]
    ok = len(hops) >= int(arg)
    print(("PASS" if ok else "FAIL"), "ecmp", "%d active next hops" % len(hops))
sys.exit(0 if ok else 1)'
  sw_vtysh sn-tora-rt 'show vrrp json' | python3 -c "$py" vrrp Master || rc=1
  sw_vtysh sn-torb-rt 'show vrrp json' | python3 -c "$py" vrrp Backup || rc=1
  sw_vtysh sn-spine 'show bgp summary json' | python3 -c "$py" bgp 2 || rc=1
  sw_vtysh sn-spine 'show bfd peers json' | python3 -c "$py" bfd 2 || rc=1
  sw_vtysh sn-spine "show ip route $SN_MGMT_PREFIX.0/$SN_MGMT_LEN json" | python3 -c "$py" ecmp 2 || rc=1
  sw_no_bpdu || rc=1
  return "$rc"
}

# --- faults -------------------------------------------------------------------------------------------
sw_side_cables() { # SIDE: "<i> <c>" for every cable of that side
  local i c
  for i in "${!HOST_IPS[@]}"; do for c in $(sn_cables); do [ "${c:0:1}" = "$1" ] && echo "$i $c"; done; done
  return 0
}
sw_ports() { # I B: the switch ports of host I bond B
  if [ "$SN_MODE" = L ]; then echo "sn-tors sn-po$1$2"; else echo "sn-tora sn-p$1a$2"; echo "sn-torb sn-p$1b$2"; fi
}
sw_netem() { # DEV ARGS...
  local d=$1; shift
  sn_modprobe sch_netem
  tc qdisc replace dev "$d" root netem "$@"
}

sw_fault() {
  local f=${1:?fault name}; shift
  local i c x ns port
  case "$f" in
    cable-down|cable-up) # I C: the switch end of one cable (the host end is host.sh)
      ip link set dev "sn-w$1$2" "${f#cable-}" ;;
    silent) # I C: 100% loss both ways, carrier stays up
      sw_netem "sn-g$1$2" loss 100%; sw_netem "sn-w$1$2" loss 100% ;;
    netem) # I C|all ARGS...: e.g. loss 1% delay 5ms 1ms (applied in each direction)
      i=$1 c=$2; shift 2
      [ "$c" = all ] && c=$(sn_cables)
      for x in $c; do sw_netem "sn-g$i$x" "$@"; sw_netem "sn-w$i$x" "$@"; done ;;
    tor-down) # A|B
      x=$(echo "$1" | tr 'AB' 'ab')
      while read -r i c; do ip link set dev "sn-w$i$c" down; done < <(sw_side_cables "$x")
      if [ "$SN_MODE" = I ]; then sn_ip "sn-tor$x" link set dev "sn-isl$x" down; fi
      sw_kill "sn-tor$x-rt" ;;
    tor-up) # A|B: ports (ISL, cables) first, then the router boots, as most switches do
      x=$(echo "$1" | tr 'AB' 'ab')
      if [ "$SN_MODE" = I ]; then sn_ip "sn-tor$x" link set dev "sn-isl$x" up; fi
      while read -r i c; do ip link set dev "sn-w$i$c" up; done < <(sw_side_cables "$x")
      sw_router "$x"
      sw_spine_link "$x"
      sw_wired "sn-tor$x-rt" ;;
    spine-down) sw_kill sn-spine ;;
    spine-up) sw_spine; sw_spine_link a; sw_spine_link b; sw_ext; sw_wired sn-spine ;;
    bgp-clear) # A|B [PEER|*] [soft]
      x=$(echo "$1" | tr 'AB' 'ab')
      sw_vtysh "sn-tor$x-rt" "clear bgp ipv4 unicast ${2:-*} ${3:-}" ;;
    bfd-drop|bgp-drop) # A|B HOSTIP: drop BFD (and BGP for bgp-drop) between ToR router X and a host
      x=$(echo "$1" | tr 'AB' 'ab')
      local ports="3784, 4784"
      [ "$f" = bgp-drop ] && ports="3784, 4784, 179"
      ip netns exec "sn-tor$x-rt" nft -f - <<EOF
table inet sn_fault {
  chain in {
    type filter hook input priority 0; policy accept;
    ip saddr $2 udp dport { $ports } drop
    ip saddr $2 tcp dport { $ports } drop
    ip saddr $2 tcp sport 179 drop
  }
  chain out {
    type filter hook output priority 0; policy accept;
    ip daddr $2 udp dport { $ports } drop
    ip daddr $2 tcp dport { $ports } drop
  }
}
EOF
      ;;
    flush) # MAC tables of the ToR bridges, ARP of the routers and sn-ext
      for ns in $(sw_bridge_namespaces); do sn_ip "$ns" link set dev sn-br type bridge fdb_flush; done
      for ns in sn-tora-rt sn-torb-rt sn-spine sn-ext; do sn_has_netns "$ns" && sn_ip "$ns" neigh flush all; done
      return 0 ;;
    garp-ignore) # IP...: drop gratuitous ARP for these addresses on the ToR routers and sn-ext
      local rules="" a
      for a in "$@"; do rules="$rules    arp saddr ip $a arp daddr ip $a drop
"; done
      for ns in sn-tora-rt sn-torb-rt sn-ext; do
        sn_has_netns "$ns" || continue
        ip netns exec "$ns" nft -f - <<EOF
table arp sn_fault {
  chain in {
    type filter hook input priority 0; policy accept;
$rules  }
}
EOF
      done ;;
    mtu) # I B MTU: the ToR port(s) of host I bond B
      while read -r ns port; do sn_ip "$ns" link set dev "$port" mtu "$3"; done < <(sw_ports "$1" "$2") ;;
    vlan-del) # I B VID
      while read -r ns port; do sn_bridge "$ns" vlan del dev "$port" vid "$3"; done < <(sw_ports "$1" "$2") ;;
    pvid) # I B VID: wrong native VLAN on the port
      while read -r ns port; do sn_bridge "$ns" vlan add dev "$port" vid "$3" pvid untagged; done < <(sw_ports "$1" "$2") ;;
    storm) # PPS: police broadcast frames from every host port
      sn_modprobe cls_flower; sn_modprobe act_police
      for i in "${!HOST_IPS[@]}"; do
        for c in 0 1; do
          [ "$SN_LAYOUT" = one ] && [ "$c" = 1 ] && continue
          while read -r ns port; do
            sn_tc "$ns" qdisc show dev "$port" | grep -q clsact || sn_tc "$ns" qdisc add dev "$port" clsact
            sn_tc "$ns" filter del dev "$port" ingress pref 20 2>/dev/null || true
            sn_tc "$ns" filter add dev "$port" ingress pref 20 handle 1 protocol all flower dst_mac ff:ff:ff:ff:ff:ff \
              action police pkts_rate "$1" pkts_burst "$1" conform-exceed drop
          done < <(sw_ports "$i" "$c")
        done
      done ;;
    *) sn_die "unknown fault $f" ;;
  esac
}

sw_heal() {
  local l ns
  for l in $(ip -o link show | awk '{n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); if (n ~ /^sn-[gw]/) print n}'); do
    tc qdisc del dev "$l" root 2>/dev/null || true
  done
  for ns in $(sw_bridge_namespaces); do
    sn_has_netns "$ns" || continue
    for l in $(sn_ip "$ns" -o link show | awk '{n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); if (n ~ /^sn-p/) print n}'); do
      tc -n "$ns" qdisc del dev "$l" clsact 2>/dev/null || true
    done
  done
  for ns in sn-tora-rt sn-torb-rt sn-spine sn-ext; do
    sn_has_netns "$ns" || continue
    ip netns exec "$ns" nft delete table inet sn_fault 2>/dev/null || true
    ip netns exec "$ns" nft delete table arp sn_fault 2>/dev/null || true
  done
  sw_up
}

case "${1:-}" in
  up) sw_up ;;
  down) sw_down ;;
  status) sw_status ;;
  check) sw_check ;;
  heal) sw_heal ;;
  fault) shift; sw_fault "$@" ;;
  will-load) sn_will_load "$2" ;;  # a probe is about to load MODULE (tcpdump: ib_core); down unloads it
  render) # NAME: print the rendered FRR config (tests)
    case "$2" in
      sn-spine) sn_render "$here/frr/spine.conf.tmpl" ;;
      sn-tora-rt) NAME=$2 ASN=$SN_TORA_ASN PRIO=200 RID=10.255.255.1 SPINE_IP=10.255.0.1 sn_render "$here/frr/tor.conf.tmpl" ;;
      sn-torb-rt) NAME=$2 ASN=$SN_TORB_ASN PRIO=100 RID=10.255.255.2 SPINE_IP=10.255.0.3 sn_render "$here/frr/tor.conf.tmpl" ;;
    esac ;;
  *) echo "usage: $0 up|down|status|check|heal|fault NAME ARGS...|will-load MODULE" >&2; exit 2 ;;
esac
