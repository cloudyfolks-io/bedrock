import hashlib
import json
import shutil
import subprocess
import sys
import unittest
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import Mock, patch

import release_core_panel as panel
from release_core_evidence import CORE_STAGE_CHECKS
from release_grouped_smoke import StageGuest, StageRun


GUEST_UID = "10000000-0000-0000-0000-000000000001"
VM_UID = "10000000-0000-0000-0000-000000000002"
NONCE = "1" * 32
BINDING = "2" * 64
GUEST = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
TEST_SHA = "3" * 64


def observations():
    return {
        "test": "TestPanelLoginAndStream", "guest_uid": GUEST_UID,
        "panel_login": {
            "user": "admin", "admin": True, "csrf_length": 43, "vm_uid": VM_UID,
            "without_csrf": 403, "with_csrf": 200,
        },
        "streaming": {
            "protocol": "bedrock.stream.v1", "event": "MODIFIED", "setting": "loki.retention-days",
            "value": "5", "refusal": "resource_not_allowed", "foreign_origin": 403,
        },
    }


def captured_record(test_sha=TEST_SHA):
    return observations() | {
        "schema": "bedrock-core-panel/v1", "stage": "fresh_install_sqlite", "nonce": NONCE,
        "binding_sha256": BINDING, "guest": GUEST.name, "lima_home": str(GUEST.lima_home), "test_sha256": test_sha,
    }


def encoded(record):
    return json.dumps(record).encode() + b"\n"


def pins_for(records):
    return {name: hashlib.sha256(raw).hexdigest() for name, raw in records.items()}


class PanelReplayTest(unittest.TestCase):
    def setUp(self):
        directory = Path(self.enterContext(TemporaryDirectory())).resolve()
        info = directory.stat()
        self.run = StageRun(NONCE, BINDING, panel.STAGE, directory, (info.st_dev, info.st_ino),
                            CORE_STAGE_CHECKS[panel.STAGE], (), datetime.now(timezone.utc), GUEST, None)
        self.status = {"exit": 0, "group_empty": True, "interrupted": False, "process_group": 10}
        self.records = {panel.LOG: encoded(captured_record()), panel.EXIT: encoded(self.status)}
        self.pins = {"expected_guest_uid": GUEST_UID, "expected_vm_uid": VM_UID, "test_sha256": TEST_SHA}

    def replay(self, *, run=None, records=None, capture_sha256=None, **pins):
        records = self.records if records is None else records
        return panel.replay_core_panel(
            run or self.run, records=records, capture_sha256=pins_for(records) if capture_sha256 is None else capture_sha256,
            **(self.pins | pins),
        )

    def test_exact_capture_binds_both_checks(self):
        proof = self.replay()
        self.assertEqual(set(proof), {"panel_login", "streaming"})
        for check in proof:
            self.assertEqual(proof[check]["native_sha256"], pins_for(self.records))
            self.assertEqual(proof[check]["observed"], observations()[check])

    def test_rejects_another_run_cluster_fixture_binary_or_edited_bytes(self):
        for kwargs in (
            {"run": replace(self.run, nonce="4" * 32)},
            {"run": replace(self.run, binding_sha256="4" * 64)},
            {"run": replace(self.run, guest=StageGuest("br-0000000000000000", Path("/var/tmp/brup.0000000000000000")))},
            {"expected_guest_uid": VM_UID},
            {"expected_vm_uid": GUEST_UID},
            {"test_sha256": "4" * 64},
        ):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError):
                self.replay(**kwargs)

    def test_rejects_nil_or_shared_guest_and_vm_uids_even_with_matching_capture(self):
        nil = "00000000-0000-0000-0000-000000000000"
        for guest_uid, vm_uid in ((nil, VM_UID), (GUEST_UID, nil), (nil, nil), (GUEST_UID, GUEST_UID)):
            record = captured_record()
            record["guest_uid"] = guest_uid
            record["panel_login"] = record["panel_login"] | {"vm_uid": vm_uid}
            records = self.records | {panel.LOG: encoded(record)}
            with self.subTest(guest_uid=guest_uid, vm_uid=vm_uid), self.assertRaisesRegex(ValueError, "exact guest"):
                self.replay(records=records, expected_guest_uid=guest_uid, expected_vm_uid=vm_uid)

    def test_rejects_edited_bytes(self):
        for kwargs in (
            {"records": self.records | {panel.LOG: self.records[panel.LOG] + b"\n"},
             "capture_sha256": pins_for(self.records)},
        ):
            with self.subTest(kwargs=kwargs), self.assertRaises(ValueError):
                self.replay(**kwargs)

    def test_rejects_generic_success_missing_watch_and_nonclean_exit_even_with_matching_digests(self):
        for native in (
            b"PASS\n",
            encoded({"result": "pass"}),
            encoded(captured_record() | {"test": "TestOther"}),
            encoded(captured_record() | {"streaming": observations()["streaming"] | {"event": "ADDED"}}),
            encoded(captured_record() | {"panel_login": observations()["panel_login"] | {"admin": 1}}),
            encoded(captured_record() | {"cookie": "private"}),
            self.records[panel.LOG].replace(b'"test":', b'"test":"TestOther","test":'),
        ):
            with self.subTest(native=native), self.assertRaises(ValueError):
                self.replay(records=self.records | {panel.LOG: native})
        for status in ({"exit": 1}, {"group_empty": False}, {"interrupted": True}, {"output_truncated": True}):
            with self.subTest(status=status), self.assertRaises(ValueError):
                self.replay(records=self.records | {panel.EXIT: encoded(self.status | status)})

    def owned_runner(self):
        inputs = Path(self.enterContext(TemporaryDirectory())).resolve()
        script = inputs / panel.SCRIPT
        script.parent.mkdir(parents=True)
        shutil.copyfile(Path(__file__).parent.parent / panel.SCRIPT, script)
        script.chmod(0o400)
        runner = Mock(
            identity=GUEST, evidence=self.run.directory, evidence_info=self.run.directory.stat(),
            not_after=self.run.not_after, inputs=inputs, input_files={panel.SCRIPT, panel.TEST_BIN},
        )
        runner.capture_fresh_check.return_value = pins_for(self.records)
        return runner, self.pins | {"script_sha256": hashlib.sha256(script.read_bytes()).hexdigest()}

    def test_owned_runner_calls_exact_command_and_checks_retained_bytes(self):
        for name, raw in self.records.items():
            path = self.run.directory / name
            path.write_bytes(raw)
            path.chmod(0o600)
        runner, pins = self.owned_runner()
        with patch.object(panel, "GuestRunner", type(runner)):
            proof, capture_sha256 = panel.capture_core_panel(self.run, runner, **pins)
            self.assertEqual((proof, capture_sha256), (self.replay(), pins_for(self.records)))
            runner.capture_fresh_check.assert_called_once_with(
                panel.SCRIPT, ("--fresh-evidence", NONCE, BINDING, GUEST.name, GUEST_UID, VM_UID, TEST_SHA),
                seconds=660, check="panel",
            )
            (self.run.directory / panel.LOG).write_bytes(b"edited")
            with self.assertRaisesRegex(ValueError, "differs from the owned command"):
                panel.capture_core_panel(self.run, runner, **pins)
            runner.input_files.remove(panel.TEST_BIN)
            with self.assertRaisesRegex(ValueError, "requires the exact owned guest"):
                panel.capture_core_panel(self.run, runner, **pins)

    def test_rejects_wrong_script_digest_before_capture(self):
        runner, pins = self.owned_runner()
        with patch.object(panel, "GuestRunner", type(runner)), self.assertRaisesRegex(ValueError, "digest mismatch"):
            panel.capture_core_panel(self.run, runner, **(pins | {"script_sha256": "4" * 64}))
        runner.capture_fresh_check.assert_not_called()

    def test_rejects_runner_with_different_deadline_before_capture(self):
        runner, pins = self.owned_runner()
        runner.not_after += timedelta(seconds=1)
        with (patch.object(panel, "GuestRunner", type(runner)),
              self.assertRaisesRegex(ValueError, "requires the exact owned guest")):
            panel.capture_core_panel(self.run, runner, **pins)
        runner.capture_fresh_check.assert_not_called()


@unittest.skipUnless(sys.platform == "linux" and shutil.which("jq"), "requires GNU file tools and jq")
class PanelGuestShellTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.script = root / "inputs" / panel.SCRIPT
        self.script.parent.mkdir(parents=True)
        shutil.copyfile(Path(__file__).parent.parent / panel.SCRIPT, self.script)
        self.test_bin = root / "inputs" / panel.TEST_BIN
        self.test_bin.parent.mkdir()
        self.password = root / "password"
        self.password.write_text("private-password\n")
        self.password.chmod(0o600)
        self.tokens = root / "tokens"
        self.tokens.mkdir(mode=0o700)
        for user in ("admin", "carol"):
            token = self.tokens / user
            token.write_text(f"private-{user}\n")
            token.chmod(0o600)

    def guest_shell(self, body, *, pin=None):
        self.test_bin.unlink(missing_ok=True)
        self.test_bin.write_text(
            "#!/bin/bash\n"
            "set -eu\n"
            "[[ $* == '-test.count=1 -test.v -test.timeout 10m -test.run ^TestPanelLoginAndStream$' ]]\n"
            "[[ $NS == acme-web && $PROJECT == web && $VM == vm1 && $BEDROCK_HOST == fixture.test ]]\n"
            "[[ $ADMIN_PASSWORD == private-password && $TOKEN_ADMIN == private-admin && $TOKEN_VIEWER == private-carol ]]\n"
            "printf '%s\\n' \"$ADMIN_PASSWORD\" \"$TOKEN_ADMIN\" 'Set-Cookie: private-session'\n"
            "printf '%s\\n' \"$TOKEN_VIEWER\" 'detail' >&2\n"
            + body
        )
        self.test_bin.chmod(0o500)
        digest = hashlib.sha256(self.test_bin.read_bytes()).hexdigest()
        # Exercise the real collector with temporary credentials and a synthetic test binary.
        completed = subprocess.run(
            ("/bin/bash", "-c", r'''
set -euo pipefail
kubectl() {
    echo 'detail from kubectl' >&2
    case "$*" in
      *'setting platform.host'*) echo fixture.test ;;
      *'secret bedrock-ca'*) printf cert | base64 ;;
      *) return 1 ;;
    esac
}
stat() {
    command stat "$@" | sed "s/^$(id -u):/0:/"
}
source "$1"
panel_fresh_evidence "${@:2}"
''', "test", str(self.script), str(self.password), str(self.tokens), NONCE, BINDING, GUEST.name,
             GUEST_UID, VM_UID, pin or digest),
            capture_output=True, timeout=10,
        )
        return completed, digest

    def test_only_allowlisted_proof_goes_to_host(self):
        body = f"""printf '%s\\n' '{json.dumps(observations())}' >"$E2E_PANEL_PROOF"\n"""
        result, digest = self.guest_shell(body)
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, b"")
        self.assertEqual(json.loads(result.stdout), captured_record(digest))

        with_secret = observations() | {"streaming": observations()["streaming"] | {"cookie": "private-session"}}
        for command, pin in (
            (body, TEST_SHA),
            (body + "exit 1\n", None),
            ("exit 0\n", None),
            (f"""printf '%s\\n' '{json.dumps(with_secret)}' >"$E2E_PANEL_PROOF"\n""", None),
        ):
            with self.subTest(command=command, pin=pin):
                result, _ = self.guest_shell(command, pin=pin)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual((result.stdout, result.stderr), (b"", b""))
