#!/usr/bin/env bash
# Pair this tree with one commit of Fabric: its chart and the image that dev-image.yaml of Fabric
# pushed for it. Usage: hack/use-fabric.sh <full commit sha>
set -euo pipefail
cd "$(dirname "$0")/.."

sha=${1:-}
[[ $sha =~ ^[0-9a-f]{40}$ ]] || { echo "usage: hack/use-fabric.sh <full Fabric commit sha>" >&2; exit 2; }
values=release/values/fabric.yaml
image=$(awk '$1 == "address:" { address = $2 } $1 == "repository:" { repository = $2 } END { print address "/" repository }' "$values")
crane=${CRANE:-$(command -v crane || echo "$(go env GOPATH)/bin/crane")}
digest=$("$crane" digest "$image:dev-$sha") && [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] ||
  { echo "no pushed image $image:dev-$sha: run the workflow dev-image.yaml of Fabric for this commit" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git init -q --bare "$work/fabric.git"
git --git-dir="$work/fabric.git" fetch -q --depth 1 "${FABRIC_REPO:-https://github.com/cloudyfolks-io/fabric.git}" "$sha"
git --git-dir="$work/fabric.git" archive "$sha" charts/fabric | tar -xf - -C "$work"
# Bedrock adds to the chart, such as the runbook links of the alerts.
git -C "$work" --git-dir=fabric.git --work-tree=. apply "$PWD/hack/fabric-chart.patch" ||
  { echo "the chart of $sha does not take hack/fabric-chart.patch: make the patch again" >&2; exit 1; }
version=$(awk '$1 == "version:" { print $2; exit }' "$work/charts/fabric/Chart.yaml")

awk -v tag="dev-$sha@$digest" '$1 == "tag:" { sub(/tag: .*/, "tag: " tag); found++ } { print } END { exit found != 1 }' \
  "$values" >"$work/values.yaml"
awk -v version="$version" '/^  - name: / { fabric = $3 == "fabric" }
  fabric && /^    version: / { $0 = "    version: " version; found++ } { print } END { exit found != 1 }' \
  release/components.yaml >"$work/components.yaml"
rm -rf charts/fabric
cp -R "$work/charts/fabric" charts/fabric
cat "$work/values.yaml" >"$values"
cat "$work/components.yaml" >release/components.yaml

echo "charts/fabric is at $sha (chart $version) with $image:dev-$sha@$digest"
echo "next: run hack/regen.sh on the build server, the rights of the operator follow the chart, and commit"
