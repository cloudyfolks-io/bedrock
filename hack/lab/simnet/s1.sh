#!/usr/bin/env bash
# s1.sh: scenario runner of the S1 qualification round on the simulated fabric (design §3.5).
# A skeleton: the fabric scenarios run end to end (baseline, probes, fault, heal, verdict on the
# longest probe gap); the scenarios that need a tenant workload, an install or a 4th host print
# their pass criteria and are run by hand (marked "manual").
#
#   s1.sh list                       the scenarios, their pass criteria and how they run
#   s1.sh baseline                   fabric check + 3 Ready nodes + Ceph HEALTH_OK
#   s1.sh run ID...                  run scenarios; results in $SN_S1_OUT (default ./s1-results)
#
# Environment: SN_S1_OUT, SN_S1_EIPS (EIPs probed from sn-ext), SN_S1_GUEST_CMD (a command that
# prints ping output of a guest at 0.1 s, probed with probe.py pingout), SN_S1_HOLD (fault hold, s),
# SN_KUBE_HOST (where kubectl runs, default the first host). Each scenario heals in an EXIT trap,
# then waits for the baseline; a scenario never starts on a dirty baseline.
set -euo pipefail
# shellcheck source=drv.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/drv.sh"
drv_flags "$@"
set -- "${DRV_ARGS[@]}"

OUT=${SN_S1_OUT:-./s1-results}
HOLD=${SN_S1_HOLD:-60}
PRE=10
POST=30
PROBE=$SN_LIBDIR/probe/probe.py

# ID|group|title|pass criteria|runner ("-" = manual)
SCENARIOS='S1-00|baseline|Fabric check after simnet up|LACP in sync (L) or active slave as configured (I); VRRP masters on ToR-A; DF ping MTU-28 passes and MTU-27 fails; no BPDU/CDP/LLDP from hosts; VLAN isolation|s1_00
S1-01|baseline|Fresh install on the simulated fabric|INSTALL_RC=0; no management-route warning; InternalIPs in 172.31.10.0/24; ovn0 and pod MTU 8900; Ceph HEALTH_OK; tenant suite 86/86|-
S1-02|baseline|MTU proof through every layer|DF max passes, +1 fails: host 8972, pod 8872, guest at guest MTU; 1 GiB pod and VM transfers; Subnet mtu 8900 accepted, 8901 MTUExceedsUnderlay|-
S1-10|links|One member link down then up (VIP holder; each bond)|VM, EIP, VIP, host probes loss <= 1 s; no etcd leader change; no OSD down; no BFD/BGP flap|s1_10
S1-11|links|Flap one member 10 x 1 s, then 60 x 2 s|extra loss <= 1 s per event; no OSD_DOWN; no BGP reset|s1_11
S1-12|links|Silent member failure (netem 100 %, carrier up)|L: member out <= 3 s, loss <= 3.5 s. I miimon: blackhole expected (informational); I arp_ip_target: <= 3 s|s1_12
S1-13|links|ToR-A down (cables + L3 at once)|VM<->VM <= 2 s (L) / 3 s (I); VIP API <= 2 s; EIP <= 4 s (L2) / 2 s (BGP); etcd <= 1 leader change; no OSD down; spine converges <= 2 s|s1_13
S1-14|links|ToR-A returns|as S1-13; LACP rejoins; VRRP preemption <= 1 s loss; BGP and ECMP return|s1_14
S1-15|links|Spine down 60 s, then up|east-west 0 loss; external recovers <= 3 s after spine returns|s1_15
S1-16|links|Both ToRs down 60 s, then up|etcd quorum <= 60 s; API via VIP <= 90 s; Ceph HEALTH_OK <= 10 min; no fencing; VMs keep running; one VIP holder|s1_16
S1-17|links|Partition of the VIP holder 60 s (bond0 down, enp1s0 up)|VIP moves <= 25 s; no duplicate VIP answer > 10 s after return; etcd rejoins; no fencing|s1_17
S1-20|failover|VIP holder hard stop|first GARP on ToR <= 1 s after takeover; API via VIP <= 25 s; sn-ext ARP updated by GARP|-
S1-21|failover|S1-20 with GARP ignored|informational: recovery = ARP expiry of the simulated router|-
S1-22|failover|kube-vip soft failover|one MAC answers the VIP within 20 s; API gap <= 20 s|-
S1-23|failover|L2 gateway failover (H1): hard stop and soft (ovn-controller stopped)|EIP from sn-ext <= 10 s; LRP MAC on new port <= 10 s; GARP/RARP for LRP and EIPs. MAC ageing (300 s) => Fabric bug|-
S1-24|failover|Services-plane LB VIP failover|service VIP <= 10 s; GARP seen|-
S1-25|failover|VM live migration with an EIP flow|ping gap <= 2 s; ToR FDB unchanged|-
S1-26|failover|ovs-ovn restart on the active gateway|management, etcd, Ceph unaffected; EIP loss <= 10 s|-
S1-27|failover|Provider uplink loss on the active gateway (H2)|EIPs move <= 10 s; blackhole expected today (P11)|-
S1-28|failover|ARP/MAC flush on ToRs and sn-ext|loss <= 1 s; each EIP and LRP IP answered by one MAC from one port|s1_28
S1-29|failover|Storm control 100 pps, 20 VPCs, then S1-23(a)|informational: time until all EIPs answer|-
S1-30|bgp|BGP bring-up|Established to both ToRs with BFD up; EIP /32 with next hop = LRP IP from the active chassis only; LB CIDR never advertised; 2 ECMP paths on spine; fabric_frr_bgp_peer_up = 1|-
S1-31|bgp|BGP reset: clear bgp on ToR-A; delete fabric-frr pod|ToR reset: EIP loss <= 1 s; pod delete: GR keeps routes, loss <= 1 s, session back <= 60 s|-
S1-32|bgp|BFD detection: silent BFD+BGP drop host<->ToR-A|BFD down <= 1 s; routes withdrawn <= 2 s; loss <= 2 s; with bfd=false <= 12 s|-
S1-33|bgp|Gateway failover in BGP mode|new chassis advertises, old withdraws; EIP loss <= 5 s|-
S1-34|bgp|Misconfiguration: wrong ASN, max-prefix, duplicate router-id|session down visible (metric, alert with P4); router-id conflict detected or documented|-
S1-40|underlay|MTU mismatch: one host ToR port 1500|informational: small packets pass, large Geneve packets drop; failure signature for the runbook|s1_40
S1-41|underlay|Mixed host MTU (9000, 9000, 1500)|informational: per-node pod MTU differs, cross-node traffic breaks|-
S1-42|underlay|VLAN mis-tag: VLAN 10 removed from one host trunk|host NotReady but not fenced without confirmation; returns cleanly|s1_42
S1-43|underlay|1 % loss + 5 ms +- 1 ms on one host 10 min, under load|no etcd leader change; API p99 < 1 s; no BFD flap; transient SLOW_OPS only|s1_43
S1-44|underlay|5 % loss, then 50 ms latency, 5 min each|informational: BFD flaps and Ceph behaviour; nothing lost; self-heals|s1_44
S1-50|removal|Remove e2e-3 with bedrock node remove|no tenant loss; Ceph HEALTH_OK; ToR ports quiet; MACs gone from the FDB|-'

kube() { drv_remote "${SN_KUBE_HOST:-${DRV_HOSTS[0]}}" "KUBECONFIG=/var/lib/k0s/pki/admin.conf kubectl $*"; }
ceph_health() {
  kube "-n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config --connect-timeout=10 health" 2>/dev/null | head -n 1
}
vip_holder() { kube "-n kube-system get lease plndr-cp-lock -o jsonpath={.spec.holderIdentity}" 2>/dev/null; }

baseline() { # [SECONDS]: wait until the fabric and the cluster are healthy
  # SN_BASELINE_NODES: the Ready nodes to wait for when a cabled host is not (yet) in the cluster.
  local deadline=$(($(date +%s) + ${1:-900})) ready health want=${SN_BASELINE_NODES:-${#DRV_HOSTS[@]}}
  while :; do
    ready=$(kube "get nodes --no-headers" 2>/dev/null | awk '$2 == "Ready"' | wc -l)
    health=$(ceph_health || true)
    if drv_sw check >/dev/null 2>&1 && [ "$ready" -ge "$want" ] && [ "$health" = HEALTH_OK ]; then
      drv_log "baseline ok: fabric converged, $ready Ready nodes, $health"
      return 0
    fi
    [ "$(date +%s)" -lt "$deadline" ] || { drv_log "baseline not reached: $ready Ready, ceph '$health'"; return 1; }
    sleep 10
  done
}

# probes DIR SECONDS: the standard probe set, in the background; wait_probes collects them.
PIDS=()
probes() {
  local dir=$1 d=$2 i j e
  mkdir -p "$dir"
  drv_sw will-load ib_core >/dev/null
  for i in "${!DRV_HOSTS[@]}"; do
    j=$(( (i + 1) % ${#DRV_HOSTS[@]} ))
    drv_remote "${DRV_HOSTS[$i]}" "python3 $PROBE icmp $(drv_mgmt_ip "$j") --duration $d --label host${i}-host${j}" >"$dir/host$i.json" & PIDS+=($!)
  done
  drv_remote "${DRV_HOSTS[0]}" "python3 $PROBE icmp $SN_MGMT_PREFIX.1 --duration $d --label host0-gateway" >"$dir/gateway.json" & PIDS+=($!)
  drv_remote "$SN_SWITCH_SSH" "ip netns exec sn-ext python3 $SN_SWITCH_DIR/probe/probe.py icmp $SN_VIP --duration $d --label ext-vip" >"$dir/ext-vip.json" & PIDS+=($!)
  drv_remote "$SN_SWITCH_SSH" "ip netns exec sn-ext python3 $SN_SWITCH_DIR/probe/probe.py tcp $SN_VIP 6443 --interval 0.2 --duration $d --label ext-api" >"$dir/ext-api.json" & PIDS+=($!)
  for e in ${SN_S1_EIPS:-}; do
    drv_remote "$SN_SWITCH_SSH" "ip netns exec sn-ext python3 $SN_SWITCH_DIR/probe/probe.py icmp $e --duration $d --label ext-eip-$e" >"$dir/eip-$e.json" & PIDS+=($!)
  done
  if [ -n "${SN_S1_GUEST_CMD:-}" ]; then
    python3 "$drv_here/probe/probe.py" pingout --duration "$d" --label guest -- bash -c "$SN_S1_GUEST_CMD" >"$dir/guest.json" & PIDS+=($!)
  fi
  local ns=sn-tors
  [ "$SN_MODE" = I ] && ns=sn-tora
  drv_remote "$SN_SWITCH_SSH" "ip netns exec $ns python3 $SN_SWITCH_DIR/probe/probe.py garp sn-br --duration $d --label garp-$ns" >"$dir/garp.json" & PIDS+=($!)
  sleep "$PRE"
}
wait_probes() { local p; for p in "${PIDS[@]}"; do wait "$p" || true; done; PIDS=(); }

# verdict ID DIR LIMIT_MS|info: PASS when no probe gap exceeds LIMIT_MS.
verdict() {
  local id=$1 dir=$2 limit=$3 sum
  sum=$(python3 "$drv_here/probe/probe.py" summarize --scenario "$id" "$dir"/*.json)
  echo "$sum" >"$dir/summary.json"
  python3 - "$id" "$limit" "$sum" <<'PY' | tee -a "$OUT/results.tsv"
import json, sys
sid, limit, s = sys.argv[1], sys.argv[2], json.loads(sys.argv[3])
gaps = {p.get("label", p.get("probe")): p.get("max_gap_ms") for p in s["probes"] if p.get("max_gap_ms") is not None}
worst = max(gaps.values()) if gaps else None
if limit == "info":
    v = "INFO"
else:
    v = "PASS" if worst is not None and worst <= float(limit) else "FAIL"
print("\t".join([sid, v, "max_gap_ms=%s" % worst, "limit=%s" % limit, json.dumps(gaps, sort_keys=True)]))
PY
}

heal() { "$drv_here/simnet.sh" heal >/dev/null 2>&1 || drv_log "heal failed"; baseline || true; }

# scenario ID DIR SECONDS LIMIT FAULT-COMMANDS...: probes, the fault body (a function), heal, verdict.
scenario() {
  local id=$1 dir=$2 d=$3 limit=$4 body=$5
  probes "$dir" "$d"
  "$body"
  wait_probes
  verdict "$id" "$dir" "$limit"
}

F="$drv_here/fault.sh"

s1_00() {
  local v=PASS
  "$drv_here/simnet.sh" check >"$DIR/check.txt" 2>&1 || v=FAIL
  printf 'S1-00\t%s\t%s checks passed, %s failed (%s)\n' "$v" "$(grep -c '^PASS' "$DIR/check.txt")" \
    "$(grep -c '^FAIL' "$DIR/check.txt")" "$DIR/check.txt" | tee -a "$OUT/results.tsv"
}
s1_10_body() { local h; h=$(vip_holder); "$F" link-down "$h" a0; sleep "$HOLD"; "$F" link-up "$h" a0; sleep 10
  "$F" link-down "$h" b0; sleep "$HOLD"; "$F" link-up "$h" b0; sleep "$POST"; }
s1_10() { scenario S1-10 "$DIR" $((PRE + 2 * HOLD + 10 + POST + 10)) 1000 s1_10_body; }
s1_11_body() { local h; h=$(vip_holder); "$F" flap "$h" a0 1 10; "$F" flap "$h" a0 2 60; sleep "$POST"; }
s1_11() { scenario S1-11 "$DIR" $((PRE + 10 + 120 + 60 + POST)) 1000 s1_11_body; }
s1_12_body() { local h; h=$(vip_holder); "$F" silent "$h" a0; sleep "$HOLD"; "$F" heal; sleep "$POST"; }
s1_12() { local lim=3500; [ "$SN_MODE" = I ] && [ -z "$SN_ARP_TARGET" ] && lim=info; scenario S1-12 "$DIR" $((PRE + HOLD + 60 + POST)) "$lim" s1_12_body; }
s1_13_body() { "$F" tor-down A; sleep "$HOLD"; }
s1_13() { local lim=2000; [ "$SN_MODE" = I ] && lim=3000; scenario S1-13 "$DIR" $((PRE + HOLD)) "$lim" s1_13_body; }
s1_14_body() { "$F" tor-up A; sleep "$POST"; }
s1_14() { "$F" tor-down A; sleep 20; local lim=2000; [ "$SN_MODE" = I ] && lim=3000; scenario S1-14 "$DIR" $((PRE + POST)) "$lim" s1_14_body; }
s1_15_body() { "$F" spine-down; sleep 60; "$F" spine-up; sleep "$POST"; }
s1_15() { scenario S1-15 "$DIR" $((PRE + 60 + POST)) info s1_15_body; }
s1_16_body() { "$F" tor-down A & "$F" tor-down B & wait; sleep 60; "$F" tor-up A & "$F" tor-up B & wait; sleep 120; }
s1_16() { scenario S1-16 "$DIR" $((PRE + 60 + 120)) info s1_16_body; }
s1_17_body() { local h; h=$(vip_holder); "$F" partition "$h"; sleep 60; "$F" unpartition "$h"; sleep "$POST"; }
s1_17() { scenario S1-17 "$DIR" $((PRE + 60 + POST)) info s1_17_body; }
s1_28_body() { "$F" flush; sleep "$POST"; }
s1_28() { scenario S1-28 "$DIR" $((PRE + POST)) 1000 s1_28_body; }
s1_40_body() { "$F" mtu "${DRV_HOSTS[1]}" 0 1500; sleep "$HOLD"; }
s1_40() { scenario S1-40 "$DIR" $((PRE + HOLD)) info s1_40_body; }
s1_42_body() { "$F" vlan-del "${DRV_HOSTS[2]}" 0 "$SN_MGMT_VLAN"; sleep "$HOLD"; }
s1_42() { scenario S1-42 "$DIR" $((PRE + HOLD)) info s1_42_body; }
s1_43_body() { "$F" netem "${DRV_HOSTS[1]}" all loss 1% delay 5ms 1ms; sleep 600; }
s1_43() { scenario S1-43 "$DIR" $((PRE + 600)) info s1_43_body; }
s1_44_body() { "$F" netem "${DRV_HOSTS[1]}" all loss 5%; sleep 300; "$F" netem "${DRV_HOSTS[1]}" all delay 50ms; sleep 300; }
s1_44() { scenario S1-44 "$DIR" $((PRE + 600)) info s1_44_body; }

run_one() {
  local id=$1 line runner
  line=$(echo "$SCENARIOS" | awk -F'|' -v id="$id" '$1 == id')
  [ -n "$line" ] || drv_die "unknown scenario $id"
  runner=$(echo "$line" | cut -d'|' -f5)
  if [ "$runner" = - ]; then
    printf '%s\tMANUAL\t%s\n' "$id" "$(echo "$line" | cut -d'|' -f4)" | tee -a "$OUT/results.tsv"
    return 0
  fi
  DIR="$OUT/$id"
  mkdir -p "$DIR"
  # S1-00 checks the fabric itself, before any install: it needs no cluster baseline and no heal.
  if [ "$id" = S1-00 ]; then "$runner"; return 0; fi
  baseline || { printf '%s\tSKIP\tdirty baseline\n' "$id" | tee -a "$OUT/results.tsv"; return 1; }
  trap 'wait_probes; heal' EXIT
  drv_log "$id: $(echo "$line" | cut -d'|' -f3)"
  "$runner"
  trap - EXIT
  heal
}

case "${1:-}" in
  list) echo "$SCENARIOS" | awk -F'|' '{ printf "%-6s %-9s %-7s %s\n        pass: %s\n", $1, $2, ($5 == "-" ? "manual" : "auto"), $3, $4 }' ;;
  baseline) drv_load running; baseline 60 ;;
  run)
    shift
    drv_load running
    mkdir -p "$OUT"
    for id in "$@"; do run_one "$id"; done ;;
  *) sed -n '2,15p' "$0" >&2; exit 2 ;;
esac
