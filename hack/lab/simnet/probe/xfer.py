#!/usr/bin/env python3
"""Bulk TCP transfer over the simulated fabric with an end-to-end checksum, throughput and CPU.

  xfer.py recv --bind ADDR --port P [--timeout 600]       print JSON: bytes, sha256, seconds, cpu
  xfer.py send HOST P --bytes N [--seed S]                print JSON: bytes, sha256, seconds, MB/s, cpu
  xfer.py cpu --seconds N                                 machine CPU busy % over N seconds

The data is pseudo random (seeded), so compression or zero pages cannot flatter the result.
CPU is the whole machine from /proc/stat (user+system+softirq+irq), which includes the tunnel,
fragmentation and bonding work of the kernel.
"""

import argparse
import hashlib
import json
import random
import socket
import sys
import time

CHUNK = 1 << 20


def cpu_times():
    with open("/proc/stat") as f:
        v = [int(x) for x in f.readline().split()[1:]]
    idle = v[3] + (v[4] if len(v) > 4 else 0)
    return sum(v), idle


def cpu_busy(before, after):
    total, idle = after[0] - before[0], after[1] - before[1]
    return round(100.0 * (total - idle) / total, 1) if total else 0.0


def recv(args):
    srv = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind((args.bind, args.port))
    srv.listen(1)
    srv.settimeout(args.timeout)
    conn, peer = srv.accept()
    conn.settimeout(args.timeout)
    h = hashlib.sha256()
    n = 0
    c0, t0 = cpu_times(), time.time()
    while True:
        b = conn.recv(CHUNK)
        if not b:
            break
        h.update(b)
        n += len(b)
    dt = time.time() - t0
    conn.close()
    return {"role": "recv", "peer": peer[0], "bytes": n, "sha256": h.hexdigest(), "seconds": round(dt, 2),
            "MBps": round(n / dt / 1e6, 1) if dt else None, "cpu_busy_pct": cpu_busy(c0, cpu_times())}


def send(args):
    rng = random.Random(args.seed)
    block = rng.randbytes(CHUNK)
    h = hashlib.sha256()
    s = socket.create_connection((args.host, args.port), timeout=30)
    n = 0
    i = 0
    c0, t0 = cpu_times(), time.time()
    while n < args.bytes:
        # vary each MiB so a dropped or repeated segment changes the checksum
        b = i.to_bytes(8, "big") + block[8:]
        b = b[: args.bytes - n]
        s.sendall(b)
        h.update(b)
        n += len(b)
        i += 1
    s.shutdown(socket.SHUT_WR)
    s.recv(1)
    dt = time.time() - t0
    s.close()
    return {"role": "send", "bytes": n, "sha256": h.hexdigest(), "seconds": round(dt, 2),
            "MBps": round(n / dt / 1e6, 1), "Mbps": round(n * 8 / dt / 1e6, 1), "cpu_busy_pct": cpu_busy(c0, cpu_times())}


def cpu(args):
    c0 = cpu_times()
    time.sleep(args.seconds)
    return {"role": "cpu", "seconds": args.seconds, "cpu_busy_pct": cpu_busy(c0, cpu_times())}


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="kind", required=True)
    p = sub.add_parser("recv"); p.add_argument("--bind", default="0.0.0.0"); p.add_argument("--port", type=int, default=5201)
    p.add_argument("--timeout", type=float, default=600)
    p = sub.add_parser("send"); p.add_argument("host"); p.add_argument("port", type=int)
    p.add_argument("--bytes", type=int, default=1 << 30); p.add_argument("--seed", type=int, default=1)
    p = sub.add_parser("cpu"); p.add_argument("--seconds", type=float, default=10)
    args = ap.parse_args(argv)
    print(json.dumps({"recv": recv, "send": send, "cpu": cpu}[args.kind](args), sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
