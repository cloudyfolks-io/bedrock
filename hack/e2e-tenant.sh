#!/usr/bin/env bash
set -euo pipefail

source "$(dirname "${BASH_SOURCE[0]}")/e2e/lib.sh"
source "$(dirname "${BASH_SOURCE[0]}")/e2e/fixtures.sh"

admin_password_file=${ADMIN_PASSWORD_FILE:-/var/lib/bedrock/e2e-admin-password}
bin=${BEDROCK_BIN:-bin/bedrock}
test_bin=${E2E_TEST:-dist/e2e-tenant.test}
cache=${E2E_TENANT_CACHE:-dist/cache/e2e-tenant}
result_dir=${E2E_RESULT_DIR:-dist/e2e-result}
steps_dir=$(dirname "${BASH_SOURCE[0]}")/e2e/tenant
flaky_file=$(dirname "${BASH_SOURCE[0]}")/e2e/flaky.txt
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
export E2E_DATA_DIR=${E2E_DATA_DIR:-/var/lib/bedrock/e2e}

# Without E2E_SHARD all shards run on one machine. The steps that delete the
# fixture run after all the others.
shards=("${e2e_shards[@]}")
if [ -n "${E2E_SHARD:-}" ]; then
  if [[ " ${e2e_shards[*]} " != *" $E2E_SHARD "* ]]; then
    echo "unknown shard: $E2E_SHARD" >&2
    exit 1
  fi
  shards=("$E2E_SHARD")
fi
# A run that fails must not leave the result of an earlier run.
for shard in "${shards[@]}"; do
  rm -f "$result_dir/$shard.json"
done

select_steps() {
  local from=${E2E_FROM:-} only=${E2E_ONLY:-} step reached=0
  # A fixture step is in no shard list. Its level has no marker after a failure,
  # so the whole shard builds it again.
  if [[ $fixtures == *" $from "* ]]; then
    from=
  fi
  for step in "$@"; do
    if [ -n "$only" ]; then
      [ "$step" = "$only" ] && echo "$step"
      continue
    fi
    if [ -z "$from" ] || [ "$step" = "$from" ]; then
      reached=1
    fi
    if [ "$reached" -eq 1 ]; then
      echo "$step"
    fi
  done
}

test -f "$admin_password_file"
test -x "$test_bin"
command -v jq >/dev/null
command -v "${CRANE:-crane}" >/dev/null || {
  echo "crane is required: set CRANE" >&2
  exit 1
}

declare -A step_shard=() shard_total=() shard_left=() shard_whole=() shard_records=()
fixtures=" "
steps=()
deferred=()
for shard in "${shards[@]}"; do
  load_shard "$shard"
  shard_total[$shard]=${#shard_steps[@]}
  for level in $(fixture_levels "$shard_fixture"); do
    fixtures+="$(fixture_steps "$level") "
  done
  for step in "${shard_steps[@]}"; do
    step_shard[$step]=$shard
    if [ -z "${E2E_SHARD:-}" ] && [[ $step == cascade_* ]]; then
      deferred+=("$step")
    else
      steps+=("$step")
    fi
  done
done
steps+=("${deferred[@]}")

if [ "${#steps[@]}" -eq 0 ] && [ -z "${E2E_FROM:-}${E2E_ONLY:-}" ]; then
  echo "shard ${E2E_SHARD:-} has no steps: not run"
  exit 0
fi
selected=$(select_steps "${steps[@]}")
if [ -z "$selected" ]; then
  echo "no step is selected: E2E_FROM=${E2E_FROM:-} E2E_ONLY=${E2E_ONLY:-}" >&2
  echo "a fixture step is built by its shard: run it again without E2E_FROM and E2E_ONLY" >&2
  exit 1
fi

sources=()
extra_images=()
entered=()
declare -A sourced=() listed=()
for step in $selected; do
  shard=${step_shard[$step]}
  [ -z "${shard_left[$shard]:-}" ] && entered+=("$shard")
  shard_left[$shard]=$((${shard_left[$shard]:-0} + 1))
done
for shard in "${entered[@]}"; do
  if [ "${shard_left[$shard]}" -eq "${shard_total[$shard]}" ]; then
    shard_whole[$shard]=1
  fi
  load_shard "$shard"
  for source in $(fixture_sources "$shard_fixture") "${shard_sources[@]}"; do
    [ -n "${sourced[$source]:-}" ] || sources+=("$source")
    sourced[$source]=1
  done
  for image in "${shard_images[@]}"; do
    [ -n "${listed[$image]:-}" ] || extra_images+=("$image")
    listed[$image]=1
  done
done

workdir=$(mktemp -d)
export BEDROCK_CA=$workdir/platform-ca.crt
export TOKEN_DIR=$workdir/tokens
export TENANT=acme
export PROJECT=web
export NS=acme-web
export S3_NS=backup-e2e

current_shard=
current_step=
current_started=0
current_retried=false

# result_write SHARD OK FAILED_STEP: a run that is killed leaves ok false and
# the step that it was in.
result_write() {
  mkdir -p "$result_dir"
  jq -cn --arg shard "$1" --argjson ok "$2" --arg failed "$3" --arg steps "${shard_records[$1]:-}" \
    '{shard: $shard, ok: $ok, failedStep: $failed, steps: [$steps | split("\n")[] | select(. != "") | fromjson]}' \
    >"$result_dir/$1.json"
}

record_step() {
  shard_records[$current_shard]+="{\"name\":\"$current_step\",\"seconds\":$((SECONDS - current_started)),\"retried\":$current_retried}"$'\n'
}

dump_cluster() {
  echo "--- bedrock kinds"
  local group
  for group in platform iam compute network storage database registry; do
    dump_api_group "$group.cloudyfolks.io"
  done
  echo "--- fabric kinds"
  dump_api_group fabric.cloudyfolks.io
  echo "--- kubevirt kinds"
  dump_api_group kubevirt.io
  dump_api_group snapshot.kubevirt.io
  dump_api_group instancetype.kubevirt.io
  echo "--- cdi kinds"
  dump_api_group cdi.kubevirt.io
  echo "--- snapshot kinds"
  dump_api_group snapshot.storage.k8s.io
  echo "--- velero kinds"
  dump_api_group velero.io
  echo "--- rook kinds"
  dump_api_group ceph.rook.io
  dump_api_group objectbucket.io
  echo "--- aaq kinds"
  dump_api_group aaq.kubevirt.io
  echo "--- storage"
  kubectl get storageclass,volumesnapshotclass,pv -o wide || true
  kubectl get pvc -A -o wide || true
}

dump_workloads() {
  local workload
  echo "--- pods"
  kubectl get pods -A -o wide || true
  echo "--- project pods"
  kubectl -n "$NS" get pods,vmi,dv,pvc -o wide || true
  kubectl -n "$NS" describe pods || true
  echo "--- operator log"
  kubectl -n bedrock-system logs deploy/bedrock-operator --tail=500 || true
  echo "--- proxy log"
  kubectl -n bedrock-system logs deploy/bedrock-proxy --tail=300 --all-containers || true
  echo "--- authn log"
  kubectl -n bedrock-system logs deploy/bedrock-authn --tail=100 --all-containers || true
  echo "--- kubevirt logs"
  dump_logs kubevirt kubevirt.io=virt-controller
  dump_logs kubevirt kubevirt.io=virt-handler
  dump_logs kubevirt kubevirt.io=virt-api
  echo "--- launcher logs"
  kubectl -n "$NS" logs -l kubevirt.io=virt-launcher --tail=200 --all-containers || true
  echo "--- cdi logs"
  dump_logs cdi app=containerized-data-importer
  echo "--- aaq logs"
  kubectl -n aaq get pods -o wide || true
  for workload in aaq-controller aaq-server aaq-operator; do
    kubectl -n aaq logs "deploy/$workload" --tail=100 --all-containers --prefix || true
  done
  echo "--- fabric logs"
  kubectl -n kube-system logs deployment/fabric-controller --tail=300 --all-containers || true
  kubectl -n kube-system logs daemonset/fabric-cni --tail=100 --all-containers || true
  echo "--- underlay"
  ip -br addr show bdrpub0 2>&1 || true
  ip -n bdrext -br addr show 2>&1 || true
  ip -n bdrext neigh show 2>&1 || true
  echo "--- rook"
  kubectl -n rook-ceph get pods,cephobjectstore,cephobjectstoreaccount,cephobjectstoreuser -o wide || true
  kubectl -n rook-ceph logs deploy/rook-ceph-operator --tail=150 || true
  echo "--- osds"
  dump_logs rook-ceph app=rook-ceph-osd-prepare
  dump_logs rook-ceph app=rook-ceph-osd
  echo "--- processes that wait for a device"
  ps -eo pid,etimes,stat,wchan:24,args | awk 'NR == 1 || $3 ~ /^D/' || true
  kubectl get addons -o yaml || true
  dump_scheduling_failure || true
  echo "--- events"
  kubectl get events -A --sort-by=.lastTimestamp | tail -150 || true
  kubectl -n default get events --field-selector involvedObject.kind=Setting || true
}

dump() {
  local status=$? shard
  trap - EXIT
  if [ "$status" -ne 0 ]; then
    if [ -n "$current_step" ]; then
      record_step
      result_write "$current_shard" false "$current_step" || true
    fi
    (dump_cluster) || true
    (dump_workloads) || true
    for shard in "${entered[@]}"; do
      [ -n "${shard_records[$shard]:-}" ] || continue
      echo "--- shard $shard"
      (load_shard "$shard" && shard_dump) || true
    done
    (if declare -F backup_target_restore >/dev/null; then backup_target_restore; fi) || printf '%s\n' 'Could not restore backup.target; check the Settings backup.target and backup.credentials-secret' >&2
    (restore_run) || printf '%s\n' 'Could not restore all that the suite changed; the records that failed are above' >&2
    if [ -z "${E2E_SHARD:-}${E2E_FROM:-}${E2E_ONLY:-}" ]; then
      (e2e_cleanup) || true
    fi
    rm -rf "$workdir" || true
    exit "$status"
  fi
  if declare -F backup_target_restore >/dev/null; then
    backup_target_restore
  fi
  if declare -F restore_run >/dev/null; then
    restore_run
  fi
  # One shard leaves the underlay and the disk, for a run of another step.
  if [ -z "${E2E_SHARD:-}${E2E_FROM:-}${E2E_ONLY:-}" ]; then
    e2e_cleanup
  fi
  rm -rf "$workdir"
}
trap dump EXIT
for shard in "${entered[@]}"; do
  result_write "$shard" false ""
done

mkdir -p "$TOKEN_DIR"

vip=$(kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.api.vip}')
host=$(kubectl get setting platform.host -o jsonpath='{.spec.value}')
test -n "$host"
export VIP=$vip HOST=$host
pin_hosts "$vip" "$host"
kubectl -n cert-manager get secret bedrock-ca -o jsonpath='{.data.ca\.crt}' | base64 -d >"$BEDROCK_CA"
test -s "$BEDROCK_CA"
# init does not wait for monitoring, and the steps read Prometheus and Grafana.
kubectl wait --for=jsonpath='{.status.version}' addon.platform.cloudyfolks.io/monitoring --timeout=900s
install -m 0755 "$bin" /usr/local/bin/bedrock

k0s ctr --namespace k8s.io images import "$cache/seaweedfs.tar"
k0s ctr --namespace k8s.io images import "$cache/aws-cli.tar"
k0s ctr --namespace k8s.io images import "$cache/busybox.tar"
k0s ctr --namespace k8s.io images import "$cache/registry.tar"
extra_archives=()
for image in "${extra_images[@]}"; do
  extra_archives+=("$cache/$(image_file "$image")")
  k0s ctr --namespace k8s.io images import "${extra_archives[-1]}"
done

for step_file in restore node-images "${sources[@]}"; do
  source "$steps_dir/$step_file.sh"
done

# The pods of the steps start on every host, not only on this one.
if declare -F node_images_import >/dev/null; then
  node_images_import "$cache/seaweedfs.tar" "$cache/aws-cli.tar" "$cache/busybox.tar" "$cache/registry.tar" "${extra_archives[@]}"
  node_images_serve docker.io/library/busybox:1.37.0 "${extra_images[@]}"
fi

# e2e/tenant/clusters.sh is pinned by the release smoke harness, which sources
# it without restore.sh, so the suite records the clusters addon here, before
# clusters_proof turns it on.
if declare -F clusters_proof_enable_addon >/dev/null; then
  eval "unrecorded_$(declare -f clusters_proof_enable_addon)"
  clusters_proof_enable_addon() {
    record_addon clusters
    unrecorded_clusters_proof_enable_addon
  }
fi

step_is_flaky() {
  awk -v step="$1" '$1 == step && NF == 3 { found = 1 } END { exit !found }' "$flaky_file"
}

# run_step STEP: only a step of flaky.txt runs a second time. A step must not
# run in an if or || list, which turns errexit off inside it.
run_step() {
  local status
  current_step=$1 current_started=$SECONDS current_retried=false
  if [[ $1 == cascade_* ]]; then
    fixture_forget
  fi
  result_write "$current_shard" false "$1"
  echo "=== $1"
  if step_is_flaky "$1"; then
    set +e
    (
      set -e
      "$1"
    )
    status=$?
    set -e
    if [ "$status" -ne 0 ]; then
      echo "FLAKY-RETRY $1"
      current_retried=true
      "$1"
    fi
  else
    "$1"
  fi
  record_step
  current_step=
  # A later failure, of another step or between two steps, is not of this one.
  result_write "$current_shard" false ""
  echo "=== $1 passed in $((SECONDS - current_started))s"
}

tokens_issued=
ensure_fixture() {
  local level step
  for level in $(fixture_levels "$1"); do
    fixture_present "$level" && continue
    for step in $(fixture_steps "$level"); do
      run_step "$step"
      if [ "$step" = tenancy_users ]; then
        tokens_issued=1
      fi
    done
    fixture_mark "$level"
  done
  if [ "$1" != none ] && [ -z "$tokens_issued" ]; then
    issue_tokens
    tokens_issued=1
  fi
  if [ "$1" = vm ]; then
    fixture_wait_kata
  fi
}

cluster_uid=$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')
test -n "$cluster_uid"
declare -A ensured=()
for step in $selected; do
  current_shard=${step_shard[$step]}
  if [ -z "${ensured[$current_shard]:-}" ]; then
    ensured[$current_shard]=1
    load_shard "$current_shard"
    ensure_fixture "$shard_fixture"
  fi
  run_step "$step"
  shard_left[$current_shard]=$((shard_left[$current_shard] - 1))
  if [ "${shard_left[$current_shard]}" -eq 0 ] && [ -n "${shard_whole[$current_shard]:-}" ]; then
    result_write "$current_shard" true ""
  fi
done
echo "e2e-tenant passed"
