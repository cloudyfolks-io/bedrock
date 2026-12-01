#!/usr/bin/env bash
set -euo pipefail

release_id=$1
[[ $release_id =~ ^[1-9][0-9]*$ ]]
gh api --paginate "repos/$GITHUB_REPOSITORY/releases/$release_id/assets?per_page=100" |
  jq -se --slurpfile expected "$RUNNER_TEMP/bedrock-release-assets.json" '
    [.[][] | {name,size,digest,state}] | sort_by(.name) as $assets |
    ($assets | length > 0) and all($assets[]; .state == "uploaded" and .size > 0) and
    ($assets | map({name,size,digest})) == $expected[0]' >/dev/null
