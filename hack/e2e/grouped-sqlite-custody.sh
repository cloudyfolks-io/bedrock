# shellcheck shell=bash

sqlite_service_guard() {
  local request=$1 service=$2 node=$3
  jq -e --arg service "$service" --arg node "$node" \
    '.service_uid==$service and .lease.owner_uid==$node' <<<"$request" >/dev/null
}

# Keep CSI handles private. Hash the exact API string, without a newline.
sqlite_handle_hash() {
  local handle=$1 sum
  [[ -n $handle && ${#handle} -le 2048 && $handle != *[[:space:]]* ]] || return 1
  sum=$(printf '%s' "$handle" | sha256sum) || return
  printf '%s\n' "${sum%% *}"
}

sqlite_worker_handle() {
  local receipt=$1 ns=$2 driver=$3 claim=sqlite-worker-root volume claim_uid volume_uid
  volume=$(jq -er '.root_volume' "$receipt") || return
  claim_uid=$(jq -er '.root_claim_uid' "$receipt") || return
  volume_uid=$(jq -er '.root_volume_uid' "$receipt") || return
  kubectl --request-timeout=10s -n "$ns" get pvc "$claim" -o json |
    jq -e --arg uid "$claim_uid" --arg volume "$volume" '
      .metadata.uid==$uid and .metadata.deletionTimestamp==null and .status.phase=="Bound" and
      .spec.volumeName==$volume and .spec.volumeMode=="Block" and .spec.storageClassName=="block" and
      .spec.accessModes==["ReadWriteOnce"]' >/dev/null || return
  kubectl --request-timeout=10s get pv "$volume" -o json |
    jq -er --arg uid "$volume_uid" --arg claim "$claim" --arg uid_claim "$claim_uid" --arg ns "$ns" --arg driver "$driver" '
      select(.metadata.uid==$uid and .metadata.deletionTimestamp==null and .status.phase=="Bound" and
        .spec.volumeMode=="Block" and .spec.storageClassName=="block" and .spec.accessModes==["ReadWriteOnce"] and
        .spec.csi.driver==$driver and (.spec.csi.readOnly // false)==false and
        (.spec.claimRef | .namespace==$ns and .name==$claim and .uid==$uid_claim)) | .spec.csi.volumeHandle'
}

sqlite_handles() {
  local source=$1 worker=$2 reference=${3:-} target=${4:-}
  jq -nce --arg source "$source" --arg worker "$worker" --arg reference "$reference" --arg target "$target" '
    if $reference == "" and $target == "" then {source:$source,worker:$worker}
    else {source:$source,worker:$worker,reference:$reference,target:$target} end |
    [.[]] as $hashes | select(($hashes | unique | length)==($hashes | length) and
    all($hashes[]; test("^[0-9a-f]{64}$")))'
}

sqlite_lease() {
  local expected=$1 worker=$2
  jq -ce --argjson expected "$expected" --arg worker "$worker" '
    select(.apiVersion=="coordination.k8s.io/v1" and .kind=="Lease" and .metadata.namespace=="kube-node-lease" and
      .metadata.name==$worker and .metadata.uid==$expected.uid and .metadata.deletionTimestamp==null and
      .spec.holderIdentity==$worker and .spec.holderIdentity==$expected.holder_identity and
      (.metadata.ownerReferences | length==1 and .[0].apiVersion=="v1" and .[0].kind=="Node" and
       .[0].name==$worker and .[0].uid==$expected.owner_uid) and
      (.spec.renewTime | test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\\.[0-9]{6}Z$"))) |
    {uid:.metadata.uid,owner_uid:.metadata.ownerReferences[0].uid,holder_identity:.spec.holderIdentity,
     renew_time:.spec.renewTime}'
}

sqlite_vmi_list() {
  local url=$1
  kubectl --request-timeout=10s get --raw "$url" |
    jq -ce 'select(.apiVersion=="kubevirt.io/v1" and .kind=="VirtualMachineInstanceList" and
      (.items | type=="array") and (.metadata.resourceVersion | test("^[1-9][0-9]{0,19}$")))'
}

sqlite_vmi_halt_version() {
  local url=$1 ns=$2 name=$3 vm=$4 vmi=$5
  sqlite_vmi_list "$url" | jq -er --arg ns "$ns" --arg name "$name" --arg vm "$vm" --arg vmi "$vmi" '
    select((.items | length)==1 and (.items[0] |
      .metadata.namespace==$ns and .metadata.name==$name and .metadata.uid==$vmi and
      .metadata.deletionTimestamp==null and .status.phase=="Running" and
      ([.metadata.ownerReferences[] | select(.controller==true) | [.apiVersion,.kind,.name,.uid]]==
       [["kubevirt.io/v1","VirtualMachine",$name,$vm]]))) | .metadata.resourceVersion'
}

sqlite_vmi_watch_window() {
  local url=$1 version=$2 ns=$3 name=$4 uid=$5 capture=$6 limit=$((2 * 1024 * 1024))
  kubectl --request-timeout=15s get --raw \
    "$url&watch=true&resourceVersion=$version&timeoutSeconds=8&allowWatchBookmarks=true" |
    head -c "$limit" >"$capture" || return 1
  [[ $(stat -c '%s' -- "$capture") -lt $limit ]] || return 1
  jq -ces --arg ns "$ns" --arg name "$name" --arg uid "$uid" --arg from "$version" '
    select(all(.[]; (.object.metadata.resourceVersion | test("^[1-9][0-9]{0,19}$")) and
      (.type=="BOOKMARK" or ($uid!="" and (.type=="MODIFIED" or .type=="DELETED") and
        (.object | .apiVersion=="kubevirt.io/v1" and .kind=="VirtualMachineInstance" and
         .metadata.name==$name and .metadata.namespace==$ns and .metadata.uid==$uid))))) |
    ([$from] + map(.object.metadata.resourceVersion)) as $versions |
    select($versions==($versions | sort_by(length,.))) |
    map(select(.type!="BOOKMARK")) as $changes |
    select($changes[0:-1] | all(.[]; .type!="DELETED")) |
    {deleted:($changes[-1].type=="DELETED"), next:$versions[-1],
     bookmark:([.[] | select(.type=="BOOKMARK")][-1].object.metadata.resourceVersion)}' "$capture" ||
    { printf '%s\n' 'The enrolled SQLite worker VMI watch lost identity or continuity.' >&2; return 1; }
}

sqlite_wait_enrolled_vmi_gone() {
  local url=$1 version=$2 ns=$3 name=$4 uid=$5 capture=$6
  local deadline=$((SECONDS + 360)) event
  while ((SECONDS < deadline)); do
    event=$(sqlite_vmi_watch_window "$url" "$version" "$ns" "$name" "$uid" "$capture") || return 1
    version=$(jq -er .next <<<"$event") || return 1
    if jq -e .deleted <<<"$event" >/dev/null; then
      printf '%s\n' "$version"
      return
    fi
  done
  printf '%s\n' 'Timed out waiting for deletion of the enrolled SQLite worker VMI.' >&2
  return 1
}

sqlite_confirm_vmi_absence() {
  local url=$1 version=$2 ns=$3 name=$4 capture=$5
  local deadline=$((SECONDS + 30)) target event
  target=$(sqlite_vmi_list "$url" | jq -er 'select(.items==[]) | .metadata.resourceVersion') || return 1
  while ((SECONDS < deadline)); do
    # The LIST supplies a barrier, never a new cursor that could skip events.
    event=$(sqlite_vmi_watch_window "$url" "$version" "$ns" "$name" "" "$capture") || return 1
    version=$(jq -er .next <<<"$event") || return 1
    # The pinned apiserver encodes etcd revisions as decimal strings. Keep full precision.
    if jq -e --arg target "$target" '.bookmark!=null and ((.bookmark | [length,.]) >= ($target | [length,.]))' \
      <<<"$event" >/dev/null; then
      printf '%s\n' "$version"
      return
    fi
  done
  printf '%s\n' 'The SQLite worker VMI watch did not reach the absence snapshot.' >&2
  return 1
}
