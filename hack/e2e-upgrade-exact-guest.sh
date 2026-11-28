#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

exact_runtime() {
  local phase=$1 role ns deploy container ref index alias listing manifest config pod cluster
  cluster=$(kubectl --request-timeout=15s get namespace kube-system -o jsonpath='{.metadata.uid}')
  test -n "$cluster"
  for role in bedrock fabric; do
    ns=bedrock-system deploy=bedrock-operator container=operator
    if [[ $role == fabric ]]; then
      ns=kube-system deploy=fabric-controller container=fabric-controller
    fi
    ref=$(jq -er --arg p "$phase" --arg r "$role" '.[$p][$r].ref' "$EXACT_FRAME")
    index=$(jq -er --arg p "$phase" --arg r "$role" '.[$p][$r].digest' "$EXACT_FRAME")
    alias=${ref%@*}
    listing=$(ctr images ls)
    grep_target() {
      awk -v ref="$1" -v digest="$index" '$1 == ref { count++; if ($3 != digest) bad = 1 }
        END { exit !(count == 1 && !bad) }' <<<"$listing"
    }
    grep_target "$alias"
    if [[ $ref == *@* ]]; then
      grep_target "${alias%:*}@$index"
    fi
    read_content "$index" "$EXACT_WORK/index.json"
    manifest=$(jq -er --arg index "$index" '
      if has("manifests") then
        [.manifests[] | select(.platform.os=="linux" and .platform.architecture=="amd64"
          and (.platform.variant // "")=="") | .digest] | select(length==1) | .[0]
      else $index end' "$EXACT_WORK/index.json")
    read_content "$manifest" "$EXACT_WORK/manifest.json"
    config=$(jq -er '.config.digest' "$EXACT_WORK/manifest.json")
    read_content "$config" "$EXACT_WORK/config.json"
    jq -e '.os=="linux" and .architecture=="amd64" and (.variant // "")==""' "$EXACT_WORK/config.json" >/dev/null
    kubectl --request-timeout=15s -n "$ns" rollout status "deployment/$deploy" --timeout=180s >&2
    pod=$(kubectl --request-timeout=15s -n "$ns" get deployments,replicasets,pods -o json |
      jq -ce --arg deploy "$deploy" --arg name "$container" --arg ref "$ref" \
        --arg index "$index" --arg manifest "$manifest" --arg config "$config" '
      (.items | map(select(.kind=="Deployment" and .metadata.name==$deploy))) as $deployments
      | select(($deployments|length)==1)
      | $deployments[0] as $d
      | select(any($d.spec.template.spec.containers[]; .name==$name and .image==$ref))
      | [.items[] | select(.kind=="ReplicaSet" and any(.metadata.ownerReferences[]?;
          .controller==true and .kind=="Deployment" and .uid==$d.metadata.uid)) | .metadata.uid] as $sets
      | [.items[] | select(.kind=="Pod" and .metadata.deletionTimestamp==null and .status.phase=="Running"
          and any(.metadata.ownerReferences[]?; .controller==true and .kind=="ReplicaSet"
            and (.uid as $uid | $sets | index($uid)))
          and any(.spec.containers[]; .name==$name and .image==$ref))
        | .metadata as $pod | .spec.nodeName as $node
        | .status.containerStatuses[] | select(.name==$name and .ready==true and .state.running!=null)
        | (.imageID | split("@") | last | sub("^containerd://"; "")) as $id
        | select($id==$index or $id==$manifest or $id==$config)
        | select(.containerID | test("^containerd://[0-9a-f]{64}$"))
        | {deployment_uid:$d.metadata.uid, pod_uid:$pod.uid, node:$node, image_id:.imageID, container_id:.containerID}]
      | select(length==1) | .[0]')
    jq -cn --arg phase "$phase" --arg role "$role" --arg uid "$cluster" --arg ref "$ref" \
      --arg index "$index" --arg manifest "$manifest" --arg config "$config" --argjson pod "$pod" \
      '{phase:$phase,role:$role,cluster_uid:$uid,ref:$ref,index:$index,manifest:$manifest,config:$config,pod:$pod}'
  done
}

ctr() {
  timeout --kill-after=5s 30s /usr/local/bin/k0s ctr --namespace k8s.io "$@"
}

read_content() {
  local digest=$1 path=$2 actual
  [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]]
  ctr content get "$digest" >"$path"
  actual=$(sha256sum -- "$path")
  test "sha256:${actual%% *}" = "$digest"
}

if [[ ${BASH_SOURCE[0]} != "$0" ]]; then
  return
fi
trap 'printf "forward guest failed at line %s\n" "$LINENO" >&2' ERR

if [[ $# == 1 && $1 == --source-init ]]; then
  export BUNDLE="$PWD/$BUNDLE" BIN="$PWD/$BIN" RELEASE_DIR="$PWD/$RELEASE_DIR"
  (cd "$EXACT_INPUT/source-harness" && /bin/bash hack/e2e-init.sh)
  exact_runtime source >"$EXACT_WORK/source-runtime.jsonl"
  exit
fi

[[ $# == 2 && $2 =~ ^[1-9][0-9]{9}$ && $(uname -sm) == 'Linux x86_64' && $EUID == 0 && -c /dev/kvm && -w /dev/kvm ]]
for path in /var/lib/{k0s,bedrock} /usr/local/bin/{k0s,bedrock,kubectl} /etc/systemd/system/k0scontroller.service; do
  [[ ! -e $path && ! -L $path ]]
done
EXACT_INPUT=$1
EXACT_FRAME=$EXACT_INPUT/forward-inputs.json
EXACT_WORK=$(mktemp -d)
export EXACT_INPUT EXACT_FRAME EXACT_WORK
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
trap 'rm -rf -- "$EXACT_WORK"' EXIT

for tool in jq python3 curl envsubst ip modinfo modprobe sysctl sha256sum zstd timeout journalctl findmnt; do
  command -v "$tool" >/dev/null
done
[[ ,$(findmnt -n -o OPTIONS --mountpoint "$EXACT_INPUT"), == *,ro,* ]]
clock_delta=$(($(date -u +%s) - $2))
(( clock_delta >= -60 && clock_delta <= 60 ))
modinfo openvswitch >/dev/null
modinfo geneve >/dev/null
sysctl -w fs.inotify.max_user_instances=8192 fs.inotify.max_user_watches=1048576
printf '#!/bin/sh\nexec /usr/local/bin/k0s kubectl "$@"\n' >/usr/local/bin/kubectl
chmod 0755 /usr/local/bin/kubectl

export VERSION_A VERSION_B K0S_A K0S_B IMAGE_A IMAGE_B
VERSION_A=$(jq -er '.source.version' "$EXACT_FRAME")
VERSION_B=$(jq -er '.target.version' "$EXACT_FRAME")
K0S_A=$(jq -er '.source.k0s' "$EXACT_FRAME")
K0S_B=$(jq -er '.target.k0s' "$EXACT_FRAME")
IMAGE_A=$(jq -er '.source.bedrock.ref' "$EXACT_FRAME")
IMAGE_B=$(jq -er '.target.bedrock.ref' "$EXACT_FRAME")
export ARCH=amd64 VERSION_A_ARCHIVES=0 ASSERT_AUTHN=1 EMULATION=false ABORT_IN=
export INIT_A="$EXACT_WORK/source-init"
printf '#!/bin/bash\nexec /bin/bash "$EXACT_INPUT/e2e-upgrade-exact-guest.sh" --source-init\n' >"$INIT_A"

cd "$EXACT_WORK"
ln -s -- "$EXACT_INPUT/target-harness/hack" hack
ln -s -- "$EXACT_INPUT/target-harness/docs" docs
mkdir dist
for phase in source target; do
  version=$(jq -er --arg phase "$phase" '.[$phase].version' "$EXACT_FRAME")
  archive=bedrock-$version-bundle-amd64.tar.zst
  binary=bedrock-$version-linux-amd64
  archive_sha=$(jq -er --arg phase "$phase" '.[$phase].archive_sha256' "$EXACT_FRAME")
  binary_sha=$(jq -er --arg phase "$phase" '.[$phase].binary_sha256' "$EXACT_FRAME")
  printf '%s  %s\n' "$archive_sha" "$EXACT_INPUT/$archive" "$binary_sha" "$EXACT_INPUT/$binary" |
    sha256sum --check --status
  [[ -x "$EXACT_INPUT/$binary" ]]
  ln -s -- "$EXACT_INPUT/$archive" "dist/$archive"
  ln -s -- "$EXACT_INPUT/$binary" "dist/$binary"
done
mkdir "dist/release-$VERSION_A"
tar --zstd -xOf "dist/bedrock-$VERSION_A-bundle-amd64.tar.zst" release/release.yaml >"dist/release-$VERSION_A/release.yaml"

/bin/bash hack/e2e-upgrade.sh
exact_runtime target >"$EXACT_WORK/target-runtime.jsonl"
runtime=("$EXACT_WORK/source-runtime.jsonl" "$EXACT_WORK/target-runtime.jsonl")
jq -es 'length==4 and ([.[].cluster_uid] | unique | length)==1' "${runtime[@]}" >/dev/null
kubectl --request-timeout=15s get events -A -o json >"$EXACT_WORK/events.json"
jq -e 'all(.items[]; ((.reason + " " + .message) | test("ImagePullBackOff|ErrImagePull|failed to pull image"; "i") | not))' \
  "$EXACT_WORK/events.json" >/dev/null
journalctl --boot --unit k0scontroller --output=cat --no-pager >"$EXACT_WORK/k0s.log"
test -s "$EXACT_WORK/k0s.log"
if grep -qiE 'ImagePullBackOff|ErrImagePull|failed to pull (and unpack )?image' "$EXACT_WORK/k0s.log"; then
  exit 1
fi
jq -cs '{schema:"bedrock-forward-runtime/v1", observations:.}' "${runtime[@]}"
