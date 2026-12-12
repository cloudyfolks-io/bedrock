import hashlib
import json
import os
import subprocess
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import Mock

from release_core_ceph_osd import CAPTURE, CHECK, SCHEMA, SCRIPT, STAGE, capture_ceph_osd, replay_ceph_osd
from release_core_evidence import CORE_STAGE_CHECKS
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_guest import GuestRunner


GUEST_UID = "10000000-0000-0000-0000-000000000001"
CEPH_UID = "10000000-0000-0000-0000-000000000002"
FSID = "10000000-0000-0000-0000-000000000003"


class CoreCephOSDTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        info = self.root.stat()
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        due = datetime.now(timezone.utc) + timedelta(minutes=5)
        self.run_state = StageRun("1" * 32, "2" * 64, STAGE, self.root, (info.st_dev, info.st_ino),
                                  CORE_STAGE_CHECKS[STAGE], (), due, guest, None)
        self.args = (GUEST_UID, guest.name, self.run_state.nonce, self.run_state.binding_sha256)
        cluster = {"uid": CEPH_UID, "deleting": None, "phase": "Ready", "fsid": FSID}
        self.log = {
            "schema": SCHEMA, "guest_uid": GUEST_UID, "guest": guest.name, "nonce": self.run_state.nonce,
            "binding_sha256": self.run_state.binding_sha256,
            "before": cluster, "after": dict(cluster),
            "osds": {"fsid": FSID, "total": 1, "up": 1, "in": 1},
        }
        self.exit = {"exit": 0, "interrupted": False, "process_group": 10, "group_empty": True}

    def records(self):
        return {f"{CAPTURE}.log": json.dumps(self.log).encode(), f"{CAPTURE}-exit.json": json.dumps(self.exit).encode()}

    def replay(self, records, pins=None):
        if pins is None:
            pins = {name: hashlib.sha256(raw).hexdigest() for name, raw in records.items()}
        return replay_ceph_osd(self.run_state, expected_guest_uid=GUEST_UID, records=records, capture_sha256=pins)

    def test_guest_script_collects_native_api_and_monitor_fields(self):
        kubectl = self.root / "kubectl"
        kubectl.write_text(f"""#!/usr/bin/env bash
set -eu
case "$*" in
  *'get namespace kube-system '*) echo uid >>"$COMMAND_LOG"; printf '%s' '{GUEST_UID}' ;;
  *'get cephclusters.ceph.rook.io rook-ceph '*) echo cluster >>"$COMMAND_LOG"; printf '%s' '{json.dumps({
      "metadata": {"uid": CEPH_UID}, "status": {"phase": "Ready", "ceph": {"fsid": FSID}},
  })}' ;;
  *'exec deploy/rook-ceph-operator -- ceph '*'status -f json') echo status >>"$COMMAND_LOG"; printf '%s' '{json.dumps({
      "fsid": FSID, "osdmap": {"num_osds": 1, "num_up_osds": 1, "num_in_osds": 1},
  })}' ;;
  *) exit 3 ;;
esac
""")
        kubectl.chmod(0o700)
        script = Path(__file__).with_name(SCRIPT.name)
        command_log = self.root / "commands"
        env = {**os.environ, "PATH": f"{self.root}:{os.environ['PATH']}", "COMMAND_LOG": str(command_log)}
        raw = subprocess.check_output(("bash", script, *self.args), env=env)
        self.assertEqual(command_log.read_text().splitlines(), ["uid", "cluster", "status", "cluster", "uid"])
        self.assertEqual(json.loads(raw), self.log)
        self.assertEqual(self.replay(self.records() | {f"{CAPTURE}.log": raw})["fsid"], FSID)
        foreign = subprocess.run(("bash", script, CEPH_UID, *self.args[1:]), env=env, capture_output=True)
        self.assertNotEqual(foreign.returncode, 0)
        self.assertEqual(foreign.stdout, b"")

    def test_capture_requires_the_exact_owned_disk_and_script(self):
        info = self.root.stat()
        runner = Mock(spec=GuestRunner, identity=self.run_state.guest, evidence=self.root, evidence_info=info,
                      not_after=self.run_state.not_after, disk="osd", input_files={SCRIPT}, inputs=self.root,
                      ready=True, cleanup_attempted=False, reap_unconfirmed=False)
        script = self.root / SCRIPT
        raw = b"#!/usr/bin/env bash\n"
        script.write_bytes(raw)
        script.chmod(0o400)
        pin = hashlib.sha256(raw).hexdigest()
        capture_ceph_osd(self.run_state, runner=runner, expected_guest_uid=GUEST_UID, script_sha256=pin)
        runner.capture_fresh_check.assert_called_once_with(SCRIPT, self.args, seconds=90, check=CHECK)
        runner.capture_fresh_check.reset_mock()
        with self.assertRaises(ValueError):
            capture_ceph_osd(self.run_state, runner=runner, expected_guest_uid=GUEST_UID, script_sha256="0" * 64)
        runner.disk = None
        with self.assertRaisesRegex(ValueError, "owned single-OSD runner"):
            capture_ceph_osd(self.run_state, runner=runner, expected_guest_uid=GUEST_UID, script_sha256=pin)
        runner.capture_fresh_check.assert_not_called()

    def test_replay_rejects_foreign_or_inactive_map(self):
        for field, value in (("fsid", CEPH_UID), ("total", 2), ("up", False), ("in", 0)):
            with self.subTest(field=field):
                original = self.log["osds"][field]
                self.log["osds"][field] = value
                with self.assertRaisesRegex(ValueError, "one active OSD"):
                    self.replay(self.records())
                self.log["osds"][field] = original

    def test_replay_requires_original_pins_and_clean_exit(self):
        records = self.records()
        pins = {name: hashlib.sha256(raw).hexdigest() for name, raw in records.items()}
        self.log["nonce"] = "3" * 32
        with self.assertRaisesRegex(ValueError, "owned guest command"):
            self.replay(self.records(), pins)
        with self.assertRaisesRegex(ValueError, "approved attempt"):
            self.replay(self.records())
        self.exit["group_empty"] = False
        with self.assertRaisesRegex(ValueError, "clean command completion"):
            self.replay(self.records())

    def test_replay_rejects_deletion_or_replacement_during_monitor_sample(self):
        for field, value in (("deleting", "2026-12-02T12:00:00Z"), ("uid", GUEST_UID), ("phase", "Progressing")):
            with self.subTest(field=field):
                original = self.log["after"][field]
                self.log["after"][field] = value
                with self.assertRaisesRegex(ValueError, "CephCluster changed"):
                    self.replay(self.records())
                self.log["after"][field] = original
