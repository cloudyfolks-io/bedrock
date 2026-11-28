import copy
from contextlib import nullcontext
from datetime import datetime, timedelta, timezone
import hashlib
from ipaddress import IPv4Address
import json
from pathlib import Path
import shutil
import socket
import subprocess
import sys
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

import release_smoke_database_endpoint_guest as guest
import release_smoke_database_endpoint_probe as probe
import release_smoke_database_endpoints as endpoints


CLUSTER = "0b0c0d0e-1111-4222-8333-444455556666"
NONCE = "aaaaaaaaaaaa4aaa8aaaaaaaaaaaaaaa"
DB = ["1b0c0d0e-1111-4222-8333-444455556666", "2b0c0d0e-1111-4222-8333-444455556666"]
POD = ["3b0c0d0e-1111-4222-8333-444455556666", "4b0c0d0e-1111-4222-8333-444455556666"]
BINDING = {"tag": "v1.3.0", "bedrock_index": "sha256:" + "a" * 64,
           "fabric_ref": "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + "b" * 64}
BUILD = {"binding": BINDING}


def request_for_test():
    # The verifier consumes trusted coordinator objects; the artifact tests
    # cover complete release-binding admission separately.
    digest = hashlib.sha256(json.dumps(BINDING, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    run = SimpleNamespace(nonce=NONCE, binding_sha256=digest, stage="databases",
                          not_after=datetime.now(timezone.utc) + timedelta(minutes=20))
    with patch.object(endpoints.time, "time_ns", return_value=time.time_ns() - 60 * endpoints.NS):
        request = endpoints.endpoint_request(run, BUILD, guest="smoke-databases", cluster_uid=CLUSTER)
    return run, request


def proof_for_test(request, index):
    engine = tuple(endpoints.ENGINES)[index]
    identity = {"database_uid": DB[index], "pod_uid": POD[index], "container_id": "containerd://" + str(index + 1) * 64}
    start = request["opened_ns"] + (index * 10 + 1) * endpoints.NS
    return {
        "request": dict(request), "engine": engine, "database": endpoints.database_name(request, engine), "outcome": "pass",
        "sample": {
            "before": identity, "after": dict(identity), "opened_ns": start, "closed_ns": start + 2000,
            "elapsed_ns": 2000, "accepted_ns": start + 3000, "healthz": 200, "readyz": 200,
            "gate_tcp": "active-connected", "backend": "readyz-and-verified-mtls-config",
            "syn": {"interface": endpoints.WIRE_IFACE, "source": "203.0.115.241", "destination": "203.0.113.129",
                    "port": endpoints.ENGINES[engine][1], "basis": "kernel-so-timestampns", "timestamp_ns": start + 1000},
        },
        "cleanup": {"database_uid": DB[index], "database_absent": True, "endpoint_absent": True,
                    "gate_absent": True, "confirmed_ns": start + 4000},
    }


def serialize(records):
    return "".join(json.dumps(row) + "\n" for row in records).encode()


class HostProof(unittest.TestCase):
    def setUp(self):
        self.run_context, self.request = request_for_test()
        self.terminals = [proof_for_test(self.request, index) for index in range(2)]

    def verify(self, records, guest_exit=0):
        return endpoints.endpoint_proofs(self.run_context, self.request, serialize(records), guest_exit=guest_exit)

    def test_exact_engine_results(self):
        self.assertEqual(self.verify(self.terminals), dict(zip(("postgres_endpoint", "mysql_endpoint"), self.terminals)))

    def test_wrong_exit_engine_coverage_or_order(self):
        for records, status in ((self.terminals, 1), (self.terminals, False), (self.terminals[:1], 0),
                                (self.terminals[::-1], 0), (self.terminals[:1] * 2, 0), (self.terminals * 2, 0)):
            with self.subTest(status=status, count=len(records)), self.assertRaises(ValueError):
                self.verify(records, status)

    def test_missing_null_and_duplicate_fields_fail(self):
        def paths(value, prefix=()):
            for key, member in value.items():
                yield prefix + (key,)
                if isinstance(member, dict):
                    yield from paths(member, prefix + (key,))

        for i in range(2):
            for path in paths(self.terminals[i]):
                for omit in (False, True):
                    records = copy.deepcopy(self.terminals)
                    current = records[i]
                    for key in path[:-1]:
                        current = current[key]
                    if omit:
                        del current[path[-1]]
                    else:
                        current[path[-1]] = None
                    with self.subTest(i=i, path=path, omit=omit), self.assertRaises(ValueError):
                        self.verify(records)
        duplicate = serialize(self.terminals).replace(b'"schema": 1', b'"schema": 1, "schema": 1', 1)
        with self.assertRaises(ValueError):
            endpoints.endpoint_proofs(self.run_context, self.request, duplicate, guest_exit=0)

    def test_postgres_and_mysql_each_need_all_observations(self):
        failures = {
            ("request", "binding_sha256"): "b" * 64, ("request", "nonce"): "bbbbbbbbbbbb4bbb8bbbbbbbbbbbbbbb",
            ("request", "cluster_uid"): DB[0], ("request", "version"): "v1.0.0-qual.608c3c92",
            ("sample", "after", "pod_uid"): DB[1], ("sample", "after", "container_id"): "containerd://" + "f" * 64,
            ("sample", "healthz"): 503, ("sample", "readyz"): "200", ("sample", "gate_tcp"): "passive-window",
            ("sample", "backend"): "up", ("sample", "syn", "interface"): "br-public",
            ("sample", "syn", "basis"): "userspace", ("sample", "syn", "source"): "203.0.115.240",
            ("sample", "syn", "destination"): "203.0.113.128", ("sample", "elapsed_ns"): 36 * endpoints.NS,
            ("cleanup", "database_uid"): POD[0], ("cleanup", "database_absent"): 1,
            ("cleanup", "endpoint_absent"): False, ("cleanup", "gate_absent"): False,
            ("cleanup", "confirmed_ns"): self.request["deadline_ns"],
        }
        for index in range(2):
            sample = self.terminals[index]["sample"]
            for path, invalid in {
                **failures, ("sample", "syn", "port"): (3306, 5432)[index],
                ("sample", "syn", "timestamp_ns"): sample["closed_ns"],
                ("sample", "opened_ns"): self.request["opened_ns"] - 1,
                ("sample", "accepted_ns"): sample["closed_ns"] - 1,
            }.items():
                terminals = copy.deepcopy(self.terminals)
                current = terminals[index]
                for key in path[:-1]:
                    current = current[key]
                current[path[-1]] = invalid
                with self.subTest(engine=index, path=path), self.assertRaises(ValueError):
                    self.verify(terminals)

    def test_reused_identity_or_expired_request(self):
        records = copy.deepcopy(self.terminals)
        records[1]["sample"]["before"]["container_id"] = records[0]["sample"]["before"]["container_id"]
        records[1]["sample"]["after"] = records[1]["sample"]["before"]
        with self.assertRaises(ValueError):
            self.verify(records)
        with patch.object(endpoints.time, "time_ns", return_value=self.request["deadline_ns"]):
            with self.assertRaises(ValueError):
                self.verify(self.terminals)


class WireAndExec(unittest.TestCase):
    def setUp(self):
        self.source = IPv4Address("203.0.115.241")
        self.target = IPv4Address("203.0.113.129")
        self.start = (10 * endpoints.NS, 5 * endpoints.NS)
        self.end = tuple(t + 2 * endpoints.NS for t in self.start)
        self.timestamp = self.start[0] + endpoints.NS

    def frame(self, *, offset=0, source=None, port=5432, tcp=2, flags=0, timestamp=True, iface=endpoints.WIRE_IFACE):
        packet = bytearray(44)
        packet[0], packet[9] = 0x46, 6
        packet[2:4] = len(packet).to_bytes(2, "big")
        packet[12:20] = (source or self.source).packed + self.target.packed
        packet[26:28] = port.to_bytes(2, "big")
        packet[37] = tcp
        ancillary = [(socket.SOL_SOCKET, probe.SO_TIMESTAMPNS_NEW,
                     probe.KERNEL_TIME.pack(*divmod(self.timestamp + offset, endpoints.NS)))] if timestamp else []
        return bytes(packet), ancillary, flags, (iface, probe.ETH_P_IP)

    def capture(self, frames, end=None):
        wire = Mock()
        wire.recvmsg.side_effect = [*frames, BlockingIOError()]
        return probe.syn_timestamp(wire, self.source, self.target, 5432, self.start, end or self.end)

    def test_kerneltime_packet_filters(self):
        rejected = [self.frame(port=3306), self.frame(timestamp=False), self.frame(flags=socket.MSG_CTRUNC),
                    self.frame(source=IPv4Address("10.2.3.4")), self.frame(tcp=0x12), self.frame(iface="br-public"),
                    self.frame(offset=-endpoints.NS), self.frame(offset=endpoints.NS)]
        self.assertIsNone(self.capture(rejected))
        self.assertEqual(self.capture([*rejected, self.frame()]), self.timestamp)
        self.assertIsNone(self.capture([self.frame()], (self.end[0] + endpoints.NS, self.end[1])))

    def test_exact_allowlisted_exec(self):
        valid = "\n".join(sorted(probe.PASS_FRAME))
        command = Mock(return_value=SimpleNamespace(returncode=0, stdout=valid, stderr=""))
        args = (command, endpoints.PROJECT, "pod", self.target, 5432, DB[0])
        self.assertEqual(probe.observe(*args), "healthy")
        self.assertEqual(command.call_args.args[:8], (
            "kubectl", "--request-timeout=30s", "-n", endpoints.PROJECT, "exec", "pod", "-c", "haproxy"))
        for stdout in (valid + "\nraw credential", valid.replace("healthz=200", "healthz=503"),
                       valid.replace("readyz=200", "healthz=200")):
            command.return_value.stdout = stdout
            self.assertEqual(probe.observe(*args), "unhealthy-or-incomplete")
        command.return_value.returncode = 124
        command.return_value.stderr = "command terminated with exit code 124\nraw credential"
        self.assertEqual(probe.observe(*args), "remote-timeout")

    def test_tls_config_matches_signed_golden(self):
        golden = Path(__file__).resolve().parents[1] / "internal/database/testdata/proxy_config.golden"
        config = probe.probe_command("100.66.16.2", 5432, CLUSTER)[-1]
        self.assertEqual(config, golden.read_text())

    @unittest.skipUnless(sys.platform == "linux" and shutil.which("busybox"), "requires Linux BusyBox")
    def test_reviewed_shell_supervisor_accepts_and_rejects_late_worker(self):
        script = probe.SAMPLE.replace("record_http healthz &\nrecord_http readyz &", "echo mock-frame")
        script = "\n".join(line for line in script.splitlines() if not line.startswith("(if "))
        result = subprocess.run(("sh", "-c", probe.SUPERVISOR, "--", "2", script), start_new_session=True,
                                capture_output=True, text=True, timeout=6)
        self.assertEqual((result.returncode, result.stdout.strip()), (0, "mock-frame"))
        script = script.replace("echo mock-frame", "trap '' TERM\nbusybox sleep 8 & wait")
        result = subprocess.run(("sh", "-c", probe.SUPERVISOR, "--", "1", script), start_new_session=True,
                                capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 124)


class GuestLifecycle(unittest.TestCase):
    def test_sample_rejects_recreated_pod_or_container(self):
        _, request = request_for_test()
        expected = proof_for_test(request, 0)
        stamp = expected["sample"]["before"]
        common = ("pod", "rs-uid", "deployment-uid", "service-uid", IPv4Address("203.0.113.129"),
                  IPv4Address("203.0.115.241"))
        for fields in ({}, {"pod_uid": POD[1]}, {"container_id": "containerd://" + "f" * 64}):
            with self.subTest(fields=fields), patch.multiple(
                guest, endpoint_stamp=Mock(side_effect=((stamp, *common), ({**stamp, **fields}, *common))),
                wire_capture=lambda: nullcontext(Mock()), observe=Mock(return_value="healthy"),
                syn_timestamp=Mock(return_value=expected["sample"]["syn"]["timestamp_ns"]),
            ):
                if fields:
                    with self.assertRaises(guest.IdentityChanged):
                        guest.sample(request, expected["database"], DB[0], 5432)
                else:
                    sample, status = guest.sample(request, expected["database"], DB[0], 5432)
                    self.assertEqual((status, sample["before"], sample["after"]), ("healthy", stamp, stamp))

    def run_guest(self, miss=False, cleanup_failure=False):
        _, request = request_for_test()
        terminals = []
        lifecycle = Mock(pending=[])

        def root_ref(name):
            index = 0 if name.endswith("-postgres") else 1
            root = {
                "metadata": {"creationTimestamp": datetime.now(timezone.utc).isoformat()},
                "status": {"phase": "Failed" if miss and index == 0 else "Ready", "instances": 1,
                           "applied": {"instances": 1}},
            }
            ref = Mock(name=name)
            ref.get.side_effect = (None, root, root)
            ref.uid = DB[index]
            return ref

        def mock_sample(request, name, _uid, _port):
            sample = proof_for_test(request, 0 if name.endswith("-postgres") else 1)["sample"]
            return sample, "healthy"

        def mock_cleanup(request, _lifecycle, ref):
            if cleanup_failure:
                raise OSError("raw private diagnostics")
            proof = proof_for_test(request, DB.index(ref.uid))["cleanup"]
            return {**proof, "confirmed_ns": time.time_ns()}

        lifecycle.create.side_effect = lambda ref, _manifest: lifecycle.pending.append(ref)
        with patch.dict(guest.driver, {"Run": lambda: lifecycle, "root_ref": root_ref}), \
                patch.multiple(guest, fixture=Mock(), guard=Mock(), sample=mock_sample, cleanup_owned=mock_cleanup):
            status = guest.qualify(request, terminals.append)
        return status, terminals, lifecycle

    def test_measure_and_cleanup_both(self):
        status, terminals, lifecycle = self.run_guest()
        self.assertEqual(lifecycle.create.call_count, 2)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (0, ["pass", "pass"]))

    def test_postgres_miss_requires_cleanup_before_mysql(self):
        status, terminals, lifecycle = self.run_guest(miss=True)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (1, ["fail", "pass"]))
        self.assertEqual(terminals[0]["cleanup"], "confirmed-absent")
        self.assertEqual(lifecycle.create.call_count, 2)

    def test_cleanup_failure_does_not_leak_or_try_mysql(self):
        status, terminals, lifecycle = self.run_guest(cleanup_failure=True)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (1, ["fail", "unreached"]))
        self.assertNotIn(b"raw private diagnostics", serialize(terminals))
        self.assertEqual(lifecycle.create.call_count, 1)


if __name__ == "__main__":
    unittest.main()
