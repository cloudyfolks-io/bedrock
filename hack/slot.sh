#!/usr/bin/env bash
# Runs one command on a build server, with the files of the repository of the
# current directory. The command runs detached there, so a broken connection does
# not stop it: this script waits and picks up the output again.
#
# usage: hack/slot.sh [--local] <command> [args...]
#
# BUILD_HOSTS  ssh destinations of the build servers, separated by spaces
# BUILD_SSH    the ssh command with its options, "ssh" by default
#
# hack/buildserver/setup.sh makes a machine a build server.

if [ "${1:-}" = --local ]; then
  shift
  exec "$@"
fi
[ $# -gt 0 ] || { echo "usage: slot.sh [--local] <command> [args...]" >&2; exit 2; }
read -ra hosts <<< "${BUILD_HOSTS:-}"
[ ${#hosts[@]} -gt 0 ] || { echo "slot.sh: set BUILD_HOSTS to the ssh destinations of the build servers" >&2; exit 2; }
run=$(cd "$(dirname "$0")" && pwd)/buildserver/run.sh
top=$(git rev-parse --show-toplevel) || exit 2
read -ra ssh <<< "${BUILD_SSH:-ssh}"
ssh+=(-o ConnectTimeout=12 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o BatchMode=yes -o ControlPath=none)
id=job-$(date +%s)-$$
out=$(mktemp "${TMPDIR:-/tmp}/slot.XXXXXX")
trap 'rm -f "$out"' EXIT
trap 'trap - TERM INT HUP; [ -n "$host" ] && "${ssh[@]}" -n "$host" "systemctl stop slot-$id" >/dev/null 2>&1; exit 143' TERM INT HUP

again() { # again <command...>: repeats it for 45 minutes while no server answers
  local end=$(($(date +%s) + 45 * 60))
  until "$@"; do
    if [ "$(date +%s)" -ge "$end" ]; then
      echo "slot.sh: no build server could take the command for 45 minutes; nothing ran" >&2
      exit 255
    fi
    sleep 15
  done
}

# Picks the server with the most free slots and copies the repository to it.
# Servers are named by their position, so that no address gets into a log.
host=
prepare() {
  local i state free disk most number full='' away='' rc message hint=''
  host=
  for i in "${!hosts[@]}"; do
    state=$("${ssh[@]}" "${hosts[i]}" "bash -s -- probe $(printf %q "$top")" < "$run" 2>/dev/null) || { away=1; continue; }
    read -r free disk <<< "$state"
    if [ "$disk" -lt 5 ]; then
      full=$((i + 1))
    elif [ -z "$host" ] || [ "$free" -gt "$most" ]; then
      host=${hosts[i]} most=$free number=$((i + 1))
    fi
  done
  if [ -z "$host" ]; then
    # A server that did not answer may have room.
    if [ -z "$full" ] || [ -n "$away" ]; then return 1; fi
    echo "slot.sh: the disk of server $full of BUILD_HOSTS is full (less than 5 GB free); nothing ran" >&2
    exit 1
  fi
  "${ssh[@]}" -n "$host" "mkdir -p $(printf %q "$top")" 2>/dev/null || return 1
  rsync -az --delete --exclude=/.git --exclude=node_modules --exclude=.next --exclude=/ui/.installed \
    -e "${ssh[*]}" "$top/" "$host:$top/" 2> "$out"
  rc=$?
  case $rc in
    0) ;;
    # A lost connection, or a file that went away during the copy.
    10 | 12 | 24 | 30 | 35 | 255) return 1 ;;
    *)
      message=$(cat "$out")
      message=${message//"$host"/server $number}
      message=${message//"${host#*@}"/server $number}
      [ -z "$message" ] || printf '%s\n' "$message" >&2
      [ $rc -ne 11 ] || hint=', its disk may be full'
      echo "slot.sh: the copy to server $number of BUILD_HOSTS failed (rsync exit $rc)$hint; nothing ran" >&2
      exit 1
      ;;
  esac
  "${ssh[@]}" "$host" "cat > slots/$id.run" < "$run" 2>/dev/null || return 1
  [ ${#hosts[@]} -eq 1 ] || echo "slot.sh: running on server $number of BUILD_HOSTS" >&2
}
again prepare

cmd="cd $(printf %q "$PWD") && "
for v in CGO_ENABLED GOOS GOARCH GOFLAGS NODE_OPTIONS UPDATE UPDATE_GOLDEN CI; do
  [ -n "${!v+x}" ] && cmd+="export $v=$(printf %q "${!v}"); "
done
args=("$@")
# pnpm of this machine is a file that the server does not have.
if [ "$1" = node ] && [[ "${2:-}" == *pnpm.mjs ]]; then args=(pnpm "${@:3}"); fi
# run.sh sets the priority itself.
if [ "$1" = nice ] && [ "${2:-}" = -n ]; then args=("${@:4}"); fi
for a in "${args[@]}"; do cmd+="$(printf %q "$a") "; done

unit="cd \"\$HOME/slots\" && bash $id.run $(printf %q "$top") \"\$(cat $id.sh)\" > $id.log 2>&1; echo \$? > $id.rc"
# A repeated start finds the unit or its log, and does not run the command twice.
start() {
  printf '%s' "$cmd" | "${ssh[@]}" "$host" "cd slots && cat > $id.sh && { systemctl cat slot-$id >/dev/null 2>&1 || [ -e $id.log ] || systemd-run --quiet --collect --unit=slot-$id --property=OOMPolicy=continue --property=RuntimeMaxSec=3h --property=TasksMax=infinity --property=Nice=15 --property=CPUWeight=20 --property=IOWeight=20 --setenv=HOME=\"\$HOME\" bash -c $(printf %q "$unit"); }" 2>/dev/null
}
again start

seen=0 last=$(date +%s) pause=2
while :; do
  # The first line is the state of the unit, the second the exit code, empty
  # while the command runs. The state is read first: a unit that has ended has
  # written its exit code.
  if "${ssh[@]}" -n "$host" "cd slots; echo \"\$(systemctl is-active slot-$id 2>/dev/null)\"; echo \"\$(cat $id.rc 2>/dev/null)\"; tail -c +$((seen + 1)) $id.log 2>/dev/null; true" > "$out" 2>/dev/null; then
    last=$(date +%s)
    { read -r state; read -r rc; } < "$out"
    new=$(($(wc -c < "$out") - ${#state} - ${#rc} - 2))
    [ $new -gt 0 ] && { tail -c "$new" "$out"; seen=$((seen + new)); }
    if [ -n "$rc" ]; then
      "${ssh[@]}" -n "$host" "rm -f slots/$id.*" >/dev/null 2>&1
      exit "$rc"
    fi
    if [ "$state" = inactive ] || [ "$state" = failed ]; then
      echo "slot.sh: the command died on the server without an exit code (time limit of 3 hours, restart or full disk)" >&2
      "${ssh[@]}" -n "$host" "rm -f slots/$id.*" >/dev/null 2>&1
      exit 1
    fi
  elif [ $(($(date +%s) - last)) -gt 3600 ]; then
    echo "slot.sh: the build server did not answer for an hour; the command may still run there as slot-$id" >&2
    exit 255
  fi
  sleep $pause
  [ $pause -lt 10 ] && pause=$((pause + 2))
done
