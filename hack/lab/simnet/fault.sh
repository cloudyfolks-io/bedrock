#!/usr/bin/env bash
# fault.sh: fault injection on the simulated fabric (design §3.3). Runs on the workstation; the
# switch-side part runs on the switch machine, so a fault survives a host fault. Every fault is
# undone by `fault.sh heal` (= simnet.sh heal). Cables: a0 b0 (bond 0), a1 b1 (bond 1).
#
#   link-down|link-up HOST CABLE      cut / restore one cable at both ends at once (carrier lost)
#   flap HOST CABLE PERIOD COUNT      COUNT down/up cycles of PERIOD seconds (e.g. 1 10, then 2 60)
#   silent HOST CABLE                 100 % loss both ways, carrier stays up (gray failure)
#   netem HOST CABLE|all ARGS...      tc netem on the switch side, each direction (loss 1% delay 5ms 1ms)
#   tor-down|tor-up A|B               all cables of that side + its router at once
#   spine-down|spine-up
#   partition|unpartition HOST        both bond-0 cables of HOST (management isolation, enp1s0 stays)
#   bgp-clear A|B [PEER|*] [soft]     vtysh clear bgp on a ToR router
#   bfd-drop|bgp-drop A|B HOSTIP      nft drops BFD (and BGP) between a ToR router and a host
#   flush                             ToR MAC tables, ARP of the routers and sn-ext
#   garp-ignore IP...                 routers and sn-ext drop gratuitous ARP for these addresses
#   mtu HOST BOND MTU                 the ToR port(s) of a host bond
#   host-mtu HOST BOND MTU            the host bond itself
#   vlan-del HOST BOND VID            remove a VLAN from the host's trunk on the ToR
#   pvid HOST BOND VID                wrong native VLAN on the host's trunk
#   storm PPS                         police broadcast from every host port
#   heal                              undo every fault and converge
set -euo pipefail
# shellcheck source=drv.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/drv.sh"
drv_flags "$@"
set -- "${DRV_ARGS[@]}"
f=${1:-}
[ -n "$f" ] || { sed -n '2,24p' "$0" >&2; exit 2; }
shift
drv_load running

# both_ends HOST CABLE up|down: the switch end and the host end in parallel.
both_ends() {
  local i rc=0
  i=$(drv_idx "$1")
  drv_sw fault "cable-$3" "$i" "$2" & local p1=$!
  drv_host "$1" fault "cable-$3" "$2" & local p2=$!
  wait "$p1" || rc=1
  wait "$p2" || rc=1
  drv_log "cable $1/$2 $3"
  return "$rc"
}

case "$f" in
  link-down) both_ends "$1" "$2" down ;;
  link-up) both_ends "$1" "$2" up ;;
  flap)
    half=$(awk -v p="$3" 'BEGIN { printf "%.3f", p / 2 }')
    for _ in $(seq "$4"); do
      both_ends "$1" "$2" down; sleep "$half"
      both_ends "$1" "$2" up; sleep "$half"
    done ;;
  silent) drv_sw fault silent "$(drv_idx "$1")" "$2" ;;
  netem) h=$1 c=$2; shift 2; drv_sw fault netem "$(drv_idx "$h")" "$c" "$@" ;;
  tor-down|tor-up)
    # A dead ToR drops the carrier of its cables on the hosts too, at the same moment.
    side=$(echo "$1" | tr 'AB' 'ab') st=${f#tor-}
    cables="${side}0"; [ "$SN_LAYOUT" = two ] && cables="${side}0 ${side}1"
    pids=()
    drv_sw fault "$f" "$1" & pids+=($!)
    for h in "${DRV_HOSTS[@]}"; do
      for c in $cables; do drv_host "$h" fault "cable-$st" "$c" & pids+=($!); done
    done
    rc=0; for p in "${pids[@]}"; do wait "$p" || rc=1; done
    drv_log "ToR-$1 $st"
    exit "$rc" ;;
  bgp-clear|bfd-drop|bgp-drop|garp-ignore|storm) drv_sw fault "$f" "$@" ;;
  spine-down|spine-up|flush) drv_sw fault "$f" ;;
  partition|unpartition)
    st=down; [ "$f" = unpartition ] && st=up
    both_ends "$1" a0 "$st" & p1=$!
    both_ends "$1" b0 "$st" & p2=$!
    wait "$p1"; wait "$p2" ;;
  mtu|vlan-del|pvid) drv_sw fault "$f" "$(drv_idx "$1")" "$2" "$3" ;;
  host-mtu) drv_host "$1" fault bond-mtu "$2" "$3" ;;
  heal) exec "$drv_here/simnet.sh" heal ;;
  *) drv_die "unknown fault $f" ;;
esac
