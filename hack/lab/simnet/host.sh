#!/usr/bin/env bash
# host.sh: the host side of the simulated datacenter fabric. Runs as root on each lab host, from
# /usr/local/lib/sn-simnet (simnet.sh copies it there with host.env).
#
#   host.sh up        cables, bonds, management VLAN, route to sn-ext (default route with SN_ROUTE=fabric)
#   host.sh boot      the same from sn-host.service after a reboot
#   host.sh down      remove everything up made and compare the network with the snapshot
#   host.sh status    bonds and cables
#   host.sh heal      remove faults and converge
#   host.sh fault NAME ARGS...   cable-down|cable-up C, netem C ARGS, bond-mtu B MTU
#   host.sh vlan-test            trunk tagging and VLAN isolation through the ToR
#   host.sh df-test MTU IP...    DF ping at MTU-28 passes and at MTU-27 fails
#
# Objects: sn-g<c> cable tunnel, sn-w<c> veth patched to it, sn-<c> its peer (bond member),
# $SN_BOND0/$SN_BOND1 (only when this harness made them), $SN_BOND0.$SN_MGMT_VLAN, sn-host.service.
# On the host SN_EXT_PEER: netns bdrext, veths bdrpub0/bdrpub0p and bdrsvc0/bdrsvc0p (the names the e2e
# tenant suite expects), each patched to its cable sn-gx1/sn-gx2.
# Cables: a0/b0 -> bond 0 (management), a1/b1 -> bond 1 (provider trunk, layout "two" only).
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SN_ROLE=host
# shellcheck source=lib.sh
. "$here/lib.sh"
SN_ENV=${SN_ENV:-$here/host.env}
# shellcheck source=topo.env
. "$SN_ENV"
: "${SN_IDX:?host.env has no SN_IDX}" "${SN_SELF:?host.env has no SN_SELF}"
MGMT_DEV="$SN_BOND0.$SN_MGMT_VLAN"
MGMT_IP="$SN_MGMT_PREFIX.$((11 + SN_IDX))"

hs_bond_name() { if [ "$1" = 0 ]; then echo "$SN_BOND0"; else echo "$SN_BOND1"; fi; }

hs_cable() { # C
  local c=$1 g="sn-g$1" w="sn-w$1" s="sn-$1" key n
  key=$(sn_cable_key "$SN_IDX" "$c")
  n=$((key % 10))
  sn_cable_dev "$g" "$SN_SELF" "$SN_SWITCH_IP" "$key"
  if ! sn_has_link - "$s"; then
    ip link add "$s" address "02:53:00:0$SN_IDX:0$n:01" mtu "$SN_MTU" type veth peer name "$w" mtu "$SN_MTU"
  fi
  sn_record link - "$s"
  sn_record link - "$w"
  sn_link_up - "$w" "$SN_MTU"
  sn_mirred - "$g" "$w"
}

hs_bond() { # B
  local b=$1 name s opts
  name=$(hs_bond_name "$b")
  if sn_has_link - "$name"; then
    sn_recorded link - "$name" || sn_die "$name exists and was not made by simnet; remove it or set SN_BOND$b"
  else
    if [ "$SN_MODE" = L ]; then
      opts="mode 802.3ad lacp_rate fast miimon 100 xmit_hash_policy layer3+4"
    else
      # Active-backup as docs/network-reference.md "Bonds" recommends: stay on the new member after a
      # failover (no fail-back the moment the old member's carrier returns) and announce the move.
      opts="primary_reselect failure num_grat_arp 3 num_unsol_na 3"
      if [ -n "$SN_ARP_TARGET" ]; then
        opts="mode active-backup arp_interval 200 arp_ip_target $SN_ARP_TARGET arp_validate all $opts"
      else
        opts="mode active-backup miimon 100 $opts"
      fi
    fi
    # shellcheck disable=SC2086
    ip link add "$name" address "02:53:00:0$SN_IDX:0$b:00" type bond $opts
    sn_record link - "$name"
    sn_log "bond $name ($opts)"
  fi
  ip link set dev "$name" mtu "$SN_MTU"
  for s in "sn-a$b" "sn-b$b"; do
    if ! ip -o link show dev "$s" | grep -q " master $name "; then
      ip link set dev "$s" down
      ip link set dev "$s" master "$name"
    fi
    ip link set dev "$s" up
  done
  [ "$SN_MODE" = I ] && ip link set dev "$name" type bond primary "sn-a$b"
  ip link set dev "$name" up
}

# hs_ext: the external peer of the e2e tenant suite (bdrext, as lab-l2.sh makes it on the flat lab),
# reached through access ports of the simulated ToR in the public and services VLANs.
hs_ext() {
  [ -n "${SN_EXT_PEER:-}" ] && [ "$SN_EXT_PEER" = "$SN_IDX" ] || return 0
  local c kind vid prefix len g key dev peer
  if sn_has_netns bdrext && ! sn_recorded netns bdrext; then
    sn_die "netns bdrext exists and was not made by simnet (stop lab-l2.service and remove it, or set SN_EXT_PEER=)"
  fi
  sn_netns_add bdrext
  while read -r c kind vid prefix len; do
    g="sn-g$c" dev="bdr${kind}0" peer="bdr${kind}0p"
    key=$(sn_cable_key "$SN_IDX" "$c")
    sn_cable_dev "$g" "$SN_SELF" "$SN_SWITCH_IP" "$key"
    if sn_has_link - "$dev"; then
      sn_recorded link - "$dev" || sn_die "$dev exists and was not made by simnet"
    else
      ip link add "$dev" mtu "$SN_MTU" type veth peer name "$peer" mtu "$SN_MTU" netns bdrext
    fi
    sn_record link - "$dev"
    sn_link_up - "$dev" "$SN_MTU"
    sn_link_up bdrext "$peer" "$SN_MTU"
    ip -n bdrext addr replace "$prefix.250/$len" dev "$peer"
    sn_mirred - "$g" "$dev"
  done < <(sn_ext_cables)
}

hs_unit() {
  [ "$SN_PERSIST" = 1 ] || return 0
  cat >"$SN_UNIT_DIR/sn-host.service.new" <<EOF
[Unit]
Description=Simulated switch fabric cables, bonds and VLANs (hack/lab/simnet)
After=network-online.target
Wants=network-online.target
Before=k0scontroller.service k0sworker.service bedrock-vip.service bedrock-agent.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$SN_LIBDIR/host.sh boot

[Install]
WantedBy=multi-user.target
EOF
  mv "$SN_UNIT_DIR/sn-host.service.new" "$SN_UNIT_DIR/sn-host.service"
  sn_record unit sn-host.service
  systemctl daemon-reload
  systemctl enable sn-host.service >/dev/null 2>&1
}

# hs_fb_tunnels: ip_gre (and vxlan's fou) would give every new network namespace the fallback devices
# gre0, gretap0 and erspan0, so a pod would see four interfaces instead of one. Keep them in the
# initial namespace only; down puts the old value back.
hs_fb_tunnels() {
  local key=net.core.fb_tunnels_only_for_init_net old
  old=$(sysctl -n "$key" 2>/dev/null) || return 0
  [ -n "$(sn_records sysctl)" ] || sn_record sysctl "$key" "$old"
  sysctl -qw "$key=1" >/dev/null
}

hs_up() {
  local c b
  hs_fb_tunnels
  if [ "$SN_CABLE" = gre ]; then sn_modprobe fou; sn_modprobe ip_gre; else sn_modprobe vxlan; fi
  sn_modprobe bonding max_bonds=0
  for c in 8021q sch_ingress act_mirred cls_matchall; do sn_modprobe "$c"; done
  sn_fou_up
  for c in $(sn_cables); do hs_cable "$c"; done
  for b in 0 1; do
    [ "$SN_LAYOUT" = one ] && [ "$b" = 1 ] && continue
    hs_bond "$b"
  done
  sn_has_link - "$MGMT_DEV" || ip link add link "$SN_BOND0" name "$MGMT_DEV" type vlan id "$SN_MGMT_VLAN"
  sn_record link - "$MGMT_DEV"
  sn_link_up - "$MGMT_DEV" "$SN_MTU"
  ip addr replace "$MGMT_IP/$SN_MGMT_LEN" dev "$MGMT_DEV"
  if [ "$SN_ROUTE" = fabric ]; then
    ip route replace default via "$SN_MGMT_PREFIX.1" dev "$MGMT_DEV" metric 50
    sn_record route default via "$SN_MGMT_PREFIX.1" dev "$MGMT_DEV" metric 50
  else
    # The default route stays out of band; only the simulated internet (sn-ext) is reached via the
    # fabric, so probes from sn-ext get their answers back the same way.
    ip route replace "$SN_EXT_PREFIX.0/24" via "$SN_MGMT_PREFIX.1" dev "$MGMT_DEV"
    sn_record route "$SN_EXT_PREFIX.0/24" via "$SN_MGMT_PREFIX.1" dev "$MGMT_DEV"
  fi
  hs_ext
  sn_record up "$SN_MODE" "$SN_LAYOUT" "$SN_CABLE" "$SN_MTU"
  sn_log "host side up: $MGMT_DEV $MGMT_IP, mode $SN_MODE, layout $SN_LAYOUT, cable $SN_CABLE, MTU $SN_MTU"
}

hs_down() {
  local r l rc=0
  if sn_recorded unit sn-host.service || [ -e "$SN_UNIT_DIR/sn-host.service" ]; then
    systemctl disable sn-host.service >/dev/null 2>&1 || true
    rm -f "$SN_UNIT_DIR/sn-host.service"
    systemctl daemon-reload
    systemctl reset-failed sn-host.service >/dev/null 2>&1 || true
  fi
  while read -r r; do
    # shellcheck disable=SC2086
    if [ -n "$r" ]; then ip route del $r 2>/dev/null || true; fi
  done < <(sn_records route)
  while read -r _ l; do
    if [ -n "$l" ]; then ip link del dev "$l" 2>/dev/null || true; fi
  done < <(sn_records link)
  sn_sweep_links -
  for l in $(sn_records netns); do ip netns del "$l" 2>/dev/null || true; done
  for l in $(sn_records fou); do ip fou del port "$l" 2>/dev/null || true; done
  nft delete table inet sn_fault 2>/dev/null || true
  while read -r r l; do
    if [ -n "$r" ]; then sysctl -qw "$r=$l" >/dev/null 2>&1 || true; fi
  done < <(sn_records sysctl)
  sn_unload_modules
  rm -f "$SN_STATE"
  rm -rf "$SN_LIBDIR"
  sn_compare || rc=$?
  return "$rc"
}

hs_status() {
  local f
  ip -br link show | awk '$1 ~ /^(sn-|'"$SN_BOND0"'|'"$SN_BOND1"')/'
  for f in /proc/net/bonding/"$SN_BOND0" /proc/net/bonding/"$SN_BOND1"; do
    [ -r "$f" ] || continue
    echo "== $f"
    grep -E 'Bonding Mode|Currently Active|^Slave Interface|MII Status|Aggregator ID|Partner Mac|actor oper port state|partner oper port state|Link Failure' "$f"
  done
}

hs_heal() {
  local l
  for l in $(ip -o link show | awk '{n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); if (n ~ /^sn-[gw]/) print n}'); do
    tc qdisc del dev "$l" root 2>/dev/null || true
    ip link set dev "$l" up
  done
  nft delete table inet sn_fault 2>/dev/null || true
  hs_up
}

hs_fault() {
  local f=${1:?fault}; shift
  case "$f" in
    cable-down|cable-up) ip link set dev "sn-w$1" "${f#cable-}" ;;
    netem) local c=$1; shift; sn_modprobe sch_netem; tc qdisc replace dev "sn-g$c" root netem "$@" ;;
    bond-mtu) ip link set dev "$(hs_bond_name "$1")" mtu "$2" ;;
    *) sn_die "unknown fault $f" ;;
  esac
}

# hs_try DESC EXPECT(pass|fail) CMD...: one check line, returns 1 when the result is not EXPECT.
hs_try() {
  local desc=$1 want=$2 got=fail
  shift 2
  "$@" >/dev/null 2>&1 && got=pass
  if [ "$got" = "$want" ]; then echo "PASS $desc ($got as expected)"; else echo "FAIL $desc ($got, want $want)"; return 1; fi
}

# hs_vlan_probe BOND VID IP TARGET EXPECT: a temporary VLAN interface sn-t<vid> pings the ToR SVI.
hs_vlan_probe() {
  local bond=$1 vid=$2 addr=$3 target=$4 want=$5 dev="sn-t$2" rc=0
  ip link add link "$bond" name "$dev" type vlan id "$vid"
  ip addr add "$addr" dev "$dev"
  ip link set dev "$dev" up
  sleep 1
  hs_try "VLAN $vid on $bond reaches $target" "$want" ping -c 3 -i 0.3 -W 1 -I "$dev" "$target" || rc=1
  ip link del dev "$dev"
  return "$rc"
}

hs_vlan_test() {
  local rc=0 o=$((11 + SN_IDX)) pub=$SN_BOND1
  hs_try "management VLAN $SN_MGMT_VLAN reaches ToR-A $SN_MGMT_PREFIX.2" pass ping -c 3 -i 0.3 -W 1 -I "$MGMT_DEV" "$SN_MGMT_PREFIX.2" || rc=1
  hs_try "management VLAN $SN_MGMT_VLAN reaches ToR-B $SN_MGMT_PREFIX.3" pass ping -c 3 -i 0.3 -W 1 -I "$MGMT_DEV" "$SN_MGMT_PREFIX.3" || rc=1
  [ "$SN_LAYOUT" = one ] && pub=$SN_BOND0
  hs_vlan_probe "$pub" "$SN_PUB_VLAN" "$SN_PUB_PREFIX.$o/24" "$SN_PUB_PREFIX.2" pass || rc=1
  hs_vlan_probe "$pub" "$SN_TRANSIT_VLAN" "$SN_TRANSIT_PREFIX.$o/24" "$SN_TRANSIT_PREFIX.3" pass || rc=1
  if [ "$SN_LAYOUT" = two ]; then
    # Isolation: the management bond port carries no provider VLAN, the provider port no management VLAN.
    hs_vlan_probe "$SN_BOND0" "$SN_PUB_VLAN" "$SN_PUB_PREFIX.$o/24" "$SN_PUB_PREFIX.2" fail || rc=1
    hs_vlan_probe "$SN_BOND1" "$SN_MGMT_VLAN" "$SN_MGMT_PREFIX.$((100 + o))/24" "$SN_MGMT_PREFIX.2" fail || rc=1
  fi
  hs_vlan_probe "$pub" 999 "198.18.$SN_IDX.1/24" "198.18.$SN_IDX.2" fail || rc=1
  if [ -n "${SN_EXT_PEER:-}" ] && [ "$SN_EXT_PEER" = "$SN_IDX" ]; then
    local c kind vid prefix len
    while read -r c kind vid prefix len; do
      hs_try "external peer bdrext reaches ToR-A $prefix.2 on VLAN $vid" pass ip netns exec bdrext ping -c 3 -i 0.3 -W 1 "$prefix.2" || rc=1
    done < <(sn_ext_cables)
  fi
  return "$rc"
}

hs_df_test() {
  local mtu=$1 rc=0 t
  shift
  for t in "$@"; do
    hs_try "DF ping $((mtu - 28)) to $t" pass ping -M "do" -s $((mtu - 28)) -c 3 -i 0.3 -W 2 "$t" || rc=1
    hs_try "DF ping $((mtu - 27)) to $t" fail ping -M "do" -s $((mtu - 27)) -c 2 -i 0.3 -W 2 "$t" || rc=1
  done
  return "$rc"
}

case "${1:-}" in
  up) sn_snapshot_before; hs_up; hs_unit ;;
  boot) hs_up ;;
  down) hs_down ;;
  status) hs_status ;;
  heal) hs_heal ;;
  fault) shift; hs_fault "$@" ;;
  vlan-test) hs_vlan_test ;;
  df-test) shift; hs_df_test "$@" ;;
  *) echo "usage: $0 up|boot|down|status|heal|fault|vlan-test|df-test" >&2; exit 2 ;;
esac
