#!/bin/bash
set -euo pipefail
umask 077

[[ ( $# == 8 || $# == 9 ) && $EUID == 0 && $(uname -sm) == 'Linux x86_64' && -c /dev/kvm && -w /dev/kvm ]]
inputs=${BASH_SOURCE[0]%/*}
assets=$1 version=$2 archive_sha=$3 binary_sha=$4 guest=$5 nonce=$6 binding_sha=$7 crictl_sha=$8
[[ $inputs == /* && ( $assets == "$inputs" || $assets == "$inputs/"* ) ]]
[[ $version =~ ^v[0-9][0-9A-Za-z_.-]{0,126}$ && $guest =~ ^br-[0-9a-f]{16}$ &&
   $nonce =~ ^[0-9a-f]{32}$ && $binding_sha =~ ^[0-9a-f]{64}$ &&
   $archive_sha =~ ^[0-9a-f]{64}$ && $binary_sha =~ ^[0-9a-f]{64}$ && $crictl_sha =~ ^[0-9a-f]{64}$ ]]

work=$(mktemp -d /var/tmp/bedrock-fresh-install.XXXXXXXX)
# Only fixed diagnostics and the independently queried UID may leave the guest.
exec 3>&1 4>&2 >"$work/install.log" 2>&1
fail() {
  printf 'fresh install: %s\n' "$1" >&4
  exit "${2:-1}"
}

for tool in awk curl envsubst findmnt getent grep ip jq journalctl losetup lsblk \
    modinfo modprobe python3 realpath sed sha256sum systemctl tar timeout wipefs zstd; do
  command -v "$tool" >/dev/null || fail "missing guest tool: $tool"
done
[[ $(realpath -e -- "$assets") == "$assets" ]] || fail 'noncanonical asset directory'
# Exactly one mount: a stacked mount adds a line, which a glob would still match.
inputs_mount=$(findmnt -rn -o FSTYPE,SOURCE,OPTIONS --mountpoint "$inputs") || inputs_mount=
[[ $inputs_mount =~ ^9p\ brinputs\ ([^[:space:]]+)$ ]] || fail 'guest inputs must use the approved mount'
[[ ,${BASH_REMATCH[1]}, == *,ro,* ]] || fail 'guest inputs must be read-only'
for module in openvswitch geneve overlay br_netfilter kvm vhost_net; do
  modinfo "$module" >/dev/null || fail "missing guest module: $module"
  modprobe "$module" || fail "unusable guest module: $module"
done
for path in /var/lib/{k0s,bedrock} /usr/local/bin/{k0s,bedrock,kubectl,crictl} /etc/systemd/system/k0scontroller.service; do
  [[ ! -e $path && ! -L $path ]] || fail 'guest is not pristine'
done

bundle=$assets/bedrock-$version-bundle-amd64.tar.zst
bin=$assets/bedrock-$version-linux-amd64
[[ -x $bin ]] || fail 'release binary is not executable'
printf '%s  %s\n' "$archive_sha" "$bundle" "$binary_sha" "$bin" | sha256sum --check --status ||
  fail 'bundle or binary checksum failed' "$?"
mkdir -- "$work/release" || fail 'could not prepare release metadata directory' "$?"
tar --zstd -xOf "$bundle" release/release.yaml >"$work/release/release.yaml" ||
  fail 'bundle release metadata extraction failed' "$?"
[[ -s $work/release/release.yaml ]] || fail 'bundle release metadata is empty'

if [[ $# == 9 ]]; then
  python3 -BEsS "$inputs/release_smoke_sqlite_log_mount.py" "$9" 3>&- 4>&- ||
    fail 'dedicated SQLite CRI log mount setup failed' "$?"
elif [[ -e $inputs/sqlite-cri-disk.json || -L $inputs/sqlite-cri-disk.json ]]; then
  fail 'missing dedicated SQLite CRI disk UUID'
fi

[[ $(realpath -e /usr/local/bin) == /usr/local/bin ]] || fail 'noncanonical guest binary directory'
python3 - "$inputs/crictl" "$crictl_sha" 3>&- 4>&- <<'PY' || fail 'crictl verification or installation failed' "$?"
import hashlib
import os
import shutil
import sys

with os.fdopen(os.open(sys.argv[1], os.O_RDONLY | os.O_NOFOLLOW), "rb") as source:
    if hashlib.file_digest(source, "sha256").hexdigest() != sys.argv[2]:
        raise SystemExit("crictl differs from its approval pin")
    source.seek(0)
    fd = os.open("/usr/local/bin/crictl", os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    with os.fdopen(fd, "wb") as target:
        shutil.copyfileobj(source, target)
        target.flush()
        os.fchmod(target.fileno(), 0o755)
PY

printf '#!/bin/sh\nexec /usr/local/bin/k0s kubectl "$@"\n' >/usr/local/bin/kubectl
chmod 0755 /usr/local/bin/kubectl
cd "$inputs/source-harness"
/usr/bin/env -i PATH="$PATH" VERSION="$version" ARCH=amd64 EMULATION=false \
  BUNDLE="$bundle" BIN="$bin" RELEASE_DIR="$work/release" \
  E2E_OVN_TLS=true E2E_OSD_DEVICE=blank E2E_PROVIDER_NETWORK=public \
  /bin/bash hack/e2e-init.sh 3>&- 4>&- || fail 'e2e-init harness failed' "$?"

uid=$(/usr/local/bin/k0s kubectl --kubeconfig=/var/lib/k0s/pki/admin.conf \
  --request-timeout=15s get namespace kube-system -o 'jsonpath={.metadata.uid}' 3>&- 4>&-) ||
  fail 'kube-system UID query failed' "$?"
[[ $uid =~ ^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$ ]] || fail 'invalid kube-system UID'
printf '{"schema":"bedrock-fresh-install/v1","guest":"%s","nonce":"%s","binding_sha256":"%s","guest_uid":"%s"}\n' \
  "$guest" "$nonce" "$binding_sha" "$uid" >&3
