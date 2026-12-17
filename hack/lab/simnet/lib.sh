# shellcheck shell=bash
# Shared helpers of the simulated switch fabric (hack/lab/simnet). Sourced by switch.sh and host.sh,
# which run as root on the switch machine and on each lab host.
#
# Every object the harness makes is named sn-* (links, netns, containers, nft tables, units) or is
# listed in the state file, so `down` can remove exactly what `up` made. Before the first `up` the
# machine's network is written to $SN_VARDIR/before.snap; `down` compares the network with it.

SN_STATE=${SN_STATE:-/run/simnet.state}
SN_VARDIR=${SN_VARDIR:-/var/lib/sn-simnet}
SN_LIBDIR=${SN_LIBDIR:-/usr/local/lib/sn-simnet}
SN_UNIT_DIR=${SN_UNIT_DIR:-/etc/systemd/system}
# Interfaces that come and go without the harness (pod veths, CNI netns, Docker bridges).
SN_SNAP_EPHEMERAL=${SN_SNAP_EPHEMERAL:-'^(veth|lxc|tap|vnet|cali|genev_sys|vxlan_sys|br-[0-9a-f]{12})|_[hc]$'}
# Addresses that may move between hosts while the harness runs (the API VIP).
SN_SNAP_IGNORE=${SN_SNAP_IGNORE:-'^$'}
# Kernel modules the harness may load; `down` unloads the ones that were not loaded before.
# (tcpdump loads ib_core through libibverbs when it lists interfaces; egress loads nft_masq, xt_comment.)
SN_MODULES_WATCH="fou ip_gre gre ip_tunnel bonding 8021q garp mrp sch_netem act_mirred act_police cls_matchall cls_flower sch_ingress vxlan macvlan ib_core nft_masq xt_comment"

sn_log() { printf '%s simnet[%s] %s\n' "$(date +%H:%M:%S)" "${SN_ROLE:-?}" "$*" >&2; }
sn_die() { sn_log "ERROR: $*"; exit 1; }

# --- state file: one object per line, "<kind> <words...>" -------------------------------------
sn_record() {
  mkdir -p "$(dirname "$SN_STATE")"
  grep -qxF -- "$*" "$SN_STATE" 2>/dev/null || printf '%s\n' "$*" >>"$SN_STATE"
}
sn_recorded() { grep -qxF -- "$*" "$SN_STATE" 2>/dev/null; }
sn_unrecord() {
  [ -f "$SN_STATE" ] || return 0
  local tmp="$SN_STATE.tmp"
  grep -vxF -- "$*" "$SN_STATE" >"$tmp" || true
  mv "$tmp" "$SN_STATE"
}
# sn_records KIND: the words after KIND of each record, newest first (the order of removal).
sn_records() {
  [ -f "$SN_STATE" ] || return 0
  awk -v k="$1" '$1 == k { sub(/^[^ ]+ /, ""); print }' "$SN_STATE" | tac
}

# --- ip in a netns ("-" = the root netns) ----------------------------------------------------
sn_ip() {
  local ns=$1; shift
  if [ "$ns" = - ]; then ip "$@"; else ip -n "$ns" "$@"; fi
}
sn_nsexec() {
  local ns=$1; shift
  if [ "$ns" = - ]; then "$@"; else ip netns exec "$ns" "$@"; fi
}
sn_tc() {
  local ns=$1; shift
  if [ "$ns" = - ]; then tc "$@"; else tc -n "$ns" "$@"; fi
}
sn_bridge() {
  local ns=$1; shift
  if [ "$ns" = - ]; then bridge "$@"; else bridge -n "$ns" "$@"; fi
}
sn_has_link() { sn_ip "$1" link show dev "$2" >/dev/null 2>&1; }
sn_has_netns() { ip netns list 2>/dev/null | awk '{print $1}' | grep -qx -- "$1"; }
sn_netns_add() {
  sn_has_netns "$1" || { ip netns add "$1"; sn_log "netns $1"; }
  sn_record netns "$1"
  sn_ip "$1" link set lo up
}

# sn_link_up NS NAME [MTU]
sn_link_up() {
  if [ -n "${3:-}" ]; then sn_ip "$1" link set dev "$2" mtu "$3"; fi
  sn_ip "$1" link set dev "$2" up
}

# sn_mirred NS A B: a patch cable between two devices that passes every frame, LACPDUs included
# (a Linux bridge drops 802.3ad frames, and a gretap has no speed or duplex for 802.3ad).
sn_mirred() {
  local ns=$1 a=$2 b=$3 d
  for d in "$a" "$b"; do
    sn_tc "$ns" qdisc show dev "$d" 2>/dev/null | grep -q clsact || sn_tc "$ns" qdisc add dev "$d" clsact
  done
  sn_redirect "$ns" "$a" "$b"
  sn_redirect "$ns" "$b" "$a"
}
sn_redirect() { # NS FROM TO (matchall cannot be replaced in place)
  sn_tc "$1" filter show dev "$2" ingress 2>/dev/null | grep -q "Redirect to device $3)" && return 0
  sn_tc "$1" filter del dev "$2" ingress pref 10 2>/dev/null || true
  sn_tc "$1" filter add dev "$2" ingress pref 10 handle 1 matchall action mirred egress redirect dev "$3"
}

# sn_cable_dev NAME LOCAL REMOTE KEY: the tunnel end of one simulated cable in the root netns.
# gre:   GRE in UDP (fou), outer packets fragment on the 1500 underlay, so the inner MTU can be 9000.
# vxlan: fallback when the underlay drops fragments, inner MTU at most 1450.
sn_cable_dev() {
  local name=$1 local_ip=$2 remote=$3 key=$4
  if ! sn_has_link - "$name"; then
    case "$SN_CABLE" in
      gre) ip link add "$name" type gretap local "$local_ip" remote "$remote" key "$key" \
             ignore-df nopmtudisc encap fou encap-sport auto encap-dport "$SN_FOU_PORT" ;;
      vxlan) ip link add "$name" type vxlan id "$key" local "$local_ip" remote "$remote" \
               dstport "$SN_VXLAN_PORT" dev "$SN_UPLINK" ;;
      *) sn_die "SN_CABLE must be gre or vxlan, not $SN_CABLE" ;;
    esac
  fi
  sn_record link - "$name"
  sn_link_up - "$name" "$SN_MTU"
}

sn_fou_up() {
  [ "$SN_CABLE" = gre ] || return 0
  ip fou show 2>/dev/null | grep -q "port $SN_FOU_PORT " || ip fou add port "$SN_FOU_PORT" ipproto 47
  sn_record fou "$SN_FOU_PORT"
}

# cable_key HOSTIDX CABLE: the GRE key / VXLAN id of a cable, the same on both ends.
sn_cable_key() {
  local i=$1 c=$2 n
  case "$c" in a0) n=1 ;; b0) n=2 ;; a1) n=3 ;; b1) n=4 ;; x1) n=5 ;; x2) n=6 ;; *) sn_die "unknown cable $c" ;; esac
  echo $((1000 + i * 10 + n))
}

# sn_ext_cables: "CABLE KIND VID PREFIX LEN" of the external peer cables (x1 public, x2 services).
sn_ext_cables() {
  echo "x1 pub $SN_PUB_VLAN $SN_PUB_PREFIX 24"
  echo "x2 svc $SN_SVC_VLAN $SN_SVC_PREFIX 22"
}

# sn_cables: the cable names of one host for the layout (two bonds or one bond).
sn_cables() {
  case "$SN_LAYOUT" in
    two) echo "a0 b0 a1 b1" ;;
    one) echo "a0 b0" ;;
    *) sn_die "SN_LAYOUT must be two or one, not $SN_LAYOUT" ;;
  esac
}

# sn_port_vids BOND: the VLAN ids the ToR port of host bond 0 or 1 carries (all tagged).
sn_port_vids() {
  if [ "$SN_LAYOUT" = one ]; then
    echo "$SN_MGMT_VLAN $SN_PROVIDER_VLANS"
  elif [ "$1" = 0 ]; then
    echo "$SN_MGMT_VLAN"
  else
    echo "$SN_PROVIDER_VLANS"
  fi
}

# --- modules ---------------------------------------------------------------------------------
sn_loaded() { lsmod | awk 'NR > 1 {print $1}' | grep -qx -- "$1"; }
sn_modprobe() {
  local m=$1; shift
  if ! sn_loaded "$m"; then
    modprobe "$m" "$@" || sn_die "modprobe $m failed"
    sn_record mod "$m"
  fi
}
# sn_will_load MODULE: a command is about to load MODULE implicitly (tc, tcpdump); record it if new.
sn_will_load() { sn_loaded "$1" || sn_record mod "$1"; }
sn_unload_modules() {
  local m
  while read -r m; do
    [ -n "$m" ] || continue
    modprobe -r "$m" 2>/dev/null || sn_log "module $m stays loaded (in use)"
    sn_unrecord mod "$m"
  done < <(sn_records mod)
}

# --- snapshot of the network, to prove that `down` restores it -------------------------------
sn_snapshot() {
  local eph=$SN_SNAP_EPHEMERAL ign=$SN_SNAP_IGNORE
  ip -o link show | awk -v eph="$eph" '{
      name = $2; sub(/:$/, "", name); sub(/@.*/, "", name)
      if (name ~ eph) next
      up = ($3 ~ /[<,]UP[,>]/) ? "up" : "down"; mtu = "?"; master = "-"
      for (i = 4; i < NF; i++) { if ($i == "mtu") mtu = $(i+1); if ($i == "master") master = $(i+1) }
      print "link", name, up, "mtu", mtu, "master", master }' | sort
  ip -o addr show | awk -v eph="$eph" -v ign="$ign" '{
      name = $2; sub(/@.*/, "", name)
      if (name ~ eph || $4 ~ ign) next
      print "addr", name, $4 }' | sort
  ip route show table main | awk -v eph="$eph" '{
      for (i = 1; i < NF; i++) if ($i == "dev" && $(i+1) ~ eph) next
      print "route", $0 }' | sort
  ip rule show | sed 's/^/rule /'
  ip fou show 2>/dev/null | sed 's/^/fou /' | sort || true
  ip netns list 2>/dev/null | awk '$1 !~ /^cni-/ {print "netns", $1}' | sort
  nft list tables 2>/dev/null | sed 's/^/nft /' | sort || true
  tc qdisc show 2>/dev/null | awk -v eph="$eph" '{
      for (i = 1; i < NF; i++) if ($i == "dev") { d = $(i+1); sub(/:$/, "", d) }
      if (d ~ eph) next
      print "qdisc", $2, d }' | sort -u || true
  local m mods
  mods=$(lsmod | awk 'NR > 1 {print $1}')
  for m in $SN_MODULES_WATCH; do grep -qx -- "$m" <<<"$mods" && echo "module $m"; done
  if command -v iptables >/dev/null 2>&1; then
    { iptables -S 2>/dev/null; iptables -t nat -S 2>/dev/null; } | grep -F 'sn-' | sed 's/^/iptables /' || true
  fi
  if [ -e "$SN_UNIT_DIR/sn-host.service" ]; then echo "file $SN_UNIT_DIR/sn-host.service"; fi
}

sn_snapshot_before() {
  mkdir -p "$SN_VARDIR"
  if [ ! -s "$SN_VARDIR/before.snap" ]; then
    sn_snapshot >"$SN_VARDIR/before.snap"
    sn_log "network snapshot written to $SN_VARDIR/before.snap"
  fi
}

# sn_compare: 0 when the network equals the snapshot taken before the first `up` (then the
# snapshot is removed), 3 with the difference printed otherwise.
sn_compare() {
  if [ ! -s "$SN_VARDIR/before.snap" ]; then
    sn_log "no snapshot to compare with"
    return 0
  fi
  sn_snapshot >"$SN_VARDIR/after.snap"
  if diff -u "$SN_VARDIR/before.snap" "$SN_VARDIR/after.snap" >"$SN_VARDIR/diff" 2>&1; then
    rm -rf "$SN_VARDIR"
    sn_log "network equals the snapshot taken before up"
    return 0
  fi
  sn_log "network differs from the snapshot taken before up (kept in $SN_VARDIR):"
  cat "$SN_VARDIR/diff" >&2
  return 3
}

# sn_sweep_links NS: delete every sn-* link left in a netns (after the recorded ones).
sn_sweep_links() {
  local ns=$1 l
  for l in $(sn_ip "$ns" -o link show 2>/dev/null | awk '{n = $2; sub(/:$/, "", n); sub(/@.*/, "", n); if (n ~ /^sn-/) print n}'); do
    sn_ip "$ns" link del dev "$l" 2>/dev/null && sn_log "removed stray link $l${ns:+ in $ns}"
  done
  return 0
}

# sn_render TEMPLATE: replace @VAR@ with the value of the shell variable VAR.
sn_render() {
  local line out var
  while IFS= read -r line || [ -n "$line" ]; do
    out=$line
    while [[ $out =~ @([A-Z][A-Z0-9_]*)@ ]]; do
      var=${BASH_REMATCH[1]}
      [ -n "${!var+x}" ] || sn_die "template $1: @$var@ is not set"
      out=${out//@$var@/${!var}}
    done
    printf '%s\n' "$out"
  done <"$1"
}
