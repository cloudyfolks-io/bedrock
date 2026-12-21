pin_hosts() {
  local vip=$1 host=$2 escaped
  escaped=${host//./\\.}
  sed -i "/[[:space:]]sso\\.$escaped\\([[:space:]]\\|\$\\)/d" /etc/hosts
  printf '%s %s sso.%s api.%s console.%s upload.%s\n' "$vip" "$host" "$host" "$host" "$host" "$host" >>/etc/hosts
}

dump_api_group() {
  local group=$1 resource
  for resource in $(kubectl api-resources --api-group="$group" --verbs=list -o name 2>/dev/null); do
    echo "--- $resource"
    kubectl get "$resource" -A -o yaml || true
  done
}

dump_logs() {
  local namespace=$1 selector=$2
  kubectl -n "$namespace" logs -l "$selector" --tail=200 --all-containers --prefix || true
}

dump_scheduling_failure() {
  local component
  local -a bounded=(timeout --kill-after=1s 8s)
  local -a kube=("${bounded[@]}" kubectl --request-timeout=5s)
  local -a format=("${bounded[@]}" jq -ecr)
  local -a paths=(/ /var/lib/k0s /var/lib/k0s/containerd /var/lib/k0s/images /var/lib/kubelet /var/lib/containerd
    /var/lib/bedrock /var/lib/bedrock/images /var/lib/bedrock/staged /var/lib/bedrock/backups)

  echo "--- E2E scheduling diagnostics"
  echo "--- Pending Pods (up to 40, unscheduled first)"
  "${kube[@]}" get pods -A --field-selector=status.phase=Pending -o json 2>/dev/null |
    "${format[@]}" '
      [.items[] | {
        pod: (.metadata.namespace + "/" + .metadata.name), node: (.spec.nodeName // null),
        PodScheduled: (first(.status.conditions[]? | select(.type == "PodScheduled") |
          {status, reason, message: (.message // "" | .[:768])}) // null)
      }] | if length == 0 then "No Pending Pods"
            else sort_by(.PodScheduled.status == "True") | .[:40][] end' 2>/dev/null ||
    echo "Pending Pod diagnostics unavailable"

  echo "--- FailedScheduling events (up to 40, newest first)"
  "${kube[@]}" get events -A --field-selector=reason=FailedScheduling,involvedObject.kind=Pod -o json 2>/dev/null |
    "${format[@]}" '
      [.items[] | {
        time: (.series.lastObservedTime // .lastTimestamp // .eventTime // .metadata.creationTimestamp),
        pod: (.metadata.namespace + "/" + .involvedObject.name), reason,
        scheduler: (.reportingComponent // .source.component), count: (.series.count // .count // 1),
        message: (.message // "" | .[:768])
      }] | if length == 0 then "No FailedScheduling events"
            else sort_by(.time) | reverse | .[:40][] end' 2>/dev/null ||
    echo "FailedScheduling events unavailable"

  echo "--- Nodes: taints, unschedulable, DiskPressure, capacity and allocatable (up to 20)"
  "${kube[@]}" get nodes -o json 2>/dev/null |
    "${format[@]}" '
      .items | if . == [] then "No Nodes returned"
      else .[:20][] | {
         node: .metadata.name, unschedulable: (.spec.unschedulable // false),
         taintCount: (.spec.taints // [] | length), taints: (.spec.taints // [] | .[:20]),
         DiskPressure: (first(.status.conditions[]? | select(.type == "DiskPressure") | {status, reason}) // null),
         capacity: (.status.capacity // {} | to_entries[:20] | from_entries),
         allocatable: (.status.allocatable // {} | to_entries[:20] | from_entries)
       } end' 2>/dev/null || echo "Node scheduling state unavailable"

  echo "--- Host filesystem bytes"
  "${bounded[@]}" df -B1 --output=file,source,target,size,used,avail,pcent -- "${paths[@]}" || true
  echo "--- Host filesystem inodes"
  "${bounded[@]}" df --output=file,source,target,itotal,iused,iavail,ipcent -- "${paths[@]}" || true

  for component in kube-scheduler kubelet; do
    echo "--- k0s $component journal (last hour, up to 60 entries)"
    "${bounded[@]}" journalctl -u k0scontroller.service -u k0sworker.service --since=-60min \
      --no-pager --quiet --grep="component=$component\\b" -n 60 -o short-iso 2>/dev/null |
      cut -b -1536 | head -n 60 || echo "No matching $component entries or journal unavailable"
  done
}

dump_nmstate() {
  local pod
  echo "--- nmstate"
  kubectl -n nmstate get pods,ds,deploy -o wide || true
  kubectl -n nmstate describe pods || true
  for pod in $(kubectl -n nmstate get pods -o name 2>/dev/null || true); do
    kubectl -n nmstate logs "$pod" --all-containers --prefix --tail=100 || true
    kubectl -n nmstate logs "$pod" --all-containers --prefix --tail=100 --previous || true
  done
}

retry_until() {
  local timeout=$1 deadline
  shift
  deadline=$((SECONDS + timeout))
  until "$@" >/dev/null 2>&1; do
    if [ "$SECONDS" -ge "$deadline" ]; then
      echo "timeout after ${timeout}s: $1" >&2
      return 1
    fi
    sleep 3
  done
}

render_upgrade_watch_config() {
  # Bedrock renders this block in the source k0s config. Per-resource cache sizing does not support CRDs.
  awk '
    /^  [^ ]/ { api = /^  api:$/ }
    api && /^    extraArgs:$/ { print; print "      watch-cache: \"false\""; changes++; next }
    api && /^      watch-cache:/ { existing = 1 }
    { print }
    END { if (changes != 1 || existing) exit 1 }
  ' "$1"
}

jsonpath_of() {
  kubectl "$@" 2>/dev/null
}

jsonpath_equals() {
  local want=$1
  shift
  [ "$(jsonpath_of "$@")" = "$want" ]
}

jsonpath_not_empty() {
  [ -n "$(jsonpath_of "$@")" ]
}

apply_settings() {
  local pair
  for pair in "$@"; do
    jq -nc --arg name "${pair%%=*}" --arg value "${pair#*=}" '{apiVersion: "bedrock.cloudyfolks.io/v1alpha1", kind: "Setting", metadata: {name: $name}, spec: {value: $value}}' | kubectl apply -f -
  done
}

lab_sizing_settings=(storage.osd-memory=2Gi storage.osd-memory-target=1536Mi storage.osd-cpu=1 storage.mon-memory=1Gi storage.mgr-memory=512Mi storage.mds-memory=512Mi storage.rgw-memory=512Mi)
lab_kubelet_flags=(--kubelet-setting=kubelet.eviction-memory-available=256Mi --kubelet-setting=kubelet.system-reserved-memory=512Mi --kubelet-setting=kubelet.kube-reserved-memory=1Gi)
single_vm_sizing_settings=(storage.osd-memory=3Gi storage.osd-memory-target=2Gi storage.osd-cpu=1 storage.mon-memory=1Gi storage.mgr-memory=512Mi storage.mds-memory=1Gi storage.rgw-memory=1Gi)

hosted_cpu_settings=(kubelet.system-reserved-cpu=100m kubelet.kube-reserved-cpu=100m)

run_init() {
  local setting
  if [ "${E2E_HOSTED_CPU:-}" = 1 ]; then
    # The hosted 4-core node needs 3800m allocatable for the platform pods.
    for setting in "${hosted_cpu_settings[@]}"; do
      set -- "$@" "--kubelet-setting=$setting"
    done
  fi
  if [ "${E2E_HOSTED_TENANT:-}" = 1 ]; then
    set -- "$@" "${lab_kubelet_flags[@]}"
  fi
  "$@" | (umask 077 && tee "$workdir/init.log") | grep --line-buffered -v '^admin password: '
}

assert_hosted_cpu() {
  [ "${E2E_HOSTED_CPU:-}" = 1 ] || return 0
  local setting key value capacity allocatable reserved=0
  for setting in "${hosted_cpu_settings[@]}"; do
    key=${setting%%=*}
    value=${setting#*=}
    expect_equal "$value" "$(kubectl get setting "$key" -o jsonpath='{.spec.value}')" "$key" || return 1
    reserved=$((reserved + ${value%m}))
  done
  read -r capacity allocatable < <(kubectl get nodes -o jsonpath='{.items[0].status.capacity.cpu} {.items[0].status.allocatable.cpu}{"\n"}') || return 1
  expect_equal "$((capacity * 1000 - reserved))m" "$allocatable" "hosted allocatable CPU ($capacity cores)" || return 1
  echo "Hosted node CPU: $allocatable allocatable from $capacity cores"
}

wait_jsonpath() {
  local timeout=$1 want=$2
  shift 2
  retry_until "$timeout" jsonpath_equals "$want" "$@" || {
    echo "want '$want' from: kubectl $*; got '$(jsonpath_of "$@")'" >&2
    return 1
  }
}

wait_not_empty() {
  local timeout=$1
  shift
  retry_until "$timeout" jsonpath_not_empty "$@" || {
    echo "empty result from: kubectl $*" >&2
    return 1
  }
}

wait_gone() {
  local timeout=$1
  shift
  retry_until "$timeout" kubectl_absent "$@" || {
    printf 'Could not verify absence with kubectl get %s\n' "$*" >&2
    return 1
  }
}

list_empty() {
  local names
  names=$(kubectl "$@" -o name 2>/dev/null) || return 1
  [ -z "$names" ]
}

wait_empty() {
  local timeout=$1
  shift
  retry_until "$timeout" list_empty "$@" || {
    printf 'Could not verify an empty result with kubectl %s\n' "$*" >&2
    kubectl "$@" -o name >&2 || true
    return 1
  }
}

kubectl_absent() {
  list_empty get "$@" --ignore-not-found
}

condition_status() {
  local kind=$1 name=$2 type=$3
  shift 3
  kubectl "$@" get "$kind" "$name" -o jsonpath="{.status.conditions[?(@.type==\"$type\")].status}" 2>/dev/null
}

condition_reason() {
  local kind=$1 name=$2 type=$3
  shift 3
  kubectl "$@" get "$kind" "$name" -o jsonpath="{.status.conditions[?(@.type==\"$type\")].reason}" 2>/dev/null
}

wait_condition() {
  local timeout=$1 kind=$2 name=$3 type=$4 status=$5
  shift 5
  retry_until "$timeout" condition_is "$status" "$kind" "$name" "$type" "$@" || {
    echo "condition $type of $kind/$name is '$(condition_status "$kind" "$name" "$type" "$@")', want $status" >&2
    kubectl "$@" get "$kind" "$name" -o jsonpath='{.status.conditions}' >&2 || true
    return 1
  }
}

condition_is() {
  local status=$1
  shift
  [ "$(condition_status "$@")" = "$status" ]
}

wait_reason() {
  local timeout=$1 kind=$2 name=$3 type=$4 reason=$5
  shift 5
  retry_until "$timeout" reason_is "$reason" "$kind" "$name" "$type" "$@" || {
    echo "reason of $type on $kind/$name is '$(condition_reason "$kind" "$name" "$type" "$@")', want $reason" >&2
    return 1
  }
}

reason_is() {
  local reason=$1
  shift
  [ "$(condition_reason "$@")" = "$reason" ]
}

expect_equal() {
  local want=$1 got=$2 what=$3
  if [ "$want" != "$got" ]; then
    echo "$what: want '$want', got '$got'" >&2
    return 1
  fi
}

expect_contains() {
  local text=$1 needle=$2 what=$3
  case "$text" in
  *"$needle"*) ;;
  *)
    echo "$what: '$needle' not found in: $text" >&2
    return 1
    ;;
  esac
}

expect_refused() {
  local needle=$1 out
  shift
  if out=$("$@" 2>&1); then
    echo "expected a refusal containing '$needle': $*" >&2
    return 1
  fi
  expect_contains "$out" "$needle" "refusal of $*"
}

as_user() {
  local user=$1
  shift
  kubectl --as="bedrock:$user" "$@"
}

guest_console_log() {
  local name=$1
  shift
  kubectl -n "$NS" logs -l "vm.kubevirt.io/name=$name" -c guest-console-log --tail=-1 "$@"
}

state_dir() {
  echo "${E2E_STATE_DIR:-/run/bedrock-e2e}"
}

state_write() {
  mkdir -p "$(state_dir)"
  printf '%s\n' "$2" >"$(state_dir)/$1"
}

state_read() {
  cat "$(state_dir)/$1" 2>/dev/null || true
}

state_clear() {
  rm -f "$(state_dir)/$1"
}

disk_is_blank() {
  local disk=$1 out
  command -v lsblk wipefs findmnt >/dev/null || return 1
  [ -b "$disk" ] || return 1
  out=$(lsblk -bdno SIZE "$disk") || return 1
  [ "${out:-0}" -gt 0 ] || return 1
  out=$(lsblk -dno PTTYPE "$disk") || return 1
  [ -z "$out" ] || return 1
  out=$(lsblk -dno FSTYPE "$disk") || return 1
  [ -z "$out" ] || return 1
  out=$(lsblk -nro NAME "$disk") || return 1
  [ "$(printf '%s\n' "$out" | wc -l)" -eq 1 ] || return 1
  out=$(lsblk -nro MOUNTPOINTS "$disk") || return 1
  [ -z "$out" ] || return 1
  out=$(wipefs -n "$disk") || return 1
  [ -z "$out" ] || return 1
  ! findmnt -rn -S "$disk" >/dev/null
}

blank_disks() {
  local listing disk
  listing=$(lsblk -bdnpo NAME,TYPE,RO,SIZE) || return 1
  for disk in $(printf '%s\n' "$listing" | awk '$2 == "disk" && $3 == 0 && $4 > 0 {print $1}'); do
    if disk_is_blank "$disk"; then
      echo "$disk"
    fi
  done
}

osd_device_blank() {
  local candidates count
  candidates=$(blank_disks) || return 1
  count=$(printf '%s\n' "$candidates" | grep -c . || true)
  if [ "$count" -ne 1 ]; then
    echo "want exactly one blank disk, found $count: $candidates" >&2
    return 1
  fi
  echo "$candidates"
}

osd_device_path() {
  if ! disk_is_blank "$1"; then
    echo "$1 is not a blank disk" >&2
    return 1
  fi
  echo "$1"
}

osd_image() {
  echo "${E2E_OSD_IMAGE:-/var/lib/bedrock/e2e-osd.img}"
}

osd_loop_remove() {
  local loop image
  loop=$(state_read loop)
  image=$(state_read image)
  if [ -n "$loop" ]; then
    losetup -d "$loop" || true
  fi
  if [ -n "$image" ]; then
    rm -f "$image"
  fi
  state_clear loop
  state_clear image
}

osd_device_loop() {
  local image loop
  image=$(osd_image)
  osd_loop_remove
  if [ -e "$image" ]; then
    echo "$image exists and this run did not create it" >&2
    return 1
  fi
  mkdir -p "$(dirname "$image")"
  truncate -s "${E2E_OSD_LOOP_GIB:-40}G" "$image"
  state_write image "$image"
  loop=$(losetup -f --show "$image")
  state_write loop "$loop"
  echo "$loop"
}

resolve_osd_device() {
  case "${E2E_OSD_DEVICE:-}" in
  "") ;;
  blank) osd_device_blank ;;
  loop) osd_device_loop ;;
  *) osd_device_path "$E2E_OSD_DEVICE" ;;
  esac
}

flow_list() {
  if [ "$#" -eq 0 ] || [ -z "$1" ]; then
    echo '[]'
  else
    echo "[$1]"
  fi
}

assert_no_storage() {
  kubectl get cluster cluster -o jsonpath='{.status.conditions[?(@.type=="StorageReady")].reason}' | grep -qx NoDevices
  ! kubectl get storageclass block 2>/dev/null
}

assert_storage_ready() {
  local class
  kubectl wait --for=condition=StorageReady cluster/cluster --timeout=1800s
  for class in block block-retain filesystem; do
    kubectl get storageclass "$class"
  done
  kubectl get volumesnapshotclass block
}

etcd_value() {
  local key_base64
  key_base64=$(printf '%s' "$1" | base64 | tr -d '\n')
  curl -sSf --cacert /var/lib/k0s/pki/etcd/ca.crt --cert /var/lib/k0s/pki/apiserver-etcd-client.crt --key /var/lib/k0s/pki/apiserver-etcd-client.key \
    -X POST -d "{\"key\": \"$key_base64\"}" https://127.0.0.1:2379/v3/kv/range |
    python3 -c 'import base64,json,sys; sys.stdout.buffer.write(base64.b64decode(json.load(sys.stdin)["kvs"][0]["value"]))'
}

assert_secret_encrypted() {
  expect_equal 'k8s:enc:aesgcm:v1:key1:' "$(etcd_value "/registry/secrets/$1/$2" | head -c 23)" "secret $1/$2 is encrypted in etcd"
}

# Fabric IPAM must leave the fixture's static addresses and DB VIP pool free.
e2e_services_host_ip=203.0.112.249
e2e_services_peer_ip=203.0.112.250
e2e_services_host_exclusion="$e2e_services_host_ip..$e2e_services_peer_ip"
e2e_database_vip_prefix=203.0.113
e2e_database_vip_exclusion="$e2e_database_vip_prefix.0..$e2e_database_vip_prefix.255"

underlay_remove() {
  local netns remaining key link
  netns=$(state_read netns)
  if [ -n "$netns" ]; then
    if ! ip netns del "$netns" 2>/dev/null; then
      remaining=$(ip netns list) || return 1
      if awk -v name="$netns" '$1 == name { found=1 } END { exit !found }' <<<"$remaining"; then
        echo "Could not remove owned fixture namespace $netns" >&2
        return 1
      fi
    fi
  fi
  for key in services-veth veth; do
    link=$(state_read "$key")
    [ -n "$link" ] || continue
    if ! ip link del "$link" 2>/dev/null; then
      remaining=$(ip -o link show) || return 1
      if awk -v name="$link" '$2 == name ":" || index($2, name "@") == 1 { found=1 } END { exit !found }' <<<"$remaining"; then
        echo "Could not remove owned fixture link $link" >&2
        return 1
      fi
    fi
    state_clear "$key"
  done
  state_clear netns
  state_clear services-mtu
  state_clear bgp-transit
}

link_mtu() {
  local link=$1
  shift
  ip "$@" -json link show dev "$link" | jq -er '.[0].mtu | select(type == "number" and . > 0 and . == floor)'
}

underlay_is_ready() {
  ip -d link show bdrpub0 | grep -qw veth &&
    ip -n bdrext -4 addr show dev bdrpub0p | grep -qw 192.0.2.250/24
}

provider_underlay_up() {
  local uplink=$1 mode=${2:-l2} services_mtu
  local -a mtu_args=()
  underlay_remove || return 1
  if ip link show bdrpub0 >/dev/null 2>&1 || ip link show bdrsvc0 >/dev/null 2>&1 || ip netns list | grep -qw bdrext; then
    echo "bdrpub0, bdrsvc0 or bdrext exists and this run did not create it" >&2
    return 1
  fi
  ip netns add bdrext
  state_write netns bdrext
  ip link add bdrpub0 type veth peer name bdrpub0p
  state_write veth bdrpub0
  ip link set bdrpub0 up
  ip link set bdrpub0p netns bdrext
  ip -n bdrext link set lo up
  ip -n bdrext link set bdrpub0p up
  if [ "$mode" = bgp ]; then
    ip -n bdrext addr add 192.0.2.250/24 dev bdrpub0p noprefixroute
    ip -n bdrext addr add 198.18.0.1/24 dev bdrpub0p
    state_write bgp-transit transit
  else
    ip -n bdrext addr add 192.0.2.250/24 dev bdrpub0p
  fi
  if [ "${E2E_HOSTED_TENANT:-}" = 1 ]; then
    # Fabric takes the services bridge MTU from its carrier and sizes the overlay from the uplink.
    services_mtu=$(link_mtu "$uplink") || return 1
    mtu_args=(mtu "$services_mtu")
  fi
  ip link add bdrsvc0 "${mtu_args[@]}" type veth peer name bdrsvc0p "${mtu_args[@]}" netns bdrext || return 1
  state_write services-veth bdrsvc0
  if [ "${E2E_HOSTED_TENANT:-}" = 1 ]; then
    state_write services-mtu "$services_mtu"
  fi
  ip link set bdrsvc0 up
  ip -n bdrext link set bdrsvc0p up
  ip -n bdrext addr add "$e2e_services_peer_ip/22" dev bdrsvc0p
  underlay_is_ready
}

e2e_cleanup() {
  local status=0
  underlay_remove || status=1
  osd_loop_remove || status=1
  return "$status"
}

shared_egress_address=192.0.2.240
shared_egress_router=203.0.112.240

provider_network_entry() {
  echo "{name: $1, interface: bdrpub0, cidr: 192.0.2.0/24, gateway: 192.0.2.1, excludeIPs: [\"192.0.2.1\", \"$shared_egress_address\", \"192.0.2.249..192.0.2.250\"]}"
}

transit_network_entry() {
  echo "{name: transit, interface: bdrpub0, providerName: $1, cidr: 198.18.0.0/24, gateway: 198.18.0.1, excludeIPs: [\"198.18.0.1\", \"198.18.0.249\"], role: transit}"
}

services_network_entry() {
  local gateway=203.0.112.1 router=
  if [ "${1:-l2}" = bgp ]; then
    router=", \"$shared_egress_router\""
  fi
  # Match Fabric's canonical exclusions so Bedrock and Fabric apply the same list.
  printf '{name: services, interface: bdrsvc0, cidr: 203.0.112.0/22, gateway: %s, excludeIPs: ["%s"%s, "%s", "%s", "203.0.115.240..203.0.115.254"], role: services}\n' \
    "$gateway" "$gateway" "$router" "$e2e_services_host_exclusion" "$e2e_database_vip_exclusion"
}

shared_egress_transit() {
  kubectl get setting network.eip-mode network.bgp.transit-network network.bgp.local-asn network.bgp.peers network.provider-networks network.egress.addresses --ignore-not-found -o json |
    jq -r '
      .items | map({key: .metadata.name, value: .spec.value}) | from_entries |
      select(."network.eip-mode" == "bgp" and (."network.egress.addresses" | length) > 0) |
      select((."network.bgp.local-asn" | length) > 0 and (."network.bgp.peers" | length) > 0) |
      ."network.bgp.transit-network" as $transit |
      select(($transit | length) > 0 and $transit != "public" and $transit != "services") |
      ."network.provider-networks" | fromjson? | .[] | select(.name == $transit) | .name'
}

docs_restore_script() {
  awk -v intro="$1" '
    /^## / { in_section = ($0 == "## Etcd snapshots"); armed = 0; next }
    in_section && index($0, intro) == 1 { armed = 1; next }
    armed && $0 == "```sh" { inside = 1; next }
    inside && $0 == "```" { exit }
    inside { print }
  ' "$2"
}

docs_restore_script_valid() {
  head -n 1 "$1" | grep -Eq "^SNAPSHOT=[^ ]+ sh -eu <<'EOF'\$" &&
    tail -n 1 "$1" | grep -qx EOF &&
    grep -q '^k0s restore ' "$1" &&
    grep -q '^  for FILE in /var/lib/bedrock/images/\*/\*/\*.tar; do$' "$1"
}
