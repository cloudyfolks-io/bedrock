#!/usr/bin/env python3
"""Probes of the simulated fabric (design §3.4). Each probe runs for a fixed time, so nobody has to
kill it, and writes one JSON summary line whose key number is the longest gap.

  probe.py icmp TARGET [--interval 0.1] [--duration 60] [--timeout 1] [--label L] [--out F]
  probe.py tcp HOST PORT [...]               TCP connect, e.g. the API through the VIP (6443)
  probe.py pingout [...] -- CMD...           parse ping output of CMD (a guest console, ssh, kubectl exec)
  probe.py garp IFACE [--duration 60]        tcpdump ARP; gratuitous ARPs with time, IP and MAC
  probe.py summarize --scenario S1-xx F...   one JSON line from the summaries of several probes

The gap is the time between the send times of two consecutive answered probes; with no loss it
equals the interval. "Loss" in the S1 pass criteria is max_gap_ms.
"""

import argparse
import json
import os
import re
import select
import socket
import struct
import subprocess
import sys
import time


def gap_summary(sent_times, ok_times, interval, start, end):
    """Longest gap between answered probes, counting the window edges as answered."""
    marks = [start] + sorted(ok_times) + [end]
    gaps = sorted(((b - a, a, b) for a, b in zip(marks, marks[1:])), reverse=True)
    lost_run = run = 0
    ok = set(ok_times)
    for t in sorted(sent_times):
        run = 0 if t in ok else run + 1
        lost_run = max(lost_run, run)
    longest = gaps[0][0] if gaps else 0.0
    return {
        "sent": len(sent_times),
        "received": len(ok_times),
        "lost": len(sent_times) - len(ok_times),
        "max_gap_ms": round(max(longest, interval) * 1000, 1),
        "max_lost_run": lost_run,
        "top_gaps": [[round(a, 3), round(b, 3), round(g * 1000, 1)] for g, a, b in gaps[:3] if g > interval * 1.5],
        "start": round(start, 3),
        "end": round(end, 3),
    }


def checksum(data):
    if len(data) % 2:
        data += b"\0"
    s = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    s = (s >> 16) + (s & 0xFFFF)
    s += s >> 16
    return ~s & 0xFFFF


def icmp(args):
    sock = socket.socket(socket.AF_INET, socket.SOCK_RAW, socket.IPPROTO_ICMP)
    target = socket.gethostbyname(args.target)
    ident = os.getpid() & 0xFFFF
    sent = {}  # seq -> send time
    times = []
    ok = set()
    start = time.time()
    end = start + args.duration
    nxt = start
    seq = 0
    while True:
        now = time.time()
        if now >= end + args.timeout:
            break
        if nxt <= now < end:
            hdr = struct.pack("!BBHHH", 8, 0, 0, ident, seq & 0xFFFF)
            payload = struct.pack("!d", now) + b"sn" * 24
            pkt = struct.pack("!BBHHH", 8, 0, checksum(hdr + payload), ident, seq & 0xFFFF) + payload
            try:
                sock.sendto(pkt, (target, 0))
            except OSError:
                pass  # no route during a fault counts as loss
            sent[seq & 0xFFFF] = now
            times.append(now)
            seq += 1
            nxt += args.interval
            continue
        deadline = nxt if nxt < end else end + args.timeout
        r, _, _ = select.select([sock], [], [], max(0.0, deadline - time.time()))
        if not r:
            continue
        data, addr = sock.recvfrom(2048)
        ihl = (data[0] & 0x0F) * 4
        typ, _, _, rid, rseq = struct.unpack("!BBHHH", data[ihl:ihl + 8])
        if typ == 0 and rid == ident and addr[0] == target and rseq in sent:
            t = sent[rseq]
            if time.time() - t <= args.timeout:
                ok.add(t)
    res = gap_summary(times, sorted(ok), args.interval, start, end)
    res.update(probe="icmp", target=args.target)
    return res


def tcp(args):
    sent, ok = [], []
    start = time.time()
    end = start + args.duration
    nxt = start
    while time.time() < end:
        now = time.time()
        if now < nxt:
            time.sleep(nxt - now)
            continue
        t = time.time()
        sent.append(t)
        try:
            with socket.create_connection((args.host, args.port), timeout=args.timeout):
                ok.append(t)
        except OSError:
            pass
        nxt = max(nxt + args.interval, time.time())
    res = gap_summary(sent, ok, args.interval, start, end)
    res.update(probe="tcp", target="%s:%d" % (args.host, args.port))
    return res


SEQ = re.compile(r"(?:icmp_seq|seq)=(\d+)")


def pingout_lines(lines, interval):
    """Longest gap from ping output: missing icmp_seq numbers between answers."""
    seqs = sorted({int(m.group(1)) for line in lines if " bytes from " in line for m in [SEQ.search(line)] if m})
    if not seqs:
        return {"received": 0, "max_gap_ms": None, "max_lost_run": None}
    run = max([b - a - 1 for a, b in zip(seqs, seqs[1:])] or [0])
    return {
        "received": len(seqs),
        "first_seq": seqs[0],
        "last_seq": seqs[-1],
        "lost": seqs[-1] - seqs[0] + 1 - len(seqs),
        "max_lost_run": run,
        "max_gap_ms": round((run + 1) * interval * 1000, 1),
    }


def pingout(args):
    start = time.time()
    try:
        out = subprocess.run(args.cmd, capture_output=True, text=True, timeout=args.duration + 30).stdout
    except subprocess.TimeoutExpired as e:
        out = e.stdout.decode() if isinstance(e.stdout, bytes) else (e.stdout or "")
    res = pingout_lines(out.splitlines(), args.interval)
    res.update(probe="pingout", cmd=" ".join(args.cmd), start=round(start, 3), end=round(time.time(), 3))
    return res


ARP = re.compile(r"^(\d+\.\d+) (\S+) > (\S+), .*?(Request who-has (\S+) tell (\S+)|Reply (\S+) is-at (\S+))")


def garp_lines(lines):
    """Gratuitous ARPs (request with sender = target, or a broadcast reply) from tcpdump -e -tt -n."""
    events = []
    for line in lines:
        m = ARP.search(line)
        if not m:
            continue
        ts, src, dst = float(m.group(1)), m.group(2), m.group(3).rstrip(",")
        if m.group(5):
            if m.group(5) == m.group(6).rstrip(","):
                events.append({"ts": ts, "ip": m.group(5), "mac": src, "op": "request"})
        elif dst == "ff:ff:ff:ff:ff:ff":
            events.append({"ts": ts, "ip": m.group(7), "mac": m.group(8).rstrip(","), "op": "reply"})
    by_ip = {}
    for e in events:
        by_ip.setdefault(e["ip"], set()).add(e["mac"])
    return {
        "count": len(events),
        "first_ts": events[0]["ts"] if events else None,
        "by_ip": {ip: sorted(macs) for ip, macs in sorted(by_ip.items())},
        "events": events[:200],
    }


def garp(args):
    start = time.time()
    try:
        out = subprocess.run(["tcpdump", "-l", "-n", "-e", "-tt", "-i", args.iface, "arp"],
                             capture_output=True, text=True, timeout=args.duration).stdout
    except subprocess.TimeoutExpired as e:
        out = e.stdout.decode() if isinstance(e.stdout, bytes) else (e.stdout or "")
    res = garp_lines(out.splitlines())
    res.update(probe="garp", iface=args.iface, start=round(start, 3), end=round(time.time(), 3))
    return res


def summarize(args):
    probes = []
    for name in args.files:
        with open(name) as f:
            for line in f:
                line = line.strip()
                if line:
                    probes.append(json.loads(line))
    gaps = [p["max_gap_ms"] for p in probes if p.get("max_gap_ms") is not None]
    return {"scenario": args.scenario, "max_gap_ms": max(gaps) if gaps else None, "probes": probes}


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="kind", required=True)

    def common(p):
        p.add_argument("--interval", type=float, default=0.1)
        p.add_argument("--duration", type=float, default=60)
        p.add_argument("--timeout", type=float, default=1.0)
        p.add_argument("--label", default="")
        p.add_argument("--out", default="-")

    p = sub.add_parser("icmp"); common(p); p.add_argument("target")
    p = sub.add_parser("tcp"); common(p); p.add_argument("host"); p.add_argument("port", type=int)
    p = sub.add_parser("pingout"); common(p); p.add_argument("cmd", nargs=argparse.REMAINDER)
    p = sub.add_parser("garp"); common(p); p.add_argument("iface")
    p = sub.add_parser("summarize"); p.add_argument("--scenario", required=True); p.add_argument("--out", default="-")
    p.add_argument("files", nargs="+")
    args = ap.parse_args(argv)
    if args.kind == "pingout" and args.cmd and args.cmd[0] == "--":
        args.cmd = args.cmd[1:]
    res = {"icmp": icmp, "tcp": tcp, "pingout": pingout, "garp": garp, "summarize": summarize}[args.kind](args)
    if getattr(args, "label", ""):
        res["label"] = args.label
    line = json.dumps(res, sort_keys=True)
    if args.out == "-":
        print(line)
    else:
        with open(args.out, "a") as f:
            f.write(line + "\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
