#!/usr/bin/env bash
set -euo pipefail

arch=${ARCH:-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')}
crane=${CRANE:-crane}
out=dist/cache/e2e-tenant
images=(docker.io/chrislusf/seaweedfs:4.48 docker.io/amazon/aws-cli:2.37.10 docker.io/library/busybox:1.37.0 docker.io/library/registry:3)
source "$(dirname "${BASH_SOURCE[0]}")/e2e/fixtures.sh"
for shard in "${e2e_shards[@]}"; do
  load_shard "$shard"
  images+=("${shard_images[@]}")
done
mapfile -t images < <(printf '%s\n' "${images[@]}" | awk '!seen[$0]++')

mkdir -p "$out"

retry() {
  local attempts=$1 i code=1
  shift
  for i in $(seq 1 "$attempts"); do
    "$@" && return 0
    code=$?
    sleep "$((i * 2))"
  done
  return "$code"
}

pinned=""
for image in "${images[@]}"; do
  file="$out/$(image_file "$image")"
  digest=$(retry 3 "$crane" digest --platform "linux/$arch" "$image")
  pin="$image@$digest"
  if [ -f "$file" ] && grep -qxF "$pin" "$out/images.txt" 2>/dev/null; then
    pinned="$pinned$pin"$'\n'
    continue
  fi
  retry 3 "$crane" pull --platform "linux/$arch" "$image" "$file"
  pinned="$pinned$pin"$'\n'
done
printf '%s' "$pinned" >"$out/images.txt"

ls -l "$out"
cat "$out/images.txt"
