"""Concurrent endpoint diagnostics and passive kernel-timestamped wire observation."""

from contextlib import contextmanager
import re
import socket
import struct
import subprocess

from release_smoke_database_endpoints import CLOCK_TOLERANCE_NS, NS, WINDOW_NS, WIRE_IFACE


# Rebound from the reviewed TECH-379 concurrent observer. The outer Kata
# exec shell stays in its session; only the asynchronous child uses setsid.
SUPERVISOR = r"""
set +m
umask 077
cancelled=
trap 'cancelled=1' HUP INT TERM
control=$(busybox mktemp -d /tmp/bedrock-db-probe.XXXXXXXX) || exit 125
trap 'busybox rm -f "$control/done" "$control/ack"; busybox rmdir "$control"' EXIT

tick() {
    IFS=' ' read -r uptime _ </proc/uptime || return 1
    whole=${uptime%.*}
    fraction=${uptime#*.}
    case "$whole.$fraction" in
        *[!0-9.]*|.*|*.*.*) return 1 ;;
    esac
    [ "${#fraction}" -eq 2 ] || return 1
    now=$((whole * 100 + 1$fraction - 100))
}

worker_alive() {
    IFS= read -r record 2>/dev/null <"/proc/$worker/stat" || return 1
    set -- ${record##*) }
    [ "$2" = "$$" ] && [ "$1" != Z ] && [ "$1" != X ] || return 1
    group=$3 session=$4
}

signal_worker() {
    if worker_alive; then
        target=$worker
        if [ "$group" = "$worker" ] && [ "$session" = "$worker" ]; then
            target=-$worker
        fi
        busybox kill "-$1" "$target" 2>/dev/null || :
    fi
}

tick || exit 125
deadline=$((now + $1 * 100))
program=$2
shift 2
[ -z "$cancelled" ] || exit 124
(
    IFS= read -r child 2>/dev/null </proc/self/stat || exit 125
    not_group_leader() {
        set -- ${child##*) }
        [ "$3" != "${child%% *}" ]
    }
    not_group_leader || exit 125
    exec busybox setsid sh -c "$program" -- "$$" "$control" "$@"
) &
worker=$!

while [ -z "$cancelled" ] && tick && [ "$now" -lt "$deadline" ] && worker_alive; do
    if [ -f "$control/done" ] && [ "$group" = "$worker" ] && [ "$session" = "$worker" ]; then
        # Once acknowledged, the child has no remaining probe jobs.
        : >"$control/ack" || break
        for _ in 1 2 3 4 5 6 7 8 9 10; do
            if ! worker_alive; then
                wait "$worker" 2>/dev/null || exit 125
                [ -z "$cancelled" ] && tick && [ "$now" -lt "$deadline" ] || exit 124
                exit 0
            fi
            busybox sleep 0.05
        done
        break
    fi
    busybox sleep 0.05
done

signal_worker TERM
busybox sleep 0.25
signal_worker KILL
for _ in 1 2 3 4 5 6 7 8 9 10; do
    if ! worker_alive; then
        wait "$worker" 2>/dev/null || :
        exit 124
    fi
    busybox sleep 0.05
done
exit 124
"""

CONFIG = """global
    maxconn 2048
defaults
    mode tcp
    timeout connect 5s
    timeout client 1h
    timeout server 1h
frontend db
    bind :{port}
    default_backend gate
backend gate
    server gate {vip}:{port} ssl crt /certs/tenant.pem ssl-min-ver TLSv1.2 ca-file /certs/ca.crt verify required sni str({host}) verifyhost {host} check check-ssl
frontend health
    mode http
    bind 127.0.0.1:8404
    http-request return status 200 if {{ path -m str /healthz }}
    http-request return status 200 if {{ path -m str /readyz }} {{ nbsrv(gate) gt 0 }}
    http-request return status 503 if {{ path -m str /readyz }}
    http-request return status 404
"""

SAMPLE = r"""
trap ':' HUP INT TERM
supervisor=$1 control=$2
shift 2

http() {
    printf 'GET /%s HTTP/1.0\r\nHost: localhost\r\nConnection: close\r\n\r\n' "$1" |
        busybox timeout -k 1 4 busybox nc 127.0.0.1 8404 2>/dev/null |
        busybox awk 'NR==1 {sub(/\r$/, ""); code=($1 ~ /^HTTP\/1\.[01]$/ && $2 ~ /^[1-5][0-9][0-9]$/) ? $2 : "malformed-status"}
                     END {print NR ? code : "no-status"}'
}

tcp() {
    if busybox nc --help 2>&1 | grep -q -- '-z'; then
        busybox timeout -k 1 5 busybox nc -z -w 3 "$1" "$2" </dev/null >/dev/null 2>&1
    elif busybox nc --help 2>&1 | grep -q -- '-e PROG'; then
        busybox timeout -k 1 5 busybox nc -w 3 "$1" "$2" -e /bin/true </dev/null >/dev/null 2>&1
    else
        return 1
    fi
}

config() {
    printf '%s' "$1" | busybox cmp -s - /certs/haproxy.cfg >/dev/null 2>&1
}

record_http() { printf '%s=%s\n' "$1" "$(http "$1")"; }
record_http healthz &
record_http readyz &
(if tcp "$1" "$2"; then echo gate_tcp=connected; else echo gate_tcp=failed; fi) &
(if config "$3"; then echo projected_config=matched; else echo projected_config=mismatch; fi) &
wait

: >"$control/done" || exit 125
while [ ! -f "$control/ack" ]; do
    IFS= read -r record 2>/dev/null </proc/self/stat || exit 125
    set -- ${record##*) }
    if [ "$2" != "$supervisor" ]; then
        if [ "$3" = "$$" ] && [ "$4" = "$$" ]; then busybox kill -KILL "-$$"; fi
        exit 125
    fi
    busybox sleep 0.05
done
"""

DIAGNOSTIC_FRAME = {"healthz=200", "readyz=200", "gate_tcp=connected", "projected_config=matched"}


def probe_command(vip, port, database_uid):
    config = CONFIG.format(vip=vip, port=port, host=database_uid + ".dbaas.internal")
    return "sh", "-c", SUPERVISOR, "--", "8", SAMPLE, str(vip), str(port), config


def observe(command, project, pod, vip, port, database_uid):
    try:
        result = command("kubectl", "--request-timeout=30s", "-n", project, "exec", pod, "-c", "haproxy",
                         "--", *probe_command(vip, port, database_uid), timeout=35)
    except subprocess.TimeoutExpired:
        return "host-timeout"
    except OSError:
        return "launch-error"
    if result.returncode:
        if re.search(r"context deadline exceeded|Client\.Timeout exceeded|i/o timeout|TLS handshake timeout"
                     r"|request did not complete within requested timeout", result.stderr):
            return "kubectl-timeout"
        if "unable to upgrade connection" in result.stderr:
            return "upgrade-error"
        if re.search(r"^command terminated with exit code 124$", result.stderr, re.MULTILINE):
            return "remote-timeout"
        if re.search(r"^command terminated with exit code [0-9]+$", result.stderr, re.MULTILINE):
            return "remote-exit"
        return "exec-error"
    lines = result.stdout.splitlines()
    return "diagnostic-frame" if len(lines) == 4 and set(lines) == DIAGNOSTIC_FRAME else "unhealthy-or-incomplete"


ETH_P_IP = 0x0800
SO_TIMESTAMPNS_NEW = 64  # Linux x86_64 time64 receive timestamps.
KERNEL_TIME = struct.Struct("=qq")


def syn_timestamp(sock, source, vip, port, opened, closed):
    """Find passive wire activity. A destination match cannot identify the active probe."""
    elapsed = closed[1] - opened[1]
    if not 0 < elapsed <= WINDOW_NS or abs(closed[0] - opened[0] - elapsed) > CLOCK_TOLERANCE_NS:
        return None
    for _ in range(512):
        try:
            packet, ancillary, flags, address = sock.recvmsg(80, socket.CMSG_SPACE(KERNEL_TIME.size))
        except BlockingIOError:
            return None
        if len(packet) < 40 or packet[0] >> 4 != 4:
            continue
        header = (packet[0] & 0x0F) * 4
        if (header < 20 or len(packet) < header + 20 or packet[9] != 6
                or int.from_bytes(packet[2:4], "big") < header + 20 or int.from_bytes(packet[6:8], "big") & 0x3FFF
                or packet[12:20] != source.packed + vip.packed
                or int.from_bytes(packet[header + 2:header + 4], "big") != port
                or packet[header + 13] & 0x17 != 0x02):
            continue
        timestamps = [raw for level, kind, raw in ancillary if (level, kind) == (socket.SOL_SOCKET, SO_TIMESTAMPNS_NEW)]
        if (address[:2] != (WIRE_IFACE, ETH_P_IP) or flags & socket.MSG_CTRUNC
                or len(timestamps) != 1 or len(timestamps[0]) != KERNEL_TIME.size):
            continue
        seconds, nanos = KERNEL_TIME.unpack(timestamps[0])
        stamp = seconds * NS + nanos
        if 0 <= nanos < NS and opened[0] < stamp < closed[0]:
            return stamp
    return None


@contextmanager
def wire_capture():
    with socket.socket(socket.AF_PACKET, socket.SOCK_DGRAM, 0) as sock:
        sock.setsockopt(socket.SOL_SOCKET, SO_TIMESTAMPNS_NEW, 1)
        sock.bind((WIRE_IFACE, ETH_P_IP))
        sock.setblocking(False)
        if sock.getsockname()[:2] != (WIRE_IFACE, ETH_P_IP):
            raise OSError("wrong services capture interface")
        yield sock
