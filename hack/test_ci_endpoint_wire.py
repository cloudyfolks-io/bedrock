import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DB_UID = "11111111-1111-1111-1111-111111111111"

MOCK = r"""#!/usr/bin/env python3
import json
import os
import signal
import socket
import sys
import time
from pathlib import Path

tool = Path(sys.argv[0]).name
args = sys.argv[1:]
scratch = Path(os.environ["MOCK_DIR"])
mode = os.environ["MOCK_MODE"]
probe_ran = (scratch / "probe").exists()
db = "db-" + os.environ["DB_UID"]
service = db + "-vip"
node = socket.gethostname().lower()
vip = "203.0.113.129"
endpoint, gate = "10.42.0.20", "10.16.0.81"
gate_uid = "22222222-2222-2222-2222-222222222222"
service_uid = "33333333-3333-3333-3333-333333333333"
ovs_uid = "44444444-4444-4444-4444-444444444444"
endpoint_uid = ("77777777-7777-7777-7777-777777777777" if mode == "replaced" and probe_ran
                else "55555555-5555-5555-5555-555555555555")
gate_container = "a" * 64
endpoint_container = "b" * 64
sandbox_id = "e" * 64 if mode == "sandbox-replaced" and probe_ran else "d" * 64
netns_name = "cni-99999999-9999-9999-9999-999999999999"
fabric_netns = scratch / "run" / "netns" / netns_name
oci_netns = scratch / "var" / "run" / "netns" / netns_name

def emit(value):
    print(json.dumps(value))

if tool == "kubectl":
    assert args[:1] == ["--request-timeout=4s"]
    args = args[1:]
    if args[2:4] == ["get", "pod"]:
        name = args[4]
        is_gate = args[1] == "bedrock-dbaas"
        expected = ["bedrock-dbaas", "gate"] if is_gate else ["acme-web", "endpoint"]
        assert args == ["-n", expected[0], "get", "pod", expected[1], "-o", "json"]
        pod_uid = gate_uid if is_gate else endpoint_uid
        emit({
            "metadata": {"name": name, "namespace": args[1], "uid": pod_uid,
                         "labels": {"app.kubernetes.io/instance": db,
                                    "app.kubernetes.io/component": name}},
            "spec": {"nodeName": "another-node" if mode == "wrong-node" else node,
                     "runtimeClassName": None if is_gate else "kata"},
            "status": {"phase": "Running", "podIP": gate if is_gate else endpoint,
                       "containerStatuses": [{"name": "haproxy",
                                              "containerID": "containerd://" + (gate_container if is_gate else endpoint_container),
                                              "state": {"running": {}}}]},
        })
    elif args == ["-n", "acme-web", "exec", "endpoint", "-c", "haproxy", "--",
                  "ip", "-4", "route", "get", vip]:
        print(f"{vip} via 10.42.0.1 dev eth0 src {endpoint}")
    elif args == ["-n", "bedrock-dbaas", "get", "service", service, "-o", "json"]:
        emit({"metadata": {"uid": service_uid, "annotations": {"kube-vip.io/loadbalancerIPs": vip}}})
    elif args == ["-n", "bedrock-dbaas", "get", "endpointslices",
                  "-l", "kubernetes.io/service-name=" + service, "-o", "json"]:
        target = {"addresses": [gate if mode != "target-ip" else "10.16.0.82"],
                  "conditions": {"ready": mode != "unready"},
                  "targetRef": {"kind": "Pod", "namespace": "bedrock-dbaas", "name": "gate",
                                "uid": service_uid if mode == "target-uid" else gate_uid}}
        emit({"items": [{"metadata": {"uid": "66666666-6666-6666-6666-666666666666",
                                      "labels": {"kubernetes.io/service-name": service},
                                      "ownerReferences": [{"kind": "Service", "name": service,
                                                           "uid": service_uid}]},
                         "addressType": "IPv4", "ports": [{"port": 5432, "protocol": "TCP"}],
                         "endpoints": [target] * (2 if mode == "duplicate-ready" else 1)}]})
    elif args == ["-n", "kube-system", "get", "pods", "-l", "app.kubernetes.io/name=kube-ovn-ovs",
                  "--field-selector", "spec.nodeName=" + node, "-o", "json"]:
        emit({"items": [{"metadata": {"name": "ovs-ovn-test"}, "spec": {"nodeName": node},
                         "status": {"phase": "Running"}}]})
    else:
        assert args[:9] == ["-n", "kube-system", "exec", "ovs-ovn-test", "-c",
                            "openvswitch", "--", "ovs-vsctl", "--timeout=3"]
        args = args[9:]
        if args == ["--format=csv", "--data=bare", "--no-headings", "--columns=_uuid,name,ofport,ifindex",
                    "find", "Interface", "external_ids:iface-id=endpoint.acme-web.default.acme-web.fabric"]:
            ofport = "-1" if mode == "bad-ofport" else "8"
            row = f"{ovs_uid},veth_test,{ofport},27"
            print(row)
            if mode == "duplicate-ovs":
                print(row)
        elif args == ["port-to-br", "veth_test"]:
            print("other-bridge" if mode == "wrong-bridge" else "br-int")
        elif args == ["get", "Interface", ovs_uid, "external_ids:ip"]:
            print(f'"{endpoint}"')
        else:
            assert args == ["get", "Interface", ovs_uid, "external_ids:pod_netns"]
            if mode != "missing-netns":
                path = fabric_netns.with_name("stale") if mode == "stale-netns" else fabric_netns
                print(f'"{path}"')
elif tool == "ip":
    assert args == ["-o", "link", "show", "dev", "veth_test"]
    print("27: veth_test@if12: <BROADCAST,UP,LOWER_UP>")
elif tool == "k0s":
    if args == ["ctr", "--namespace", "k8s.io", "tasks", "ls"]:
        print("TASK PID STATUS")
        print("c" * 64, "1 RUNNING")
        row = f'{gate_container} {os.environ["GATE_PID"]} {"STOPPED" if mode == "stopped" else "RUNNING"}'
        print(row)
        if mode == "duplicate-task":
            print(row)
    elif args == ["ctr", "--namespace", "k8s.io", "containers", "info", endpoint_container]:
        emit({"ID": endpoint_container, "SandboxID": "" if mode == "missing-sandbox-id" else sandbox_id})
    else:
        assert args == ["ctr", "--namespace", "k8s.io", "containers", "info", sandbox_id]
        fabric_netns.parent.mkdir(parents=True, exist_ok=True)
        (scratch / "var").mkdir(exist_ok=True)
        if not (scratch / "var" / "run").is_symlink():
            (scratch / "var" / "run").symlink_to(scratch / "run")
        proc_ns = Path("/proc", os.environ["GATE_PID"], "ns")
        if mode == "unmounted-netns":
            fabric_netns.touch()
        elif not fabric_netns.is_symlink():
            fabric_netns.symlink_to(proc_ns / "net")
        if mode == "stale-netns":
            fabric_netns.with_name("stale").symlink_to(proc_ns / "mnt")
        network = {"type": "network"}
        if mode != "missing-oci-netns":
            network["path"] = str(oci_netns)
        emit({
            "ID": sandbox_id,
            "Runtime": {"Name": "io.containerd.kata-qemu.v2"},
            "Labels": {"io.cri-containerd.kind": "sandbox",
                       "io.kubernetes.pod.uid": gate_uid if mode == "wrong-sandbox-owner" else endpoint_uid,
                       "io.kubernetes.pod.namespace": "acme-web",
                       "io.kubernetes.pod.name": "endpoint"},
            "Spec": {"linux": {"namespaces": [{"type": "pid"}, network]}},
        })
elif tool == "nsenter":
    assert args[0].startswith("--net=/proc/self/fd/") and args[1] == "--"
    fd = int(args[0].split("/")[-1])
    assert os.fstat(fd).st_ino == os.stat("/proc/" + os.environ["GATE_PID"] + "/ns/net").st_ino
    if args[2:] == ["ip", "-4", "-o", "addr", "show", "dev", "eth0"]:
        address = "10.16.0.82" if mode == "wrong-eth0" else gate
        print(f"2: eth0    inet {address}/24 brd 10.16.0.255 scope global eth0")
    else:
        assert args[2] == "tcpdump"
        os.execvp(args[2], args[2:])
elif tool == "tcpdump":
    assert args[:13] == ["-p", "-nn", "-tt", "-S", "-s54", "-y", "EN10MB", "--immediate-mode",
                         "-l", "-c", "80", "-i", args[12]]
    interface, capture_filter = args[12:]
    assert interface in {"eth0", "veth_test"}
    common = "ip and tcp and ip[0] & 0x0f >= 5 and ip[6:2] & 0x3fff = 0 and tcp[12] & 0xf0 >= 0x50"
    if interface == "eth0":
        assert capture_filter == (f"{common} and ((dst host {gate} and dst port 5432) or "
                                  f"(src host {gate} and src port 5432))")
        if mode == "observer-failed":
            sys.exit("mock private error")
        packets = [
            f"192.0.2.17.45555 > {gate}.5432: Flags [S], seq 4294967295, win 64240, options [[|tcp]",
            f"{gate}.5432 > 192.0.2.17.45555: Flags [S.], seq 99, ack {1 if mode == 'wrong-ack' else 0}, win 32",
        ]
        if mode == "ambiguous":
            packets.append(f"192.0.2.17.45556 > {gate}.5432: Flags [S], seq 4294967295, win 64240")
        if mode in ("no-gate-syn", "missing-gate-syn"):
            packets = []
    else:
        assert capture_filter == (f"{common} and ((src host {endpoint} and dst host {vip} and dst port 5432) or "
                                  f"(src host {vip} and src port 5432 and dst host {endpoint}))")
        packets = [
            f"{endpoint}.21080 > {vip}.5432: Flags [S], seq 4294967295, win 64240, options [[|tcp]",
            f"{vip}.5432 > {endpoint}.21080: Flags [S.], seq 99, ack 0, win 32",
            f"{endpoint}.21080 > {vip}.5432: Flags [P.], seq 4294967294:6, ack 100, win 32, options [[|tcp]",
        ]
        if mode == "no-gate-syn":
            packets = packets[:1]
    if mode == "empty":
        packets = []
    if mode == "stray":
        packets.append("192.0.2.10.1234 > 192.0.2.20.5432: Flags [S], seq 9, win 8")

    def stop(*_):
        count = 80 if mode == "capped" else len(packets)
        received = count + int(mode == "queued")
        subject = f"{count} packet" + ("" if count == 1 else "s")
        print(f"{subject} captured", file=sys.stderr, flush=True)
        print(f"{received} packets received by filter", file=sys.stderr, flush=True)
        print("0 packets dropped by kernel", file=sys.stderr, flush=True)
        if mode == "dropped":
            print("1 packet dropped by interface", file=sys.stderr, flush=True)
        sys.exit(0)

    signal.signal(signal.SIGTERM, stop)
    (scratch / interface).write_text(str(os.getpid()))
    print(f"listening on {interface}, link-type EN10MB (Ethernet), snapshot length 54 bytes",
          file=sys.stderr, flush=True)
    for packet in packets:
        print(f"1796000000.123456 IP {packet} private-decoder-output", flush=True)
    if mode == "observer-ended" and interface == "eth0":
        while not probe_ran:
            probe_ran = (scratch / "probe").exists()
            time.sleep(0.01)
        stop()
    while True:
        signal.pause()
elif tool == "known-probe":
    assert args == ["argument with spaces", "$(no-shell-evaluation)", "--last"]
    assert all((scratch / name).exists() for name in ("eth0", "veth_test"))
    (scratch / "probe").touch()
    if mode == "interrupted":
        os.kill(os.getppid(), signal.SIGTERM)
    time.sleep(0.25)
    answer = "no-response" if mode == "no-gate-syn" else "S"
    print(f"gate_sslrequest={answer}")
    sys.exit(int(os.environ["PROBE_STATUS"]))
else:
    raise AssertionError(tool)
"""


@unittest.skipUnless(os.path.exists("/proc/self/ns/net"), "requires Linux namespace file descriptors")
class EndpointWireTest(unittest.TestCase):
    def run_fixture(self, mode, probe_status=0):
        with tempfile.TemporaryDirectory() as directory:
            scratch = Path(directory)
            mock = scratch / "mock"
            mock.write_text(MOCK)
            mock.chmod(0o700)
            for tool in ("kubectl", "ip", "k0s", "nsenter", "tcpdump", "known-probe"):
                (scratch / tool).symlink_to(mock)
            result = subprocess.run(
                ["bash", "-euo", "pipefail", "-c", """
                    source hack/e2e/tenant/database-endpoint-wire.sh
                    database_endpoint_wire acme-web endpoint bedrock-dbaas gate "$DB_UID" 203.0.113.129 5432 -- \
                      known-probe 'argument with spaces' '$(no-shell-evaluation)' --last
                """],
                cwd=ROOT, text=True, capture_output=True, timeout=12,
                env=dict(os.environ, PATH=f"{scratch}{os.pathsep}{os.environ['PATH']}",
                         DB_UID=DB_UID, GATE_PID=str(os.getpid()), MOCK_DIR=directory,
                         MOCK_MODE=mode, PROBE_STATUS=str(probe_status)),
            )
            for observer in ("veth_test", "eth0"):
                pid_file = scratch / observer
                if pid_file.exists():
                    self.assertFalse(Path("/proc", pid_file.read_text()).exists(), f"{observer} observer survived")
            self.assertNotIn("private", result.stdout + result.stderr)
            self.assertEqual((scratch / "probe").exists(), "gate_sslrequest=" in result.stdout)
            return result

    def test_runs_one_probe_in_two_observation_windows_and_preserves_its_exit(self):
        result = self.run_fixture("ok", probe_status=23)
        self.assertEqual(result.returncode, 23, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertIn("wire_sql_probe=matched-syn syn_seq=4294967295 gate_peer=192.0.2.17.45555\n", result.stdout)
        self.assertIn("wire_plane=endpoint_vip matching_headers=3\n", result.stdout)
        self.assertIn("wire_plane=gate_pod matching_headers=2\n", result.stdout)
        self.assertIn("flags=P. seq=4294967294 ack=100 length=8\n", result.stdout)

    def test_rejects_incomplete_identity_or_observer_before_probe(self):
        for mode in ("wrong-node", "target-uid", "target-ip", "unready", "duplicate-ready", "duplicate-ovs",
                     "bad-ofport", "wrong-bridge", "stopped", "duplicate-task", "wrong-eth0", "observer-failed",
                     "missing-netns", "stale-netns", "unmounted-netns", "missing-sandbox-id",
                     "missing-oci-netns", "wrong-sandbox-owner"):
            with self.subTest(mode=mode):
                result = self.run_fixture(mode)
                self.assertEqual(result.returncode, 125, result.stderr)
                self.assertIn("wire_observation=incomplete", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_reports_gate_silence_against_controlled_endpoint_syn(self):
        result = self.run_fixture("no-gate-syn")
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, "")
        self.assertIn("gate_sslrequest=no-response\n", result.stdout)
        self.assertIn("wire_sql_probe=endpoint-syn-only syn_seq=4294967295\n", result.stdout)
        self.assertIn("wire_plane=gate_pod matching_headers=0\n", result.stdout)

    def test_discards_headers_when_identity_changes_or_observers_fail_during_probe(self):
        for mode in ("replaced", "observer-ended", "dropped", "capped", "stray", "interrupted",
                     "queued", "empty", "wrong-ack", "ambiguous", "missing-gate-syn", "sandbox-replaced"):
            with self.subTest(mode=mode):
                result = self.run_fixture(mode)
                self.assertEqual(result.returncode, 143 if mode == "interrupted" else 124, result.stderr)
                self.assertIn("wire_observation=incomplete", result.stderr)
                self.assertEqual(result.stdout, "gate_sslrequest=S\n")


if __name__ == "__main__":
    unittest.main()
