# shellcheck shell=bash
# Workstation side of the simulated fabric: configuration and remote execution, sourced by
# simnet.sh, fault.sh and s1.sh. The workstation reaches the switch machine and the hosts by ssh.

drv_here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SN_LIBDIR=${SN_LIBDIR:-/usr/local/lib/sn-simnet}
# One multiplexed connection per machine keeps the two ends of a cable fault close in time.
SN_SSH=${SN_SSH:-ssh -o BatchMode=yes -o ConnectTimeout=15 -o ControlMaster=auto -o ControlPath=/tmp/sn-ssh-%r@%h:%p -o ControlPersist=300}
SN_ENV_KEYS="SN_MODE SN_LAYOUT SN_CABLE SN_MTU SN_FOU_PORT SN_VXLAN_PORT SN_SWITCH_SSH SN_SWITCH_IP SN_SWITCH_DIR
SN_UPLINK SN_HOSTS SN_HOST_IPS SN_BOND0 SN_BOND1 SN_ROUTE SN_ARP_TARGET SN_PERSIST SN_MGMT_VLAN SN_PUB_VLAN
SN_SVC_VLAN SN_TRANSIT_VLAN SN_PROVIDER_VLANS SN_MGMT_PREFIX SN_MGMT_LEN SN_VIP SN_PUB_PREFIX SN_SVC_PREFIX
SN_TRANSIT_PREFIX SN_EXT_PREFIX SN_CLUSTER_ASN SN_SPINE_ASN SN_TORA_ASN SN_TORB_ASN SN_HOST_MAX_PREFIX
SN_IMAGE SN_EGRESS SN_EXT_PEER SN_SNAP_IGNORE"

drv_log() { printf '%s simnet %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
drv_die() { drv_log "ERROR: $*"; exit 1; }

# drv_flags ARGS...: consume --mode/--layout/--cable/--mtu/--route/--hosts/--host-ips/--no-persist/
# --egress; the remaining words are left in DRV_ARGS.
drv_flags() {
  DRV_ARGS=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --mode) export SN_MODE=$2; shift 2 ;;
      --layout) export SN_LAYOUT=$2; shift 2 ;;
      --cable) export SN_CABLE=$2; shift 2 ;;
      --mtu) export SN_MTU=$2; shift 2 ;;
      --route) export SN_ROUTE=$2; shift 2 ;;
      --hosts) export SN_HOSTS=$2; shift 2 ;;
      --host-ips) export SN_HOST_IPS=$2; shift 2 ;;
      --no-persist) export SN_PERSIST=0; shift ;;
      --egress) export SN_EGRESS=1; shift ;;
      *) DRV_ARGS+=("$1"); shift ;;
    esac
  done
}

drv_remote() { local h=$1; shift; $SN_SSH "$h" "$@"; }
drv_sw() { drv_remote "$SN_SWITCH_SSH" "$SN_SWITCH_DIR/switch.sh" "$@"; }
drv_host() { local h=$1; shift; drv_remote "$h" "$SN_LIBDIR/host.sh" "$@"; }

# drv_load [running]: topo.env with the environment and flags on top. With "running", the run.env
# of a fabric that is up on the switch machine wins, so down/fault/heal act on what is there.
drv_load() {
  # shellcheck source=topo.env
  . "$drv_here/topo.env"
  if [ "${1:-}" = running ]; then
    local env
    if env=$(drv_remote "$SN_SWITCH_SSH" "cat $SN_SWITCH_DIR/run.env 2>/dev/null"); then
      [ -n "$env" ] && eval "$env"
    fi
  fi
  read -ra DRV_HOSTS <<<"$SN_HOSTS"
  read -ra DRV_IPS <<<"$SN_HOST_IPS"
  [ "${#DRV_HOSTS[@]}" = "${#DRV_IPS[@]}" ] || drv_die "SN_HOSTS and SN_HOST_IPS differ in length"
}

drv_env() {
  local k
  for k in $SN_ENV_KEYS; do printf '%s=%q\n' "$k" "${!k-}"; done
}

drv_idx() { # HOST: its index in SN_HOSTS
  local i
  for i in "${!DRV_HOSTS[@]}"; do [ "${DRV_HOSTS[$i]}" = "$1" ] && { echo "$i"; return 0; }; done
  drv_die "unknown host $1 (SN_HOSTS: $SN_HOSTS)"
}
drv_mgmt_ip() { echo "$SN_MGMT_PREFIX.$((11 + $1))"; }
