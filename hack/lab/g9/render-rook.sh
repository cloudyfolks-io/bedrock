#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 ]]; then
  echo "usage: $0 <chart-dir> <snapshot-crds|operator|drivers|cluster>" >&2
  exit 2
fi

inputs=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$inputs/../../.." && pwd)

check() {
  shasum -a 256 --check --strict --quiet "$@" >&2
}
render() {
  helm template --namespace rook-ceph --kube-version v1.36.3 "$@"
}

cd "$1"
check "$inputs/rook-charts.sha256"

case "$2" in
  snapshot-crds)
    cd "$repo/manifests/40-rook"
    check <<'SHA256SUMS'
75e6565aac2c0f2949ed13ea884bbaa388cb7be576b558b709cf1168e011828d  00-volumesnapshotclasses.yaml
895a3c1e73b60f06a0deb566dd123d01bdf1b2efc5d5ff5231ff8bbcf42dafc7  01-volumesnapshotcontents.yaml
b032116e987fb1d7d93cec7d942833adeb9d95c9bdc7e00c10b280c2fe4a6c33  02-volumesnapshots.yaml
SHA256SUMS
    cat 00-volumesnapshotclasses.yaml 01-volumesnapshotcontents.yaml 02-volumesnapshots.yaml
    ;;
  operator)
    render rook-ceph ./rook-ceph-v1.20.6.tgz -f "$inputs/rook-operator-values.yaml"
    ;;
  drivers)
    render ceph-csi-drivers ./ceph-csi-drivers-1.0.4.tgz -f "$inputs/ceph-csi-drivers-values.yaml"
    ;;
  cluster)
    (
      cd "$inputs/.."
      check <<'SHA256SUMS'
001ac7241918aa3e160758eb3b70afcf5cfc9ca1350369e4aaeeecdf795de41c  old-rook-values.yaml
SHA256SUMS
    )
    render rook-ceph-cluster ./rook-ceph-cluster-v1.20.6.tgz \
      -f "$inputs/../old-rook-values.yaml" -f "$inputs/rook-cluster-images.yaml"
    ;;
  *)
    echo "unknown manifest set: $2" >&2
    exit 2
    ;;
esac
