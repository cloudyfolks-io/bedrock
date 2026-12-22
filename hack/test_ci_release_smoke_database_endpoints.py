import copy
from contextlib import nullcontext
from datetime import datetime, timedelta, timezone
import base64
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
    runtime = runtime_for_test(request)
    return {
        "request": dict(request), "engine": engine,
        "database": endpoints.database_name(request, engine), "outcome": "diagnostic-only",
        "sample": {
            "before": identity, "after": dict(identity), "opened_ns": start, "closed_ns": start + 2000,
            "elapsed_ns": 2000, "checked_ns": start + 3000, "healthz": 200, "readyz": 200,
            "gate_tcp": "active-connected", "backend": "readyz-and-projected-config", "blocked": endpoints.BLOCKED,
            "runtime_before": runtime, "runtime_after": copy.deepcopy(runtime),
            "syn": {"interface": endpoints.WIRE_IFACE, "source": "203.0.115.241", "destination": "203.0.113.129",
                    "port": endpoints.ENGINES[engine][1], "basis": "kernel-timestamp-passive-only",
                    "timestamp_ns": start + 1000},
        },
        "cleanup": {"database_uid": DB[index], "database_absent": True, "endpoint_absent": True,
                    "gate_absent": True, "confirmed_ns": start + 4000},
    }


def runtime_for_test(request):
    refs = endpoints.release_refs(request)
    return {
        role: {"reference": refs[product], "manifest_digest": "sha256:" + "b" * 64,
               "config_digest": "sha256:" + "c" * 64, "pod_uid": CLUSTER,
               "container_id": "containerd://" + str(index + 1) * 64, "pid": 1191 + index}
        for index, (role, (product, *_)) in enumerate(endpoints.RUNTIME_ROLES.items())
    }


def serialize(records):
    return "".join(json.dumps(row) + "\n" for row in records).encode()


class HostProof(unittest.TestCase):
    def setUp(self):
        self.run_context, self.request = request_for_test()
        self.terminals = [proof_for_test(self.request, index) for index in range(2)]

    def verify(self, records, guest_exit=endpoints.DIAGNOSTIC_EXIT):
        return endpoints.endpoint_diagnostics(self.run_context, self.request, serialize(records), guest_exit=guest_exit)

    def test_exact_engine_results(self):
        self.assertEqual(self.verify(self.terminals), dict(zip(("postgresql", "mysql"), self.terminals)))

    def test_both_diagnostics_cannot_grant_passing_leaves(self):
        with self.assertRaisesRegex(endpoints.EndpointProofUnavailable, endpoints.BLOCKED):
            endpoints.endpoint_proofs(self.run_context, self.request, serialize(self.terminals),
                                      guest_exit=endpoints.DIAGNOSTIC_EXIT)
        for record in self.terminals:
            record["request"]["schema"] = 1
            record["outcome"] = "pass"
        with self.assertRaises(ValueError):
            endpoints.endpoint_proofs(self.run_context, self.request, serialize(self.terminals), guest_exit=0)

    def test_wrong_exit_engine_coverage_or_order(self):
        diag = endpoints.DIAGNOSTIC_EXIT
        for records, status in ((self.terminals, 0), (self.terminals, 1), (self.terminals, False), (self.terminals[:1], diag),
                                (self.terminals[::-1], diag), (self.terminals[:1] * 2, diag), (self.terminals * 2, diag)):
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
        duplicate = serialize(self.terminals).replace(b'"schema": 2', b'"schema": 2, "schema": 2', 1)
        with self.assertRaises(ValueError):
            endpoints.endpoint_diagnostics(self.run_context, self.request, duplicate, guest_exit=endpoints.DIAGNOSTIC_EXIT)

    def test_postgres_and_mysql_each_need_all_observations(self):
        failures = {
            ("request", "binding_sha256"): "b" * 64, ("request", "nonce"): "bbbbbbbbbbbb4bbb8bbbbbbbbbbbbbbb",
            ("request", "cluster_uid"): DB[0], ("request", "version"): "v1.0.0-qual.608c3c92",
            ("sample", "after", "pod_uid"): DB[1], ("sample", "after", "container_id"): "containerd://" + "f" * 64,
            ("sample", "healthz"): 503, ("sample", "readyz"): "200", ("sample", "gate_tcp"): "passive-window",
            ("sample", "backend"): "up", ("sample", "syn", "interface"): "br-public",
            ("sample", "syn", "basis"): "userspace", ("sample", "syn", "source"): "203.0.115.240",
            ("sample", "syn", "destination"): "203.0.113.128", ("sample", "elapsed_ns"): 36 * endpoints.NS,
            ("sample", "runtime_after", "fabric", "config_digest"): "sha256:" + "f" * 64,
            ("sample", "runtime_after", "bedrock", "pid"): 12345,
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
                ("sample", "checked_ns"): sample["closed_ns"] - 1,
            }.items():
                terminals = copy.deepcopy(self.terminals)
                current = terminals[index]
                for key in path[:-1]:
                    current = current[key]
                current[path[-1]] = invalid
                with self.subTest(engine=index, path=path), self.assertRaises(ValueError):
                    self.verify(terminals)

    def test_bad_ipv4_is_rejected_without_disclosure(self):
        self.terminals[0]["sample"]["syn"]["source"] = "invalid-address-credential-canary"
        with self.assertRaisesRegex(ValueError, "^translated SYN does not match the engine's services path$") as error:
            self.verify(self.terminals)
        self.assertIsNone(error.exception.__context__)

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
        valid = "\n".join(sorted(probe.DIAGNOSTIC_FRAME))
        command = Mock(return_value=SimpleNamespace(returncode=0, stdout=valid, stderr=""))
        args = (command, endpoints.PROJECT, "pod", self.target, 5432, DB[0])
        self.assertEqual(probe.observe(*args), "diagnostic-frame")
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


class Admission(unittest.TestCase):
    local_ca = b"local CA fixture"

    def view(self, ca, **options):
        return {
            "clusters": [{"cluster": {"server": "https://10.5.0.3:6443",
                                      "certificate-authority-data": base64.b64encode(ca).decode(), **options}}],
            "users": [{"user": {"client-certificate-data": "test", "client-key-data": "fixture-only"}}],
        }

    def test_admin_cannot_make_authenticated_call_before_ca_match(self):
        for ca, opts in ((b"foreign CA", {}), (self.local_ca, {"insecure-skip-tls-verify": True}),
                         (self.local_ca, {"proxy-url": "https://proxy.invalid"}),
                         (self.local_ca, {"tls-server-name": "api.invalid"})):
            with self.subTest(opts=opts), patch.object(guest, "root_file", return_value=self.local_ca), \
                    patch.object(guest, "invoke") as invoke, self.assertRaises(guest.driver["Failed"]):
                guest.local_api(self.view(ca, **opts))
            invoke.assert_not_called()
        for flags in ((None, False), (91, False)):
            session = guest.ADMIN_SESSION.set(flags)
            try:
                with patch.object(guest.subprocess, "Popen") as popen, self.assertRaises(guest.driver["Failed"]):
                    guest.command("kubectl", "get", "nodes")
                popen.assert_not_called()
            finally:
                guest.ADMIN_SESSION.reset(session)

    @unittest.skipUnless(sys.platform == "linux", "requires Linux sealed memfd")
    def test_ca_validation_and_calls_share_one_sealed_config(self):
        _, request = request_for_test()
        admin = b"synthetic kubeconfig"
        links = [{"addr_info": [{"local": "10.5.0.3"}]}]
        with patch.multiple(guest, root_file=Mock(side_effect=[admin, self.local_ca]),
                            invoke=Mock(side_effect=[request["guest"], json.dumps(self.view(self.local_ca)),
                                                     json.dumps(links)])), patch.object(guest.os, "geteuid", return_value=0):
            with guest.admin_session(request) as local:
                fd, allowed = guest.ADMIN_SESSION.get()
                self.assertTrue(allowed)
                self.assertEqual(local, {IPv4Address("10.5.0.3")})
                self.assertEqual(guest.os.pread(fd, 4096, 0), admin)
                with self.assertRaises(PermissionError):
                    guest.os.pwrite(fd, b"X", 0)
            self.assertEqual(guest.ADMIN_SESSION.get(), (None, False))

    def test_oci_image_config_derived_only_from_digest_pinned_local_bytes(self):
        _, request = request_for_test()
        objects = {}

        def store(obj):
            raw = json.dumps(obj).encode()
            digest = "sha256:" + hashlib.sha256(raw).hexdigest()
            objects[digest] = raw
            return digest

        config = store({"os": "linux", "architecture": "amd64"})
        manifest = store({"schemaVersion": 2, "config": {"digest": config}})
        index = store({"schemaVersion": 2, "manifests": [
            {"digest": manifest, "platform": {"os": "linux", "architecture": "amd64"}},
        ]})
        request["bedrock_index"] = index
        request["fabric_ref"] = request["fabric_ref"].split("@")[0] + "@" + index

        def content(*args, **kwargs):
            self.assertFalse(kwargs["text"])
            self.assertEqual(args[:-1], (*guest.ctr("content", "get"),))
            return SimpleNamespace(returncode=0, stdout=objects[args[-1]])

        with patch.object(guest, "command", side_effect=content):
            pins = guest.image_pins(request)
            self.assertEqual([pin["config_digest"] for pin in pins.values()], [config, config])
            objects[manifest] += b" "
            with self.assertRaises(guest.driver["Failed"]):
                guest.image_pins(request)

    def test_live_cri_config_and_task_required_for_every_role(self):
        _, request = request_for_test()
        runtime = runtime_for_test(request)
        pins = {product: {field: runtime[product][field] for field in ("reference", "config_digest", "manifest_digest")}
                for product in endpoints.release_refs(request)}
        listing = {"bedrock-system": [], "kube-system": []}
        statuses, tasks = {}, []
        node = "smoke-database"

        def controller(kind, name, uid):
            return [{"apiVersion": "apps/v1", "kind": kind, "name": name, "uid": uid, "controller": True}]

        for role, (product, ns, kind, workload, container) in endpoints.RUNTIME_ROLES.items():
            ref, config = pins[product]["reference"], pins[product]["config_digest"]
            pod_uid, task = runtime[role]["pod_uid"], runtime[role]["container_id"].split("//")[1]
            image = [{"name": container, "image": ref}]
            listing[ns].append({
                "metadata": {"name": workload, "uid": DB[0]}, "kind": kind,
                "spec": {"template": {"spec": {"containers": image}}},
            })
            owners = controller(kind, workload, DB[0])
            if kind == "Deployment":
                listing[ns].append({"metadata": {"name": workload + "-rs", "uid": DB[1], "ownerReferences": owners},
                                    "kind": "ReplicaSet"})
                owners = controller("ReplicaSet", workload + "-rs", DB[1])
            listing[ns].append({
                "metadata": {"uid": pod_uid, "ownerReferences": owners}, "kind": "Pod",
                "spec": {"nodeName": node, "containers": image},
                "status": {"phase": "Running", "conditions": [{"type": "Ready", "status": "True"}],
                           "containerStatuses": [{"name": container, "containerID": "containerd://" + task,
                                                  "imageID": config, "ready": True, "state": {"running": {}}}]},
            })
            statuses[task] = {"id": task, "metadata": {"name": container}, "state": "CONTAINER_RUNNING",
                              "labels": {"io.kubernetes.pod.uid": pod_uid}, "imageRef": config}
            tasks.append(f"{task} {runtime[role]['pid']} RUNNING")

        def invoke(*args):
            if args == guest.ctr("tasks", "ls"):
                return "\n".join(["TASK PID STATUS", *tasks])
            self.assertEqual(args[0], "crictl")
            return json.dumps({"status": statuses[args[-1]]})

        release = {"spec": {"image": pins["bedrock"]["reference"]}}
        cluster = {"status": {"version": request["version"]}}
        setting = {"spec": {"value": "e2e.bedrock.test"}}
        with patch.multiple(guest, cluster_guard=Mock(return_value=(node, None)),
                            get=Mock(side_effect=lambda kind, _: {"cluster.platform.cloudyfolks.io": cluster, "release": release,
                                                                  "setting": setting}[kind]),
                            invoke=invoke, kube=lambda _, ns, *args: json.dumps({"items": listing[ns]})):
            self.assertEqual(guest.live_runtime(request, set(), pins), runtime)
            self.assertEqual(endpoints.RUNTIME_ROLES["openvswitch"],
                             ("fabric", "kube-system", "DaemonSet", "ovs-ovn", "openvswitch"))
            ovs = runtime["openvswitch"]["container_id"].split("//")[1]
            statuses[ovs]["imageId"] = "sha256:" + "f" * 64
            with self.assertRaises(guest.driver["Failed"]):
                guest.live_runtime(request, set(), pins)
            del statuses[ovs]["imageId"]
            tasks[-1] = tasks[-1].replace("RUNNING", "STOPPED")
            with self.assertRaises(guest.driver["Failed"]):
                guest.live_runtime(request, set(), pins)


class GuestLifecycle(unittest.TestCase):
    def test_host_drift_blocks_measurement_and_preserves_uid_conditioned_delete(self):
        _, request = request_for_test()
        node_ip = IPv4Address("10.0.0.10")
        local = {node_ip}
        ns = {"metadata": {"uid": request["cluster_uid"]}}
        node_list = {"items": [{"metadata": {"name": request["guest"]}, "status": {
            "addresses": [{"type": "InternalIP", "address": str(node_ip)}]}}]}
        lifecycle = guest.driver["Run"]()
        ref = guest.driver["root_ref"](endpoints.database_name(request, "postgresql"))
        lifecycle.pending.append(ref)
        ref.uid = DB[0]
        obj = lifecycle.owned(ref.manifest({}))
        obj["metadata"].update(uid=ref.uid, resourceVersion="13")

        def get(kind, _name, *_args, optional=False):
            if kind == "namespace":
                return ns
            if kind == "setting":
                return {"spec": {"value": "drift.invalid"}}
            self.assertTrue(optional)
            return None

        def kube(*args):
            if args[:2] == ("get", "nodes"):
                return json.dumps(node_list)
            self.assertIn(endpoints.PROJECT, args)
            self.assertIn(guest.endpoint_selector(ref.uid), args)
            return '{"items":[]}'

        delete = Mock()
        with patch.multiple(guest, get=Mock(side_effect=get), invoke=Mock(return_value=request["guest"]), kube=kube), \
                patch.object(ref, "get", side_effect=[obj, None, None]), \
                patch.dict(lifecycle.delete.__globals__, {"kube": delete}):
            with self.assertRaises(guest.driver["Failed"]):
                guest.live_runtime(request, local, {})
            guest.get.assert_any_call("setting", "platform.host")
            guest.get.reset_mock()
            ns["metadata"]["uid"] = POD[0]
            with self.assertRaises(guest.driver["Failed"]):
                guest.cleanup_owned(request, local, lifecycle, ref)
            delete.assert_not_called()
            ns["metadata"]["uid"] = request["cluster_uid"]
            self.assertTrue(guest.cleanup_owned(request, local, lifecycle, ref)["database_absent"])
            delete.assert_called_once_with("delete", "--raw", ref.path(), "-f", "-", body={
                "apiVersion": "v1", "kind": "DeleteOptions",
                "preconditions": {"uid": ref.uid, "resourceVersion": "13"},
            })
            self.assertTrue(all(call.args[0] != "setting" for call in guest.get.call_args_list))

    def test_sample_rejects_recreated_pod_or_container(self):
        _, request = request_for_test()
        expected = proof_for_test(request, 0)
        stamp = expected["sample"]["before"]
        common = ("pod", "rs-uid", "deployment-uid", "service-uid", IPv4Address("203.0.113.129"),
                  IPv4Address("203.0.115.241"))
        for fields in ({}, {"pod_uid": POD[1]}, {"container_id": "containerd://" + "f" * 64}):
            with self.subTest(fields=fields), patch.multiple(
                guest, endpoint_stamp=Mock(side_effect=((stamp, *common), ({**stamp, **fields}, *common))),
                wire_capture=lambda: nullcontext(Mock()), observe=Mock(return_value="diagnostic-frame"),
                syn_timestamp=Mock(return_value=expected["sample"]["syn"]["timestamp_ns"]),
            ):
                if fields:
                    with self.assertRaises(guest.IdentityChanged):
                        guest.sample(request, expected["database"], DB[0], 5432, lambda: runtime_for_test(request))
                else:
                    sample, status = guest.sample(request, expected["database"], DB[0], 5432,
                                                  lambda: runtime_for_test(request))
                    self.assertEqual((status, sample["before"], sample["after"]), ("diagnostic-only", stamp, stamp))

    def test_runtime_is_checked_after_probe_and_a_passive_collision_stays_diagnostic(self):
        _, request = request_for_test()
        original = runtime_for_test(request)
        changed = copy.deepcopy(original)
        changed["openvswitch"]["pid"] += 1
        runtime = Mock(side_effect=[original, changed])
        terminal = proof_for_test(request, 0)
        identity = terminal["sample"]["before"]
        stamp = (identity, "pod", "rs", "deploy", "svc", IPv4Address("203.0.113.129"), IPv4Address("203.0.115.241"))
        with patch.multiple(guest, endpoint_stamp=Mock(return_value=stamp), wire_capture=lambda: nullcontext(Mock()),
                            observe=Mock(return_value="diagnostic-frame"), syn_timestamp=Mock(return_value=10)):
            with self.assertRaises(guest.RuntimeChanged):
                guest.sample(request, terminal["database"], DB[0], 5432, runtime)
            result, _ = guest.sample(request, terminal["database"], DB[0], 5432, lambda: original)
        self.assertEqual(runtime.call_count, 2)
        self.assertEqual(result["syn"]["basis"], "kernel-timestamp-passive-only")
        self.assertEqual(result["blocked"], endpoints.BLOCKED)

    def run_guest(self, miss=False, cleanup_failure=False, runtime_drift=False):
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

        def mock_sample(request, name, _uid, _port, read_runtime):
            if runtime_drift:
                read_runtime()
            sample = proof_for_test(request, 0 if name.endswith("-postgres") else 1)["sample"]
            return sample, "diagnostic-only"

        def mock_cleanup(request, _local, _lifecycle, ref):
            if cleanup_failure:
                raise OSError("raw private diagnostics")
            proof = proof_for_test(request, DB.index(ref.uid))["cleanup"]
            return {**proof, "confirmed_ns": time.time_ns()}

        lifecycle.create.side_effect = lambda ref, _manifest: lifecycle.pending.append(ref)
        runtime = Mock(side_effect=[{}, {}, guest.driver["Failed"]()] if runtime_drift else None)
        if runtime_drift:
            mock_cleanup = Mock(wraps=mock_cleanup)
        with patch.dict(guest.driver, {"Run": lambda: lifecycle, "root_ref": root_ref}), \
                patch.multiple(guest, fixture=Mock(), cluster_guard=Mock(return_value=("node", "127.0.0.1")),
                               image_pins=Mock(), live_runtime=runtime, sample=mock_sample, cleanup_owned=mock_cleanup,
                               require_fixture_host=Mock()):
            status = guest.qualify(request, object(), terminals.append)
        if runtime_drift:
            mock_cleanup.assert_called_once()
        return status, terminals, lifecycle

    def test_measure_and_cleanup_both(self):
        status, terminals, lifecycle = self.run_guest()
        self.assertEqual(lifecycle.create.call_count, 2)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]),
                         (endpoints.DIAGNOSTIC_EXIT, ["diagnostic-only", "diagnostic-only"]))

    def test_postgres_miss_requires_cleanup_before_mysql(self):
        status, terminals, lifecycle = self.run_guest(miss=True)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (1, ["fail", "diagnostic-only"]))
        self.assertEqual(terminals[0]["cleanup"], "confirmed-absent")
        self.assertEqual(lifecycle.create.call_count, 2)

    def test_cleanup_failure_does_not_leak_or_try_mysql(self):
        status, terminals, lifecycle = self.run_guest(cleanup_failure=True)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (1, ["fail", "unreached"]))
        self.assertNotIn(b"raw private diagnostics", serialize(terminals))
        self.assertEqual(lifecycle.create.call_count, 1)

    def test_runtime_drift_stops_measurement_but_still_cleans_owned_database(self):
        status, terminals, lifecycle = self.run_guest(runtime_drift=True)
        self.assertEqual((status, [rec["outcome"] for rec in terminals]), (1, ["fail", "unreached"]))
        self.assertEqual(terminals[0]["phase"], "running-release-identity")
        self.assertEqual(terminals[0]["cleanup"], "confirmed-absent")
        self.assertEqual(lifecycle.create.call_count, 1)


if __name__ == "__main__":
    unittest.main()
