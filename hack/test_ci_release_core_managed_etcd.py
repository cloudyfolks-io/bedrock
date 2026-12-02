import json
import subprocess
import unittest
from dataclasses import replace
from datetime import datetime, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from types import MappingProxyType
from unittest.mock import Mock

import release_core_managed_etcd as managed
from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_guest import GuestRunner
from test_ci_smoke_receipt import fixture, sha256


def uid(number):
    return f"00000000-0000-0000-0000-{number:012d}"


def encoded(record):
    return json.dumps(record).encode() + b"\n"


def source_fixture():
    def role(name, claim, number, digest):
        return {
            "statefulset": name, "statefulset_uid": uid(number), "pod": name + "-0",
            "pod_uid": uid(number + 1), "image_id": "sha256:" + digest,
            "disk": {
                "claim": claim, "claim_uid": uid(number + 2), "volume": f"pvc-{uid(number + 2)}",
                "volume_uid": uid(number + 3), "handle_sha256": digest,
            },
        }

    return {
        "version": 1, "guest_uid": uid(1), "namespace": "bedrock-e2e-etcd-source", "namespace_uid": uid(2),
        "cluster": "etcd-source", "cluster_uid": uid(3), "k0s_version": "v1.36.3+k0s.1",
        "api_endpoint": "https://10.16.0.90:6443", "konnectivity_endpoint": "10.16.0.90:8132",
        "api_service": {"name": "etcd-endpoint", "uid": uid(4), "address": "10.16.0.90"},
        "controller": role("kmc-etcd-source", "kmc-etcd-source-kmc-etcd-source-0", 5, "a" * 64),
        "etcd": {
            **role("kmc-etcd-source-etcd", "etcd-data-kmc-etcd-source-etcd-0", 9, "b" * 64),
            "service": {"name": "kmc-etcd-source-etcd", "uid": uid(13)},
            "status": {
                "cluster_id": "0123456789abcdef", "member_id": "fedcba9876543210",
                "peer_url": "https://kmc-etcd-source-etcd-0.kmc-etcd-source-etcd:2380",
                "endpoint": "https://kmc-etcd-source-etcd:2379", "version": "3.7.1",
                "committed_revision": "10400", "raft_term": "2", "raft_index": "9999", "raft_applied_index": "9999",
            },
        },
        "marker": {"name": "bedrock-etcd-continuity", "uid": uid(14), "revision": "9999"},
    }


class CoreManagedEtcdTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        evidence = self.root / "evidence"
        evidence.mkdir(mode=0o700)
        info = evidence.stat()
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        self.binding = fixture()["binding"]
        identity = _attempt_identity(self.binding, "1" * 32)
        self.run = StageRun(identity["nonce"], identity["binding_sha256"], managed.STAGE, evidence,
                            (info.st_dev, info.st_ino), CORE_STAGE_CHECKS[managed.STAGE], (),
                            datetime.now(timezone.utc), guest, None)
        inputs = self.root / "inputs"
        self.input_digests = {}
        for name in managed.INPUT_FILES:
            path = inputs / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes((Path(__file__).parent / name).read_bytes())
            path.chmod(0o400)
            self.input_digests[name] = sha256(path.read_bytes())
        self.capture, self.replay = self.prepare()
        self.runner = Mock(spec=GuestRunner, identity=guest, evidence=evidence, evidence_info=info, inputs=inputs,
                           input_files=frozenset(map(Path, managed.INPUT_FILES)))
        self.runner.capture_fresh_check = Mock(side_effect=self.save_records)
        self.exit = {"exit": 0, "interrupted": False, "process_group": 123, "group_empty": True}
        self.records = {managed.LOG: encoded(source_fixture()), managed.EXIT: encoded(self.exit)}

    def prepare(self, **overrides):
        arguments = dict(expected_binding=self.binding, expected_guest_uid=uid(1),
                         expected_input_sha256=self.input_digests)
        return managed.prepare_core_managed_etcd(**(arguments | overrides))

    def save_records(self, *_args, **_kwargs):
        for name, raw in self.records.items():
            path = self.run.directory / name
            path.write_bytes(raw)
            path.chmod(0o600)
        return MappingProxyType(self.digests(self.records))

    @staticmethod
    def digests(records):
        return {name: sha256(raw) for name, raw in records.items()}

    def test_capture_runs_only_the_pinned_script_and_replays_its_retained_bytes(self):
        observed, pins = self.capture(self.run, self.runner, seconds=1000)
        self.runner.capture_fresh_check.assert_called_once_with(
            managed.SCRIPT, ("--fresh-smoke", uid(1)), seconds=1000, check="managed-etcd",
        )
        self.assertEqual(self.replay(self.run, self.records, capture=pins), observed)
        self.assertEqual(observed, {
            "schema": managed.SCHEMA, "nonce": self.run.nonce, "binding_sha256": self.run.binding_sha256,
            "stage": "fresh_install_sqlite", "guest": self.run.guest.name, "lima_home": str(self.run.guest.lima_home),
            "guest_uid": uid(1), "input_sha256": self.input_digests, "native_sha256": self.digests(self.records),
            "cluster_uid": uid(3), "etcd_member_id": "fedcba9876543210",
        })

    def test_capture_rejects_other_runners_stages_or_input_bytes_before_command(self):
        for run in (replace(self.run, checks=()), replace(self.run, stage="tenant_workloads"),
                    replace(self.run, binding_sha256="b" * 64), replace(self.run, directory_identity=(0, 0))):
            with self.subTest(run=run), self.assertRaises(ValueError):
                self.capture(run, self.runner, seconds=1)
        with self.assertRaisesRegex(ValueError, "exact owned guest runner"):
            self.capture(self.run, object(), seconds=1)
        dependency = self.runner.inputs / "e2e/lib.sh"
        dependency.chmod(0o600)
        dependency.write_text("changed")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.capture(self.run, self.runner, seconds=1)
        self.runner.capture_fresh_check.assert_not_called()

    def test_replay_rejects_attempt_guest_script_and_retained_record_swaps(self):
        _, pins = self.capture(self.run, self.runner, seconds=1)
        other_guest = StageGuest("br-abcdef1234567890", Path("/var/tmp/brup.abcdef1234567890"))
        for run in (replace(self.run, nonce="2" * 32), replace(self.run, guest=other_guest)):
            with self.subTest(run=run), self.assertRaisesRegex(ValueError, "approved attempt, guest or inputs"):
                self.replay(run, self.records, capture=pins)
        for approvals in ({"expected_guest_uid": uid(99)},
                          {"expected_input_sha256": self.input_digests | {managed.SCRIPT: "a" * 64}}):
            with self.subTest(approvals=approvals), self.assertRaisesRegex(ValueError, "approved attempt, guest or inputs"):
                _, replay = self.prepare(**approvals)
                replay(self.run, self.records, capture=pins)
        for name, raw in self.records.items():
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "differs from the owned command capture"):
                self.replay(self.run, self.records | {name: raw + b" "}, capture=pins)
        with self.assertRaisesRegex(ValueError, "unexpected fields in native managed etcd records"):
            self.replay(self.run, {managed.LOG: b'{"result":"pass"}'}, capture=pins)

    def test_replay_checks_native_json_and_exact_clean_exit_even_when_repinned(self):
        _, pins = self.capture(self.run, self.runner, seconds=1)
        for changes in ({"exit": 1}, {"exit": False}, {"interrupted": True}, {"group_empty": False},
                        {"output_truncated": True}):
            records = self.records | {managed.EXIT: encoded(self.exit | changes)}
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                self.replay(self.run, records, capture=pins | {"native_sha256": self.digests(records)})

        for path, value in (
            (("guest_uid",), uid(99)), (("version",), True), (("marker", "revision"), "10401"),
            (("etcd", "status", "raft_applied_index"), "10000"), (("etcd", "status", "raft_term"), str(2**64)),
            (("etcd", "status", "member_id"), "0" * 16), (("etcd", "status", "endpoint"), "https://localhost:2379"),
            (("etcd", "disk", "handle_sha256"), "a" * 64), (("controller", "disk", "volume_uid"), uid(12)),
            (("controller", "image_id"), "quay.io/k0sproject/k0s:latest"),
        ):
            source = source_fixture()
            field = source
            for key in path[:-1]:
                field = field[key]
            field[path[-1]] = value
            records = self.records | {managed.LOG: encoded(source)}
            with self.subTest(path=path), self.assertRaises(ValueError):
                self.replay(self.run, records, capture=pins | {"native_sha256": self.digests(records)})
        for raw in (b'{"passed":true}\n', self.records[managed.LOG] + b"{}\n",
                    self.records[managed.LOG].replace(b'"version": 1', b'"version": 1, "version": 1', 1)):
            records = self.records | {managed.LOG: raw}
            with self.subTest(raw=raw[:32]), self.assertRaises(ValueError):
                self.replay(self.run, records, capture=pins | {"native_sha256": self.digests(records)})

    def test_legacy_and_protected_invocations_reach_the_same_guest_guard(self):
        uname = self.root / "uname"
        uname.write_text("#!/bin/bash\nprintf 'not a guest\\n'\n")
        uname.chmod(0o700)
        script = Path(__file__).with_name(managed.SCRIPT)
        for args, env, code in (
            ((uid(1),), {"E2E_MANAGED_ETCD_SOURCE": "1"}, 1),
            (("--fresh-smoke", uid(1)), {}, 1),
            (("--fresh-smoke", "bad UID"), {}, 2),
            ((uid(1),), {}, 2),
        ):
            with self.subTest(args=args, env=env):
                result = subprocess.run(("/bin/bash", script, *args), env={"PATH": str(self.root), **env},
                                        capture_output=True, check=False)
                self.assertEqual(result.returncode, code)
                self.assertFalse(result.stdout)
                if code == 1:
                    self.assertIn(b"inside an initialized Bedrock development guest", result.stderr)
