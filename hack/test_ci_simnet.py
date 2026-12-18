"""Static and unit tests of the simulated switch fabric harness (hack/lab/simnet).

switch.sh and host.sh run against a stateful fake of ip, bridge, tc, docker, modprobe, nft, iptables
and friends (hack/lab/simnet/fake_tools.py), so the tests can check that `down` removes everything
`up` made, after faults and heals too, and that the network snapshot comparison agrees.
"""

import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SIMNET = ROOT / "hack" / "lab" / "simnet"
TOOLS = ["ip", "bridge", "tc", "docker", "nft", "iptables", "modprobe", "lsmod", "systemctl", "tcpdump", "sysctl"]


def load(name, path):
    # No bytecode cache next to the harness: simnet.sh copies hack/lab/simnet to the machines.
    keep, sys.dont_write_bytecode = sys.dont_write_bytecode, True
    try:
        spec = importlib.util.spec_from_file_location(name, path)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    finally:
        sys.dont_write_bytecode = keep
    return mod


fake = load("simnet_fake_tools", SIMNET / "fake_tools.py")
probe = load("simnet_probe", SIMNET / "probe" / "probe.py")


class Machine:
    """A temporary machine: fake tools on PATH, a fake kernel state, a copy of the harness."""

    def __init__(self, testcase, modules=("vxlan", "bridge"), **env):
        self.dir = Path(tempfile.mkdtemp(prefix="simnet-test-"))
        testcase.addCleanup(shutil.rmtree, self.dir, True)
        self.bin = self.dir / "bin"
        self.bin.mkdir()
        wrapper = self.bin / "fake_tools"
        # The module is copied next to the wrapper, so its bytecode cache stays in the temporary dir.
        shutil.copy(SIMNET / "fake_tools.py", self.bin / "fake_tools.py")
        wrapper.write_text("#!%s -SE\nimport sys; sys.path.insert(0, %r)\nimport fake_tools; fake_tools.main()\n" % (sys.executable, str(self.bin)))
        wrapper.chmod(0o755)
        for t in TOOLS:
            (self.bin / t).symlink_to("fake_tools")
        self.state = self.dir / "fake.json"
        st = fake.initial(modules)
        self.state.write_text(json.dumps(st))
        self.lib = self.dir / "lib"
        shutil.copytree(SIMNET, self.lib, ignore=shutil.ignore_patterns("__pycache__"))
        self.units = self.dir / "units"
        self.units.mkdir()
        self.env = dict(os.environ)
        self.env.update(
            PATH="%s:%s" % (self.bin, os.environ["PATH"]),
            FAKE_STATE=str(self.state),
            SN_STATE=str(self.dir / "simnet.state"),
            SN_VARDIR=str(self.dir / "var"),
            SN_LIBDIR=str(self.lib),
            SN_UNIT_DIR=str(self.units),
            SN_RUN=str(self.dir / "run"),
        )
        self.env.pop("FAKE_NS", None)
        self.env.update({k: str(v) for k, v in env.items()})
        self.initial = self.snapshot()

    def run(self, script, *args, ok=True, stdin=None):
        r = subprocess.run(["bash", str(self.lib / script), *args], env=self.env, capture_output=True, text=True, input=stdin, timeout=600)
        if ok:
            assert r.returncode == 0, "%s %s rc=%d\n%s\n--- fake log tail:\n%s" % (
                script, " ".join(args), r.returncode, r.stderr[-3000:], "\n".join(self.fake()["log"][-25:]))
        return r

    def fake(self):
        return json.loads(self.state.read_text())

    def snapshot(self):
        st = self.fake()
        names = {v: k for k, v in st["names"].items()}
        def named(k):
            n, rest = k.split("/", 1)
            return "%s/%s" % (names.get(n, n), rest)
        return {
            "links": sorted(named(k) for k in st["links"]),
            "netns": sorted(st["names"]),
            "live_netns": sorted(names.get(n, n) for n in st["netns"]),
            "fou": st["fou"],
            "modules": sorted(st["modules"]),
            "sysctl": st.get("sysctl", {}),
            "containers": sorted(st["containers"]),
            "images": sorted(st["images"]),
            "iptables": st["iptables"],
            "nft": {k: v for k, v in st["nft"].items() if v},
            "routes": st["routes"],
            "addrs": st["addrs"],
            "qdiscs": st["qdiscs"],
            "units": st["units"],
        }


def switch_env(**extra):
    # One host with one bond keeps the fake (one process per command) fast; the mode L test uses more.
    env = dict(SN_HOSTS="h0", SN_HOST_IPS="10.0.0.11", SN_SWITCH_IP="10.0.0.10", SN_LAYOUT="one")
    env.update(extra)
    return env


def host_env(**extra):
    env = dict(SN_IDX=1, SN_SELF="10.0.0.12", SN_SWITCH_IP="10.0.0.10", SN_ENV=str(SIMNET / "topo.env"))
    env.update(extra)
    return env


class SwitchTest(unittest.TestCase):
    def up_down(self, m):
        m.run("switch.sh", "up")
        mid = m.snapshot()
        self.assertNotEqual(mid["links"], m.initial["links"])
        m.run("switch.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)
        self.assertFalse((m.dir / "var").exists(), "the snapshot is removed when the network matches")
        self.assertFalse((m.dir / "simnet.state").exists())
        return mid

    def test_mode_l_up_creates_the_fabric_and_down_removes_all_of_it(self):
        m = Machine(self, **switch_env(SN_MODE="L", SN_LAYOUT="two", SN_CABLE="gre", SN_HOSTS="h0 h1", SN_HOST_IPS="10.0.0.11 10.0.0.12"))
        mid = self.up_down(m)
        self.assertEqual(mid["containers"], ["sn-spine", "sn-tora-rt", "sn-torb-rt"])
        self.assertEqual(mid["netns"], ["sn-ext", "sn-spine", "sn-tora-rt", "sn-torb-rt", "sn-tors"])
        root = [k.split("/", 1)[1] for k in mid["links"] if k.startswith("root/")]
        # 2 hosts x 4 cables and the 2 cables of the external peer on h0, a tunnel and a patch veth each
        self.assertEqual(len([n for n in root if n.startswith("sn-g")]), 10)
        self.assertEqual(len([n for n in root if n.startswith("sn-w")]), 10)
        self.assertEqual(mid["fou"], ["7900"])
        for mod in ("fou", "ip_gre", "bonding", "8021q", "macvlan"):
            self.assertIn(mod, mid["modules"])
        st = m.fake()
        log = "\n".join(st["log"])
        self.assertIn("type gretap local 10.0.0.10 remote 10.0.0.12 key 1013 ignore-df nopmtudisc encap fou", log)
        self.assertIn("type bond mode 802.3ad lacp_rate fast", log)
        self.assertNotIn("sn_nat", log, "egress is off by default")

    def test_mode_i_one_bond_vxlan_with_egress_is_removed_exactly(self):
        m = Machine(self, **switch_env(SN_MODE="I", SN_LAYOUT="one", SN_CABLE="vxlan", SN_EGRESS=1))
        mid = self.up_down(m)
        self.assertIn("sn-tora", mid["netns"])
        self.assertIn("sn-torb", mid["netns"])
        self.assertNotIn("sn-tors", mid["netns"])
        self.assertTrue(any("sn-egress" in r for r in mid["iptables"]["filter"]))
        self.assertTrue(any("MASQUERADE" in r for r in mid["iptables"]["nat"]))
        log = "\n".join(m.fake()["log"])
        self.assertIn("type vxlan id 1001 local 10.0.0.10 remote 10.0.0.11 dstport 4791", log)
        self.assertIn("mtu 1450", log)

    def test_up_is_idempotent(self):
        m = Machine(self, **switch_env())
        m.run("switch.sh", "up")
        first = m.snapshot()
        m.run("switch.sh", "up")
        self.assertEqual(m.snapshot(), first)
        m.run("switch.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)

    def test_faults_heal_and_down_leave_nothing_behind(self):
        m = Machine(self, **switch_env(SN_MODE="I"))
        m.run("switch.sh", "up")
        before = m.snapshot()
        vlans = m.fake()["vlans"]
        m.run("switch.sh", "fault", "silent", "0", "a0")
        m.run("switch.sh", "fault", "netem", "0", "all", "loss", "1%", "delay", "5ms", "1ms")
        m.run("switch.sh", "fault", "storm", "100")
        m.run("switch.sh", "fault", "garp-ignore", "172.31.10.250")
        m.run("switch.sh", "fault", "bfd-drop", "A", "100.65.0.11")
        m.run("switch.sh", "fault", "vlan-del", "0", "0", "10")
        m.run("switch.sh", "fault", "mtu", "0", "0", "1500")
        m.run("switch.sh", "fault", "tor-down", "A")
        st = m.fake()
        self.assertEqual(st["containers"]["sn-tora-rt"]["state"], "exited")
        self.assertNotIn("sn-tora-rt", st["names"])
        self.assertIn("sch_netem", st["modules"])
        m.run("switch.sh", "heal")
        healed = m.snapshot()
        self.assertEqual(healed["qdiscs"], before["qdiscs"], "heal removes netem and policers")
        self.assertEqual(sorted(healed["links"]), sorted(before["links"]), "heal rebuilds the ToR-A router links")
        self.assertEqual(m.fake()["vlans"], vlans, "heal restores the VLANs of the ports")
        self.assertEqual(healed["nft"], before["nft"])
        m.run("switch.sh", "check", ok=False)  # loads ib_core through tcpdump
        self.assertIn("ib_core", m.fake()["modules"])
        m.run("switch.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)

    def test_heal_restores_the_vlans_of_a_port(self):
        m = Machine(self, **switch_env(SN_MODE="I", SN_LAYOUT="two"))
        m.run("switch.sh", "up")
        vlans = m.fake()["vlans"]
        m.run("switch.sh", "fault", "vlan-del", "0", "1", "100")
        m.run("switch.sh", "fault", "pvid", "0", "0", "100")
        self.assertNotEqual(m.fake()["vlans"], vlans)
        m.run("switch.sh", "heal")
        self.assertEqual(m.fake()["vlans"], vlans)
        port = [v for k, v in vlans.items() if k.endswith("/sn-p0a1")][0]
        self.assertEqual(port, [[30, False], [100, False], [200, False]])

    def test_external_peer_cables_end_on_access_ports_of_tor_a(self):
        for mode, ns in (("L", "sn-tors"), ("I", "sn-tora")):
            m = Machine(self, **switch_env(SN_MODE=mode, SN_LAYOUT="two"))
            m.run("switch.sh", "up")
            st = m.fake()
            nsid = st["names"][ns]
            self.assertEqual(st["vlans"]["%s/sn-p0x1" % nsid], [[100, True]], mode)
            self.assertEqual(st["vlans"]["%s/sn-p0x2" % nsid], [[200, True]], mode)
            log = "\n".join(st["log"])
            self.assertIn("ip link add sn-g0x1 type gretap local 10.0.0.10 remote 10.0.0.11 key 1005 ", log)
            self.assertIn("ip link add sn-g0x2 type gretap local 10.0.0.10 remote 10.0.0.11 key 1006 ", log)
            m.run("switch.sh", "fault", "tor-down", "A")
            m.run("switch.sh", "heal")
            self.assertEqual(m.fake()["vlans"]["%s/sn-p0x1" % nsid], [[100, True]], "heal keeps the access port")
            m.run("switch.sh", "down")
            self.assertEqual(m.snapshot(), m.initial)

    def test_no_external_peer_when_unset(self):
        m = Machine(self, **switch_env(SN_EXT_PEER=""))
        mid = self.up_down(m)
        self.assertFalse([k for k in mid["links"] if "x1" in k or "x2" in k])

    def test_down_reports_a_difference_it_cannot_undo(self):
        m = Machine(self, **switch_env())
        m.run("switch.sh", "up")
        subprocess.run(["ip", "link", "add", "other0", "type", "dummy"], env=m.env, check=True)
        r = m.run("switch.sh", "down", ok=False)
        self.assertEqual(r.returncode, 3)
        self.assertIn("+link other0", r.stderr)
        self.assertTrue((m.dir / "var" / "before.snap").exists())

    def test_frr_configs_render_completely(self):
        m = Machine(self, **switch_env())
        a = m.run("switch.sh", "render", "sn-tora-rt").stdout
        b = m.run("switch.sh", "render", "sn-torb-rt").stdout
        s = m.run("switch.sh", "render", "sn-spine").stdout
        for conf in (a, b, s):
            self.assertNotRegex(conf, r"@[A-Z_]+@")
        self.assertIn("vrrp 10 priority 200", a)
        self.assertIn("vrrp 10 priority 100", b)
        self.assertIn("vrrp 100 ip 192.0.2.1", a)
        self.assertIn("router bgp 65101", a)
        self.assertIn("neighbor 10.255.0.3 peer-group SPINE", b)
        self.assertIn("bgp listen range 100.65.0.0/24 peer-group HOSTS", a)
        self.assertIn("neighbor HOSTS remote-as 65010", a)
        self.assertIn("maximum-paths 2", s)
        self.assertIn("neighbor TORS bfd", s)


class HostTest(unittest.TestCase):
    def test_host_up_down_restores_the_network_unit_and_files(self):
        m = Machine(self, **host_env(SN_MODE="L", SN_LAYOUT="two", SN_ROUTE="fabric", SN_PERSIST=1))
        m.run("host.sh", "up")
        mid = m.snapshot()
        names = [k.split("/", 1)[1] for k in mid["links"]]
        for n in ("bond0", "bond1", "bond0.10", "sn-a0", "sn-wa0", "sn-ga0", "sn-b1"):
            self.assertIn(n, names)
        self.assertIn("default via 172.31.10.1 dev bond0.10 metric 50", mid["routes"]["root"])
        self.assertEqual(mid["units"], ["sn-host.service"])
        unit = (m.units / "sn-host.service").read_text()
        self.assertIn("ExecStart=%s/host.sh boot" % m.lib, unit)
        self.assertIn("Before=k0scontroller.service", unit)
        m.run("host.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)
        self.assertFalse((m.units / "sn-host.service").exists())
        self.assertFalse(m.lib.exists(), "down removes the copied harness")

    def test_host_keeps_the_fallback_tunnels_out_of_new_namespaces(self):
        m = Machine(self, **host_env(SN_PERSIST=0))
        m.run("host.sh", "up")
        self.assertEqual(m.fake()["sysctl"]["net.core.fb_tunnels_only_for_init_net"], "1",
                         "with ip_gre loaded a pod would see gre0, gretap0 and erspan0")
        m.run("host.sh", "heal")
        m.run("host.sh", "up")
        m.run("host.sh", "down")
        self.assertEqual(m.snapshot(), m.initial, "down puts the old value back")

    def test_oob_route_mode_keeps_the_default_route(self):
        m = Machine(self, **host_env(SN_LAYOUT="one", SN_MODE="I", SN_ROUTE="oob", SN_PERSIST=0))
        m.run("host.sh", "up")
        routes = m.snapshot()["routes"]["root"]
        self.assertIn("default via 10.0.0.1 dev enp1s0 proto dhcp metric 100", routes)
        self.assertIn("198.51.100.0/24 via 172.31.10.1 dev bond0.10", routes)
        self.assertFalse(any(r.startswith("default via 172.31") for r in routes))
        names = [k.split("/", 1)[1] for k in m.snapshot()["links"]]
        self.assertNotIn("bond1", names)
        self.assertIn("mode active-backup miimon 100 primary_reselect failure num_grat_arp 3 num_unsol_na 3",
                      "\n".join(m.fake()["log"]))
        m.run("host.sh", "fault", "netem", "a0", "loss", "5%")
        m.run("host.sh", "heal")
        m.run("host.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)

    def test_host_refuses_a_bond_it_did_not_make(self):
        m = Machine(self, **host_env())
        subprocess.run(["ip", "link", "add", "bond0", "type", "bond"], env=m.env, check=True)
        r = m.run("host.sh", "up", ok=False)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("bond0 exists and was not made by simnet", r.stderr)
        m.run("host.sh", "down")
        names = [k.split("/", 1)[1] for k in m.snapshot()["links"]]
        self.assertIn("bond0", names, "down never removes a bond it did not make")
        self.assertFalse([n for n in names if n.startswith("sn-")])

    def test_external_peer_has_the_names_of_the_tenant_suite_and_goes_away(self):
        m = Machine(self, **host_env(SN_IDX=0, SN_SELF="10.0.0.11", SN_EXT_PEER=0, SN_PERSIST=0))
        m.run("host.sh", "up")
        mid = m.snapshot()
        self.assertIn("bdrext", mid["netns"])
        names = [k.split("/", 1)[1] for k in mid["links"]]
        for n in ("bdrpub0", "bdrsvc0", "bdrpub0p", "bdrsvc0p", "sn-gx1", "sn-gx2"):
            self.assertIn(n, names)
        nsid = m.fake()["names"]["bdrext"]
        self.assertIn("192.0.2.250/24", m.fake()["addrs"]["%s/bdrpub0p" % nsid])
        self.assertIn("203.0.112.250/22", m.fake()["addrs"]["%s/bdrsvc0p" % nsid])
        log = "\n".join(m.fake()["log"])
        self.assertIn("ip link add sn-gx1 type gretap local 10.0.0.11 remote 10.0.0.10 key 1005 ", log)
        self.assertIn("mirred egress redirect dev bdrpub0", log)
        m.run("host.sh", "heal")
        self.assertEqual(m.snapshot(), mid, "heal converges to the same external peer")
        m.run("host.sh", "down")
        self.assertEqual(m.snapshot(), m.initial)

    def test_host_refuses_an_external_peer_it_did_not_make(self):
        m = Machine(self, **host_env(SN_IDX=0, SN_SELF="10.0.0.11", SN_EXT_PEER=0, SN_PERSIST=0))
        subprocess.run(["ip", "netns", "add", "bdrext"], env=m.env, check=True)
        r = m.run("host.sh", "up", ok=False)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("netns bdrext exists and was not made by simnet", r.stderr)
        m.run("host.sh", "down")
        self.assertIn("bdrext", m.snapshot()["netns"], "down never removes a netns it did not make")

    def test_cable_keys_match_on_both_ends(self):
        sw = Machine(self, **switch_env(SN_LAYOUT="two", SN_HOSTS="h0 h1", SN_HOST_IPS="10.0.0.11 10.0.0.12"))
        sw.run("switch.sh", "up")
        h = Machine(self, **host_env(SN_IDX=1, SN_SELF="10.0.0.12", SN_LAYOUT="two"))
        h.run("host.sh", "up")
        swlog = "\n".join(sw.fake()["log"])
        hlog = "\n".join(h.fake()["log"])
        for c, key in (("a0", 1011), ("b0", 1012), ("a1", 1013), ("b1", 1014)):
            self.assertIn("ip link add sn-g1%s type gretap local 10.0.0.10 remote 10.0.0.12 key %d " % (c, key), swlog)
            self.assertIn("ip link add sn-g%s type gretap local 10.0.0.12 remote 10.0.0.10 key %d " % (c, key), hlog)


class ProbeTest(unittest.TestCase):
    def test_gap_is_the_longest_time_between_answers(self):
        sent = [i * 0.1 for i in range(100)]
        ok = [t for t in sent if not 2.0 <= t < 3.5]
        r = probe.gap_summary(sent, ok, 0.1, 0.0, 10.0)
        self.assertEqual(r["lost"], 15)
        self.assertEqual(r["max_lost_run"], 15)
        self.assertAlmostEqual(r["max_gap_ms"], 1600.0, places=0)
        self.assertEqual(len(r["top_gaps"]), 1)

    def test_no_loss_gives_the_interval(self):
        sent = [i * 0.1 for i in range(50)]
        r = probe.gap_summary(sent, sent, 0.1, 0.0, 4.95)
        self.assertLessEqual(r["max_gap_ms"], 100.1)
        self.assertEqual(r["lost"], 0)

    def test_pingout_counts_missing_sequence_numbers(self):
        lines = ["64 bytes from 10.0.0.1: icmp_seq=%d ttl=64 time=0.5 ms" % i for i in range(1, 50) if not 10 <= i < 22]
        lines += ["64 bytes from 10.0.0.1: seq=60 ttl=64 time=0.5 ms"]  # busybox
        r = probe.pingout_lines(lines, 0.1)
        self.assertEqual(r["max_lost_run"], 12)
        self.assertAlmostEqual(r["max_gap_ms"], 1300.0)
        self.assertEqual(r["last_seq"], 60)

    def test_garp_parser_finds_gratuitous_requests_and_broadcast_replies(self):
        lines = [
            "1797370000.100000 02:53:00:00:00:00 > ff:ff:ff:ff:ff:ff, ethertype ARP (0x0806), length 42: Request who-has 172.31.10.250 tell 172.31.10.250, length 28",
            "1797370000.200000 02:53:00:01:00:00 > ff:ff:ff:ff:ff:ff, ethertype ARP (0x0806), length 42: Request who-has 172.31.10.2 tell 172.31.10.12, length 28",
            "1797370000.300000 0a:00:00:00:00:01 > ff:ff:ff:ff:ff:ff, ethertype ARP (0x0806), length 42: Reply 192.0.2.10 is-at 0a:00:00:00:00:01, length 28",
            "1797370000.400000 0a:00:00:00:00:02 > 02:53:00:01:00:00, ethertype ARP (0x0806), length 42: Reply 192.0.2.11 is-at 0a:00:00:00:00:02, length 28",
        ]
        r = probe.garp_lines(lines)
        self.assertEqual(r["count"], 2)
        self.assertEqual(r["first_ts"], 1797370000.1)
        self.assertEqual(r["by_ip"], {"172.31.10.250": ["02:53:00:00:00:00"], "192.0.2.10": ["0a:00:00:00:00:01"]})


class StaticTest(unittest.TestCase):
    SCRIPTS = ["lib.sh", "drv.sh", "switch.sh", "host.sh", "fault.sh", "simnet.sh", "s1.sh", "topo.env"]

    def test_scripts_parse_and_entry_points_are_executable(self):
        for s in self.SCRIPTS:
            r = subprocess.run(["bash", "-n", str(SIMNET / s)], capture_output=True, text=True)
            self.assertEqual(r.returncode, 0, "%s: %s" % (s, r.stderr))
        for s in ("switch.sh", "host.sh", "fault.sh", "simnet.sh", "s1.sh", "probe/probe.py", "probe/xfer.py"):
            self.assertTrue(os.access(SIMNET / s, os.X_OK), s)

    @unittest.skipUnless(shutil.which("shellcheck"), "shellcheck not installed")
    def test_shellcheck_clean(self):
        r = subprocess.run(["shellcheck", "-x", *self.SCRIPTS], cwd=SIMNET, capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stdout)

    def test_every_object_name_has_the_sn_prefix(self):
        for s in ("switch.sh", "host.sh"):
            text = (SIMNET / s).read_text()
            for m in re.finditer(r'link add "?([A-Za-z0-9$_.{}-]+)', text):
                name = m.group(1).strip('"')
                if name in ("link",) or name.startswith("$"):
                    continue
                if name in ("bdrpub0", "bdrsvc0"):  # names of the e2e tenant suite (hack/e2e/lib.sh)
                    continue
                self.assertTrue(name.startswith("sn-"), "%s: link %s" % (s, name))
        self.assertIn("sn-tora-rt", (SIMNET / "switch.sh").read_text())

    def test_s1_lists_every_scenario_of_the_design(self):
        r = subprocess.run(["bash", str(SIMNET / "s1.sh"), "list"], capture_output=True, text=True, env=dict(os.environ, SN_SSH="false"))
        self.assertEqual(r.returncode, 0, r.stderr)
        ids = re.findall(r"^(S1-\d\d) ", r.stdout, re.M)
        want = ["S1-%02d" % i for i in [0, 1, 2, *range(10, 18), *range(20, 30), *range(30, 35), *range(40, 45), 50]]
        self.assertEqual(ids, want)

    def test_s1_00_runs_before_any_install(self):
        # S1-00 is the fabric check after simnet up: it must not wait for Ready nodes and Ceph.
        out = Path(tempfile.mkdtemp(prefix="simnet-s1-"))
        self.addCleanup(shutil.rmtree, out, True)
        env = dict(os.environ, SN_SSH="true", SN_S1_OUT=str(out))
        r = subprocess.run(["bash", str(SIMNET / "s1.sh"), "run", "S1-00"], capture_output=True, text=True, env=env, timeout=60)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertRegex((out / "results.tsv").read_text(), r"^S1-00\tPASS\t")

    def test_harness_is_outside_the_release_pins(self):
        for p in (ROOT / "hack").glob("release_*.py"):
            self.assertNotIn("hack/lab/simnet", p.read_text(), p.name)
            self.assertNotIn("test_ci_simnet", p.read_text(), p.name)

    def test_cluster_template_names_the_simulated_interfaces(self):
        t = (SIMNET / "cluster.yaml.tmpl").read_text()
        self.assertIn("vip: 172.31.10.250", t)
        self.assertIn("managementInterface: ${MGMT_IF}", t)
        self.assertNotIn("podMTU", t.split("apiVersion", 1)[1])
        self.assertEqual(t.count("providerName: public"), 3)


if __name__ == "__main__":
    unittest.main()
