#!/usr/bin/env bash
# simnet.sh: bring the simulated datacenter switch fabric up or down from the workstation.
#
#   simnet.sh [--mode L|I] [--layout two|one] [--cable gre|vxlan] [--mtu N] [--route oob|fabric]
#             [--hosts "e2e-0 e2e-1 e2e-2"] [--host-ips "10.0.0.11 ..."] [--no-persist] [--egress] CMD
#
#   up       copy the harness, build the switch plane, then the host side of every host; wait for LACP
#   down     remove the host side of every host, then the switch plane; each machine compares its
#            network with the snapshot taken before the first up (rc 3 when it differs)
#   status   switch plane and host bonds
#   check    baseline (S1-00 fabric part): LACP, VRRP, BGP/BFD/ECMP, no BPDUs, VLAN tagging and
#            isolation, DF ping at the exact MTU and +1 between all hosts and to the ToRs
#   heal     remove every fault (fault.sh) and converge
#
# Defaults are in topo.env. Every object is named sn-*; see switch.sh and host.sh.
set -euo pipefail
# shellcheck source=drv.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/drv.sh"

drv_flags "$@"
set -- "${DRV_ARGS[@]}"
cmd=${1:-}

push_switch() {
  tar -C "$drv_here" -cf - lib.sh switch.sh topo.env frr probe |
    drv_remote "$SN_SWITCH_SSH" "mkdir -p $SN_SWITCH_DIR && tar -C $SN_SWITCH_DIR -xf -"
  drv_env | drv_remote "$SN_SWITCH_SSH" "cat > $SN_SWITCH_DIR/run.env"
}

push_host() { # I
  local h=${DRV_HOSTS[$1]}
  tar -C "$drv_here" -cf - lib.sh host.sh topo.env probe |
    drv_remote "$h" "mkdir -p $SN_LIBDIR && tar -C $SN_LIBDIR -xf -"
  { drv_env; echo "SN_IDX=$1"; echo "SN_SELF=${DRV_IPS[$1]}"; } | drv_remote "$h" "cat > $SN_LIBDIR/host.env"
}

wait_check() { # SECONDS: until the switch check passes
  local deadline=$(($(date +%s) + $1))
  until drv_sw check >/dev/null 2>&1; do
    if [ "$(date +%s)" -ge "$deadline" ]; then
      drv_sw check || true
      drv_die "switch plane not converged after $1 s"
    fi
    sleep 2
  done
  drv_log "switch plane converged"
}

case "$cmd" in
  up)
    drv_load
    push_switch
    drv_sw up
    for i in "${!DRV_HOSTS[@]}"; do
      push_host "$i"
      drv_host "${DRV_HOSTS[$i]}" up
    done
    wait_check "${SN_UP_TIMEOUT:-120}"
    ;;
  down)
    drv_load running
    rc=0
    for h in "${DRV_HOSTS[@]}"; do
      if drv_remote "$h" "test -x $SN_LIBDIR/host.sh"; then
        drv_host "$h" down || rc=$?
      else
        drv_log "$h: no host side installed"
      fi
      left=$(drv_remote "$h" "ip -o link show | awk '{print \$2}' | grep '^sn-' || true; test ! -e $SN_LIBDIR || echo $SN_LIBDIR; test ! -e /run/simnet.state || echo /run/simnet.state")
      [ -z "$left" ] || { drv_log "$h: left over: $left"; rc=1; }
    done
    if drv_remote "$SN_SWITCH_SSH" "test -x $SN_SWITCH_DIR/switch.sh"; then
      drv_sw down || rc=$?
      drv_remote "$SN_SWITCH_SSH" "rm -rf $SN_SWITCH_DIR"
    fi
    left=$(drv_remote "$SN_SWITCH_SSH" "docker ps -a --filter label=sn-simnet=1 --format '{{.Names}}'; ip netns list | grep '^sn-' || true; ip -o link show | awk '{print \$2}' | grep '^sn-' || true")
    [ -z "$left" ] || { drv_log "switch: left over: $left"; rc=1; }
    [ "$rc" = 0 ] && drv_log "down: every machine is back to its network before up"
    exit "$rc"
    ;;
  status)
    drv_load running
    drv_sw status
    for h in "${DRV_HOSTS[@]}"; do echo "=== $h"; drv_host "$h" status || true; done
    ;;
  check)
    drv_load running
    rc=0
    drv_sw check || rc=1
    for i in "${!DRV_HOSTS[@]}"; do
      h=${DRV_HOSTS[$i]}
      echo "=== $h"
      drv_host "$h" vlan-test || rc=1
      targets="$SN_MGMT_PREFIX.2"
      for j in "${!DRV_HOSTS[@]}"; do [ "$j" = "$i" ] || targets="$targets $(drv_mgmt_ip "$j")"; done
      # shellcheck disable=SC2086
      drv_host "$h" df-test "$SN_MTU" $targets || rc=1
    done
    exit "$rc"
    ;;
  heal)
    drv_load running
    drv_sw heal
    for h in "${DRV_HOSTS[@]}"; do drv_host "$h" heal; done
    wait_check "${SN_UP_TIMEOUT:-120}"
    ;;
  *)
    sed -n '2,20p' "$0" >&2
    exit 2
    ;;
esac
