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
