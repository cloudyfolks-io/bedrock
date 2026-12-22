#!/usr/bin/env bash

panel_fixture_acls() {
  python3 - "$@" <<'PY'
import os
import sys

operation, *paths = sys.argv[1:]
acl_names = {"system.posix_acl_access", "system.posix_acl_default"}
for path in paths:
    if operation == "strip":
        for name in acl_names.intersection(os.listxattr(path, follow_symlinks=False)):
            os.removexattr(path, name, follow_symlinks=False)
    if acl_names.intersection(os.listxattr(path, follow_symlinks=False)):
        raise SystemExit(1)
PY
}

panel_fixture_private() {
  local dir=$1 file
  shift
  [[ -d $dir && ! -L $dir && $(stat -c '%u:%a' -- "$dir") == 0:700 ]] || return 1
  for file; do
    [[ -f $file && ! -L $file && $(stat -c '%u:%a:%h' -- "$file") == 0:600:1 ]] || return 1
  done
  panel_fixture_acls check "$dir" "$@"
}

panel_fresh_fixture() (
  set +x
  set -euo pipefail
  umask 077
  # Helpers can print raw API diagnostics. Only the identity record goes to the runner.
  exec 3>&1 >/dev/null 2>&1
  [[ $# == 5 ]]
  local state=$1 guest_uid=$2 guest=$3 nonce=$4 binding=$5
  local uid_pattern='^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'
  [[ $guest_uid =~ $uid_pattern && $guest =~ ^br-[0-9a-f]{16}$ ]]
  [[ $nonce =~ ^[0-9a-f]{32}$ && $binding =~ ^[0-9a-f]{64}$ ]]
  local -x KUBECONFIG=/var/lib/k0s/pki/admin.conf
  local -a api=(kubectl --request-timeout=15s)
  [[ $("${api[@]}" get namespace kube-system -o jsonpath='{.metadata.uid}') == "$guest_uid" ]]

  local steps input manifest reference tag digest
  steps=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
  input=$(cd -- "$steps/../../.." && pwd -P)
  manifest=$input/release/images.txt
  source "$steps/../lib.sh" 3>&-
  source "$steps/tenancy.sh" 3>&-
  source "$steps/images.sh" 3>&-
  source "$steps/compute.sh" 3>&-

  reference=$(cirros_reference "$manifest")
  [[ -n $reference && $reference != *$'\n'* ]]
  tag=${reference%@*}
  digest=${reference##*@}
  # Bundle import registers both names, and CDI uses the node pull path.
  k0s ctr --namespace k8s.io images ls | awk \
    -v tag="$tag" -v pinned="${tag%:*}@$digest" -v digest="$digest" '
      $1 == tag && $3 == digest { tagged++ }
      $1 == pinned && $3 == digest { pinned_image++ }
      END { exit !(tagged == 1 && pinned_image == 1) }'

  local password=$state/e2e-admin-password tokens=$state/e2e-panel-tokens
  [[ -d $state && $(realpath -e -- "$state") == "$state" && $state != "$input/"* && $state != "$input" ]]
  [[ $(stat -c '%u:%a' -- "$state") =~ ^0:[0-7][0145][0145]$ ]]
  [[ -s $password && -f $password && $(realpath -e -- "$password") == "$password" ]]
  [[ $(stat -c '%u:%a:%h' -- "$password") == 0:600:1 && ! -e $tokens && ! -L $tokens ]]

  local -x TENANT=acme PROJECT=web NS=acme-web VIP HOST TOKEN_DIR
  VIP=$("${api[@]}" get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.spec.api.vip}')
  HOST=$("${api[@]}" get setting platform.host -o jsonpath='{.spec.value}')
  [[ $VIP =~ ^[0-9]+(\.[0-9]+){3}$ && $HOST =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]
  ip -j -4 address show | jq -e --arg vip "$VIP" 'any(.[].addr_info[]; .local == $vip)' >/dev/null
  local existing
  existing=$("${api[@]}" get --ignore-not-found -o name tenant/acme project/web project/data \
    namespace/acme-web namespace/acme-data clusterimage/cirros)
  [[ -z $existing ]]
  existing=$("${api[@]}" -n bedrock-system get --ignore-not-found -o name user/alice user/bob \
    user/carol user/dana user/erin group/ops)
  [[ -z $existing ]]

  local workdir vm_uid
  workdir=$(mktemp -d -- "$state/.e2e-panel.XXXXXXXX")
  trap 'rm -rf -- "$workdir"' EXIT
  # A default ACL survives mkdir mode 0700 and overrides umask for new children.
  panel_fixture_acls strip "$workdir" 3>&-
  chmod 0700 -- "$workdir"
  panel_fixture_private "$workdir" 3>&-
  TOKEN_DIR=$workdir/tokens
  mkdir -m 0700 -- "$TOKEN_DIR"
  install -m 0600 -- /dev/null "$TOKEN_DIR/admin"
  install -m 0600 -- /dev/null "$TOKEN_DIR/carol"
  panel_fixture_private "$TOKEN_DIR" "$TOKEN_DIR/admin" "$TOKEN_DIR/carol" 3>&-
  tenancy_users admin carol 3>&-
  tenancy_tenant 3>&-
  tenancy_projects 3>&-
  images_cluster_image "$manifest" 3>&-
  compute_prepare 3>&-
  compute_vm 3>&-
  vm_uid=$("${api[@]}" -n "$NS" get virtualmachine.compute.cloudyfolks.io vm1 -o jsonpath='{.metadata.uid}')
  [[ $vm_uid =~ $uid_pattern ]]
  [[ $("${api[@]}" get namespace kube-system -o jsonpath='{.metadata.uid}') == "$guest_uid" ]]
  [[ -s $TOKEN_DIR/admin && -s $TOKEN_DIR/carol ]]
  panel_fixture_private "$TOKEN_DIR" "$TOKEN_DIR/admin" "$TOKEN_DIR/carol" 3>&-
  mv -T --no-clobber --no-copy -- "$TOKEN_DIR" "$tokens"
  [[ ! -e $TOKEN_DIR && ! -L $TOKEN_DIR ]]
  panel_fixture_private "$tokens" "$tokens/admin" "$tokens/carol" 3>&-
  printf '{"schema":"bedrock-fresh-panel-fixture/v1","guest_uid":"%s","guest":"%s","nonce":"%s","binding_sha256":"%s","vm_uid":"%s"}\n' \
    "$guest_uid" "$guest" "$nonce" "$binding" "$vm_uid" >&3
)

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  [[ $EUID == 0 ]] || exit 1
  panel_fresh_fixture /var/lib/bedrock "$@"
fi
