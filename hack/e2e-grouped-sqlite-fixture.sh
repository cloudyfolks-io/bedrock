#!/usr/bin/env bash
set +x
set -euo pipefail
umask 077

[[ $# == 5 && $EUID == 0 && $(uname -sm) == 'Linux x86_64' ]] || exit 2
stage=$1
case "$stage" in enrolled|frozen|copied|restored) ;; *) exit 2 ;; esac
request=$2
proof=$3
assets=$4
observer=$5
here=$(dirname -- "${BASH_SOURCE[0]}")
export KUBECONFIG=/var/lib/k0s/pki/admin.conf

for directory in "$proof" "$assets"; do
  [[ -d $directory && $directory == /* && $(realpath -e -- "$directory") == "$directory" &&
    -O $directory && $(stat -c '%a' -- "$directory") == 700 ]]
done
[[ -f $request && ! -L $request && -O $request && $(stat -c '%a' -- "$request") == 600 ]]
[[ -f $KUBECONFIG && ! -L $KUBECONFIG ]]
jq -e '
  .schema == "bedrock-grouped-sqlite/v1" and .stage == "fresh_install_sqlite" and
  (.nonce | test("^[0-9a-f]{32}$")) and (.binding_sha256 | test("^[0-9a-f]{64}$")) and
  (.guest | test("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")) and
  (.lima_home | type == "string" and startswith("/")) and
  (.guest_uid | test("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$"))
' "$request" >/dev/null
guest=$(jq -er .guest_uid "$request")
[[ $(kubectl --request-timeout=10s get namespace kube-system -o jsonpath='{.metadata.uid}') == "$guest" ]]

hash() {
  local sum
  sum=$(sha256sum -- "$1") || return
  printf '%s\n' "${sum%% *}"
}

bound() {
  [[ -f $1 && ! -L $1 && -O $1 && $(stat -c '%a' -- "$1") == 600 &&
    $(hash "$1") == "$(jq -er "$2" "$request")" ]]
}

if [[ $stage == enrolled ]]; then
  [[ -z $(find "$proof" -mindepth 1 -maxdepth 1 -print -quit) ]]
  jq -e --slurpfile installed "$assets/assets.json" '[.assets] == $installed' "$request" >/dev/null
  (set -o noclobber; E2E_MANAGED_SQLITE_SOURCE=1 bash "$here/e2e-managed-sqlite-source.sh" "$guest" >"$proof/source.json")
  (set -o noclobber
   E2E_GROUPED_SQLITE_NONCE=$(jq -er .nonce "$request") \
     E2E_GROUPED_SQLITE_BINDING=$(jq -er .binding_sha256 "$request") \
     E2E_GROUPED_SQLITE_OBSERVER="$observer" E2E_MANAGED_SQLITE_WORKER=1 \
     E2E_MANAGED_SQLITE_WORKER_PROOF_DIR="$proof/prejoin" \
     bash "$here/e2e-managed-sqlite-worker.sh" "$guest" "$proof/source.json" "$assets" >"$proof/worker.json")
  exit
fi

bound "$proof/source.json" .source_receipt_sha256
bound "$proof/worker.json" .worker_receipt_sha256
E2E_GROUPED_SQLITE_REQUEST=$(jq -ce . "$request")
export E2E_GROUPED_SQLITE_REQUEST
[[ ${BEDROCK_MIGRATE_SHA256:-} =~ ^[0-9a-f]{64}$ && ${BEDROCK_MIGRATE:-} == /* &&
  -f $BEDROCK_MIGRATE && ! -L $BEDROCK_MIGRATE && -x $BEDROCK_MIGRATE &&
  $(hash "$BEDROCK_MIGRATE") == "$BEDROCK_MIGRATE_SHA256" ]]
case "$stage" in
  frozen)
    E2E_MANAGED_SQLITE_RECOVERY=1 bash "$here/e2e-managed-sqlite-recovery.sh" freeze "$guest" \
      "$proof/source.json" "$proof/worker.json" "$proof" >/dev/null
    ;;
  copied)
    bound "$proof/frozen.json" .frozen_receipt_sha256
    copy=$(E2E_MANAGED_SQLITE_COPY=1 bash "$here/e2e-managed-sqlite-copy.sh" "$guest" "$proof/source.json" \
      "$proof" "$(jq -er .frozen_receipt_sha256 "$request")" "$(jq -er .assets.busybox_digest "$request")")
    [[ $copy == "$(hash "$proof/retained-copy.json")" ]]
    ;;
  restored)
    bound "$proof/frozen.json" .frozen_receipt_sha256
    bound "$proof/retained-copy.json" .retained_copy_sha256
    (set -o noclobber; E2E_MANAGED_SQLITE_RECOVERY=1 bash "$here/e2e-managed-sqlite-recovery.sh" restore "$guest" \
      "$proof/source.json" "$proof/worker.json" "$proof" "$(jq -er .retained_copy_sha256 "$request")" >"$proof/restored.json")
    ;;
esac
