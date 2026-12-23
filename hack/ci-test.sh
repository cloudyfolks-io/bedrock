#!/usr/bin/env bash
set -euo pipefail
mode=$1
shard=${ENVTEST_SHARD:-}
operator=./internal/operator

args=(-count=1 -timeout 30m)

if [[ "$mode" == envtest && -n "$shard" ]]; then
  go_flags=$(go env GOFLAGS)
  test_selection="(^|[[:space:]\"'])--?(test[.])?(run|skip|short|list|c|exec|n)(=|[[:space:]\"']|$)"
  if [[ "$go_flags" =~ $test_selection ]]; then
    printf 'Envtest shards do not accept test selection or execution flags in GOFLAGS.\n' >&2
    exit 2
  fi
fi

case "$mode:$shard" in
  envtest:operator)
    go test "${args[@]}" "$operator"
    exit
    ;;
  unit:|envtest:|envtest:packages-1|envtest:packages-2) ;;
  *)
    printf 'Invalid CI test mode/shard: %s/%s\n' "$mode" "$shard" >&2
    exit 2
    ;;
esac

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go list -deps -test -json ./... > "$tmp/packages.json"
python3 hack/ci_packages.py "$mode" < "$tmp/packages.json" > "$tmp/packages"
test -s "$tmp/packages"
if [ -n "$shard" ]; then
  operator=$(go list "$operator")
  grep -Fxq "$operator" "$tmp/packages"
  # Every other package, so that a new one is always in one of the two shards.
  grep -Fvx "$operator" "$tmp/packages" | awk -v rest="$((${shard#packages-} % 2))" 'NR % 2 == rest' > "$tmp/other-packages"
  test -s "$tmp/other-packages"
  mv "$tmp/other-packages" "$tmp/packages"
fi
xargs go test "${args[@]}" < "$tmp/packages"
