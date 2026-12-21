import hashlib
import json
import os
import subprocess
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
import release_smoke_support as support
from release_smoke_testlib import TARGET_VERSION, binding_for


LOG_UUID = "4ac3a985-04e4-4a43-9c2d-b5de52d014bb"


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


class FreshInstallTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        mount = root / "inputs"
        assets = mount / "assets"
        assets.mkdir(parents=True)
        archive, binaries = support.names(TARGET_VERSION)
        sums = f"{'1' * 64}  {archive}\n{'2' * 64}  {binaries[0]}\n{'3' * 64}  {binaries[1]}\n".encode()
        sums_path = assets / support.SUMS
        sums_path.write_bytes(sums)
        sums_path.chmod(0o400)
        binding = binding_for({"bedrock": {"digest": f"sha256:{'4' * 64}"},
                               "fabric": {"ref": FABRIC_REF}}, "1" * 64, digest(sums))
        self.inputs = {"binding": binding, "asset_directory": assets, "bundle": assets / archive,
                       "linux_binaries": {"amd64": assets / binaries[0]}}
        harness = {install.HARNESS_ROOT / name: Path(__file__).parent.parent / name for name in install.HARNESS}
        harness.update({path: Path(__file__).with_name(path.name) for path in install.GUEST_FILES})
        for path, original in harness.items():
            path = mount / path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(original.read_bytes())
            path.chmod(0o400)
        self.crictl = mount / install.CRICTL
        self.crictl_bytes = b"\x7fELF\x02\x01\x01" + bytes(9) + b"\x02\x00\x3e\x00" + b"fixture"
        self.crictl.write_bytes(self.crictl_bytes)
        self.crictl.chmod(0o400)
        self.crictl_sha256 = digest(self.crictl_bytes)
        info = root.stat()
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        nonce = "5" * 32
        self.run_state = StageRun(nonce, _attempt_identity(binding, nonce)["binding_sha256"], install.STAGE, root,
                                  (info.st_dev, info.st_ino), CORE_STAGE_CHECKS[install.STAGE], (),
                                  datetime.now(timezone.utc), guest, None)
        self.runner = Mock(
            spec=GuestRunner, identity=guest, evidence=root, evidence_info=info, inputs=mount,
            input_files={*harness, install.CRICTL, *(path.relative_to(mount) for path in
                                     (sums_path, self.inputs["bundle"], assets / binaries[0]))},
            not_after=self.run_state.not_after, disk="osd", ready=True, cleanup_attempted=False,
            reap_unconfirmed=False,
        )
        self.runner.capture_fresh_check = GuestRunner.capture_fresh_check.__get__(self.runner)
        self.runner.sqlite_cri_disk = f"sqlite-cri-{guest.name[3:]}"
        self.runner.sqlite_cri_uuid = LOG_UUID
        self.manifest = mount / install.SQLITE_CRI_UUID_FILE
        self.manifest.write_bytes(install.sqlite_cri_uuid_bytes(guest.name, LOG_UUID))
        self.manifest.chmod(0o400)
        self.runner.input_files.add(Path(self.manifest.name))
        self.runner._shell = GuestRunner._shell.__get__(self.runner)
        self.enterContext(patch.object(install.os, "statvfs", return_value=SimpleNamespace(f_flag=os.ST_RDONLY)))
        self.uid = "10000000-0000-0000-0000-000000000001"

    def test_harness_pins_match_the_working_tree(self):
        # A harness edit must move its pin in the same change, or the release smoke refuses the source.
        repo = Path(__file__).resolve().parents[1]
        for name, (mode, pin) in install.HARNESS.items():
            with self.subTest(name=name):
                path = repo / name
                self.assertEqual(digest(path.read_bytes()), pin)
                self.assertEqual(mode == "100755", os.access(path, os.X_OK))

    def test_e2e_init_runs_without_a_kubectl_on_the_host(self):
        # A fresh Ubuntu host has no kubectl (exit 127); e2e-init falls back to the one k0s embeds.
        script = (Path(__file__).resolve().parents[1] / "hack/e2e-init.sh").read_text()
        wrapper = script.index("if ! command -v kubectl >/dev/null 2>&1; then")
        self.assertIn("exec /usr/local/bin/k0s kubectl", script[wrapper:wrapper + 300])
        body = script.split("\ntrap dump EXIT\n", 1)[1]
        self.assertLess(body.index("command -v kubectl"), body.index("kubectl get nodes"))
        self.assertLess(wrapper, script.index('run_init "$bin" init'))

    def test_prepare_pins_script_and_uses_approved_source_commit(self):
        binding = self.inputs["binding"]
        with patch.object(install, "harness_files", return_value={}) as harness_files:
            files = install.fresh_install_files(self.runner.inputs, binding)
        harness_files.assert_called_once_with(self.runner.inputs, binding["source_sha"],
                                             install.HARNESS_ROOT, install.HARNESS, install.HARNESS)
        self.assertEqual(files.keys(), install.GUEST_FILES.keys())
        for path, (raw, executable) in files.items():
            self.assertEqual(digest(raw), install.GUEST_FILES[path])
            self.assertEqual(executable, path == install.SCRIPT)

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
        self.assertEqual(
            install.capture_fresh_install(run, runner=self.runner, inputs=self.inputs,
                                          crictl_sha256=self.crictl_sha256, sqlite_log_uuid=LOG_UUID),
            (self.uid, pins),
        )
        args = (
            "shell", run.guest.name, "--", "sudo", "/usr/bin/env", "-i", f"PATH={PATH}", "/bin/bash",
            str(self.runner.inputs / install.SCRIPT), str(self.inputs["asset_directory"]), TARGET_VERSION,
            "1" * 64, "2" * 64, run.guest.name, run.nonce, run.binding_sha256, self.crictl_sha256, LOG_UUID,
        )
        self.runner._capture_command.assert_called_once_with(args, 120 * 60, "work-fresh-install")
        with self.assertRaisesRegex(ValueError, "verified artifact handoff"):
            install.capture_fresh_install(run, runner=self.runner, inputs=self.inputs | {"bundle": Path("/foreign")},
                                          crictl_sha256=self.crictl_sha256, sqlite_log_uuid=LOG_UUID)
        with self.assertRaisesRegex(ValueError, "unsupported guest runner path"):
            install.capture_fresh_install(run, runner=self.runner,
                                          inputs=self.inputs | {"asset_directory": self.runner.inputs / "bad;path"},
                                          crictl_sha256=self.crictl_sha256, sqlite_log_uuid=LOG_UUID)
        self.runner._capture_command.assert_called_once()

        self.runner.sqlite_cri_disk = self.runner.sqlite_cri_uuid = None
        self.runner.input_files.remove(Path(self.manifest.name))
        self.manifest.unlink()
        self.runner._capture_command.reset_mock()
        self.assertEqual(install.capture_fresh_install(run, runner=self.runner, inputs=self.inputs,
                                                      crictl_sha256=self.crictl_sha256), (self.uid, pins))
        self.runner._capture_command.assert_called_once_with(args[:-1], 120 * 60, "work-fresh-install")

        with self.assertRaisesRegex(ValueError, "owned guest command"):
            install.replay_fresh_install(run, records=records | {install.EXIT: records[install.EXIT] + b"\n"},
                                         capture_sha256=pins)
        nil = {**records, install.LOG: json.dumps(native | {"guest_uid": "00000000-0000-0000-0000-000000000000"}).encode()}
        with self.assertRaisesRegex(ValueError, "approved attempt"):
            install.replay_fresh_install(run, records=nil, capture_sha256={k: digest(v) for k, v in nil.items()})
        records[install.LOG] = json.dumps(native | {"admin_password": "must stay in guest"}).encode()
        with self.assertRaisesRegex(ValueError, "unexpected fields"):
            install.replay_fresh_install(run, records=records, capture_sha256={k: digest(v) for k, v in records.items()})

    def test_requires_independent_pin_and_mounted_amd64_bytes(self):
        with self.assertRaisesRegex(ValueError, "launcher must supply"):
            install.capture_fresh_install(self.run_state, runner=self.runner, inputs=self.inputs,
                                          crictl_sha256=self.crictl_sha256, sqlite_log_uuid=None)
        for pin, error in ((None, "independently pinned"), ("a" * 64, "approval pin")):
            with self.subTest(pin=pin), self.assertRaisesRegex(ValueError, error):
                install.capture_fresh_install(self.run_state, runner=self.runner, inputs=self.inputs,
                                              crictl_sha256=pin, sqlite_log_uuid=LOG_UUID)
        arm64 = self.crictl_bytes[:18] + b"\xb7\x00" + self.crictl_bytes[20:]
        self.crictl.unlink()
        self.crictl.write_bytes(arm64)
        self.crictl.chmod(0o400)
        with self.assertRaisesRegex(ValueError, "Linux amd64 executable"):
            install.capture_fresh_install(self.run_state, runner=self.runner, inputs=self.inputs,
                                          crictl_sha256=digest(arm64), sqlite_log_uuid=LOG_UUID)
        self.runner.input_files.remove(install.CRICTL)
        with self.assertRaisesRegex(ValueError, "independently pinned"):
            install.capture_fresh_install(self.run_state, runner=self.runner, inputs=self.inputs,
                                          crictl_sha256=self.crictl_sha256, sqlite_log_uuid=LOG_UUID)
        self.runner._capture_command.assert_not_called()

    def test_refuses_foreign_uuid_and_rebound_manifest_before_guest_command(self):
        def capture(uuid):
            return install.capture_fresh_install(self.run_state, runner=self.runner, inputs=self.inputs,
                                                 crictl_sha256=self.crictl_sha256, sqlite_log_uuid=uuid)
        with self.assertRaisesRegex(ValueError, "guest allocation"):
            capture(LOG_UUID.replace("4ac3", "0ac3"))
        self.manifest.unlink()
        self.manifest.write_bytes(install.sqlite_cri_uuid_bytes("br-0000000000000000", LOG_UUID))
        self.manifest.chmod(0o400)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            capture(LOG_UUID)
        self.runner.sqlite_cri_disk = self.runner.sqlite_cri_uuid = None
        with self.assertRaisesRegex(ValueError, "unallocated"):
            capture(None)
        self.runner._capture_command.assert_not_called()

    def test_guest_phase_failures_keep_raw_output_private_and_preserve_exit(self):
        script = Path(__file__).with_name(install.SCRIPT.name).read_text()
        fail = script[script.index("fail() {"):].split("\n}\n", 1)[0] + "\n}"
        log = self.run_state.directory / "guest-install.log"
        messages = (
            "bundle or binary checksum failed",
            "bundle release metadata extraction failed",
            "dedicated SQLite CRI log mount setup failed",
            "e2e-init harness failed",
            "kube-system UID query failed",
        )
        for status, message in enumerate(messages, 21):
            with self.subTest(message=message):
                invocation = f"fail '{message}' \"$?\""
                self.assertIn(invocation, script)
                command = f"""set -euo pipefail
{fail}
exec 3>&1 4>&2 >"$1" 2>&1
(printf '%s\\n' 'fixture credential'; printf '%s\\n' 'raw diagnostic' >&2; exit "$2") 3>&- 4>&- ||
  {invocation}
"""
                result = subprocess.run(("bash", "-c", command, "guest", str(log), str(status)), capture_output=True)
                self.assertEqual(result.returncode, status)
                self.assertEqual(result.stdout, b"")
                self.assertEqual(result.stderr, f"fresh install: {message}\n".encode())
                self.assertEqual(log.read_bytes(), b"fixture credential\nraw diagnostic\n")


class GuestInputMountTest(unittest.TestCase):
    """Run the script's exact inputs-mount checks against a stubbed findmnt."""

    def check(self, mount):
        script = (Path(__file__).resolve().parent / install.SCRIPT).read_text()
        start = script.index("inputs_mount=$(findmnt")
        end = script.index("\n", script.index("guest inputs must be read-only'", start))
        harness = (
            'set -euo pipefail\n'
            'fail() { printf "%s\\n" "$1" >&2; exit 1; }\n'
            'findmnt() { [[ $* == "-rn -o FSTYPE,SOURCE,OPTIONS --mountpoint /inputs" ]] && printf "%s" "$MOUNT"; }\n'
            'inputs=/inputs\n' + script[start:end] + '\nprintf ok\n'
        )
        return subprocess.run(("/bin/bash", "-c", harness), env={"PATH": "/usr/bin:/bin", "MOUNT": mount},
                              capture_output=True, text=True, check=False)

    def test_requires_one_read_only_approved_mount(self):
        result = self.check("9p brinputs ro,relatime,access=client,trans=virtio\n")
        self.assertEqual((result.returncode, result.stdout), (0, "ok"), result.stderr)
        for mount, error in (
            ("9p brinputs rw,relatime\n", "read-only"),
            ("9p brinputs ro\ntmpfs tmpfs rw,relatime\n", "approved mount"),
            ("tmpfs tmpfs rw\n9p brinputs ro\n", "approved mount"),
            ("9p other ro\n", "approved mount"),
            ("", "approved mount"),
        ):
            with self.subTest(mount=mount):
                result = self.check(mount)
                self.assertEqual(result.returncode, 1)
                self.assertIn(error, result.stderr)


if __name__ == "__main__":
    unittest.main()
