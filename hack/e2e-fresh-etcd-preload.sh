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

ctr() {
  timeout --kill-after=5s 240s /usr/local/bin/k0s ctr --address /run/k0s/containerd.sock --namespace k8s.io "$@"
}

image_digest() {
  awk -v ref="$1" '$1 == ref { count++; digest=$3 }
    END { if (count > 1 || (count == 1 && (digest !~ /^sha256:[0-9a-f]+$/ || length(digest) != 71))) exit 1
          if (count) print digest }'
}

preload() {
  [[ $# == 6 ]] || fail 'expected the owned attempt and image pins'
  local guest=$1 nonce=$2 binding_sha=$3 uid=$4 archive_sha=$5 manifest=$6
  local inputs=${BASH_SOURCE[0]%/*} archive target=quay.io/k0sproject/etcd:v3.7.1 source
  local mount options sum listing source_digest tag_digest
  [[ $guest =~ ^br-[0-9a-f]{16}$ && $nonce =~ ^[0-9a-f]{32}$ && $binding_sha =~ ^[0-9a-f]{64}$ &&
     $uid =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ && $uid != 00000000-0000-0000-0000-000000000000 &&
     $archive_sha =~ ^[0-9a-f]{64}$ && $manifest =~ ^sha256:[0-9a-f]{64}$ ]] ||
    fail 'invalid approved attempt or image pins'
  guest_runtime || fail 'requires the owned Linux amd64 k0s guest'
  archive=$inputs/supplemental-etcd.tar
  source=${target%:*}@$manifest
  [[ $inputs == /* && -f $archive && ! -L $archive && $(realpath -e -- "$archive") == "$archive" ]] ||
    fail 'missing canonical supplemental archive'
  mount=$(findmnt -rn -o FSTYPE,SOURCE --mountpoint "$inputs")
  options=$(findmnt -rn -o OPTIONS --mountpoint "$inputs")
  [[ $mount == '9p brinputs' && ,$options, == *,ro,* &&
     $(findmnt -rn -o TARGET --target "$archive") == "$inputs" ]] ||
    fail 'supplemental archive must be on the read-only guest input mount'
  sum=$(sha256sum -- "$archive")
  [[ ${sum%% *} == "$archive_sha" ]] || fail 'supplemental archive differs from the approval pin'
  [[ $(cluster_uid) == "$uid" ]] || fail 'kube-system UID differs from the approved guest'

  listing=$(ctr images ls)
  source_digest=$(image_digest "$source" <<<"$listing") || fail 'invalid existing digest alias'
  tag_digest=$(image_digest "$target" <<<"$listing") || fail 'invalid existing etcd tag'
  [[ ( -z $source_digest || $source_digest == "$manifest" ) &&
     ( -z $tag_digest || $tag_digest == "$manifest" ) ]] || fail 'conflicting etcd image reference'
  if [[ -z $source_digest ]]; then
    [[ $(cluster_uid) == "$uid" ]] || fail 'kube-system UID changed before import'
    # The protected host verifies the tar has exactly one digest alias.
    ctr images import --local --platform linux/amd64 --base-name "${target%:*}" "$archive" >&2
  fi

  listing=$(ctr images ls)
  [[ $(image_digest "$source" <<<"$listing") == "$manifest" ]] || fail 'import did not create the approved digest alias'
  [[ $(ctr images check -q "name==$source") == "$source" ]] || fail 'approved manifest is not complete and unpacked'
  tag_digest=$(image_digest "$target" <<<"$listing") || fail 'invalid etcd tag after import'
  if [[ -z $tag_digest ]]; then
    [[ $(cluster_uid) == "$uid" ]] || fail 'kube-system UID changed before tagging'
    # Local tag without --force fails if the target already exists.
    ctr images tag --local "$source" "$target" >&2
  fi

  listing=$(ctr images ls)
  source_digest=$(image_digest "$source" <<<"$listing")
  tag_digest=$(image_digest "$target" <<<"$listing")
  [[ $source_digest == "$manifest" && $tag_digest == "$manifest" && $(cluster_uid) == "$uid" ]] ||
    fail 'etcd aliases or guest UID changed'
  printf '{"schema":"bedrock-fresh-etcd-preload/v1","guest":"%s","nonce":"%s","binding_sha256":"%s","guest_uid":"%s","archive_sha256":"%s","source":"%s","source_digest":"%s","tag":"%s","tag_digest":"%s"}\n' \
    "$guest" "$nonce" "$binding_sha" "$uid" "$archive_sha" "$source" "$source_digest" "$target" "$tag_digest"
}

preload "$@"
