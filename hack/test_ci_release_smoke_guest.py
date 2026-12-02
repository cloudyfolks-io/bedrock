import errno
import fcntl
import hashlib
import json
import os
import platform
import signal
import subprocess
import tempfile
import time
import unittest
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import release_core_teardown as core_teardown
import release_smoke_guest as guest
import release_smoke_host as host
from release_core_evidence import CORE_STAGE_CHECKS
from release_grouped_smoke import StageGuest, StageRun


BACKEND = """#!/usr/bin/python3
import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path

op, *args = sys.argv[1:]
if op == "preflight":
    assert not args
    assert "LIMA_HOME" not in os.environ
    assert "KUBECONFIG" not in os.environ
    assert not Path("/proc/self/fd/200").exists()
    assert Path.cwd() == Path(os.environ["HOME"]) == Path(os.environ["TMPDIR"])
    if MODE == "preflight-failure":
        sys.exit(5)
    if MODE == "preflight-timeout":
        time.sleep(60)
    if MODE == "preflight-interrupted":
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        os.kill(os.getppid(), signal.SIGTERM)
        time.sleep(60)
    if MODE == "preflight-overflow":
        sys.stderr.write("x" * 200000)
    print(json.dumps({
        "profile": "bedrock-offline-single-qemu-guest/v3",
        "network": "isolated-control-only" if MODE == "preflight-wrong-network" else "private-loopback-restricted-user",
    }))
    sys.exit(0)
home = Path(os.environ["LIMA_HOME"])
disks = home / "_disks"
if op == "check-image":
    image = json.loads(Path(args[0]).read_bytes())["images"][0]
    print(json.dumps({
        "format": "raw" if MODE == "wrong-image-format" else image["format"],
        "sha256": image["digest"].split(":", 1)[1],
        "backing": "/unknown" if MODE == "backing-image" else None,
        "external_data": "/unknown" if MODE == "external-image-data" else None,
    }))
    if MODE == "collect-overflow":
        sys.stdout.write(" " * 200000)
elif op == "start":
    config = json.loads(Path(args[0]).read_bytes())
    (home / config["guest"]).mkdir()
    if MODE == "start-failure":
        sys.exit(7)
elif op == "list":
    names = [] if (home / ".runner" / "deleted").exists() else sorted(path.name for path in home.glob("br-*"))
    if not names and MODE in ("inventory-stderr-overflow", "inventory-stdout-overflow"):
        sys.stderr.write("x" * 200000)
    print(json.dumps(names))
    if not names and MODE == "inventory-stdout-overflow":
        sys.stdout.write(" " * 200000)
elif op == "disk-list":
    names = (sorted(path.name for path in disks.iterdir())
             if disks.exists() and not (home / ".runner" / "disk-deleted").exists() else [])
    if not names and MODE == "inventory-stderr-overflow":
        sys.stderr.write("x" * 200000)
    print(json.dumps(names))
elif op == "disk-create":
    disks.mkdir(exist_ok=True)
    (disks / args[0]).mkdir()
    if MODE == "ext4-failure" and args[0].startswith("sqlite-cri-"):
        sys.exit(6)
    if args[0].startswith("sqlite-cri-"):
        (disks / args[0] / "data.raw").touch(mode=0o600)
elif op == "disk-delete":
    if MODE == "disk-residue":
        (home / ".runner" / "disk-deleted").touch()
    else:
        (disks / args[0] / "data.raw").unlink(missing_ok=True)
        (disks / args[0]).rmdir()
elif op == "delete":
    if MODE == "guest-residue":
        (home / ".runner" / "deleted").touch()
    else:
        (home / args[0]).rmdir()
    if MODE == "delete-failure":
        sys.exit(8)
    if MODE == "delete-diagnostics":
        sys.stdout.write("x" * 200000)
elif op in ("sqlite-runtime", "sqlite-custody"):
    if MODE in ("sqlite-disconnect", "delete-failure"):
        sys.exit(255)
    if MODE == "output-overflow":
        sys.stdout.write("x" * 200000)
    if MODE == "command-timeout":
        time.sleep(60)
    print("{}")
elif op == "shell":
    if MODE == "command-timeout":
        subprocess.Popen(["/usr/bin/sleep", "60"])
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        print(os.getpid(), flush=True)
        time.sleep(60)
    elif MODE == "unmarked-child":
        print(subprocess.Popen(["/usr/bin/sleep", "60"], stdin=subprocess.DEVNULL,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).pid, flush=True)
    elif MODE == "output-overflow":
        sys.stdout.write("x" * 200000)
    elif args[-3] == "capture":
        raw, behavior = args[-2:]
        sys.stdout.buffer.write(bytes.fromhex(raw))
        sys.stdout.buffer.flush()
        sys.stderr.write("collector diagnostics\\n")
        if behavior == "stdout-overflow":
            sys.stdout.write(" " * 200000)
        elif behavior == "stderr-overflow":
            sys.stderr.write("x" * 200000)
        elif behavior == "nonzero":
            sys.exit(7)
        elif behavior == "late-stderr":
            sys.stderr.flush()
            parent_stat = Path(f"/proc/{os.getpid()}/stat")
            if os.fork() == 0:
                os.close(sys.stdout.fileno())
                while parent_stat.read_bytes().rsplit(b") ", 1)[1][0:1] != b"Z":
                    time.sleep(0.01)
                time.sleep(0.15)
                os.write(sys.stderr.fileno(), b"proxy closed\\n")
                os._exit(0)
        elif behavior == "open-pipe":
            subprocess.Popen(["/usr/bin/sleep", "60"])
        elif behavior == "timeout":
            time.sleep(60)
    else:
        print(json.dumps({"args": args, "env": dict(os.environ),
                          "fd_closed": not Path(f"/proc/self/fd/{args[-1]}").exists()}))
else:
    sys.exit(9)
"""


@unittest.skipUnless(platform.system() == "Linux" and platform.machine() == "x86_64" and os.getuid() != 0,
                     "requires unprivileged Linux amd64")
class GuestRunnerTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix="bedrock-guest-test.")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.pool = self.root / "lima"
        self.pool.mkdir(mode=0o700)
        self.evidence = self.root / "evidence"
        self.evidence.mkdir(mode=0o700)
        self.inputs = self.root / "inputs"
        self.inputs.mkdir(mode=0o700)
        self.script = self.inputs / "e2e-upgrade-exact-guest.sh"
        self.script.write_text("Guest script consumed only by the simulated backend.\n")
        self.script.chmod(0o500)
        self.base = self.root / "base.img"
        self.base.write_bytes(b"fixed mock image")
        self.base.chmod(0o400)
        self.digest = hashlib.sha256(self.base.read_bytes()).hexdigest()
        self.contract = self.root / "fixture.json"
        self.backend = self.root / "fixture"
        self.addCleanup(patch.stopall)
        patch.object(guest, "LIMA_ROOT", self.pool).start()
        patch.object(guest, "STOP_GRACE", 0.15).start()
        patch.object(guest.shutil, "disk_usage", return_value=SimpleNamespace(free=guest.DISK_STOP_BYTES)).start()
        self.identity = guest.new_guest_identity()
        self.approve_backend()

    def approve_backend(self, mode="pass", *, sqlite_cri_disk=False):
        self.backend.unlink(missing_ok=True)
        self.contract.unlink(missing_ok=True)
        first, rest = BACKEND.split("\n", 1)
        self.backend.write_text(f"{first}\nMODE = {mode!r}\n{rest}")
        self.backend.chmod(0o500)
        contract = {
            "schema": guest.FIXTURE_SCOPE, "host": "linux-amd64", "guest_limit": 1,
            "network": "private-loopback-restricted-user", "host_mounts": "one-read-only-input",
            "process_scope": "same-uid-private-home-token",
            "image_policy": guest.IMAGE_POLICY, "image_format": "qcow2",
            "fixture_log_limit_bytes": guest.FIXTURE_LOG_LIMIT,
            "executable_sha256": hashlib.sha256(self.backend.read_bytes()).hexdigest(),
        }
        if sqlite_cri_disk:
            contract["sqlite_cri_disk"] = guest.SQLITE_CRI_SERIAL
        self.contract.write_text(json.dumps(contract))
        self.contract.chmod(0o400)
        self.fixture = guest.FixturePin(self.contract, hashlib.sha256(self.contract.read_bytes()).hexdigest(),
                                        self.backend)

    def runner(self, **overrides):
        arguments = dict(identity=self.identity, evidence=self.evidence, inputs=self.inputs,
                         input_files=[self.script.name], base=self.base, base_sha256=self.digest,
                         fixture=self.fixture, not_after=datetime.now(timezone.utc) + timedelta(minutes=1))
        return guest.GuestRunner(**(arguments | overrides))

    def sqlite_cri_runner(self, mode="pass"):
        self.approve_backend(mode, sqlite_cri_disk=True)
        uuid = "4ced942c-b266-44cf-86a6-6d241fc091ad"
        uuid_file = self.inputs / guest.SQLITE_CRI_UUID_FILE
        uuid_file.write_bytes(guest.sqlite_cri_uuid_bytes(self.identity.name, uuid))
        uuid_file.chmod(0o400)
        return self.runner(osd=True, sqlite_cri_uuid=uuid, input_files=[self.script.name, uuid_file.name])

    def verified_attachment_fixture(self, identity, image):
        self.assertEqual(identity, self.identity)
        name = f"sqlite-cri-{identity.name[3:]}"
        self.assertEqual(image, identity.lima_home / "_disks" / name / "data.raw")
        self.assertTrue(image.is_file())
        self.assertFalse((identity.lima_home / identity.name).exists())
        return {"guest": identity.name, "disk": name, "serial": guest.SQLITE_CRI_SERIAL,
                "filesystem_uuid": "4ced942c-b266-44cf-86a6-6d241fc091ad"}

    def test_sqlite_cri_start_and_cleanup_bind_both_owned_disks(self):
        runner = self.sqlite_cri_runner()
        runner.start(verify_signed_attachment=self.verified_attachment_fixture)
        config = json.loads((self.evidence / "guest-config.json").read_bytes())
        self.assertEqual(config["additionalDisks"], [
            {"name": runner.disk, "format": False},
            {"name": runner.sqlite_cri_disk, "format": False, "serial": guest.SQLITE_CRI_SERIAL,
             "filesystem_uuid": runner.sqlite_cri_uuid},
        ])
        self.assertEqual(json.loads((self.evidence / "disks-started.log").read_bytes()),
                         [runner.disk, runner.sqlite_cri_disk])
        self.assertEqual(runner.cleanup()["owned_disks"], [])
        self.assertTrue((self.evidence / "sqlite-cri-disk-delete-exit.json").exists())
        self.assertTrue((self.evidence / "disk-delete-exit.json").exists())

    def test_sqlite_cri_partial_preparation_and_start_clean_up_both_attempted_disks(self):
        for mode, status in (("ext4-failure", 6), ("start-failure", 7)):
            with self.subTest(mode=mode):
                self.evidence = self.root / mode
                self.evidence.mkdir(mode=0o700)
                runner = self.sqlite_cri_runner(mode)
                with self.assertRaises(subprocess.CalledProcessError) as error:
                    runner.start(verify_signed_attachment=self.verified_attachment_fixture)
                self.assertEqual(error.exception.returncode, status)
                self.assertEqual(runner.start_attempted, mode == "start-failure")
                runner.cleanup()
                self.assertFalse(runner.home.exists())
                self.assertTrue((self.evidence / "sqlite-cri-disk-delete-exit.json").exists())
                self.assertTrue((self.evidence / "disk-delete-exit.json").exists())
                (self.inputs / guest.SQLITE_CRI_UUID_FILE).unlink()

    def test_sqlite_cri_requires_explicit_fixture_capability_and_exact_sealed_uuid(self):
        uuid = "4ced942c-b266-44cf-86a6-6d241fc091ad"
        with self.assertRaisesRegex(ValueError, "explicit disk policy"):
            self.runner(sqlite_cri_uuid=uuid)
        with self.assertRaisesRegex(ValueError, "fixture contract"):
            self.runner(osd=True, sqlite_cri_uuid=uuid)
        self.approve_backend(sqlite_cri_disk=True)
        with self.assertRaisesRegex(ValueError, "sealed UUID"):
            self.runner(osd=True, sqlite_cri_uuid=uuid)
        file = self.inputs / guest.SQLITE_CRI_UUID_FILE
        file.write_bytes(guest.sqlite_cri_uuid_bytes(self.identity.name, uuid.replace("4ced", "0ced")))
        file.chmod(0o400)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.runner(osd=True, sqlite_cri_uuid=uuid, input_files=[self.script.name, file.name])

    def test_sqlite_cri_signed_attachment_required_before_boot(self):
        runner = self.sqlite_cri_runner()
        with self.assertRaisesRegex(ValueError, "signed attachment verifier"):
            runner.start()
        self.assertFalse(runner.home.exists())

        def foreign(identity, image):
            return self.verified_attachment_fixture(identity, image) | {"guest": "br-0000000000000000"}

        with self.assertRaisesRegex(ValueError, "signed attachment differs"):
            runner.start(verify_signed_attachment=foreign)
        self.assertFalse(runner.start_attempted)
        runner.cleanup()
        self.assertFalse(runner.home.exists())

    @unittest.skipUnless(Path("/usr/bin/qemu-system-x86_64").is_file(), "requires desktop QEMU")
    def test_cleanup_fences_both_disks_while_a_marked_qmp_child_is_alive(self):
        runner = self.sqlite_cri_runner()
        runner.start(verify_signed_attachment=self.verified_attachment_fixture)
        with subprocess.Popen(
            ("/usr/bin/qemu-system-x86_64", "-machine", "none", "-nodefaults", "-display", "none",
             "-name", runner.identity.name, "-qmp", "stdio"),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True,
        ) as child:
            try:
                with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
                    runner.cleanup()
                record = json.loads((self.evidence / "host-after-delete.json").read_bytes())
                self.assertEqual([process["pid"] for process in record["host"]["owned_processes"]], [child.pid])
                self.assertEqual(sorted(path.name for path in (runner.home / "_disks").iterdir()),
                                 [runner.disk, runner.sqlite_cri_disk])
                self.assertFalse((self.evidence / "guest-cleanup.json").exists())
            finally:
                try:
                    out, _ = child.communicate(b'{"execute":"qmp_capabilities"}\n{"execute":"quit"}\n', timeout=5)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.communicate(timeout=5)
                    raise
            self.assertIn(b'"QMP"', out)
            self.assertEqual(child.returncode, 0)

    def capture_identity(self, runner, *, phase="deployed", raw=b'{"observation":1}\n', behavior="success", seconds=10):
        return runner.capture_release_identity(
            self.script.name, ("capture", raw.hex(), behavior), seconds=seconds, phase=phase,
        )

    def test_core_teardown_binds_both_fresh_stages_to_the_owned_disk_cleanup(self):
        for stage, checks in CORE_STAGE_CHECKS.items():
            with self.subTest(stage=stage), patch.object(core_teardown, "LIMA_ROOT", self.pool):
                evidence = self.root / stage
                evidence.mkdir(mode=0o700)
                info = evidence.stat()
                identity = guest.new_guest_identity()
                runner = self.runner(osd=True, identity=StageGuest(identity.name, identity.lima_home), evidence=evidence)
                run = StageRun("1" * 32, "2" * 64, stage, evidence, (info.st_dev, info.st_ino), checks,
                               (), runner.not_after, runner.identity, None)
                runner.start()
                with self.assertRaisesRegex(ValueError, "requires completed cleanup"):
                    host.record_core_guest_teardown(run, runner)
                runner.cleanup()
                self.assertFalse(runner.identity.lima_home.exists())

                with self.assertRaisesRegex(ValueError, "requires an approved fresh core stage"):
                    host.record_core_guest_teardown(replace(run, stage="databases"), runner)
                native_record = evidence / "host-after-removal.json"
                raw = native_record.read_bytes()
                native_record.write_bytes(raw + b"\n")
                with self.assertRaisesRegex(ValueError, "differs from the owned cleanup"):
                    host.record_core_guest_teardown(run, runner)
                self.assertFalse((evidence / "teardown.json").exists())

                native_record.write_bytes(raw)
                digest = host.record_core_guest_teardown(run, runner)
                host.check_core_guest_teardown(run, expected_summary_sha256=digest)
                with self.assertRaisesRegex(ValueError, "differs from the owned stage summary"):
                    host.check_core_guest_teardown(run, expected_summary_sha256="3" * 64)
                native_record.write_bytes(raw + b"\n")
                with self.assertRaisesRegex(ValueError, "differs from native evidence"):
                    host.check_core_guest_teardown(run, expected_summary_sha256=digest)
                native_record.unlink()
                with self.assertRaises(FileNotFoundError):
                    host.check_core_guest_teardown(run, expected_summary_sha256=digest)

    def test_preflight_refuses_missing_or_changed_pins_and_extra_inputs(self):
        with patch.object(guest.subprocess, "Popen") as spawn:
            with self.assertRaisesRegex(ValueError, "independently reviewed"):
                self.runner(fixture=None)
            with self.assertRaisesRegex(ValueError, "approval pin"):
                self.runner(fixture=guest.FixturePin(self.contract, "0" * 64, self.backend))
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                self.runner(base_sha256="0" * 64)
            self.backend.chmod(0o700)
            self.backend.write_bytes(self.backend.read_bytes() + b"\n")
            with self.assertRaisesRegex(ValueError, "fixture executable"):
                self.runner()
            self.approve_backend()
            (self.inputs / "unexpected").symlink_to(self.base)
            with self.assertRaisesRegex(ValueError, "unexpected guest input"):
                self.runner()
            spawn.assert_not_called()
        self.assertFalse(self.identity.lima_home.exists())

    def test_fixture_preflight_uses_approved_bytes_without_inherited_context(self):
        executable, _ = guest.fixture_bytes(self.fixture)
        self.backend.unlink()
        with self.base.open("rb") as file:
            inherited = fcntl.fcntl(file, fcntl.F_DUPFD, 200)
            self.addCleanup(os.close, inherited)
            self.assertEqual(inherited, 200)
            self.assertTrue(os.get_inheritable(inherited))
            with patch.dict(os.environ, {"LIMA_HOME": "/unexpected", "KUBECONFIG": "/unexpected"}):
                guest.fixture_preflight(executable)
        self.assertEqual(list(self.pool.iterdir()), [])

    def test_fixture_preflight_bounds_output_and_time_and_requires_exact_profile(self):
        for mode, error, message in (
            ("preflight-failure", subprocess.CalledProcessError, "non-zero exit status 5"),
            ("preflight-overflow", ValueError, "output exceeded"),
            ("preflight-wrong-network", ValueError, "approved profile and network"),
            ("preflight-timeout", subprocess.TimeoutExpired, "timed out"),
        ):
            with self.subTest(mode=mode):
                self.approve_backend(mode)
                executable, _ = guest.fixture_bytes(self.fixture)
                with patch.object(guest, "PREFLIGHT_SECONDS", 0.5), self.assertRaisesRegex(error, message):
                    guest.fixture_preflight(executable)
                self.assertEqual(list(self.pool.iterdir()), [])

    def test_sigterm_during_preflight_stops_and_reaps_the_fixture_group(self):
        self.approve_backend("preflight-interrupted")
        executable, _ = guest.fixture_bytes(self.fixture)
        popen = subprocess.Popen
        original = signal.getsignal(signal.SIGTERM)
        processes = []

        def unexpected_term(_signum, _frame):
            self.fail("preflight did not handle SIGTERM")

        def spawn(*args, **kwargs):
            self.assertIsNot(signal.getsignal(signal.SIGTERM), unexpected_term)
            self.assertTrue(kwargs["start_new_session"])
            process = popen(*args, **kwargs)
            processes.append(process)
            return process

        signal.signal(signal.SIGTERM, unexpected_term)
        try:
            with (patch.object(guest.subprocess, "Popen", side_effect=spawn),
                  patch.object(guest, "PREFLIGHT_SECONDS", 2),
                  self.assertRaisesRegex(InterruptedError, "fixture preflight interrupted")):
                guest.fixture_preflight(executable)
            self.assertIs(signal.getsignal(signal.SIGTERM), unexpected_term)
        finally:
            signal.signal(signal.SIGTERM, original)
        self.assertEqual(len(processes), 1)
        process = processes[0]
        self.assertEqual(process.returncode, -signal.SIGKILL)
        with self.assertRaises(ChildProcessError):
            os.waitpid(process.pid, os.WNOHANG)
        with self.assertRaises(ProcessLookupError):
            os.killpg(process.pid, 0)
        self.assertEqual(list(self.pool.iterdir()), [])

    def test_sigterm_during_preflight_handler_restoration_cancels_success(self):
        executable, _ = guest.fixture_bytes(self.fixture)
        install = signal.signal
        previous = signal.getsignal(signal.SIGTERM)

        def interrupt_on_restore(signum, handler):
            if signum == signal.SIGTERM and handler is previous:
                signal.raise_signal(signal.SIGTERM)
            return install(signum, handler)

        with (patch.object(guest.signal, "signal", side_effect=interrupt_on_restore),
              self.assertRaisesRegex(InterruptedError, "fixture preflight interrupted")):
            guest.fixture_preflight(executable)
        self.assertIs(signal.getsignal(signal.SIGTERM), previous)
        self.assertEqual(list(self.pool.iterdir()), [])

    def test_exact_config_guest_command_and_no_host_context(self):
        runner = self.runner(osd=True)
        fd = os.open(self.base, os.O_RDONLY)
        inherited = fcntl.fcntl(fd, fcntl.F_DUPFD, 200)
        self.addCleanup(os.close, fd)
        self.addCleanup(os.close, inherited)
        self.assertTrue(os.get_inheritable(inherited))
        host_context = dict(HOME="/untrusted-home", LIMA_HOME="/untrusted-lima", SSH_AUTH_SOCK="/agent",
                            KUBECONFIG="/context", AWS_PROFILE="host", HTTPS_PROXY="host",
                            XDG_RUNTIME_DIR="/untrusted-runtime", PATH="/untrusted-path")
        try:
            with patch.dict(os.environ, host_context):
                runner.start()
                log = runner.shell(self.script.name, ("two words", str(inherited)), seconds=10, label="test")
            config = json.loads((self.evidence / "guest-config.json").read_bytes())
            self.assertEqual(config["images"], [
                {"location": str(self.base), "arch": "x86_64", "digest": f"sha256:{self.digest}", "format": "qcow2"},
            ])
            self.assertEqual(config["additionalDisks"], [{"name": runner.disk, "format": False}])
            self.assertEqual(config["mounts"], [
                {"location": str(self.inputs), "mountPoint": str(self.inputs), "writable": False},
            ])
            self.assertEqual(config["isolation"], "isolated-control-only")
            observed = json.loads(log.read_bytes())
            self.assertEqual(observed["args"], [
                self.identity.name, "--", "sudo", "/usr/bin/env", "-i", f"PATH={guest.PATH}",
                "/bin/bash", str(self.script), "two words", str(inherited),
            ])
            self.assertTrue(observed["fd_closed"])
            self.assertTrue(all(observed["env"].get(key) != value for key, value in host_context.items()))
            self.assertEqual(observed["env"]["LIMA_HOME"], str(self.identity.lima_home))
            self.assertEqual(observed["env"]["XDG_CONFIG_HOME"], str(runner.control))
        finally:
            runner.cleanup()
        self.assertTrue((self.evidence / "guest-cleanup.json").is_file())
        self.assertFalse(self.identity.lima_home.exists())

    def test_forward_receipt_and_exact_invocation(self):
        runner = self.runner()
        try:
            runner.start()
            log = runner.forward()
            frame = json.loads(log.read_bytes())
            self.assertEqual(log.name, "upgrade.log")
            self.assertEqual(frame["args"][-2], str(self.inputs))
            self.assertLessEqual(abs(int(frame["args"][-1]) - time.time()), 2)
            exit_record = self.evidence / "upgrade-exit.json"
            captured = tuple(hashlib.sha256(path.read_bytes()).hexdigest() for path in (log, exit_record))
            log.write_bytes(b"rewritten log")
            exit_record.write_bytes(b"rewritten exit record")
            self.assertEqual(runner.forward_digests, captured)
        finally:
            proof = runner.forward_teardown(nonce="1" * 32, binding_sha256="2" * 64)
        self.assertEqual(set(proof), {"guest_absent", "disks_absent", "private_home_absent", "processes_absent"})
        self.assertTrue((self.evidence / guest.FORWARD_NATIVE_TEARDOWN).exists())
        self.assertFalse(self.identity.lima_home.exists())

    def test_forward_discards_captured_digests_when_its_post_command_check_fails(self):
        runner = self.runner()
        try:
            runner.start()
            with (patch.object(runner, "check_inputs", side_effect=[None, ValueError("inputs changed")]),
                  self.assertRaisesRegex(ValueError, "inputs changed")):
                runner.forward()
            self.assertTrue((self.evidence / "upgrade-exit.json").is_file())
            self.assertIsNone(runner.forward_digests)
        finally:
            runner.cleanup()

    def test_release_identity_returns_original_stdout_and_exit_pins_per_phase(self):
        runner = self.runner()
        runner.start()
        self.addCleanup(runner.cleanup)
        for phase in ("deployed", "restored", "completed"):
            with self.subTest(phase=phase):
                raw = f'{{ "sample": "{phase}" }}\n'.encode()
                pins = self.capture_identity(runner, phase=phase, raw=raw)
                label = f"work-release-identity-{phase}"
                stdout = self.evidence / f"{label}.log"
                exit_record = self.evidence / f"{label}-exit.json"
                self.assertEqual(stdout.read_bytes(), raw)
                self.assertEqual((self.evidence / f"{label}.stderr").read_bytes(), b"collector diagnostics\n")
                result = json.loads(exit_record.read_bytes())
                self.assertGreater(result.pop("process_group"), 0)
                self.assertEqual(result, {"exit": 0, "interrupted": False, "group_empty": True})
                expected = {path.name: hashlib.sha256(path.read_bytes()).hexdigest() for path in (stdout, exit_record)}
                for path in (stdout, exit_record):
                    path.write_bytes(b"rewritten")
                self.assertEqual(pins, expected)
                with self.assertRaises(TypeError):
                    pins[stdout.name] = "0" * 64
                for path in self.evidence.glob(f"{label}*"):
                    path.unlink()
                with (patch.object(guest.subprocess, "Popen") as spawn,
                      self.assertRaisesRegex(ValueError, "capture phase already attempted")):
                    self.capture_identity(runner, phase=phase)
                spawn.assert_not_called()
        self.assertIsNone(runner.forward_digests)

    def test_release_identity_pins_do_not_read_back_evidence(self):
        runner = self.runner()
        runner.start()
        self.addCleanup(runner.cleanup)
        check_inputs = runner.check_inputs
        expected = {}
        exit_record = self.evidence / "work-release-identity-deployed-exit.json"

        def replace_records():
            check_inputs()
            if exit_record.exists():
                for path in (self.evidence / "work-release-identity-deployed.log", exit_record):
                    expected[path.name] = hashlib.sha256(path.read_bytes()).hexdigest()
                    path.write_bytes(b"rewritten")

        with patch.object(runner, "check_inputs", side_effect=replace_records):
            pins = self.capture_identity(runner)
        self.assertEqual(len(expected), 2)
        self.assertEqual(pins, expected)

    def test_fresh_checks_use_distinct_owned_structured_captures(self):
        runner = self.runner()
        runner.start()
        self.addCleanup(runner.cleanup)
        raw = b'{"observation":1}\n'
        args = ("capture", raw.hex(), "success")
        for check in ("ceph-osd", "managed-etcd", "panel-fixture", "panel"):
            with self.subTest(check=check):
                pins = runner.capture_fresh_check(self.script.name, args, seconds=10, check=check)
                log = self.evidence / f"work-fresh-{check}.log"
                exit_record = self.evidence / f"work-fresh-{check}-exit.json"
                self.assertEqual(log.read_bytes(), raw)
                self.assertEqual(pins, {
                    path.name: hashlib.sha256(path.read_bytes()).hexdigest() for path in (log, exit_record)
                })
        with patch.object(guest.subprocess, "Popen") as spawn:
            with self.assertRaisesRegex(ValueError, "invalid fresh guest capture check"):
                runner.capture_fresh_check(self.script.name, args, seconds=10, check="../panel")
            with self.assertRaisesRegex(ValueError, "capture phase already attempted"):
                runner.capture_fresh_check(self.script.name, args, seconds=10, check="panel")
            spawn.assert_not_called()

    def test_sqlite_transport_failure_confirms_guest_teardown_before_raising(self):
        for mode, error in (("sqlite-disconnect", subprocess.CalledProcessError),
                            ("output-overflow", ValueError), ("command-timeout", subprocess.TimeoutExpired)):
            with self.subTest(mode=mode):
                evidence = self.root / mode
                evidence.mkdir(mode=0o700)
                self.approve_backend(mode)
                runner = self.runner(identity=guest.new_guest_identity(), evidence=evidence, osd=True)
                runner.start()
                capture = runner._capture_command
                limit = 0.2 if mode == "command-timeout" else 4
                with patch.object(runner, "_capture_command", side_effect=lambda argv, _, label: capture(argv, limit, label)):
                    with self.assertRaises(error):
                        runner.capture_sqlite_custody("frozen", b"{}", b"{}", "2" * 64)
                self.assertFalse(runner.ready)
                self.assertFalse(runner.home.exists())
                self.assertEqual(json.loads((evidence / "guest-cleanup.json").read_bytes())["delete_exit"], 0)
                with self.assertRaisesRegex(ValueError, "not ready"):
                    runner.capture_sqlite_runtime("restored", "1" * 64, "2" * 64, seconds=30)
                self.assertTrue(runner.cleanup()["guest_absent"])
                with self.assertRaisesRegex(ValueError, "already attempted"):
                    runner.cleanup()

    def test_sqlite_transport_failure_fences_guest_if_teardown_is_unconfirmed(self):
        self.approve_backend("delete-failure")
        runner = self.runner()
        runner.start()
        with self.assertRaisesRegex(ValueError, "owned guest teardown is unconfirmed"):
            runner.capture_sqlite_runtime("deployed", "1" * 64, "2" * 64, seconds=30)
        self.assertFalse(runner.ready)
        self.assertTrue(runner.home.exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())
        with self.assertRaisesRegex(ValueError, "already attempted"):
            runner.cleanup()

    def test_release_identity_rejects_invalid_structured_stdout(self):
        invalid = (b"", b"\xff", b"[]", b"{}\n{}", b'{"value":NaN}', b'{"value":{"key":1,"key":2}}')
        for index, raw in enumerate(invalid):
            with self.subTest(raw=raw):
                evidence = self.root / f"invalid-{index}"
                evidence.mkdir(mode=0o700)
                runner = self.runner(identity=guest.new_guest_identity(), evidence=evidence)
                runner.start()
                try:
                    with self.assertRaisesRegex(ValueError, "structured guest command"):
                        self.capture_identity(runner, raw=raw)
                    for path in evidence.glob("work-release-identity-deployed*"):
                        path.unlink()
                    with (patch.object(guest.subprocess, "Popen") as spawn,
                          self.assertRaisesRegex(ValueError, "capture phase already attempted")):
                        self.capture_identity(runner)
                    spawn.assert_not_called()
                finally:
                    runner.cleanup()

    def test_release_identity_drains_late_proxy_stderr_before_reaping(self):
        runner = self.runner()
        runner.start()
        self.addCleanup(runner.cleanup)
        pins = self.capture_identity(runner, behavior="late-stderr")
        label = "work-release-identity-deployed"
        self.assertEqual((self.evidence / f"{label}.stderr").read_bytes(),
                         b"collector diagnostics\nproxy closed\n")
        result = json.loads((self.evidence / f"{label}-exit.json").read_bytes())
        self.assertTrue(result["group_empty"])
        self.assertFalse(result["interrupted"])
        self.assertIn(f"{label}-exit.json", pins)

    def test_release_identity_rejects_overflow_open_pipes_timeout_and_nonzero_exit(self):
        for behavior, seconds, error, message in (
            ("stdout-overflow", 10, ValueError, "output exceeded"),
            ("stderr-overflow", 10, ValueError, "output exceeded"),
            ("open-pipe", 10, ValueError, "left command output open"),
            ("open-pipe", 0.25, subprocess.TimeoutExpired, "timed out"),
            ("timeout", 0.25, subprocess.TimeoutExpired, "timed out"),
            ("nonzero", 10, subprocess.CalledProcessError, "non-zero exit status 7"),
        ):
            with self.subTest(behavior=behavior, seconds=seconds):
                evidence = self.root / f"{behavior}-{seconds}"
                evidence.mkdir(mode=0o700)
                runner = self.runner(identity=guest.new_guest_identity(), evidence=evidence)
                runner.start()
                try:
                    with self.assertRaisesRegex(error, message):
                        self.capture_identity(runner, behavior=behavior, seconds=seconds)
                    for extension in (".log", ".stderr"):
                        self.assertLessEqual(
                            (evidence / f"work-release-identity-deployed{extension}").stat().st_size, guest.RECORD_LIMIT,
                        )
                    result = json.loads((evidence / "work-release-identity-deployed-exit.json").read_bytes())
                    self.assertTrue(result["group_empty"])
                    self.assertEqual(result["interrupted"], behavior != "nonzero")
                    self.assertEqual(result.get("output_truncated", False), behavior.endswith("-overflow"))
                finally:
                    runner.cleanup()

    def test_release_identity_pins_one_directory_across_evidence_renames(self):
        label = "work-release-identity-deployed"
        for swap_at in ("directory-open", "stdout-open"):
            with self.subTest(swap_at=swap_at):
                evidence = self.root / swap_at
                evidence.mkdir(mode=0o700)
                original = self.root / f"{swap_at}-original"
                replacement = self.root / f"{swap_at}-replacement"
                runner = self.runner(identity=guest.new_guest_identity(), evidence=evidence)
                runner.start()
                real_open = os.open
                files = {f"{label}.log", f"{label}.stderr", f"{label}-exit.json"}
                target = evidence if swap_at == "directory-open" else f"{label}.log"

                def swap_on_open(path, flags, *args, **kwargs):
                    name = Path(path) if swap_at == "directory-open" else Path(path).name
                    if name == target:
                        evidence.rename(original)
                        evidence.mkdir(mode=0o700)
                    return real_open(path, flags, *args, **kwargs)

                try:
                    with (patch.object(guest.os, "open", side_effect=swap_on_open),
                          self.assertRaisesRegex(ValueError, "guest evidence directory changed")):
                        self.capture_identity(runner)
                    self.assertEqual(list(evidence.iterdir()), [])
                    saved = {path.name for path in original.iterdir()} & files
                    self.assertEqual(saved, files if swap_at == "stdout-open" else set())
                finally:
                    if original.exists():
                        evidence.rename(replacement)
                        original.rename(evidence)
                    runner.cleanup()

    def test_release_identity_writes_exclusively_when_symlinks_appear_after_spawn(self):
        runner = self.runner()
        runner.start()
        self.addCleanup(runner.cleanup)
        target = self.root / "untouched"
        target.write_bytes(b"untouched")
        save_command = runner.save_command
        for phase, suffix in (("deployed", ".log"), ("restored", ".stderr"), ("completed", "-exit.json")):
            with self.subTest(phase=phase, suffix=suffix):
                link = self.evidence / f"work-release-identity-{phase}{suffix}"

                def add_symlink(*args, **kwargs):
                    link.symlink_to(target)
                    return save_command(*args, **kwargs)

                with patch.object(runner, "save_command", side_effect=add_symlink), self.assertRaises(FileExistsError):
                    self.capture_identity(runner, phase=phase)
                self.assertEqual(link.readlink(), target)
                self.assertEqual(target.read_bytes(), b"untouched")

    def test_release_identity_checks_phase_lifecycle_and_final_input_pin(self):
        runner = self.runner()
        with self.assertRaisesRegex(ValueError, "guest is not ready"):
            self.capture_identity(runner)
        runner.start()
        try:
            with (patch.object(guest.subprocess, "Popen") as spawn,
                  self.assertRaisesRegex(ValueError, "invalid guest release identity capture phase")):
                self.capture_identity(runner, phase="../restored")
            spawn.assert_not_called()
            with (patch.object(runner, "check_inputs", side_effect=[None, ValueError("inputs changed")]),
                  self.assertRaisesRegex(ValueError, "inputs changed")):
                self.capture_identity(runner)
            self.assertTrue((self.evidence / "work-release-identity-deployed-exit.json").is_file())
        finally:
            runner.cleanup()
        with self.assertRaisesRegex(ValueError, "guest is not ready"):
            self.capture_identity(runner, phase="restored")

    def test_failed_start_cleans_up_and_never_uses_expired_approval_for_commands(self):
        self.approve_backend("start-failure")
        runner = self.runner(osd=True)
        with self.assertRaises(subprocess.CalledProcessError):
            runner.start()
        runner.not_after = datetime.now(timezone.utc) - timedelta(seconds=1)
        self.assertTrue(runner.cleanup()["lima_home_absent"])
        self.assertFalse(self.identity.lima_home.exists())

    def test_unsafe_image_is_rejected_before_guest_or_osd_start(self):
        for mode in ("wrong-image-format", "backing-image", "external-image-data", "collect-overflow"):
            with self.subTest(mode=mode):
                self.approve_backend(mode)
                self.evidence = self.root / f"evidence-{mode}"
                self.evidence.mkdir(mode=0o700)
                runner = self.runner(osd=True)
                with self.assertRaisesRegex(ValueError, "pinned standalone base image|output exceeded"):
                    runner.start()
                self.assertIsNone(runner.cleanup())
                self.assertFalse(runner.start_attempted)
                self.assertFalse(runner.disks_attempted)
                self.assertFalse(self.identity.lima_home.exists())
                self.assertLessEqual((self.evidence / "base-image-check.log").stat().st_size, guest.RECORD_LIMIT)

    def test_output_cap_aborts_guest_command_and_preserves_cleanup(self):
        self.approve_backend("output-overflow")
        runner = self.runner()
        try:
            runner.start()
            with patch.object(guest, "OUTPUT_LIMIT", 4096):
                with self.assertRaisesRegex(ValueError, "output exceeded"):
                    runner.forward()
            self.assertEqual((self.evidence / "upgrade.log").stat().st_size, 4096)
            result = json.loads((self.evidence / "upgrade-exit.json").read_bytes())
            self.assertTrue(result["output_truncated"])
            self.assertIsNone(runner.forward_digests)
        finally:
            runner.cleanup()

    def test_delete_caps_diagnostics_without_stopping_successful_cleanup(self):
        self.approve_backend("delete-diagnostics")
        runner = self.runner(osd=True)
        runner.start()
        self.assertTrue(runner.cleanup()["lima_home_absent"])
        self.assertEqual((self.evidence / "guest-delete.log").stat().st_size, guest.RECORD_LIMIT)
        result = json.loads((self.evidence / "guest-delete-exit.json").read_bytes())
        self.assertGreater(result.pop("process_group"), 0)
        self.assertEqual(result, {"exit": 0, "interrupted": False, "output_truncated": True, "group_empty": True})

    def test_cleanup_inventory_truncates_stderr_without_skipping_osd_deletion(self):
        self.approve_backend("inventory-stderr-overflow")
        runner = self.runner(osd=True)
        runner.start()
        self.assertTrue(runner.cleanup()["lima_home_absent"])
        self.assertTrue((self.evidence / "disk-delete-exit.json").is_file())
        for label in ("guests-deleted", "disks-deleted"):
            self.assertEqual(json.loads((self.evidence / f"{label}.log").read_bytes()), [])
            self.assertEqual((self.evidence / f"{label}.stderr").stat().st_size, guest.RECORD_LIMIT)
            result = json.loads((self.evidence / f"{label}-exit.json").read_bytes())
            self.assertTrue(result["output_truncated"])

    def test_cleanup_inventory_rejects_oversized_stdout_even_with_valid_json_prefix(self):
        self.approve_backend("inventory-stdout-overflow")
        runner = self.runner(osd=True)
        runner.start()
        with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
            runner.cleanup()
        self.assertEqual(json.loads((self.evidence / "guests-deleted.log").read_bytes()), [])
        self.assertFalse((runner.home / self.identity.name).exists())
        self.assertTrue((runner.home / "_disks" / runner.disk).exists())
        self.assertFalse((self.evidence / "disk-delete-exit.json").exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_delete_and_inventory_run_even_when_evidence_storage_is_full(self):
        runner = self.runner(osd=True)
        runner.start()
        with patch.object(runner, "save_command", side_effect=OSError(errno.ENOSPC, "disk full")) as save:
            with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
                runner.cleanup()
        self.assertEqual([call.args[0] for call in save.call_args_list],
                         ["guest-delete", "guests-deleted", "disk-delete", "disks-deleted"])
        self.assertFalse((runner.home / self.identity.name).exists())
        self.assertFalse((runner.home / "_disks" / runner.disk).exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_osd_start_checks_stop_floor_on_both_filesystems(self):
        for low in (self.evidence, self.pool):
            with self.subTest(path=low):
                def usage(path):
                    return SimpleNamespace(free=guest.DISK_STOP_BYTES - (path == low))

                runner = self.runner(osd=True)
                with patch.object(guest.shutil, "disk_usage", side_effect=usage):
                    with self.assertRaisesRegex(ValueError, "below 25 GiB"):
                        runner.start()
                self.assertFalse(self.identity.lima_home.exists())

    def test_osd_running_command_stops_at_disk_floor_and_cleanup_ignores_it(self):
        self.approve_backend("command-timeout")
        runner = self.runner(osd=True)
        runner.start()
        deadline = time.monotonic() + 0.25

        def usage(path):
            return SimpleNamespace(free=guest.DISK_STOP_BYTES - (path == self.pool and time.monotonic() >= deadline))

        with patch.object(guest.shutil, "disk_usage", side_effect=usage), \
                patch.object(guest, "DISK_POLL_SECONDS", 0.05):
            with self.assertRaisesRegex(ValueError, "below 25 GiB"):
                runner.shell(self.script.name, (), seconds=10, label="floor")
            self.assertTrue(runner.cleanup()["lima_home_absent"])
        pid = int((self.evidence / "work-floor.log").read_text())
        with self.assertRaises(ChildProcessError):
            os.waitpid(pid, os.WNOHANG)

    def test_successful_command_waits_for_unmarked_transient_child(self):
        self.approve_backend("unmarked-child")
        runner = self.runner()
        try:
            runner.start()
            log = runner.shell(self.script.name, (), seconds=10, label="unmarked-child")
            self.assertFalse(Path(f"/proc/{int(log.read_text())}").exists())
        finally:
            runner.cleanup()

    def test_unconfirmed_group_blocks_command_and_cleanup_receipts(self):
        runner = self.runner()
        runner.start()
        send = guest.send_group
        with patch.object(guest, "send_group", side_effect=lambda process, sig: sig == 0 or send(process, sig)), \
                patch.object(guest, "REAP_SECONDS", 0.1):
            with self.assertRaisesRegex(ValueError, "process group did not empty"):
                runner.forward()
        result = json.loads((self.evidence / "upgrade-exit.json").read_bytes())
        self.assertFalse(result["group_empty"])
        self.assertIsNone(runner.forward_digests)
        with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
            runner.cleanup()
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())
        self.assertTrue(self.identity.lima_home.exists())

    def test_cleanup_retains_home_without_independent_disk_absence(self):
        self.approve_backend("disk-residue")
        runner = self.runner(osd=True)
        runner.start()
        with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
            runner.cleanup()
        self.assertTrue(self.identity.lima_home.exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())
        observation = json.loads((self.evidence / "host-after-delete.json").read_bytes())
        self.assertTrue(observation["guest_absent"])
        self.assertFalse(observation["disks_absent"])
        self.assertEqual(json.loads((self.evidence / "disks-deleted.log").read_bytes()), [])
        with self.assertRaisesRegex(ValueError, "already attempted"):
            runner.cleanup()

    def test_cleanup_retains_home_when_guest_path_remains_after_successful_list(self):
        self.approve_backend("guest-residue")
        runner = self.runner(osd=True)
        runner.start()
        with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
            runner.cleanup()
        self.assertEqual(json.loads((self.evidence / "guests-deleted.log").read_bytes()), [])
        self.assertTrue((self.identity.lima_home / self.identity.name).exists())
        self.assertTrue((self.identity.lima_home / "_disks" / runner.disk).exists())
        self.assertFalse((self.evidence / "disk-delete.log").exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_cleanup_retains_home_after_delete_failure(self):
        self.approve_backend("delete-failure")
        runner = self.runner()
        runner.start()
        with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
            runner.cleanup()
        self.assertTrue(self.identity.lima_home.exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_cleanup_retains_home_with_owned_mount(self):
        runner = self.runner()
        runner.start()
        mounts = {"owned_processes": [], "owned_mounts": [str(self.identity.lima_home / "mount")]}
        with patch.object(guest, "host_inventory", return_value=mounts):
            with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
                runner.cleanup()
        self.assertTrue(self.identity.lima_home.exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_cleanup_detects_detached_owned_process_despite_empty_fixture_list(self):
        runner = self.runner()
        runner.start()
        with subprocess.Popen([f"mock-{runner.token}", "60"], executable="/usr/bin/sleep",
                              start_new_session=True) as detached:
            try:
                with self.assertRaisesRegex(ValueError, "cleanup unconfirmed"):
                    runner.cleanup()
                observation = json.loads((self.evidence / "host-after-delete.json").read_bytes())
                self.assertEqual([item["pid"] for item in observation["host"]["owned_processes"]], [detached.pid])
            finally:
                detached.kill()
        self.assertTrue(self.identity.lima_home.exists())
        self.assertFalse((self.evidence / "guest-cleanup.json").exists())

    def test_timeout_kills_group_and_reaps_command(self):
        self.approve_backend("command-timeout")
        runner = self.runner()
        try:
            runner.start()
            with self.assertRaises(subprocess.TimeoutExpired):
                runner.shell(self.script.name, (), seconds=0.35, label="timeout")
            pid = int((self.evidence / "work-timeout.log").read_text())
            with self.assertRaises(ChildProcessError):
                os.waitpid(pid, os.WNOHANG)
            result = json.loads((self.evidence / "work-timeout-exit.json").read_bytes())
            self.assertEqual(result, {"exit": -signal.SIGKILL, "interrupted": True,
                                      "process_group": pid, "group_empty": True})
        finally:
            runner.cleanup()
        self.assertFalse(self.identity.lima_home.exists())

    def test_cancellation_kills_group_and_reaps_command(self):
        self.approve_backend("command-timeout")
        runner = self.runner()
        runner.start()

        def cancel(*_):
            raise InterruptedError("test cancellation")

        previous = signal.signal(signal.SIGALRM, cancel)
        try:
            signal.setitimer(signal.ITIMER_REAL, 0.35)
            with self.assertRaisesRegex(InterruptedError, "test cancellation"):
                runner.shell(self.script.name, (), seconds=15, label="cancel")
            pid = int((self.evidence / "work-cancel.log").read_text())
            with self.assertRaises(ChildProcessError):
                os.waitpid(pid, os.WNOHANG)
        finally:
            signal.setitimer(signal.ITIMER_REAL, 0)
            signal.signal(signal.SIGALRM, previous)
            runner.cleanup()
        self.assertFalse(self.identity.lima_home.exists())


if __name__ == "__main__":
    unittest.main()
