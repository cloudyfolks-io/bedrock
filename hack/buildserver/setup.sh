#!/usr/bin/env bash
# Makes a fresh Ubuntu 24.04 amd64 machine a build server for hack/slot.sh.
# Run it as root from a copy of the repository: the versions come from its files.
# It is safe to run again, and refuses while commands run. BUILD_ROOT stands for / in tests.
set -euo pipefail
root=${BUILD_ROOT:-}
repo=$(cd "$(dirname "$0")/../.." && pwd)

fail() { echo "setup.sh: $*" >&2; exit 1; }
[ -n "$root" ] || [ "$(id -u)" = 0 ] || fail "run it as root"
[ "$(uname -m)" = x86_64 ] || fail "only amd64 is supported"
grep -q '^VERSION_ID="24.04"' "$root/etc/os-release" || fail "only Ubuntu 24.04 is supported"

go_version=$(awk '$1 == "go" {print $2; exit}' "$repo/go.mod")
envtest_version=$(sed -n 's/^ENVTEST_VERSION ?= //p' "$repo/Makefile")
envtest_k8s=$(sed -n 's/^ENVTEST_K8S_VERSION ?= //p' "$repo/Makefile")
node_major=$(sed -n 's/.*"node": *">=\([0-9]*\)".*/\1/p' "$repo/ui/package.json")
pnpm_version=$(sed -n 's/.*"packageManager": *"pnpm@\([^"]*\)".*/\1/p' "$repo/ui/package.json")
helm_version=$(awk '/azure\/setup-helm@/ {helm = 1} helm && $1 == "version:" {print $2; exit}' "$repo/.github/workflows/ci.yml")
for value in "$go_version" "$envtest_version" "$envtest_k8s" "$node_major" "$pnpm_version" "$helm_version"; do
  [ -n "$value" ] || fail "a version is missing in the repository"
done

# Packages, Go and Docker must not change under a command.
idle() {
  local units
  units=$(systemctl list-units --type=service --state=active,activating --no-legend 'slot-*')
  [ -z "$units" ] || fail "commands run on this server; run it again when they are done"
}
idle

export DEBIAN_FRONTEND=noninteractive HOME=$root/root GOBIN=$root/root/go/bin
export PATH=$root/usr/local/go/bin:$root/usr/local/bin:$PATH
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fetch() { curl -fsSL --retry 5 --retry-all-errors "$@"; }

apt-get -o DPkg::Lock::Timeout=600 update -q
apt-get -o DPkg::Lock::Timeout=600 install -y -q git make gcc g++ curl jq rsync unzip xz-utils zstd ripgrep shellcheck \
  python3-yaml python3-venv python3-cryptography pkg-config automake autoconf libtool \
  libpcap-dev libssl-dev libcap-ng-dev libunbound-dev nftables ipset iptables conntrack dnsmasq-base cryptsetup lvm2 \
  docker.io docker-buildx skopeo qemu-system-x86 qemu-utils cloud-image-utils genisoimage

mkdir -p "$root/etc/docker" "$root/etc/profile.d" "$root/etc/sysctl.d" "$root/usr/local/bin" "$root/root/release-cache"
daemon='{"registry-mirrors":["https://mirror.gcr.io"],"log-opts":{"max-size":"20m"}}'
systemctl enable --now docker
if [ "$(cat "$root/etc/docker/daemon.json" 2>/dev/null)" != "$daemon" ]; then
  idle
  echo "$daemon" > "$root/etc/docker/daemon.json"
  systemctl restart docker
fi
# Many test clusters at once run out of the default inotify limits.
printf 'fs.inotify.max_user_instances=8192\nfs.inotify.max_user_watches=1048576\n' > "$root/etc/sysctl.d/60-build.conf"
sysctl -q -p "$root/etc/sysctl.d/60-build.conf"
echo 'export PATH=/usr/local/go/bin:/root/go/bin:$PATH' > "$root/etc/profile.d/build.sh"

# go.mod names a release line or one release; take the newest that matches.
read -r go_release go_sum < <(fetch 'https://go.dev/dl/?mode=json&include=all' | python3 -I -c '
import json, sys
want = "go" + sys.argv[1]
for release in json.load(sys.stdin):
    if release["stable"] and (release["version"] == want or release["version"].startswith(want + ".")):
        name = release["version"] + ".linux-amd64.tar.gz"
        print(release["version"], *[f["sha256"] for f in release["files"] if f["filename"] == name])
        break
' "$go_version")
if [ "$(go env GOVERSION 2>/dev/null || true)" != "$go_release" ]; then
  fetch -o "$work/$go_release.linux-amd64.tar.gz" "https://go.dev/dl/$go_release.linux-amd64.tar.gz"
  echo "$go_sum  $work/$go_release.linux-amd64.tar.gz" | sha256sum -c -
  idle
  rm -rf "$root/usr/local/go"
  tar -C "$root/usr/local" -xzf "$work/$go_release.linux-amd64.tar.gz"
fi

case $(node -v 2>/dev/null || true) in
  "v$node_major".*) ;;
  *)
    node=$(fetch https://nodejs.org/dist/index.json | python3 -I -c '
import json, sys
print(next(r["version"] for r in json.load(sys.stdin) if r["version"].startswith("v" + sys.argv[1] + ".")))
' "$node_major")
    archive=node-$node-linux-x64.tar.xz
    fetch -o "$work/$archive" "https://nodejs.org/dist/$node/$archive"
    fetch "https://nodejs.org/dist/$node/SHASUMS256.txt" | awk -v f="$archive" -v d="$work" '$2 == f {print $1 "  " d "/" f}' | sha256sum -c -
    tar -C "$root/usr/local" --strip-components=1 -xJf "$work/$archive"
    ;;
esac
# From /, so that no package.json picks another version.
if [ "$(cd / && pnpm --version 2>/dev/null || true)" != "$pnpm_version" ]; then
  npm install -g "pnpm@$pnpm_version"
fi

if [ "$(helm version --template '{{.Version}}' 2>/dev/null || true)" != "$helm_version" ]; then
  archive=helm-$helm_version-linux-amd64.tar.gz
  fetch -o "$work/$archive" "https://get.helm.sh/$archive"
  fetch "https://get.helm.sh/$archive.sha256sum" | awk -v f="$work/$archive" '{print $1 "  " f}' | sha256sum -c -
  tar -C "$work" -xzf "$work/$archive" --strip-components=1
  install -m 755 "$work/helm" "$root/usr/local/bin/helm"
fi

go install "sigs.k8s.io/controller-runtime/tools/setup-envtest@$envtest_version"
"$GOBIN/setup-envtest" use "$envtest_k8s" -p path

echo "setup.sh: done"
