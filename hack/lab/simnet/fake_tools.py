"""Test double of the commands the simulated-fabric scripts run (ip, bridge, tc, docker, modprobe, lsmod,
sysctl, systemctl, nft, iptables, tcpdump), used by hack/test_ci_simnet.py through symlinks on PATH.

It keeps a model of network namespaces, links, addresses, routes, fou ports, qdiscs, VLANs,
containers, images, modules, nft tables and iptables rules in the JSON file $FAKE_STATE, so a test
can check that `down` removes everything `up` made. A netns lives while a name, a running container
or a link in another netns refers to it; deleting it deletes its links and their veth peers, as the
kernel does. tc netem and tcpdump load their modules implicitly, as on a real host.
"""

import json
import os
import sys

ROOT = "root"


def load():
    with open(os.environ["FAKE_STATE"]) as f:
        return json.load(f)


def save(st):
    tmp = os.environ["FAKE_STATE"] + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, os.environ["FAKE_STATE"])


def initial(modules=("vxlan", "bridge")):
    return {
        "seq": 100,
        "netns": {ROOT: {}},
        "names": {},
        "links": {"root/lo": {"kind": "lo", "up": True, "mtu": 65536}, "root/enp1s0": {"kind": "phys", "up": True, "mtu": 1500}},
        "addrs": {"root/enp1s0": ["10.0.0.11/24"]},
        "routes": {ROOT: ["default via 10.0.0.1 dev enp1s0 proto dhcp metric 100", "10.0.0.0/24 dev enp1s0 proto kernel scope link src 10.0.0.11"]},
        "fou": [],
        "qdiscs": {},
        "filters": {},
        "vlans": {},
        "containers": {},
        "images": ["quay.io/frrouting/frr:10.7.0"],
        "modules": sorted(modules),
        "nft": {ROOT: []},
        "iptables": {"filter": ["-N DOCKER-USER", "-A DOCKER-USER -j RETURN"], "nat": ["-N POSTROUTING"]},
        "units": [],
        "sysctl": {"net.core.fb_tunnels_only_for_init_net": "0"},
        "log": [],
    }


class Fail(Exception):
    def __init__(self, msg, code=1):
        super().__init__(msg)
        self.code = code


def nsid(st, name):
    if name in (None, "-", ""):
        return ROOT
    if name not in st["names"]:
        raise Fail('Cannot open network namespace "%s": No such file or directory' % name)
    return st["names"][name]


def key(ns, name):
    return "%s/%s" % (ns, name)


def link(st, ns, name):
    k = key(ns, name)
    if k not in st["links"]:
        raise Fail('Device "%s" does not exist.' % name)
    return k


def new_ns(st):
    st["seq"] += 1
    n = "ns%d" % st["seq"]
    st["netns"][n] = {}
    st["nft"][n] = []
    st["links"][key(n, "lo")] = {"kind": "lo", "up": False, "mtu": 65536}
    return n


def del_link(st, k):
    if k not in st["links"]:
        return
    l = st["links"].pop(k)
    st["addrs"].pop(k, None)
    st["qdiscs"].pop(k, None)
    st["filters"].pop(k, None)
    st["vlans"].pop(k, None)
    for other, v in list(st["links"].items()):
        if v.get("master") == k:
            v["master"] = None
        if v.get("parent") == k:
            del_link(st, other)
    if l.get("peer"):
        del_link(st, l["peer"])
    gc(st)


def ns_alive(st, n):
    if n == ROOT:
        return True
    if n in st["names"].values():
        return True
    if any(c["state"] == "running" and c["ns"] == n for c in st["containers"].values()):
        return True
    return False


def gc(st):
    for n in list(st["netns"]):
        if n in st["netns"] and not ns_alive(st, n):
            st["netns"].pop(n)
            st["nft"].pop(n, None)
            st["routes"].pop(n, None)
            for k in [k for k in st["links"] if k.split("/", 1)[0] == n]:
                del_link(st, k)


# ---------------------------------------------------------------------------- ip
def ip(st, argv):
    ns = os.environ.get("FAKE_NS")
    opts = set()
    while argv and argv[0].startswith("-"):
        a = argv.pop(0)
        if a == "-n":
            ns = argv.pop(0)
        else:
            opts.add(a)
    obj, rest = argv[0], argv[1:]
    if obj in ("netns",):
        return ip_netns(st, rest)
    n = nsid(st, ns)
    if obj in ("link", "l"):
        return ip_link(st, n, rest, opts)
    if obj in ("addr", "a", "address"):
        return ip_addr(st, n, rest)
    if obj in ("route", "r"):
        return ip_route(st, n, rest)
    if obj == "rule":
        return "0:\tfrom all lookup local\n32766:\tfrom all lookup main\n32767:\tfrom all lookup default\n"
    if obj == "neigh":
        return ""
    if obj == "fou":
        if rest[0] == "show":
            return "".join("port %s ipproto 47\n" % p for p in st["fou"])
        port = rest[rest.index("port") + 1]
        if rest[0] == "add":
            if port in st["fou"]:
                raise Fail("RTNETLINK answers: File exists")
            st["fou"].append(port)
        elif rest[0] == "del":
            if port not in st["fou"]:
                raise Fail("RTNETLINK answers: No such file or directory")
            st["fou"].remove(port)
        return ""
    raise Fail("fake ip: unsupported %s" % obj, 2)


def ip_netns(st, rest):
    verb = rest[0]
    if verb == "list":
        return "".join("%s\n" % name for name in sorted(st["names"]))
    if verb == "add":
        if rest[1] in st["names"]:
            raise Fail('Cannot create namespace file "/run/netns/%s": File exists' % rest[1])
        st["names"][rest[1]] = new_ns(st)
        return ""
    if verb in ("del", "delete"):
        if rest[1] not in st["names"]:
            raise Fail('Cannot remove namespace file "/run/netns/%s": No such file or directory' % rest[1])
        st["names"].pop(rest[1])
        gc(st)
        return ""
    if verb == "attach":
        if rest[1] in st["names"]:
            raise Fail("File exists")
        pid = int(rest[2])
        for c in st["containers"].values():
            if c["state"] == "running" and c["pid"] == pid:
                st["names"][rest[1]] = c["ns"]
                return ""
        raise Fail("No such process")
    if verb == "exec":
        name, cmd = rest[1], rest[2:]
        nsid(st, name)
        save(st)
        env = dict(os.environ, FAKE_NS=name)
        os.execvpe(cmd[0], cmd, env)
    raise Fail("fake ip netns: unsupported %s" % verb, 2)


def parse_add(rest):
    spec = {"opts": [], "peer": {}}
    cur = spec
    i = 0
    if rest and rest[0] not in ("link", "name"):
        spec["name"] = rest[0]
        i = 1
    while i < len(rest):
        t = rest[i]
        if t == "peer":
            cur = spec["peer"]
            i += 1
            continue
        if t in ("link", "name", "netns", "address", "mtu") and "type" not in cur:
            cur[t] = rest[i + 1]
            i += 2
            continue
        if t == "type" and cur is spec:
            spec["type"] = rest[i + 1]
            i += 2
            continue
        if cur is spec and "type" in spec:
            spec["opts"].append(t)
        elif t in ("name", "netns", "mtu", "address"):
            cur[t] = rest[i + 1]
            i += 2
            continue
        i += 1
    return spec


def ip_link(st, n, rest, opts):
    verb = rest[0] if rest else "show"
    args = rest[1:]
    if verb == "show":
        name = None
        master = typ = None
        while args:
            a = args.pop(0)
            if a == "dev":
                name = args.pop(0)
            elif a == "master":
                master = args.pop(0)
            elif a == "type":
                typ = args.pop(0)
            else:
                name = a
        if name:
            link(st, n, name)
        out = []
        for i, (k, v) in enumerate(sorted(st["links"].items())):
            kn, nm = k.split("/", 1)
            if kn != n or (name and nm != name) or (typ and v["kind"] != typ):
                continue
            m = v.get("master")
            if master and (not m or m.split("/", 1)[1] != master):
                continue
            flags = "BROADCAST,MULTICAST" + (",UP,LOWER_UP" if v.get("up") else "")
            out.append("%d: %s: <%s> mtu %s %sstate %s\\    link/ether 00:00:00:00:00:00" % (
                i + 1, nm, flags, v.get("mtu", 1500), ("master %s " % m.split("/", 1)[1]) if m else "",
                "UP" if v.get("up") else "DOWN"))
        return "\n".join(out) + ("\n" if out else "")
    if verb == "add":
        spec = parse_add(args)
        name = spec.get("name")
        target = nsid(st, spec["netns"]) if "netns" in spec else n
        k = key(target, name)
        if k in st["links"]:
            raise Fail("RTNETLINK answers: File exists")
        l = {"kind": spec.get("type"), "up": False, "mtu": int(spec.get("mtu", 1500)), "master": None, "opts": spec["opts"]}
        if "link" in spec:
            l["parent"] = link(st, n, spec["link"])
        st["links"][k] = l
        if spec.get("type") == "veth":
            p = spec["peer"]
            pt = nsid(st, p["netns"]) if "netns" in p else n
            pk = key(pt, p["name"])
            if pk in st["links"]:
                del st["links"][k]
                raise Fail("RTNETLINK answers: File exists")
            st["links"][pk] = {"kind": "veth", "up": False, "mtu": int(p.get("mtu", 1500)), "master": None, "peer": k}
            l["peer"] = pk
        return ""
    if verb in ("del", "delete"):
        if args and args[0] == "dev":
            args = args[1:]
        del_link(st, link(st, n, args[0]))
        return ""
    if verb == "set":
        if args and args[0] == "dev":
            args = args[1:]
        k = link(st, n, args[0])
        l = st["links"][k]
        a = args[1:]
        while a:
            t = a.pop(0)
            if t in ("up", "down"):
                l["up"] = t == "up"
            elif t == "mtu":
                l["mtu"] = int(a.pop(0))
            elif t == "master":
                l["master"] = link(st, n, a.pop(0))
            elif t == "nomaster":
                l["master"] = None
            elif t == "address":
                a.pop(0)
            elif t == "netns":
                target = nsid(st, a.pop(0))
                st["links"][key(target, args[0])] = st["links"].pop(k)
            elif t == "type":
                a.clear()
        return ""
    raise Fail("fake ip link: unsupported %s" % verb, 2)


def ip_addr(st, n, rest):
    verb = rest[0] if rest else "show"
    if verb == "show":
        out = []
        for i, (k, addrs) in enumerate(sorted(st["addrs"].items())):
            kn, nm = k.split("/", 1)
            if kn == n:
                out += ["%d: %s    inet %s scope global %s" % (i + 1, nm, a, nm) for a in addrs]
        return "\n".join(out) + ("\n" if out else "")
    addr, dev = rest[1], rest[rest.index("dev") + 1]
    k = link(st, n, dev)
    lst = st["addrs"].setdefault(k, [])
    if verb in ("add", "replace"):
        if addr in lst and verb == "add":
            raise Fail("RTNETLINK answers: File exists")
        if addr not in lst:
            lst.append(addr)
    elif verb == "del":
        lst.remove(addr)
    elif verb == "flush":
        lst.clear()
    return ""


def ip_route(st, n, rest):
    verb = rest[0] if rest else "show"
    routes = st["routes"].setdefault(n, [])
    if verb in ("show", "list"):
        return "".join(r + "\n" for r in routes)
    r = " ".join(rest[1:])
    dst = rest[1]
    if verb == "replace":
        def ident(x):
            w = x.split()
            return (w[0], w[w.index("metric") + 1] if "metric" in w else None)
        routes[:] = [x for x in routes if ident(x) != ident(r)] + [r]
    elif verb == "add":
        if r in routes:
            raise Fail("RTNETLINK answers: File exists")
        routes.append(r)
    elif verb in ("del", "delete"):
        if r not in routes:
            raise Fail("RTNETLINK answers: No such process")
        routes.remove(r)
    return ""


# ---------------------------------------------------------------------------- bridge, tc
def bridge(st, argv):
    ns = os.environ.get("FAKE_NS")
    if argv[0] == "-n":
        ns = argv[1]
        argv = argv[2:]
    n = nsid(st, ns)
    if argv[:2] == ["vlan", "show"]:
        k = link(st, n, argv[argv.index("dev") + 1])
        vids = st["vlans"].get(k, [])
        out = "port              vlan-id  \n"
        for i, (v, pvid) in enumerate(vids):
            out += "%-17s %s%s\n" % (k.split("/", 1)[1] if i == 0 else "", v, " PVID Egress Untagged" if pvid else "")
        return out
    if argv[:2] in (["vlan", "add"], ["vlan", "del"]):
        k = link(st, n, argv[argv.index("dev") + 1])
        vid = int(argv[argv.index("vid") + 1])
        vids = [x for x in st["vlans"].get(k, []) if x[0] != vid]
        if argv[1] == "add":
            vids.append([vid, "pvid" in argv])
        st["vlans"][k] = sorted(vids)
        return ""
    if argv[:2] == ["link", "show"]:
        return ""
    raise Fail("fake bridge: unsupported %s" % argv, 2)


def tc(st, argv):
    ns = os.environ.get("FAKE_NS")
    if argv[0] == "-n":
        ns = argv[1]
        argv = argv[2:]
    n = nsid(st, ns)
    obj, verb = argv[0], argv[1]
    if obj == "qdisc" and verb == "show" and "dev" not in argv:
        out = ""
        for k, qs in sorted(st["qdiscs"].items()):
            if k.split("/", 1)[0] == n:
                out += "".join("qdisc %s 1: dev %s root\n" % (q, k.split("/", 1)[1]) for q in qs)
        return out
    k = link(st, n, argv[argv.index("dev") + 1])
    qs = st["qdiscs"].setdefault(k, [])
    if obj == "qdisc":
        if verb == "show":
            return "".join("qdisc %s 1: dev %s\n" % (q, k.split("/", 1)[1]) for q in qs)
        kind = "clsact" if "clsact" in argv else argv[argv.index("root") + 1] if "root" in argv and argv.index("root") + 1 < len(argv) else "root"
        if verb == "add":
            if kind in qs:
                raise Fail("RTNETLINK answers: File exists")
            qs.append(kind)
        elif verb == "replace":
            if kind == "netem" and "sch_netem" not in st["modules"]:
                st["modules"].append("sch_netem")  # loaded implicitly, as the kernel does
            qs[:] = [q for q in qs if q == "clsact"] + [kind]
        elif verb == "del":
            target = "clsact" if "clsact" in argv else None
            left = [q for q in qs if (q != target if target else q == "clsact")]
            if left == qs:
                if not qs:
                    st["qdiscs"].pop(k, None)
                raise Fail("Error: Cannot delete qdisc with handle of zero.", 2)
            qs[:] = left
            if target == "clsact":
                st["filters"].pop(k, None)
        if not qs:
            st["qdiscs"].pop(k, None)
        return ""
    if obj == "filter":
        fl = st["filters"].setdefault(k, {})
        if "clsact" not in qs:
            raise Fail("Error: Parent Qdisc doesn't exists.", 2)
        if verb == "show":
            return "".join("filter pref %s\n\taction order 1: mirred (Egress Redirect to device %s) stolen\n" % (p, d) for p, d in fl.items())
        pref = argv[argv.index("pref") + 1]
        if verb == "add":
            if pref in fl:
                raise Fail("RTNETLINK answers: File exists", 2)
            fl[pref] = argv[argv.index("dev", argv.index("pref")) + 1] if "redirect" in argv else "police"
        elif verb == "del":
            if pref not in fl:
                raise Fail("Error: Filter with specified priority/protocol not found.", 2)
            fl.pop(pref)
        return ""
    raise Fail("fake tc: unsupported", 2)


# ---------------------------------------------------------------------------- docker
def docker(st, argv):
    cs = st["containers"]
    cmd = argv[0]
    if cmd == "ps":
        flt = argv[argv.index("--filter") + 1] if "--filter" in argv else ""
        fmt = argv[argv.index("--format") + 1]
        out = []
        for name, c in sorted(cs.items()):
            if flt.startswith("name=") and name != flt[len("name=^"):].rstrip("$"):
                continue
            if flt.startswith("label=") and flt[len("label="):] not in c["labels"]:
                continue
            out.append(fmt.replace("{{.State}}", c["state"]).replace("{{.Names}}", name).replace("{{.Status}}", c["state"]))
        return "\n".join(out) + ("\n" if out else "")
    if cmd == "image":
        if argv[2] not in st["images"]:
            raise Fail("Error: No such image")
        return "[]\n"
    if cmd == "pull":
        st["images"].append(argv[-1])
        return ""
    if cmd == "rmi":
        if argv[1] not in st["images"]:
            raise Fail("Error: No such image")
        st["images"].remove(argv[1])
        return ""
    if cmd == "run":
        name = argv[argv.index("--name") + 1]
        if name in cs:
            raise Fail("Conflict")
        labels = [argv[i + 1] for i, a in enumerate(argv) if a == "--label"]
        st["seq"] += 1
        cs[name] = {"state": "running", "pid": st["seq"], "ns": new_ns(st), "labels": labels}
        return "abc\n"
    if cmd == "inspect":
        return "%d\n" % cs[argv[-1]]["pid"]
    if cmd == "start":
        c = cs[argv[1]]
        if c["state"] != "running":
            st["seq"] += 1
            c.update(state="running", pid=st["seq"], ns=new_ns(st))
        return argv[1] + "\n"
    if cmd in ("kill", "stop"):
        cs[argv[-1]]["state"] = "exited"
        cs[argv[-1]]["pid"] = 0
        gc(st)
        return ""
    if cmd == "rm":
        name = argv[-1]
        if name not in cs:
            raise Fail("Error: No such container: %s" % name)
        cs.pop(name)
        gc(st)
        return ""
    if cmd == "exec":
        return "{}\n"
    raise Fail("fake docker: unsupported %s" % cmd, 2)


# ---------------------------------------------------------------------------- the rest
def nft(st, argv):
    n = nsid(st, os.environ.get("FAKE_NS"))
    tables = st["nft"].setdefault(n, [])
    if argv[:2] == ["list", "tables"]:
        return "".join("table %s\n" % t for t in tables)
    if argv[:2] == ["delete", "table"]:
        t = "%s %s" % (argv[2], argv[3])
        if t not in tables:
            raise Fail("Error: No such file or directory")
        tables.remove(t)
        return ""
    if argv == ["-f", "-"]:
        for line in sys.stdin.read().splitlines():
            w = line.split()
            if w[:1] == ["table"] and len(w) >= 3:
                t = "%s %s" % (w[1], w[2])
                if t not in tables:
                    tables.append(t)
            elif w[:2] == ["delete", "table"]:
                tables.remove("%s %s" % (w[2], w[3]))
        return ""
    raise Fail("fake nft: unsupported %s" % argv, 2)


def iptables(st, argv):
    table = "filter"
    if argv[:1] == ["-t"]:
        table, argv = argv[1], argv[2:]
    rules = st["iptables"].setdefault(table, [])
    op, chain, rest = argv[0], argv[1] if len(argv) > 1 else None, argv[2:]
    if op == "-S":
        return "".join(r + "\n" for r in rules if chain is None or r.split()[1] == chain)
    rule = " ".join(["-A", chain] + rest)
    if op == "-C":
        if rule not in rules:
            raise Fail("iptables: Bad rule (does a matching rule exist in that chain?).")
    elif op in ("-I", "-A"):
        rules.append(rule)
    elif op == "-D":
        if rule not in rules:
            raise Fail("iptables: Bad rule.")
        rules.remove(rule)
    return ""


def modprobe(st, argv):
    if argv[0] == "-r":
        for m in argv[1:]:
            if m in st["modules"]:
                st["modules"].remove(m)
        return ""
    if argv[0] not in st["modules"]:
        st["modules"].append(argv[0])
    return ""


def lsmod(st, argv):
    return "Module                  Size  Used by\n" + "".join("%s 1000 0\n" % m for m in sorted(st["modules"]))


def systemctl(st, argv):
    verb = argv[0]
    unit = argv[1] if len(argv) > 1 else None
    if verb == "enable" and unit not in st["units"]:
        st["units"].append(unit)
    elif verb == "disable" and unit in st["units"]:
        st["units"].remove(unit)
    elif verb == "is-enabled":
        if unit not in st["units"]:
            raise Fail("disabled")
        return "enabled\n"
    return ""


def tcpdump(st, argv):
    if "ib_core" not in st["modules"]:
        st["modules"].append("ib_core")  # libpcap loads it when it lists interfaces
    return ""


def sysctl(st, argv):
    """sysctl -n KEY prints the value; -w/-qw KEY=VALUE sets it. Keys the fake does not model read 0."""
    values = st.setdefault("sysctl", {})
    keys = [a for a in argv if not a.startswith("-")]
    if "-n" in argv:
        return "".join("%s\n" % values.get(k, "0") for k in keys)
    for k in keys:
        if "=" in k:
            name, value = k.split("=", 1)
            if name in values:
                values[name] = value
    return ""


TOOLS = {"ip": ip, "bridge": bridge, "tc": tc, "docker": docker, "nft": nft, "iptables": iptables,
         "modprobe": modprobe, "lsmod": lsmod, "systemctl": systemctl, "tcpdump": tcpdump,
         "sysctl": sysctl}


def main():
    tool = os.path.basename(sys.argv[0])
    argv = sys.argv[1:]
    st = load()
    st["log"].append(" ".join([tool] + argv) + ((" [ns %s]" % os.environ["FAKE_NS"]) if os.environ.get("FAKE_NS") else ""))
    try:
        out = TOOLS[tool](st, list(argv))
    except Fail as e:
        st["log"].append("  -> fail: %s" % e)
        save(st)
        sys.stderr.write(str(e) + "\n")
        sys.exit(e.code)
    save(st)
    sys.stdout.write(out or "")


if __name__ == "__main__":
    main()
