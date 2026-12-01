#!/usr/bin/env bash
set -Eeuo pipefail
umask 077

exact_runtime() {
  local phase=$1 role ns deploy container ref index alias listing manifest config pod cluster task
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
        --arg repository "${alias%:*}" --arg index "$index" --arg manifest "$manifest" --arg config "$config" '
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
        | select(.imageID==($repository + "@" + $index) or .imageID==($repository + "@" + $manifest)
                 or .imageID==$config or .imageID==("containerd://" + $config))
        | select(.containerID | test("^containerd://[0-9a-f]{64}$"))
        | {deployment_uid:$d.metadata.uid, pod_uid:$pod.uid, node:$node, image_id:.imageID, container_id:.containerID}]
      | select(length==1) | .[0]')
    task=null
    if [[ $phase == target ]]; then
      task=$(live_task "$pod" "$container" "$config")
    fi
    jq -cn --arg phase "$phase" --arg role "$role" --arg uid "$cluster" --arg ref "$ref" \
      --arg index "$index" --arg manifest "$manifest" --arg config "$config" --argjson pod "$pod" --argjson task "$task" \
      '{phase:$phase,role:$role,cluster_uid:$uid,ref:$ref,index:$index,manifest:$manifest,config:$config,pod:$pod,task:$task}'
  done
}

live_task() {
  local pod=$1 name=$2 config=$3 uid id cri pid
  uid=$(jq -er '.pod_uid | select(length>0)' <<<"$pod") || return
  id=$(jq -er '.container_id | sub("^containerd://"; "")' <<<"$pod") || return
  cri=$(inspect_cri "$id" | jq -ce --arg id "$id" --arg uid "$uid" --arg name "$name" --arg config "$config" '
    .status | select(.id==$id and .state=="CONTAINER_RUNNING" and .metadata.name==$name
      and .labels["io.kubernetes.pod.uid"]==$uid)
    | (if has("imageId") and .imageId!="" then "imageId" else "imageRef" end) as $field
    | select(.[$field]==$config) | {image_config_digest:.[$field],cri_digest_field:$field}') || return
  pid=$(ctr tasks ls | awk -v id="$id" '$1 == id {
    count++; if (NF == 3 && $2 ~ /^[1-9][0-9]*$/ && $3 == "RUNNING") pid=$2
  } END { if (count != 1 || !pid) exit 1; print pid }') || return
  jq -cn --arg id "$id" --argjson cri "$cri" --argjson pid "$pid" \
    '$cri + {container_id:("containerd://"+$id),pid:$pid,state:"RUNNING"}'
}

inspect_cri() {
  local endpoint=unix:///run/k0s/containerd.sock
  timeout --kill-after=5s 30s crictl --runtime-endpoint "$endpoint" --image-endpoint "$endpoint" inspect --output json "$1"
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

fresh_runtime() {
  [[ $# == 3 && $1 == /* && $3 =~ ^[0-9a-f]{64}$ ]]
  local phase=$2 EXACT_FRAME
  case $phase in
    deployed|restored|completed) ;;
    *) return 1 ;;
  esac
  local frame=$1/core-runtime-inputs-$phase.json
  [[ -f $frame && ! -L $frame ]]
  EXACT_WORK=$(mktemp -d)
  trap 'rm -rf -- "$EXACT_WORK"' EXIT
  EXACT_FRAME=$EXACT_WORK/core-runtime-inputs.json
  head -c 4097 -- "$frame" >"$EXACT_FRAME"
  [[ $(wc -c <"$EXACT_FRAME") -le 4096 ]]
  printf '%s  %s\n' "$3" "$EXACT_FRAME" | sha256sum --check --status
  jq -es --arg phase "$phase" '
    def digest: test("^sha256:[0-9a-f]{64}\\z");
    def image($repository):
      keys==["config","digest","manifest","ref"]
      and ([.config,.digest,.manifest] | all(.[]; digest))
      and ((.ref | split("@")) as [$tag,$index]
           | ($tag | startswith($repository + ":")) and $index==.digest and .ref==($tag + "@" + $index));
    length==1 and (.[0] |
      keys==["binding_sha256","guest","lima_home","nonce","phase","schema","stage","target"]
      and .schema=="bedrock-core-release-runtime-inputs/v1"
      and (.nonce | test("^[0-9a-f]{32}\\z"))
      and (.binding_sha256 | test("^[0-9a-f]{64}\\z"))
      and (.guest | test("^br-[0-9a-f]{16}\\z"))
      and .lima_home==("/var/tmp/brup." + .guest[3:])
      and .phase==$phase
      and ((.stage=="fresh_install_sqlite" and (.phase=="deployed" or .phase=="restored"))
           or (.stage=="tenant_workloads" and .phase=="completed"))
      and (.target | keys==["bedrock","fabric"]
           and (.bedrock | image("ghcr.io/cloudyfolks-io/bedrock"))
           and (.fabric | image("ghcr.io/cloudyfolks-io/fabric"))))' "$EXACT_FRAME" >/dev/null

  local -x KUBECONFIG=/var/lib/k0s/pki/admin.conf
  exact_runtime target >"$EXACT_WORK/runtime.jsonl"
  jq -ces --slurpfile input "$EXACT_FRAME" '
    $input[0] as $frame
    | select(map(.role)==["bedrock","fabric"] and ([.[].cluster_uid] | unique | length)==1
      and all(.[]; . as $item | $frame.target[$item.role]=={ref,digest:.index,manifest,config}))
    | map(.phase=$frame.phase) as $observations
    | $frame | del(.target) | .schema="bedrock-core-release-runtime/v1" | .observations=$observations
  ' "$EXACT_WORK/runtime.jsonl"
}

boot_identity() {
  tr -d '\n-' </proc/sys/kernel/random/boot_id
}

monotonic_us() {
  python3 -c 'import time; print(time.monotonic_ns() // 1000)'
}

controller_identity() {
  local boot
  boot=$(boot_identity) || return
  [[ $boot == "$EXACT_BOOT_ID" ]] || return 1
  command systemctl show k0scontroller.service \
    -p ActiveState -p InvocationID -p ActiveEnterTimestamp -p ActiveEnterTimestampMonotonic |
    jq -nRce --arg boot "$boot" '
      [inputs | capture("^(?<key>[^=]+)=(?<value>.*)$")] | from_entries
      | select(.ActiveState=="active" and (.InvocationID | test("^[0-9a-f]{32}$"))
        and (.ActiveEnterTimestamp | length)>0 and (.ActiveEnterTimestampMonotonic | test("^[1-9][0-9]*$")))
      | {boot_id:$boot,invocation_id:.InvocationID,active_at:.ActiveEnterTimestamp,
         active_monotonic_us:(.ActiveEnterTimestampMonotonic | tonumber)}'
}

bash() {
  if [[ ${BASH_SOURCE[1]-} == hack/e2e-upgrade.sh && $# == 2 && $1 == -x && $2 == /*/restore-etcd-snapshot.sh ]]; then
    # The signed harness invokes the restore script only after target verification.
    local upgraded boundary
    upgraded=$(controller_identity) || return
    boundary=$(monotonic_us) || return
    (set -C; jq -ce --argjson boundary "$boundary" '. + {restore_boundary_monotonic_us:$boundary}' \
      <<<"$upgraded" >"$EXACT_WORK/upgraded-controller.json") || return
  fi
  command bash "$@"
}

systemctl() {
  if [[ $# == 5 && $* == 'show k0scontroller -p ActiveEnterTimestamp --value' ]]; then
    # This exact signed harness call samples the restored controller start time.
    local restored
    restored=$(controller_identity) || return
    (set -C; printf '%s\n' "$restored" >"$EXACT_WORK/restore-controller.json") || return
    jq -er '.active_at' <<<"$restored"
  else
    command systemctl "$@"
  fi
}

journal_receipt() {
  local started=$1 finished=$2
  (( started < finished )) || return 1
  journalctl --quiet --no-pager --boot="$EXACT_BOOT_ID" --unit=k0scontroller.service \
    --output=json --all --output-fields=MESSAGE,_SYSTEMD_UNIT,_SYSTEMD_INVOCATION_ID |
    jq -nce --arg boot "$EXACT_BOOT_ID" --argjson start "$started" --argjson end "$finished" \
      --slurpfile source "$EXACT_WORK/source-controller.json" --slurpfile upgraded "$EXACT_WORK/upgraded-controller.json" \
      --slurpfile restored "$EXACT_WORK/restore-controller.json" '
    $source[0] as $a | $upgraded[0] as $b | $restored[0] as $c
    | select(all($a,$b,$c; .boot_id==$boot) and ([$a,$b,$c] | map(.invocation_id) | unique | length)==3
      and $a.active_monotonic_us>=$start and $a.active_monotonic_us<$b.active_monotonic_us
      and $b.active_monotonic_us<=$b.restore_boundary_monotonic_us
      and $b.restore_boundary_monotonic_us<$c.active_monotonic_us and $c.active_monotonic_us<=$end)
    | reduce inputs as $entry ({source_entries:0,upgraded_entries:0,restore_entries:0,entries:0};
      ($entry.__MONOTONIC_TIMESTAMP | tonumber) as $time
      | if $entry._BOOT_ID!=$boot then
        error("invalid k0s journal entry")
      elif $time<$start or $time>$end then .
      elif ($entry.MESSAGE|type)!="string" then error("invalid k0s journal message")
      elif ($entry.MESSAGE | test("^-- No entries --$|ImagePullBackOff|ErrImagePull|failed to pull (and unpack )?image"; "i"))
        then error("k0s journal contains an image pull failure or no-entry marker")
      else
        .entries += 1
        | if ($entry._SYSTEMD_UNIT=="k0scontroller.service" and ($entry.MESSAGE | test("\\S"))) then
            if ($entry._SYSTEMD_INVOCATION_ID==$a.invocation_id and $time>=$a.active_monotonic_us
                and $time<$b.active_monotonic_us)
                then .source_entries += 1
              elif ($entry._SYSTEMD_INVOCATION_ID==$b.invocation_id and $time>=$b.active_monotonic_us
                and $time<=$b.restore_boundary_monotonic_us)
                then .upgraded_entries += 1
              elif ($entry._SYSTEMD_INVOCATION_ID==$c.invocation_id and $time>=$c.active_monotonic_us)
                then .restore_entries += 1
              else . end
          else . end
      end)
    | select(.source_entries>0 and .upgraded_entries>0 and .restore_entries>0)
    | . + {boot_id:$boot,replay_started_monotonic_us:$start,observed_until_monotonic_us:$end,
           source_controller:$a,upgraded_controller:$b,restored_controller:$c}'
}

if [[ ${BASH_SOURCE[0]} != "$0" ]]; then
  return
fi
if [[ ${1-} == --fresh-runtime ]]; then
  trap 'printf "fresh runtime guest failed at line %s\n" "$LINENO" >&2' ERR
  fresh_runtime "${@:2}"
  exit
fi
trap 'printf "forward guest failed at line %s\n" "$LINENO" >&2' ERR

if [[ $# == 1 && $1 == --source-init ]]; then
  export BUNDLE="$PWD/$BUNDLE" BIN="$PWD/$BIN" RELEASE_DIR="$PWD/$RELEASE_DIR"
  (cd "$EXACT_INPUT/source-harness" && /bin/bash hack/e2e-init.sh)
  exact_runtime source >"$EXACT_WORK/source-runtime.jsonl"
  controller_identity >"$EXACT_WORK/source-controller.json"
  exit
fi

[[ $# == 2 && $2 =~ ^[1-9][0-9]{9}$ && $(uname -sm) == 'Linux x86_64' && $EUID == 0 && -c /dev/kvm && -w /dev/kvm ]]
for path in /var/lib/{k0s,bedrock} /usr/local/bin/{k0s,bedrock,kubectl} /etc/systemd/system/k0scontroller.service; do
  [[ ! -e $path && ! -L $path ]]
done
EXACT_INPUT=$1
EXACT_FRAME=$EXACT_INPUT/forward-inputs.json
EXACT_WORK=$(mktemp -d)
EXACT_BOOT_ID=$(boot_identity)
[[ $EXACT_BOOT_ID =~ ^[0-9a-f]{32}$ ]]
export EXACT_INPUT EXACT_FRAME EXACT_WORK EXACT_BOOT_ID
export -f bash boot_identity controller_identity monotonic_us systemctl
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
trap 'rm -rf -- "$EXACT_WORK"' EXIT

for tool in jq python3 curl envsubst ip modinfo modprobe sysctl sha256sum zstd timeout journalctl findmnt crictl; do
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

replay_started=$(monotonic_us)
/bin/bash hack/e2e-upgrade.sh
[[ $(controller_identity) == "$(<"$EXACT_WORK/restore-controller.json")" ]]
exact_runtime target >"$EXACT_WORK/target-runtime.jsonl"
runtime=("$EXACT_WORK/source-runtime.jsonl" "$EXACT_WORK/target-runtime.jsonl")
jq -es 'length==4 and ([.[].cluster_uid] | unique | length)==1' "${runtime[@]}" >/dev/null
kubectl --request-timeout=15s get events -A -o json >"$EXACT_WORK/events.json"
jq -e 'all(.items[]; ((.reason + " " + .message) | test("ImagePullBackOff|ErrImagePull|failed to pull image"; "i") | not))' \
  "$EXACT_WORK/events.json" >/dev/null
journal=$(journal_receipt "$replay_started" "$(monotonic_us)")
[[ $(controller_identity) == "$(<"$EXACT_WORK/restore-controller.json")" ]]
jq -cs --argjson journal "$journal" '{schema:"bedrock-forward-runtime/v1", observations:., journal:$journal}' "${runtime[@]}"
