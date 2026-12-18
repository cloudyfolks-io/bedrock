#!/usr/bin/env bash
set -euo pipefail

dir=${1:-dist/release}

test -f "$dir/release.yaml"
if [ -n "${REQUIRE_PINNED_IMAGE:-}" ]; then
  grep -q '^image: .*@sha256:[0-9a-f]\{64\}$' "$dir/release.yaml" || { echo "release.yaml: the bedrock image is not pinned by digest" >&2; exit 1; }
fi
