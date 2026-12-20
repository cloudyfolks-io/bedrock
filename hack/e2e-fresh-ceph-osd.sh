#!/usr/bin/env bash
set -euo pipefail

[[ $# == 4 ]]
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
export LC_ALL=C
api=(kubectl --request-timeout=15s)

cluster_uid() {
  "${api[@]}" get namespace kube-system -o jsonpath='{.metadata.uid}'
}

ceph_cluster() {
  "${api[@]}" -n rook-ceph get cephclusters.ceph.rook.io rook-ceph -o json |
    jq -ce '{uid:.metadata.uid, deleting:.metadata.deletionTimestamp, phase:.status.phase, fsid:.status.ceph.fsid}'
}

[[ $(cluster_uid) == "$1" ]]
before=$(ceph_cluster)
osds=$(timeout --kill-after=5s 45s "${api[@]}" -n rook-ceph exec deploy/rook-ceph-operator -- \
  ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config --connect-timeout=10 status -f json |
  jq -ce '{fsid, total:.osdmap.num_osds, up:.osdmap.num_up_osds, in:.osdmap.num_in_osds}')
after=$(ceph_cluster)
[[ $(cluster_uid) == "$1" ]]

jq -cn --arg guest_uid "$1" --arg guest "$2" --arg nonce "$3" --arg binding "$4" \
  --argjson before "$before" --argjson after "$after" --argjson osds "$osds" '
  {schema:"bedrock-fresh-ceph-osd/v1", guest_uid:$guest_uid, guest:$guest,
   nonce:$nonce, binding_sha256:$binding, before:$before, osds:$osds, after:$after}'
