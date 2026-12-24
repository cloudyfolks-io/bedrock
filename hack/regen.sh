#!/usr/bin/env bash
# Writes every generated file of the tree again and prints the ones that changed:
# deepcopy code, CRDs, go.mod and go.sum, the role of the operator and the SHA-256 pins of hack/.
# Needs Go, Helm and the pinned controller-gen. CONTROLLER_GEN names another path for it,
# RELEASE_CACHE a directory with downloaded release files.
set -euo pipefail
cd "$(dirname "$0")/.."

CONTROLLER_GEN=${CONTROLLER_GEN:-$(go env GOPATH)/bin/controller-gen}
export CONTROLLER_GEN
want=$(awk '$1 == "CONTROLLER_GEN_VERSION" {print $3}' Makefile)
if [ -x "$CONTROLLER_GEN" ]; then
  have=$("$CONTROLLER_GEN" --version | awk '{print $2}')
  [ "$have" = "$want" ] || { echo "regen: $CONTROLLER_GEN is $have, not $want; set CONTROLLER_GEN" >&2; exit 1; }
fi

generated() {
  find api manifests/00-crds manifests/90-bedrock/operator-rbac.yaml go.mod go.sum hack/*.py -type f |
    LC_ALL=C sort | xargs shasum -a 256
}

before=$(generated)
stubs=()
trap 'rm -f ${stubs[@]+"${stubs[@]}"}' EXIT
# The binary embeds the panel. A stub is enough to build the release and the role.
for dir in internal/authn/server/ui/dist internal/proxy/ui/dist; do
  [ -f "$dir/index.html" ] && continue
  mkdir -p "$dir"
  echo '<html></html>' >"$dir/index.html"
  stubs+=("$dir/index.html")
done
cache=${RELEASE_CACHE:-/root/release-cache}
if [ ! -d dist/cache ] && [ -d "$cache" ]; then
  mkdir -p dist
  cp -r "$cache" dist/cache
fi

# Tidy first: controller-gen needs a whole go.sum, and tidy does not need current generated code.
go mod tidy
make generate crds
rm -rf dist/release
make release UI_PREBUILT=1
make rbac UI_PREBUILT=1
python3 hack/regen_pins.py rewrite .

changed=$({ diff <(echo "$before") <(generated) || true; } | awk '/^[<>]/ {print $3}' | LC_ALL=C sort -u)
if [ -z "$changed" ]; then
  echo "regen: nothing changed"
else
  echo "$changed" | sed 's/^/regen: changed /'
fi
