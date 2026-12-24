#!/usr/bin/env bash
# The server part of hack/slot.sh, which sends this file with every command.
#   run.sh probe <repository>           prints "<free slots> <free disk in GB>"
#   run.sh <repository> <command line>  runs the command line in one slot
# BUILD_ROOT stands for / in tests.
root=${BUILD_ROOT:-}

# A slot needs 3 cores and 6 GB.
slots() {
  local cores memory count
  cores=$(nproc)
  memory=$(awk '/^MemTotal:/ {print int($2 / 1048576)}' "$root/proc/meminfo")
  count=$((cores / 3 < memory / 6 ? cores / 3 : memory / 6))
  echo $((count > 0 ? count : 1))
}

if [ "$1" = probe ]; then
  top=$2
  mkdir -p "$HOME/slots/copies"
  exec 8>"$HOME/slots/copies.lock"
  flock 8
  # The entry is written before the old ones are removed, so this copy stays.
  printf '%s\n' "$top" > "$HOME/slots/copies/$(printf %s "$top" | sha256sum | cut -c1-16)"
  find "$HOME/slots/copies" -type f -mmin +2880 | while read -r entry; do
    old=$(cat "$entry")
    # A client that did not probe may run a command in the copy.
    readlink "$root"/proc/[0-9]*/cwd 2>/dev/null |
      awk -v d="$old" '$0 == d || index($0, d "/") == 1 {used = 1} END {exit !used}' && continue
    case $old in /*/*/*) rm -rf -- "$old" ;; esac
    rm -f "$entry"
  done
  # Left behind by a client that never came back.
  find "$HOME/slots" -maxdepth 1 -type f -name 'job-*' -mmin +2880 -delete
  dir=$top
  while [ ! -d "$dir" ]; do dir=$(dirname "$dir"); done
  disk=$(df -Pk "$dir" | awk 'NR == 2 {print int($4 / 1048576)}')
  # Units that wait for a slot count too.
  jobs=$(systemctl list-units --type=service --state=active,activating --no-legend 'slot-*' | grep -c .)
  echo "$(($(slots) - jobs)) $disk"
  exit
fi

top=$1 cmd=$2
[ -f "$root/etc/profile.d/build.sh" ] && . "$root/etc/profile.d/build.sh"
ulimit -n 1048576 2>/dev/null
mkdir -p "$root/run"
count=$(slots)
exec 9>/dev/null
while :; do
  for ((n = 1; n <= count; n++)); do
    exec 9>"$root/run/slot$n"
    flock -n 9 && break 2
  done
  sleep 2
done
export TMPDIR=$root/dev/shm/s$n GOTMPDIR=$root/var/tmp/s$n
rm -rf "$TMPDIR" "$GOTMPDIR"
mkdir -p "$TMPDIR" "$GOTMPDIR"
minor=$(sed -n 's/^ENVTEST_K8S_VERSION ?= \(.*\)\.x$/\1/p' "$top/Makefile" 2>/dev/null)
assets=$(ls -d "$HOME/.local/share/kubebuilder-envtest/k8s/${minor:+$minor.}"*-linux-amd64 2>/dev/null | sort -V | tail -n 1)
[ -n "$assets" ] && export KUBEBUILDER_ASSETS=$assets
export GOFLAGS="${GOFLAGS:+$GOFLAGS }-buildvcs=false"
if [ -f "$top/ui/pnpm-lock.yaml" ] && [[ "$cmd" == *pnpm* || "$cmd" == *vitest* || "$cmd" == *"/ui"* || "$cmd" == *tsc* ]]; then
  hash=$(cat "$top/ui/pnpm-lock.yaml" "$top"/ui/apps/*/package.json | sha256sum | cut -c1-16)
  (
    flock 8
    [ "$(cat "$top/ui/.installed" 2>/dev/null)" = "$hash" ] || {
      cd "$top/ui" && pnpm install --frozen-lockfile > "$GOTMPDIR/pnpm.log" 2>&1 && echo "$hash" > .installed || cat "$GOTMPDIR/pnpm.log"
    }
  ) 8>"$root/run/ui-$(echo "$top" | sha256sum | cut -c1-8)"
fi
nice -n 15 bash -c "$cmd" 9>&-
rc=$?
# An envtest control plane whose test died stays and holds memory.
ps -eo pid,ppid,args | awk '$2 == 1 && /kubebuilder-envtest\/k8s/ {print $1}' | xargs -r kill 2>/dev/null
rm -rf "$TMPDIR" "$GOTMPDIR"
exit $rc
