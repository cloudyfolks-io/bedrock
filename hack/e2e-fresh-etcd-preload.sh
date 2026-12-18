#!/bin/bash
set -euo pipefail

fail() {
  printf 'fresh etcd preload: %s\n' "$1" >&2
  exit 1
}

guest_runtime() {
  [[ $EUID == 0 && $(uname -sm) == 'Linux x86_64' &&
     -f /var/lib/k0s/pki/admin.conf && ! -L /var/lib/k0s/pki/admin.conf &&
     -S /run/k0s/containerd.sock && ! -L /run/k0s/containerd.sock ]]
}

cluster_uid() {
  /usr/local/bin/k0s kubectl --kubeconfig=/var/lib/k0s/pki/admin.conf --request-timeout=15s \
    get namespace kube-system -o 'jsonpath={.metadata.uid}'
}

load_image() {
  local binary=$1
  shift
  timeout --kill-after=5s 250s "$binary" "$@"
}

preload() {
  [[ $# == 8 ]] || fail 'expected the owned attempt and image pins'
  local guest=$1 nonce=$2 binding_sha=$3 uid=$4 archive_sha=$5 manifest=$6 config=$7 binary_sha=$8
  local inputs=${BASH_SOURCE[0]%/*} archive binary target=quay.io/k0sproject/etcd:v3.7.1 source
  local mount options observed source_digest tag_digest
  [[ $guest =~ ^br-[0-9a-f]{16}$ && $nonce =~ ^[0-9a-f]{32}$ && $binding_sha =~ ^[0-9a-f]{64}$ &&
     $uid =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ && $uid != 00000000-0000-0000-0000-000000000000 &&
     $archive_sha =~ ^[0-9a-f]{64}$ && $manifest =~ ^sha256:[0-9a-f]{64}$ &&
     $config =~ ^sha256:[0-9a-f]{64}$ && $binary_sha =~ ^[0-9a-f]{64}$ ]] ||
    fail 'invalid approved attempt or image pins'
  guest_runtime || fail 'requires the owned Linux amd64 k0s guest'
  archive=$inputs/supplemental-etcd.tar
  binary=$inputs/etcd-preload
  source=${target%:*}@$manifest
  [[ $inputs == /* && -f $archive && ! -L $archive && $(realpath -e -- "$archive") == "$archive" ]] ||
    fail 'missing canonical supplemental archive'
  [[ -f $binary && -x $binary && ! -L $binary && $(realpath -e -- "$binary") == "$binary" ]] ||
    fail 'missing canonical etcd preload executable'
  mount=$(findmnt -rn -o FSTYPE,SOURCE --mountpoint "$inputs")
  options=$(findmnt -rn -o OPTIONS --mountpoint "$inputs")
  [[ $mount == '9p brinputs' && ,$options, == *,ro,* &&
     $(findmnt -rn -o TARGET --target "$archive") == "$inputs" &&
     $(findmnt -rn -o TARGET --target "$binary") == "$inputs" ]] ||
    fail 'supplemental archive and loader must be on the read-only guest input mount'
  printf '%s  %s\n' "$archive_sha" "$archive" "$binary_sha" "$binary" | sha256sum --check --status ||
    fail 'supplemental archive or loader differs from its approval pin'
  [[ $(cluster_uid) == "$uid" ]] || fail 'kube-system UID differs from the approved guest'

  observed=$(load_image "$binary" "$archive" "$archive_sha" "$manifest" "$config" "$uid")
  read -r source_digest tag_digest <<<"$observed"
  [[ $observed == "$manifest $manifest" && $(cluster_uid) == "$uid" ]] ||
    fail 'etcd aliases or guest UID changed'
  printf '{"schema":"bedrock-fresh-etcd-preload/v2","guest":"%s","nonce":"%s","binding_sha256":"%s","guest_uid":"%s","archive_sha256":"%s","binary_sha256":"%s","source":"%s","source_digest":"%s","tag":"%s","tag_digest":"%s"}\n' \
    "$guest" "$nonce" "$binding_sha" "$uid" "$archive_sha" "$binary_sha" "$source" "$source_digest" "$target" "$tag_digest"
}

preload "$@"
