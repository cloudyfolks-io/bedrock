import hashlib
import json
import os
import unittest
from datetime import datetime, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from types import MappingProxyType, SimpleNamespace
from unittest.mock import Mock, patch

import release_core_fresh_install as install
from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_guest import GuestRunner, PATH
from release_smoke_inputs import FABRIC_REF
from test_release_smoke_forward import TARGET_VERSION, binding_for, forward


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


class FreshInstallTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        mount = root / "inputs"
        assets = mount / "assets"
        assets.mkdir(parents=True)
        archive, binaries = forward.names(TARGET_VERSION)
        sums = f"{'1' * 64}  {archive}\n{'2' * 64}  {binaries[0]}\n{'3' * 64}  {binaries[1]}\n".encode()
        sums_path = assets / forward.SUMS
        sums_path.write_bytes(sums)
        sums_path.chmod(0o400)
        binding = binding_for({"bedrock": {"digest": f"sha256:{'4' * 64}"},
                               "fabric": {"ref": FABRIC_REF}}, "1" * 64, digest(sums))
        self.inputs = {"binding": binding, "asset_directory": assets, "bundle": assets / archive,
                       "linux_binaries": {"amd64": assets / binaries[0]}}
        harness = {install.HARNESS_ROOT / name: Path(__file__).parent.parent / name for name in install.HARNESS}
        harness[install.SCRIPT] = Path(__file__).with_name(install.SCRIPT.name)
        for path, original in harness.items():
            path = mount / path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(original.read_bytes())
            path.chmod(0o400)
        info = root.stat()
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        nonce = "5" * 32
        self.run_state = StageRun(nonce, _attempt_identity(binding, nonce)["binding_sha256"], install.STAGE, root,
                                  (info.st_dev, info.st_ino), CORE_STAGE_CHECKS[install.STAGE], (),
                                  datetime.now(timezone.utc), guest, None)
        self.runner = Mock(
            spec=GuestRunner, identity=guest, evidence=root, evidence_info=info, inputs=mount,
            input_files={*harness, *(path.relative_to(mount) for path in
                                     (sums_path, self.inputs["bundle"], assets / binaries[0]))},
            not_after=self.run_state.not_after, disk="osd", ready=True, cleanup_attempted=False,
            reap_unconfirmed=False,
        )
        self.runner.capture_fresh_check = GuestRunner.capture_fresh_check.__get__(self.runner)
        self.runner._shell = GuestRunner._shell.__get__(self.runner)
        self.enterContext(patch.object(install.os, "statvfs", return_value=SimpleNamespace(f_flag=os.ST_RDONLY)))
        self.uid = "10000000-0000-0000-0000-000000000001"

    def test_prepare_pins_script_and_uses_approved_source_commit(self):
        binding = self.inputs["binding"]
        with patch.object(install, "harness_files", return_value={}) as harness_files:
            files = install.fresh_install_files(self.runner.inputs, binding)
        harness_files.assert_called_once_with(self.runner.inputs, binding["source_sha"],
                                             install.HARNESS_ROOT, install.HARNESS, install.HARNESS)
        raw, executable = files[install.SCRIPT]
        self.assertEqual(digest(raw), install.SCRIPT_SHA256)
        self.assertIs(executable, True)

    def test_exact_arguments_and_native_data_custody(self):
        run = self.run_state
        native = {"schema": install.SCHEMA, "guest": run.guest.name, "nonce": run.nonce,
                  "binding_sha256": run.binding_sha256, "guest_uid": self.uid}
        status = {"exit": 0, "interrupted": False, "process_group": 10, "group_empty": True}
        records = {name: json.dumps(value).encode() for name, value in ((install.LOG, native), (install.EXIT, status))}
        pins = MappingProxyType({name: digest(raw) for name, raw in records.items()})
        for name, raw in records.items():
            path = run.directory / name
            path.write_bytes(raw)
            path.chmod(0o600)
        (run.directory / "work-fresh-install.stderr").write_bytes(b"not evidence")
        self.runner._capture_command.return_value = pins
        self.assertEqual(install.capture_fresh_install(run, runner=self.runner, inputs=self.inputs), (self.uid, pins))
        args = (
            "shell", run.guest.name, "--", "sudo", "/usr/bin/env", "-i", f"PATH={PATH}", "/bin/bash",
            str(self.runner.inputs / install.SCRIPT), str(self.inputs["asset_directory"]), TARGET_VERSION,
            "1" * 64, "2" * 64, run.guest.name, run.nonce, run.binding_sha256,
        )
        self.runner._capture_command.assert_called_once_with(args, 120 * 60, "work-fresh-install")
        with self.assertRaisesRegex(ValueError, "verified artifact handoff"):
            install.capture_fresh_install(run, runner=self.runner, inputs=self.inputs | {"bundle": Path("/foreign")})
        with self.assertRaisesRegex(ValueError, "unsupported guest runner path"):
            install.capture_fresh_install(run, runner=self.runner,
                                          inputs=self.inputs | {"asset_directory": self.runner.inputs / "bad;path"})
        self.runner._capture_command.assert_called_once()

        with self.assertRaisesRegex(ValueError, "owned guest command"):
            install.replay_fresh_install(run, records=records | {install.EXIT: records[install.EXIT] + b"\n"},
                                         capture_sha256=pins)
        records[install.LOG] = json.dumps(native | {"admin_password": "must stay in guest"}).encode()
        with self.assertRaisesRegex(ValueError, "unexpected fields"):
            install.replay_fresh_install(run, records=records, capture_sha256={k: digest(v) for k, v in records.items()})


if __name__ == "__main__":
    unittest.main()
