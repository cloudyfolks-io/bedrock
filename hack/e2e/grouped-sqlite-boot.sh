# shellcheck shell=bash

# Use the retained read-only observer on the enrolled worker, without its recovery gate.
sqlite_boot_seed() {
  local nonce=$1 binding=$2 observer=$3 checksum payload mark command
  [[ $nonce =~ ^[0-9a-f]{32}$ && $binding =~ ^[0-9a-f]{64}$ && -f $observer && ! -L $observer &&
    $(realpath -e -- "$observer") == "$observer" && $(stat -c '%s' -- "$observer") -le 65536 ]] || return 1
  checksum=d64f153386a6c74b7b9614c6bb5f444687f0eb67936963579c6e01a9c4c8fa6a
  payload=$(base64 -w0 -- "$observer") || return
  [[ $(printf '%s' "$payload" | base64 -d | sha256sum) == "$checksum  -" ]] || return 1

  mark="/usr/bin/python3 -I -c 'import sys,time;print(\"SQLITE-COLDBOOT\",time.monotonic_ns()//1000,sys.argv[1])'"
  command="set -eu; printf 'SQLITE-COLDBOOT-BIND %s %s %s\n' '$nonce' '$binding' \"\$(cat /proc/sys/kernel/random/boot_id)\" >/dev/ttyS0;
    $mark stage=bootcmd >/dev/ttyS0;
    /usr/bin/timeout 3s /usr/bin/systemd-run --quiet --no-block --unit=sqlite-boot-checkpoint
    --property=DefaultDependencies=no --property=IgnoreOnIsolate=yes --property=RuntimeMaxSec=30min
    /usr/bin/python3 -I -c \"import base64;exec(base64.b64decode('$payload'))\" observe"
  # Shell commands run as a single cloud-init bootcmd item.
  sqlite_bootcmd="bootcmd: [$(jq -cn --arg command "${command//$'\n'/ }" '$command')]" || return
  sqlite_boot_begin="trap 'rc=\$?; if [ \"\$rc\" -ne 0 ]; then mark result=failed; fi' EXIT
      mark() { $mark \"\$1\" >/dev/ttyS0; }
      mark stage=final
      [ \"\$(findmnt -n -o SOURCE -M /boot)\" = /dev/vda16 ]
      [ \"\$(findmnt -n -o SOURCE -M /boot/efi)\" = /dev/vda15 ]
      mark mount=clean"
  sqlite_boot_assets='mark asset=verified'
  sqlite_boot_done='mark result=ok'
  sqlite_boot_serial='          logSerialConsole: true'
}
