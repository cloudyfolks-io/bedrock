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

if [[ ${BASH_SOURCE[0]} != "$0" ]]; then
  return
fi
[[ ${1-} == --fresh-runtime ]]
trap 'printf "fresh runtime guest failed at line %s\n" "$LINENO" >&2' ERR
fresh_runtime "${@:2}"
