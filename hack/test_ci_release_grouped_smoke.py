import fcntl
import hashlib
import json
import os
import signal
import stat
import tempfile
import time
import unittest
from contextlib import contextmanager
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import MappingProxyType, SimpleNamespace
from unittest.mock import patch

import release_grouped_smoke as grouped
import release_smoke_forward as forward
import release_smoke_forward_stage as forward_stage
import release_smoke_guest as guest
import release_smoke_host as host
import release_smoke_inputs as smoke_inputs
from release_smoke_receipt import STAGES, parse_receipt
from test_release_smoke_forward import TARGET_VERSION, binding_for, make_bundle, put


BINDING = {
    "repository": "cloudyfolks-io/bedrock", "tag": "v9.0.0-proof", "source_sha": "1" * 40,
    "bedrock_index": "sha256:" + "2" * 64, "fabric_ref": "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + "3" * 64,
    "bundle_sha256": "4" * 64, "sha256sums_sha256": "5" * 64, "artifact_digest": "sha256:" + "6" * 64,
    "run_id": 3, "run_attempt": 1, "artifact_id": 4,
}


class GroupedSmokeTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.batch = self.root / "batch"
        self.batch.mkdir(mode=0o700)
        self.set_slot("slot")
        self.guests = {
            stage: grouped.StageGuest(name, self.root / f"{name}-home")
            for stage, name in zip(STAGES[:-1], ("br-forward", "br-sqlite", "br-databases"), strict=True)
        }
        self.calls = []
        self.runner_calls = []
        self.preparations = 0
        self.stages = dict.fromkeys(STAGES[:-1], self.stage)
        self.replays = {"forward": self.replay_forward, "fresh_install_sqlite": self.replay_sqlite}

    def set_slot(self, name):
        self.slot = self.root / name
        self.slot.mkdir(mode=0o700)
        info = self.slot.stat()
        self.slot_pin = grouped.SlotDirectoryPin(self.slot, info.st_dev, info.st_ino)
        self.locks = []
        for name in (".bedrock-exact-upgrade.lock", ".bedrock-storage-batch.lock", "pack.lock", "build.lock"):
            path = self.slot / name
            path.touch(mode=0o600)
            info = path.stat()
            self.locks.append(grouped.LockPin(path, info.st_dev, info.st_ino))

    def marker(self):
        return self.slot / grouped.SLOT_MARKER

    def assert_locks(self, held, *, unlocked=None):
        for lock in self.locks:
            with lock.path.open("rb") as file:
                if held and lock != unlocked:
                    with self.assertRaises(BlockingIOError):
                        fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                else:
                    fcntl.flock(file, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def proof(self, run, name, checks, leaf_override=None, observations=None, **override):
        observations = observations or {check: {"fixture": check} for check in checks}
        hashes = {check: grouped.write_record(run.directory / f"{name}-{check}.json", {
            "nonce": run.nonce, "binding_sha256": run.binding_sha256, "stage": run.stage,
            "check": check, "result": "pass", "observed": observations[check], **(leaf_override or {}),
        })
                  for check in checks}
        grouped.write_record(run.directory / f"{name}.json", {
            "nonce": run.nonce, "binding_sha256": run.binding_sha256, "stage": run.stage,
            "result": "pass", "checks": hashes, **override,
        })

    def record_forward_command(self, directory):
        log = b"forward fixture\n"
        fd = os.open(directory / "upgrade.log", os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as stream:
            stream.write(log)
        exit_hash = grouped.write_record(directory / "upgrade-exit.json", {
            "exit": 0, "interrupted": False, "process_group": 42, "group_empty": True,
        })
        return hashlib.sha256(log).hexdigest(), exit_hash

    def observed_stage(self, run, *, stale_sqlite_payload=False, record_forward=True):
        self.assert_locks(True)
        self.assertEqual({pin for pin, _ in run.lock_fds}, set(self.locks))
        self.assertTrue((self.batch / "started.json").is_file())
        self.calls.append(run.stage)
        observed = {check: {"fixture": check} for check in run.checks}
        if run.stage == "forward":
            if record_forward:
                self.record_forward_command(run.directory)
            log_hash = hashlib.sha256((run.directory / "upgrade.log").read_bytes()).hexdigest()
            for value in observed.values():
                value["upgrade_log_sha256"] = log_hash
            observed["forward_upgrade"]["guest_exit_sha256"] = hashlib.sha256(
                (run.directory / "upgrade-exit.json").read_bytes(),
            ).hexdigest()
        if run.stage == "fresh_install_sqlite":
            identity = {"schema": "bedrock-grouped-sqlite/v1", "stage": run.stage, "nonce": run.nonce,
                        "binding_sha256": run.binding_sha256, "guest": run.guest.name,
                        "lima_home": str(run.guest.lima_home), "guest_uid": "cluster"}
            phases = set().union(*grouped.SQLITE_NATIVE.values())
            hashes = {phase: grouped.write_record(run.directory / f"sqlite-{phase}.json", {
                **identity, "phase": phase, "evidence": {"fixture": "stale" if stale_sqlite_payload else phase},
            }) for phase in phases}
            for check, required in grouped.SQLITE_NATIVE.items():
                observed[check] = {
                    "guest": identity["guest"], "lima_home": identity["lima_home"], "guest_uid": identity["guest_uid"],
                    **{f"{phase}_sha256": hashes[phase] for phase in required},
                }
            self.sqlite_observed = {check: observed[check] for check in grouped.SQLITE_NATIVE}
        return observed

    def replay_forward(self, run, records, *, expected_log=b"forward fixture\n"):
        self.assert_locks(True)
        if expected_log is not None:
            self.assertEqual(records["upgrade.log"], expected_log)
        log_hash = hashlib.sha256(records["upgrade.log"]).hexdigest()
        observed = {check: {"fixture": check, "upgrade_log_sha256": log_hash} for check in run.checks}
        observed["forward_upgrade"]["guest_exit_sha256"] = hashlib.sha256(records["upgrade-exit.json"]).hexdigest()
        return observed

    def replay_sqlite(self, _run, records):
        self.assert_locks(True)
        for phase in grouped.SQLITE_PHASES:
            native = json.loads(records[f"sqlite-{phase}.json"])
            if native["evidence"]["fixture"] != phase:
                raise ValueError("stale native payload fixture")
        return self.sqlite_observed

    def stage(self, run):
        self.proof(run, "stage", run.checks, observations=self.observed_stage(run))

    def teardown(self, run):
        self.assert_locks(True)
        self.calls.append(f"{run.stage}/teardown")
        observations = self.forward_cleanup(run) if run.stage == "forward" else None
        self.proof(run, "teardown", grouped.CHECKS["teardown"], observations=observations)

    def forward_cleanup(self, run):
        name = run.guest.name
        home = str(run.guest.lima_home)
        path = run.directory / grouped.FORWARD_NATIVE_TEARDOWN
        grouped.write_record(path, {
            "schema": "bedrock-forward-native-teardown/v1", "nonce": run.nonce,
            "binding_sha256": run.binding_sha256, "guest": name, "lima_home": home,
            "delete_exit": 0, "list_exit": 0, "guest_absent": True, "lima_home_absent": True,
            "owned_disks": [], "owned_mounts": [], "owned_processes": [],
        })
        return grouped.native_teardown_proof(
            path.read_bytes(), nonce=run.nonce, binding_sha256=run.binding_sha256, guest=name, lima_home=home,
        )

    def launch(self, **override):
        args = dict(batch=self.batch, binding=BINDING, locks=self.locks, slot_directory=self.slot_pin,
                    guests=self.guests,
                    not_after=datetime.now(timezone.utc) + timedelta(minutes=1),
                    authorize=lambda _batch, _binding, _guest: True, check_idle=lambda: True,
                    stages=self.stages, teardown=self.teardown, replays=self.replays)
        return grouped.run_grouped_smoke(**(args | override)).path

    def test_pass_receipt_requires_every_stage_and_released_locks(self):
        write = grouped.write_record

        def check_order(path, value, **kwargs):
            if path.name == "smoke-receipt.json":
                self.assert_locks(False)
                self.assertTrue(self.marker().exists())
            return write(path, value, **kwargs)

        with patch.object(grouped, "write_record", side_effect=check_order):
            receipt = parse_receipt(self.launch().read_bytes())
        self.assertEqual(receipt["binding"], BINDING)
        self.assertEqual(self.calls, ["forward", "forward/teardown", "fresh_install_sqlite",
                                     "fresh_install_sqlite/teardown", "databases", "databases/teardown"])
        self.assertTrue(json.loads((self.batch / "teardown.json").read_bytes())["locks_released"])
        self.assertTrue(self.marker().exists())
        self.assertTrue((self.slot / grouped.SLOT_COMPLETION).exists())
        with self.assertRaisesRegex(ValueError, "must be fresh"):
            self.launch()

    def test_prepared_inputs_drive_every_stage_and_supply_receipt_binding(self):
        handoff = self.root / "read-only-handoff"
        handoff.mkdir(mode=0o700)
        expiry = datetime.now(timezone.utc) + timedelta(minutes=1)
        prepared = object()
        observed = []

        def stage(run, inputs):
            observed.append(inputs)
            self.stage(run)

        kwargs = dict(prepared=prepared, handoff_root=handoff, batch=self.batch, not_after=expiry,
                      locks=self.locks, slot_directory=self.slot_pin, guests=self.guests,
                      authorize=lambda *_: True, check_idle=lambda: True,
                      stages=dict.fromkeys(STAGES[:-1], stage), teardown=self.teardown, replays=self.replays)
        with patch.object(grouped, "check_smoke_inputs", side_effect=ValueError("artifact changed")):
            with self.assertRaisesRegex(ValueError, "artifact changed"):
                grouped.run_prepared_grouped_smoke(**kwargs)
        self.assertFalse(self.marker().exists())
        checked = {"binding": BINDING, "expires_at": expiry, "bundle": handoff / "exact-bundle",
                   "oci_layout": handoff / "verified-oci", "linux_binaries": {"amd64": handoff / "bedrock"}}
        with patch.object(grouped, "check_smoke_inputs", return_value=checked) as check:
            receipt = parse_receipt(grouped.run_prepared_grouped_smoke(**kwargs).path.read_bytes())
        check.assert_called_once_with(prepared, handoff_root=handoff)
        self.assertEqual(len(observed), 3)
        self.assertTrue(all(inputs is observed[0] for inputs in observed))
        self.assertEqual(observed[0]["bundle"], handoff / "exact-bundle")
        self.assertEqual(receipt["binding"], BINDING)

    def fixture_pin(self, **override):
        directory = Path(self.enterContext(tempfile.TemporaryDirectory(dir=self.root)))
        executable = directory / "offline-fixture"
        executable.write_bytes(b"offline fixture bytes; never executed\n")
        executable.chmod(0o500)
        contract = directory / "fixture.json"
        contract.write_text(json.dumps({
            "schema": "bedrock-offline-single-qemu-guest/v3", "host": "linux-amd64", "guest_limit": 1,
            "network": "private-loopback-restricted-user", "host_mounts": "one-read-only-input",
            "process_scope": "same-uid-private-home-token",
            "image_policy": "pinned-format-no-backing-or-external-data", "image_format": "qcow2",
            "fixture_log_limit_bytes": 64 * 1024**2,
            "executable_sha256": hashlib.sha256(executable.read_bytes()).hexdigest(),
            **override,
        }))
        contract.chmod(0o600)
        return guest.FixturePin(contract, hashlib.sha256(contract.read_bytes()).hexdigest(), executable)

    def guest_inputs(self, stage):
        return {
            "inputs": self.root / f"{stage}-inputs", "input_files": ("guest.sh",),
            "base": self.root / "reviewed-base.img", "base_sha256": "a" * 64,
        }

    def launch_host(self, mount_checks=None, interfaces=((1, "lo"),), start_error=None, cleanup_error=None,
                    preflight_error=None, lost_lock=None, checked_inputs=None, expected_forward_inputs=None,
                    **override):
        handoff = self.root / "read-only-handoff"
        handoff.mkdir(mode=0o700, exist_ok=True)
        scratch = self.root / "scratch"
        scratch.mkdir(mode=0o700, exist_ok=True)
        expiry = datetime.now(timezone.utc) + timedelta(minutes=1)
        binding = override.get("approval", {"binding": BINDING})["binding"]
        prepared = SimpleNamespace(directory=scratch / "owned", binding=binding, expires_at=expiry)
        checked = {"binding": binding, "expires_at": expiry, "linux_binaries": {}, **(checked_inputs or {})}
        fixture = override["fixture"] if "fixture" in override else self.fixture_pin()

        @contextmanager
        def prepare(_archive, *, teardown_handoff, **_kwargs):
            try:
                self.preparations += 1
                self.assert_locks(True)
                yield prepared
            finally:
                if teardown_handoff(prepared.directory) is not True:
                    raise RuntimeError("handoff teardown unconfirmed")

        def stage(run, _inputs, start_guest):
            workload = start_guest(**self.guest_inputs(run.stage))
            if run.stage == "forward":
                workload.forward()
            return MappingProxyType(self.observed_stage(run, record_forward=False))

        def make_runner(**kwargs):
            self.assert_locks(True)
            self.runner_calls.append(("construct", kwargs))
            identity = kwargs["identity"]
            directory = kwargs["evidence"]
            stage = directory.name
            self.assertIs(identity, self.guests[stage])
            inputs = expected_forward_inputs() if stage == "forward" and expected_forward_inputs else self.guest_inputs(stage)
            self.assertEqual(kwargs, {
                **inputs, "identity": identity, "evidence": self.batch / "run" / stage,
                "fixture": fixture, "not_after": min(expiry, override.get("not_after", expiry)),
                "osd": stage in ("fresh_install_sqlite", "databases"),
            })
            self.assertIs(kwargs["fixture"], fixture)
            runner = SimpleNamespace(start_attempted=False, cleanup_attempted=False, ready=False, forward_digests=None)

            def start():
                self.assert_locks(True)
                self.runner_calls.append(("start", stage))
                runner.start_attempted = True
                if start_error is not None:
                    raise start_error
                runner.ready = True

            def forward():
                self.assert_locks(True)
                self.runner_calls.append(("forward", stage))
                runner.forward_digests = self.record_forward_command(directory)
                return directory / "upgrade.log"

            def shell(script, args, *, seconds, label):
                self.assert_locks(True)
                self.runner_calls.append(("shell", (script, args, seconds, label)))
                return directory / f"work-{label}.log"

            def cleanup():
                self.assert_locks(True, unlocked=lost_lock)
                self.runner_calls.append(("cleanup", stage))
                self.calls.append(f"{stage}/teardown")
                runner.cleanup_attempted = True
                if cleanup_error is not None:
                    raise cleanup_error
                return {
                    "guest": identity.name, "lima_home": str(identity.lima_home), "guest_absent": True,
                    "lima_home_absent": True, "owned_disks": [], "owned_mounts": [], "owned_processes": [],
                }

            def forward_teardown(**binding):
                started = json.loads((self.batch / "started.json").read_bytes())
                self.assertEqual(binding, {
                    "nonce": started["nonce"], "binding_sha256": hashlib.sha256(json.dumps(
                        started["binding"], sort_keys=True, separators=(",", ":"),
                    ).encode()).hexdigest(),
                })
                cleanup()
                return self.forward_cleanup(SimpleNamespace(directory=directory, guest=identity, **binding))

            runner.start, runner.cleanup, runner.forward_teardown = start, cleanup, forward_teardown
            runner.forward, runner.shell = forward, shell
            return runner

        def capacity(_batch, _slot, _stage):
            self.assert_locks(True)

        def preflight(executable):
            self.assert_locks(False)
            self.assertEqual(self.preparations, 0)
            self.assertEqual(executable, fixture.executable.read_bytes())
            if preflight_error is not None:
                raise preflight_error

        args = dict(
            archive=self.root / "stage.zip", scratch=scratch, approval={"binding": BINDING}, stage_evidence=b"",
            trusted_root=self.root / "sigstore-root", batch=self.batch, handoff_root=handoff,
            not_after=expiry, locks=self.locks, slot_directory=self.slot_pin, guests=self.guests, fixture=fixture,
            authorize=lambda *_: True, check_idle=lambda: True, establish_handoff=lambda *_: None,
            prove_isolation=lambda *_: True, teardown_handoff=lambda _: True,
            stages=dict.fromkeys(STAGES[:-1], stage), replays=self.replays,
        )
        with (patch.object(host.sys, "platform", "linux"),
              patch.object(host.socket, "if_nameindex",
                           side_effect=interfaces if isinstance(interfaces, OSError) else None,
                           return_value=list(interfaces) if not isinstance(interfaces, OSError) else None),
              patch.object(host, "GuestRunner", side_effect=make_runner),
              patch.object(host, "fixture_preflight", side_effect=preflight),
              patch.object(host, "prepare_smoke_inputs", prepare),
              patch.object(host, "check_host_capacity", side_effect=capacity) as resources,
              patch.object(host, "check_readonly_handoff", side_effect=mount_checks) as check,
              patch.object(grouped, "check_smoke_inputs", return_value=checked)):
            raw = host.launch_grouped_smoke(**(args | override))
        self.assertEqual(sum(call.args[1] == handoff for call in check.call_args_list), 4)
        self.assertEqual([call.args[-1] for call in resources.call_args_list],
                         ["forward"] * (4 if expected_forward_inputs else 3) + ["fresh_install_sqlite", "databases"])
        return raw

    @unittest.skipUnless(os.path.exists("/proc/self/fdinfo"), "Linux flock proof")
    def test_protected_forward_launch_requires_the_provisioned_exact_tree(self):
        published, staged, root = (self.root / name for name in ("published", "staged", "forward-view"))
        for directory in (published, staged, root):
            directory.mkdir(mode=0o700)
        archive, source_binary, _, source_sums, _ = make_bundle(
            published, forward.SOURCE_VERSION, forward.SOURCE_K0S, target=False,
        )
        signature = put(published / forward.SIGNATURE, b"fixture signature")
        bundle, _, bundle_digest, staged_sums, images = make_bundle(staged, TARGET_VERSION, forward.TARGET_K0S, target=True)
        binding = binding_for(images, bundle_digest, staged_sums)
        binary = staged / forward.names(TARGET_VERSION)[1][0]
        base = self.root / "approved.img"
        base_digest = put(base, b"independently approved base")
        base.chmod(0o400)
        saved_target = self.root / "unmounted-forward-view"
        real_identity = smoke_inputs._identity
        real_statvfs = os.statvfs
        expected_files = {
            **dict.fromkeys((
                archive,
                bundle,
                "forward-inputs.json",
                "source-harness/hack/e2e/cluster.yaml.tmpl",
                "source-harness/hack/e2e/components-kind.yaml",
                "source-harness/hack/e2e/lib.sh",
                "source-harness/hack/e2e/tenant/addons.sh",
                "source-harness/hack/e2e/tenant/backup.sh",
                "source-harness/hack/e2e/tenant/cascade.sh",
                "source-harness/hack/e2e/tenant/compute.sh",
                "source-harness/hack/e2e/tenant/encryption.sh",
                "source-harness/hack/e2e/tenant/images.sh",
                "source-harness/hack/e2e/tenant/metering.sh",
                "source-harness/hack/e2e/tenant/network.sh",
                "source-harness/hack/e2e/tenant/objectstorage.sh",
                "source-harness/hack/e2e/tenant/panel.sh",
                "source-harness/hack/e2e/tenant/tenancy.sh",
                "target-harness/docs/backup.md",
                "target-harness/hack/e2e/lib.sh",
            ), 0o400),
            **dict.fromkeys((
                forward.names(forward.SOURCE_VERSION)[1][0],
                binary.name,
                "e2e-upgrade-exact-guest.sh",
                "source-harness/hack/e2e-init.sh",
                "target-harness/hack/e2e-upgrade.sh",
            ), 0o500),
        }
        git_responses = {}
        fixture_pins = {}
        for commit, prefix, paths, actual_pins in (
            (forward.SOURCE_COMMIT, "source-harness/", ("hack/e2e-init.sh", "hack/e2e/"), forward_stage.SOURCE_HARNESS),
            (forward.HARNESS, "target-harness/", ("docs/backup.md", "hack/e2e/lib.sh", "hack/e2e-upgrade.sh"),
             forward_stage.TARGET_HARNESS),
        ):
            listing = []
            pins = {}
            for path, permissions in expected_files.items():
                if not path.startswith(prefix):
                    continue
                name = path.removeprefix(prefix)
                mode = "100755" if permissions == 0o500 else "100644"
                blob = f"synthetic forward harness bytes: {path}\n".encode("ascii")
                oid = hashlib.sha1(f"blob {len(blob)}\0".encode("ascii") + blob).hexdigest()
                listing.append(f"{mode} blob {oid}\t{name}\0".encode("ascii"))
                git_responses["cat-file", "blob", oid] = blob
                pins[name] = mode, hashlib.sha256(blob).hexdigest()
            self.assertEqual({name: mode for name, (mode, _) in actual_pins.items()},
                             {name: mode for name, (mode, _) in pins.items()})
            git_responses["ls-tree", "-rz", commit, "--", *paths] = b"".join(listing)
            fixture_pins[commit] = pins
        repo = self.root / "fixture-repo"
        repo.mkdir()

        for case in ("git-blob", "git-extra", "git-missing", "git-mode", "partial-setup", "unverified", "not-read-only",
                     "swapped", "remounted", "tampered", "wrong-base", "unmount-fails", "success"):
            with self.subTest(case=case):
                self.batch = self.root / f"batch-{case}"
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"slot-{case}")
                self.runner_calls.clear()
                self.preparations = 0
                seen = {}

                def git(git_repo, *args):
                    self.assertEqual(git_repo, repo)
                    stdout = git_responses[args]
                    if case == "git-blob" and args[:2] == ("cat-file", "blob"):
                        stdout += b"\nmodified Git blob bytes\n"
                    if args[:3] == ("ls-tree", "-rz", forward.SOURCE_COMMIT):
                        first, _, rest = stdout.partition(b"\0")
                        if case == "git-extra":
                            stdout += first.split(b"\t")[0] + b"\thack/e2e/extra.sh\0"
                        elif case == "git-missing":
                            stdout = rest
                        elif case == "git-mode":
                            stdout = stdout.replace(b"100755 blob ", b"100644 blob ", 1)
                    return SimpleNamespace(stdout=stdout)

                def approve_base(request_binding):
                    self.assert_locks(True)
                    self.assertEqual(request_binding, binding)
                    return base, "0" * 64 if case == "wrong-base" else base_digest

                def establish(source, target):
                    self.assert_locks(True)
                    self.assertEqual(target, root)
                    seen["source"] = source
                    root.rename(saved_target)
                    if case == "swapped":
                        root.mkdir(mode=0o700)
                    else:
                        source.rename(root)
                        if case == "tampered":
                            frame = root / "forward-inputs.json"
                            frame.chmod(0o600)
                            frame.write_bytes(b"substituted frame\n")
                            frame.chmod(0o400)
                        if case == "partial-setup":
                            raise ValueError("partial forward mount setup")

                def identity(info):
                    # Rename stands in for a bind; normalize only its change to the root ctime.
                    state, mode, owner = real_identity(info)
                    if stat.S_ISDIR(info.st_mode):
                        state = (*state[:-1], 0)
                    return state, mode, owner

                real_readonly_handoff = host.check_readonly_handoff

                def mountcheck(source, target, prove):
                    if target != root:
                        return ("artifact", 1, 2)
                    return real_readonly_handoff(source, target, prove)

                def statvfs(path):
                    if path == base or path == root:
                        return SimpleNamespace(f_flag=0 if path == root and case == "not-read-only" else os.ST_RDONLY)
                    return real_statvfs(path)

                def prove(source, target, approved_base):
                    self.assertEqual((source, target, approved_base), (seen["source"], root, base))
                    return case != "unverified"

                def remove(source, target):
                    self.assertEqual((source, target), (seen["source"], root))
                    if case in ("success", "unmount-fails"):
                        self.assertTrue((self.batch / "run/forward/teardown.json").is_file())
                    if case == "swapped":
                        root.rmdir()
                    else:
                        root.rename(source)
                    saved_target.rename(root)
                    seen["removed"] = True
                    return case != "unmount-fails"

                def expected_inputs():
                    observed = {str(p.relative_to(root)): stat.S_IMODE(p.stat().st_mode)
                                for p in root.rglob("*") if p.is_file()}
                    self.assertEqual(observed, expected_files)
                    return {"inputs": root, "input_files": tuple(sorted(map(Path, expected_files))),
                            "base": base, "base_sha256": base_digest}

                def runtime_proof(raw, *, run, frame, exit_code):
                    self.assertEqual(frame["binding"], binding)
                    self.assertEqual(frame["base_sha256"], base_digest)
                    self.assertEqual(exit_code, 0)
                    # The full transcript parser is covered by test_release_smoke_forward.
                    seen["replayed_after_unmount"] = bool(seen.get("removed"))
                    return {check: {"upgrade_log_sha256": hashlib.sha256(raw).hexdigest()} for check in run.checks}

                config = host.ProtectedForward(repo, published, root, approve_base, establish, prove, remove)
                kwargs = {
                    "approval": {"binding": binding}, "forward": config,
                    "stages": {stage: self.observed_host_stage for stage in STAGES[1:-1]},
                    "replays": {"fresh_install_sqlite": self.replay_sqlite},
                    "checked_inputs": {"asset_directory": staged, "bundle": staged / bundle, "linux_binaries": {"amd64": binary}},
                    "expected_forward_inputs": expected_inputs, "mount_checks": mountcheck,
                }
                with (patch.multiple(forward, SOURCE_ARCHIVE_SIZE=(published / archive).stat().st_size,
                                     SOURCE_BINARY=source_binary, SOURCE_BINARY_SIZE=len(forward.SOURCE_VERSION),
                                     SOURCE_SUMS=source_sums, SOURCE_SIGNATURE=signature,
                                      SOURCE_SIGNATURE_SIZE=len(b"fixture signature"), yaml_mapping=forward.json_mapping,
                                      forward_runtime_proof=runtime_proof),
                      patch.multiple(forward_stage, SOURCE_HARNESS=fixture_pins[forward.SOURCE_COMMIT],
                                     TARGET_HARNESS=fixture_pins[forward.HARNESS]),
                      patch.object(forward, "verify_git") as verify_git,
                      patch.object(smoke_inputs, "_identity", side_effect=identity),
                      patch.object(forward, "git_forward", side_effect=git),
                      patch.object(host, "readonly_mount", return_value=5,
                                   side_effect=(5, 6) if case == "remounted" else None),
                      patch.object(os, "statvfs", side_effect=statvfs)):
                    if case == "success":
                        self.assertEqual(parse_receipt(self.launch_host(**kwargs))["binding"], binding)
                        self.assertTrue(seen["replayed_after_unmount"])
                    else:
                        error, message = {
                            "git-blob": (ValueError, "forward harness digest mismatch"),
                            "git-extra": (ValueError, "unexpected forward harness entry or mode"),
                            "git-missing": (ValueError, "missing entry in the pinned forward harness"),
                            "git-mode": (ValueError, "unexpected forward harness entry or mode"),
                            "partial-setup": (ValueError, "partial forward mount setup"),
                            "unverified": (ValueError, "writable aliases"),
                            "not-read-only": (ValueError, "read-only filesystem"),
                            "swapped": (ValueError, "directory identity changed"),
                            "remounted": (ValueError, "handoff or approved base changed"),
                            "tampered": (ValueError, "input identity or checksum changed"),
                            "wrong-base": (ValueError, "digest mismatch.*approved.img"),
                            "unmount-fails": (RuntimeError, "handoff teardown unconfirmed"),
                        }[case]
                        with self.assertRaisesRegex(error, message):
                            self.launch_host(**kwargs)
                        if case != "unmount-fails":
                            self.assertEqual(self.runner_calls, [])
                            self.assertFalse((self.batch / "smoke-receipt.json").exists())
                    verify_git.assert_called_once_with(repo)
                if case.startswith("git-") or case == "wrong-base":
                    self.assertNotIn("source", seen)
                else:
                    self.assertTrue(seen["removed"])

    def observed_host_stage(self, run, _inputs, start_guest):
        start_guest(**self.guest_inputs(run.stage))
        return self.observed_stage(run, record_forward=False)

    def test_host_returns_receipt_only_after_inputs_are_torn_down(self):
        def unmount(_source):
            self.assert_locks(False)
            self.assertTrue((self.slot / grouped.SLOT_COMPLETION).is_file())
            self.calls.append("handoff/teardown")
            return True

        raw = self.launch_host(teardown_handoff=unmount)
        self.assertEqual(parse_receipt(raw)["binding"], BINDING)
        self.assertEqual([name for name, _ in self.runner_calls],
                         ["construct", "start", "forward", "cleanup"] + ["construct", "start", "cleanup"] * 2)
        for stage in STAGES[1:-1]:
            root = self.batch / "run" / stage
            leaf = json.loads((root / "teardown-private_home_absent.json").read_bytes())
            self.assertEqual(leaf["observed"], {
                "guest": self.guests[stage].name, "lima_home": str(self.guests[stage].lima_home),
                "lima_home_absent": True, "owned_mounts": [],
            })
        self.assertEqual(self.calls[-1], "handoff/teardown")
        self.assert_locks(False)

    def test_host_refuses_unconfirmed_handoff_even_with_durable_smoke_receipt(self):
        with self.assertRaisesRegex(RuntimeError, "handoff teardown unconfirmed"):
            self.launch_host(teardown_handoff=lambda _: 1)
        self.assertTrue((self.batch / "smoke-receipt.json").is_file())
        self.assertTrue(self.marker().exists())

    def test_host_rejects_network_and_fixture_errors_before_locks_or_preparation(self):
        pin = self.fixture_pin()
        bad_contract = replace(pin, contract_sha256="0" * 64)
        cases = (
            ({"interfaces": ()}, ValueError, "loopback-only"),
            ({"interfaces": ((1, "lo"), (2, "ens1"))}, ValueError, "loopback-only"),
            ({"interfaces": OSError("interfaces unavailable")}, OSError, "interfaces unavailable"),
            ({"fixture": None}, ValueError, "independently reviewed"),
            ({"fixture": bad_contract}, ValueError, "contract differs"),
            ({"fixture": self.fixture_pin(schema="bedrock-offline-single-lima-guest/v2",
                                         network="isolated-control-only")}, ValueError, "unsupported"),
            ({"fixture": self.fixture_pin(network="isolated-control-only")}, ValueError, "unsupported"),
            ({"fixture": self.fixture_pin(executable_sha256="0" * 64)}, ValueError, "executable differs"),
            ({"preflight_error": ValueError("fixture preflight failed")}, ValueError, "fixture preflight failed"),
        )
        for args, error, message in cases:
            with self.subTest(message=message), patch.object(host, "hold_slot") as lock:
                with self.assertRaisesRegex(error, message):
                    self.launch_host(**args)
                lock.assert_not_called()
        self.assertEqual(self.preparations, 0)
        self.assertEqual(self.runner_calls, [])
        self.assertFalse(self.marker().exists())

    def test_host_factory_is_single_use_and_cannot_override_fixture(self):
        factories = []

        def stage(run, _inputs, start_guest):
            for prior in factories:
                with self.assertRaisesRegex(ValueError, "single-use"):
                    prior(**self.guest_inputs(run.stage))
            factories.append(start_guest)
            kwargs = self.guest_inputs(run.stage)
            with self.assertRaisesRegex(TypeError, "fixture"):
                start_guest(**kwargs, fixture=None)
            workload = start_guest(**kwargs)
            with self.assertRaisesRegex(ValueError, "single-use"):
                start_guest(**kwargs)
            self.assertEqual(set(vars(workload)), {"forward", "shell"})
            for method in (workload.forward, workload.shell):
                self.assertFalse(hasattr(method, "__self__"))
            if run.stage == "forward":
                self.assertEqual(workload.forward(), run.directory / "upgrade.log")
            elif run.stage == "databases":
                self.assertEqual(
                    workload.shell("guest.sh", ("test",), seconds=2, label="databases"),
                    run.directory / "work-databases.log",
                )
            return self.observed_stage(run, record_forward=False)

        self.launch_host(stages=dict.fromkeys(STAGES[:-1], stage))
        self.assertEqual([name for name, _ in self.runner_calls], [
            "construct", "start", "forward", "cleanup", "construct", "start", "cleanup",
            "construct", "start", "shell", "cleanup",
        ])
        self.assertIn(("shell", ("guest.sh", ("test",), 2, "databases")), self.runner_calls)

    def test_host_rejects_stage_observations_without_a_started_guest(self):
        def stage(run, _inputs, _start_guest):
            return self.observed_stage(run)

        with self.assertRaisesRegex(ValueError, "no ready launcher-owned guest"):
            self.launch_host(stages=dict.fromkeys(STAGES[:-1], stage))
        self.assertFalse((self.batch / "run/forward/stage.json").exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        self.assertEqual(self.runner_calls, [])

    def test_host_rejects_prewritten_forward_evidence_without_owned_workload(self):
        def stage(run, _inputs, start_guest):
            start_guest(**self.guest_inputs(run.stage))
            return self.observed_stage(run)

        with self.assertRaisesRegex(ValueError, "did not complete the owned guest workload"):
            self.launch_host(stages=dict.fromkeys(STAGES[:-1], stage))
        self.assertEqual([name for name, _ in self.runner_calls], ["construct", "start", "cleanup"])
        self.assertFalse((self.batch / "run/forward/stage.json").exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_rejects_forward_observations_matching_replaced_native_bytes(self):
        for filename in ("upgrade.log", "upgrade-exit.json"):
            with self.subTest(filename=filename):
                self.batch = self.root / f"changed-{filename}"
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"changed-{filename}-slot")
                self.preparations = 0
                self.runner_calls.clear()

                def stage(run, _inputs, start_guest):
                    start_guest(**self.guest_inputs(run.stage)).forward()
                    path = run.directory / filename
                    path.write_bytes(path.read_bytes() + b"\n")
                    return self.observed_stage(run, record_forward=False)

                with self.assertRaisesRegex(ValueError, "observations differ from the owned guest command"):
                    self.launch_host(stages=dict.fromkeys(STAGES[:-1], stage))
                self.assertEqual([name for name, _ in self.runner_calls], ["construct", "start", "forward", "cleanup"])
                self.assertFalse((self.batch / "run/forward/stage.json").exists())
                self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_rejects_forward_bytes_and_consistent_summaries_replaced_after_stage_write(self):
        def substitute(directory):
            log = b"substituted forward log\n"
            (directory / "upgrade.log").write_bytes(log)
            exit_path = directory / "upgrade-exit.json"
            exit_record = json.loads(exit_path.read_bytes())
            exit_record["process_group"] += 1
            exit_raw = json.dumps(exit_record).encode()
            exit_path.write_bytes(exit_raw)
            summary_path = directory / "stage.json"
            summary = json.loads(summary_path.read_bytes())
            for check in summary["checks"]:
                path = directory / f"stage-{check}.json"
                leaf = json.loads(path.read_bytes())
                leaf["observed"]["upgrade_log_sha256"] = hashlib.sha256(log).hexdigest()
                if check == "forward_upgrade":
                    leaf["observed"]["guest_exit_sha256"] = hashlib.sha256(exit_raw).hexdigest()
                raw = json.dumps(leaf).encode()
                path.write_bytes(raw)
                summary["checks"][check] = hashlib.sha256(raw).hexdigest()
            summary_path.write_text(json.dumps(summary))

        write = host.write_observations
        for during_handoff_teardown in (False, True):
            with self.subTest(during_handoff_teardown=during_handoff_teardown):
                self.batch = self.root / f"substituted-{during_handoff_teardown}"
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"substituted-slot-{during_handoff_teardown}")
                self.preparations = 0
                replayed = []

                def replay(run, records):
                    replayed.append(records["upgrade.log"])
                    return self.replay_forward(run, records, expected_log=None)

                def write_then_substitute(run, record, *args, **kwargs):
                    write(run, record, *args, **kwargs)
                    if not during_handoff_teardown and run.stage == "forward" and record == "stage":
                        substitute(run.directory)

                def unmount(_source):
                    if during_handoff_teardown:
                        self.assertTrue((self.slot / grouped.SLOT_COMPLETION).is_file())
                        substitute(self.batch / "run" / "forward")
                    return True

                with (patch.object(host, "write_observations", side_effect=write_then_substitute),
                      self.assertRaisesRegex(ValueError, "retained forward evidence differs")):
                    self.launch_host(teardown_handoff=unmount, replays=self.replays | {"forward": replay})
                self.assertEqual(replayed, [b"forward fixture\n"] * (2 if during_handoff_teardown else 0))

    def test_host_cleans_partial_start_even_if_adapter_suppresses_the_error(self):
        def stage(run, _inputs, start_guest):
            kwargs = self.guest_inputs(run.stage)
            with self.assertRaisesRegex(InterruptedError, "startup interrupted"):
                start_guest(**kwargs)
            with self.assertRaisesRegex(ValueError, "single-use"):
                start_guest(**kwargs)
            return self.observed_stage(run)

        with self.assertRaisesRegex(ValueError, "no ready launcher-owned guest"):
            self.launch_host(stages=dict.fromkeys(STAGES[:-1], stage),
                             start_error=InterruptedError("startup interrupted"))
        self.assertEqual([name for name, _ in self.runner_calls], ["construct", "start", "cleanup"])
        self.assertTrue((self.batch / "run/forward" / grouped.FORWARD_NATIVE_TEARDOWN).is_file())
        self.assertFalse((self.batch / "run/forward/stage.json").exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_rejects_unconfirmed_guest_cleanup_after_successful_stage(self):
        with self.assertRaisesRegex(ValueError, "guest cleanup unconfirmed"):
            self.launch_host(cleanup_error=ValueError("guest cleanup unconfirmed"))
        self.assertEqual([name for name, _ in self.runner_calls], ["construct", "start", "forward", "cleanup"])
        self.assertTrue((self.batch / "run/forward/stage.json").is_file())
        self.assertFalse((self.batch / "run/forward/teardown.json").exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_stops_before_next_stage_if_readonly_mount_is_replaced(self):
        with self.assertRaisesRegex(ValueError, "handoff mount changed"):
            self.launch_host(mount_checks=[(1, 2, 3), (1, 2, 3), (4, 2, 3)])
        self.assertEqual(self.calls, ["forward", "forward/teardown"])
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_never_publishes_a_partial_adapter_result(self):
        def partial(run, _inputs, start_guest):
            workload = start_guest(**self.guest_inputs(run.stage))
            if run.stage == "forward":
                workload.forward()
            observed = self.observed_stage(run, record_forward=False)
            if run.stage == "fresh_install_sqlite":
                del observed["managed_etcd"]
            return observed

        with self.assertRaisesRegex(ValueError, "unexpected fields in completed stage observations"):
            self.launch_host(stages=dict.fromkeys(STAGES[:-1], partial))
        self.assertEqual(self.calls, ["forward", "forward/teardown", "fresh_install_sqlite", "fresh_install_sqlite/teardown"])
        self.assertFalse((self.batch / "run/fresh_install_sqlite/stage.json").exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_host_refuses_evidence_changed_during_handoff_teardown(self):
        def unmount(_source):
            leaf = self.batch / "run" / "databases" / "stage-postgres_endpoint.json"
            leaf.write_text("{}")
            return True

        with self.assertRaisesRegex(ValueError, "evidence digest mismatch"):
            self.launch_host(teardown_handoff=unmount)
        self.assertTrue(self.marker().exists())

    def test_host_compares_replay_after_handoff_teardown(self):
        handed_off = False

        def unmount(_source):
            nonlocal handed_off
            handed_off = True
            return True

        def replay(run, records):
            result = self.replay_sqlite(run, records)
            if handed_off:
                return result | {"cold_boot": result["cold_boot"] | {"replayed_measurement": "changed"}}
            return result

        with self.assertRaisesRegex(ValueError, "native replay differs from stage evidence: cold_boot"):
            self.launch_host(teardown_handoff=unmount, replays=self.replays | {"fresh_install_sqlite": replay})
        self.assertTrue(handed_off)
        self.assertTrue((self.batch / "smoke-receipt.json").is_file())

    def test_host_refuses_rewritten_receipt_and_matching_completion(self):
        def unmount(_source):
            path = self.batch / "smoke-receipt.json"
            revised = path.read_bytes() + b"\n"
            path.write_bytes(revised)
            path = self.slot / grouped.SLOT_COMPLETION
            record = json.loads(path.read_bytes())
            record["receipt_sha256"] = hashlib.sha256(revised).hexdigest()
            path.write_text(json.dumps(record))
            return True

        with self.assertRaisesRegex(ValueError, "does not match the completed slot attempt"):
            self.launch_host(teardown_handoff=unmount)

    def test_host_cannot_follow_symlink_to_relocated_stage_evidence(self):
        def unmount(_source):
            staging = self.batch / "run"
            evidence = self.root / "relocated"
            staging.rename(evidence)
            staging.symlink_to(evidence, target_is_directory=True)
            return True

        with self.assertRaises(OSError):
            self.launch_host(teardown_handoff=unmount)

    def test_host_rejects_unauthorized_attempt_before_input_preparation(self):
        with self.assertRaisesRegex(ValueError, "not authorized"):
            self.launch_host(authorize=lambda *_: False)
        self.assertEqual(self.preparations, 0)
        self.assertFalse(self.marker().exists())

    def test_host_rechecks_expiry_after_slot_admission(self):
        now = datetime.now(timezone.utc)
        with patch.object(host, "datetime") as clock:
            clock.now.side_effect = [now, now + timedelta(hours=1)]
            with self.assertRaisesRegex(ValueError, "expired before input preparation"):
                self.launch_host()
        self.assertEqual(self.preparations, 0)
        self.assert_locks(False)

    def test_readonly_handoff_requires_exact_private_mount_without_submounts(self):
        root = Path("/private/smoke input")
        read_only = b"20 1 0:1 /bytes /private/smoke\\040input ro,nodev - tmpfs tmpfs rw\n"
        host.readonly_mount(root, read_only)
        for mountinfo in (
            b"", read_only.replace(b"ro,nodev", b"rw,nodev"),
            read_only.replace(b" - ", b" shared:1 - "), read_only * 2,
            read_only + read_only.replace(b"\\040input ", b"\\040input/nested "),
        ):
            with self.subTest(mountinfo=mountinfo), self.assertRaises(ValueError):
                host.readonly_mount(root, mountinfo)

    def test_busy_slot_unauthorized_and_expired_inputs_leave_no_run(self):
        with self.locks[-1].path.open("rb") as held:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaises(BlockingIOError):
                self.launch()
        self.assert_locks(False)
        with self.assertRaisesRegex(ValueError, "not authorized"):
            self.launch(authorize=lambda *_: False)
        with self.assertRaisesRegex(ValueError, "not authorized"):
            self.launch(check_idle=lambda: False)
        with self.assertRaisesRegex(ValueError, "expired"):
            self.launch(not_after=datetime.now(timezone.utc))
        self.assertFalse(any(self.batch.iterdir()))
        self.assertEqual(self.calls, [])

    def test_wrong_stage_guest_or_inherited_kubeconfig_cannot_start(self):
        def authorize(batch, binding, guests):
            return batch == self.batch and binding == BINDING and guests == self.guests

        for stage in STAGES[:-1]:
            with self.subTest(stage=stage), self.assertRaisesRegex(ValueError, "not authorized"):
                guests = self.guests | {stage: grouped.StageGuest("br-other", self.root / "other")}
                self.launch(authorize=authorize, guests=guests)
        with patch.dict(os.environ, {"KUBECONFIG": "/unexpected/cluster"}):
            with self.assertRaisesRegex(ValueError, "clean host lab environment"):
                self.launch(authorize=authorize)
        self.assertFalse(any(self.batch.iterdir()))

    def test_replacement_lock_cannot_reserve_slot(self):
        pin = self.locks[0]
        pin.path.rename(self.root / "previous.lock")
        pin.path.touch(mode=0o600)
        with self.assertRaisesRegex(ValueError, "approved inode"):
            self.launch()
        self.assertFalse(any(self.batch.iterdir()))

    def test_same_lock_inodes_moved_into_a_replacement_slot_directory_are_rejected(self):
        original = self.root / "original-slot"
        self.slot.rename(original)
        self.slot.mkdir(mode=0o700)
        for pin in self.locks:
            (original / pin.path.name).rename(pin.path)
        with self.assertRaisesRegex(ValueError, "quarantine directory changed"):
            self.launch()
        self.assertFalse(any(self.batch.iterdir()))

    def test_stage_error_runs_teardown_but_blocks_later_stages(self):
        def fail(run):
            self.calls.append(run.stage)
            raise RuntimeError("fixture failed")

        self.stages["forward"] = fail
        with self.assertRaisesRegex(RuntimeError, "fixture failed"):
            self.launch()
        self.assertEqual(self.calls, ["forward", "forward/teardown"])
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

        self.assertEqual(json.loads((self.batch / "result.json").read_bytes())["status"], "failed")
        self.assert_locks(False)

    def test_missing_teardown_blocks_later_stages(self):
        with self.assertRaises(FileNotFoundError):
            self.launch(teardown=lambda _run: None)
        self.assertEqual(self.calls, ["forward"])
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_forward_teardown_requires_native_binding_at_first_and_final_reads(self):
        for problem in ("missing", "changed"):
            with self.subTest(problem=problem):
                self.batch = self.root / f"forward-{problem}"
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"forward-{problem}-slot")

                def teardown(run):
                    if problem == "missing":
                        self.proof(run, "teardown", grouped.CHECKS["teardown"])
                        return
                    self.teardown(run)
                    if run.stage == "databases":
                        path = self.batch / "run/forward" / grouped.FORWARD_NATIVE_TEARDOWN
                        path.unlink()

                with self.assertRaises(FileNotFoundError):
                    self.launch(teardown=teardown)
                self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_forward_stage_requires_exact_successful_native_exit(self):
        def stage(run):
            self.stage(run)
            path = run.directory / "upgrade-exit.json"
            record = json.loads(path.read_bytes())
            record["exit"] = False
            path.write_text(json.dumps(record))

        with self.assertRaisesRegex(ValueError, "forward guest did not exit cleanly"):
            self.launch(stages=self.stages | {"forward": stage})
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_sqlite_native_evidence_is_required_and_unchanged_at_final_read(self):
        for problem in ("missing", "modified", "wrong-home", "stale-payload"):
            with self.subTest(problem=problem):
                self.batch = self.root / f"sqlite-{problem}"
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"sqlite-{problem}-slot")
                native = self.batch / "run/fresh_install_sqlite/sqlite-frozen.json"

                def stage(run):
                    if problem == "wrong-home" and run.stage == "fresh_install_sqlite":
                        run = replace(run, guest=replace(run.guest, lima_home=self.root / "other"))
                    observations = self.observed_stage(run, stale_sqlite_payload=problem == "stale-payload")
                    self.proof(run, "stage", run.checks, observations=observations)
                    if problem == "missing" and run.stage == "fresh_install_sqlite":
                        native.unlink()
                    elif problem == "modified" and run.stage == "databases":
                        native.write_bytes(native.read_bytes() + b"\n")

                expected = FileNotFoundError if problem == "missing" else ValueError
                with self.assertRaises(expected):
                    self.launch(stages=dict.fromkeys(STAGES[:-1], stage))
                self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_forward_native_observations_reject_equal_values_of_the_wrong_type(self):
        for key, substitute in (("guest_absent", 1), ("delete_exit", False)):
            with self.subTest(key=key):
                self.batch = self.root / key
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"{key}-slot")

                def substitute_type(run):
                    self.teardown(run)
                    path = run.directory / "teardown-guest_absent.json"
                    leaf = json.loads(path.read_bytes())
                    leaf["observed"][key] = substitute
                    raw = json.dumps(leaf).encode()
                    path.write_bytes(raw)
                    summary_path = run.directory / "teardown.json"
                    summary = json.loads(summary_path.read_bytes())
                    summary["checks"]["guest_absent"] = hashlib.sha256(raw).hexdigest()
                    summary_path.write_text(json.dumps(summary))

                with self.assertRaisesRegex(ValueError, "differs from native evidence"):
                    self.launch(teardown=substitute_type)
                self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_leaked_child_descriptor_blocks_passing_receipt(self):
        def stage(run):
            self.stage(run)
            self.addCleanup(os.close, os.dup(run.lock_fds[0][1]))

        self.stages["databases"] = stage
        with self.assertRaises(BlockingIOError):
            self.launch()
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        self.assertFalse((self.batch / "teardown.json").exists())
        self.assertEqual(json.loads((self.batch / "result.json").read_bytes())["status"], "failed")

    def test_expiry_during_stage_still_runs_teardown(self):
        before = datetime.now(timezone.utc)
        now = [before]

        def stage(run):
            self.stage(run)
            now[0] = before + timedelta(seconds=2)

        self.stages["forward"] = stage
        with patch.object(grouped, "datetime") as clock:
            clock.now.side_effect = lambda _: now[0]
            with self.assertRaisesRegex(ValueError, "expired"):
                self.launch(not_after=before + timedelta(seconds=1))
        self.assertEqual(self.calls, ["forward", "forward/teardown"])
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_real_stage_timer_and_termination_return_to_teardown(self):
        for problem in ("alarm", "SIGHUP", "SIGTERM", "SIGINT"):
            with self.subTest(problem=problem):
                self.batch = self.root / problem
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"{problem}-slot")
                self.calls.clear()

                def wait_or_stop(run):
                    self.calls.append(run.stage)
                    if problem == "alarm":
                        time.sleep(3)
                    else:
                        os.kill(os.getpid(), getattr(signal, problem))
                    self.fail("interrupted adapter continued")

                self.stages["forward"] = wait_or_stop
                limit = datetime.now(timezone.utc) + timedelta(seconds=0.25)
                with self.assertRaisesRegex((ValueError, InterruptedError), "deadline|interrupted"):
                    self.launch(not_after=limit)
                self.assertEqual(self.calls, ["forward", "forward/teardown"])
                self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_ctrl_c_during_owned_stage_cleanup_is_deferred_and_fails_launch(self):
        def teardown(run):
            signal.raise_signal(signal.SIGINT)
            self.teardown(run)

        with self.assertRaisesRegex(InterruptedError, "interrupted during teardown"):
            self.launch(teardown=teardown)
        self.assertTrue((self.batch / "run/forward/teardown.json").is_file())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_unlocked_inherited_descriptor_stops_before_next_stage(self):
        check_locks = grouped.check_held_slot
        lost = self.locks[0]

        def unlock_before_cleanup(held):
            if self.calls == ["forward"]:
                fcntl.flock(dict(held)[lost], fcntl.LOCK_UN)
            return check_locks(held)

        with (patch.object(grouped, "check_held_slot", side_effect=unlock_before_cleanup),
              self.assertRaisesRegex(ValueError, "lost a desktop slot lock")):
            self.launch_host(lost_lock=lost)
        self.assertEqual(self.calls, ["forward", "forward/teardown"])
        self.assertEqual([name for name, _ in self.runner_calls], ["construct", "start", "forward", "cleanup"])
        cleanup = json.loads((self.batch / "run/forward" / grouped.FORWARD_NATIVE_TEARDOWN).read_bytes())
        self.assertEqual(cleanup["guest"], self.guests["forward"].name)
        self.assertEqual(cleanup["lima_home"], str(self.guests["forward"].lima_home))
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        self.assertFalse((self.slot / grouped.SLOT_COMPLETION).exists())
        pending = self.marker().read_bytes()
        self.batch = self.root / "another-batch"
        self.batch.mkdir(mode=0o700)
        with self.assertRaisesRegex(ValueError, "quarantined pending reconciliation"):
            self.launch()
        self.assertFalse(any(self.batch.iterdir()))
        self.assertEqual(self.marker().read_bytes(), pending)

    def test_second_stop_does_not_interrupt_owned_reaping(self):
        def interrupted(run):
            self.calls.append(run.stage)
            try:
                os.kill(os.getpid(), signal.SIGTERM)
            finally:
                os.kill(os.getpid(), signal.SIGHUP)
                self.calls.append("owned command reaped")

        self.stages["forward"] = interrupted
        with self.assertRaisesRegex(InterruptedError, "stage interrupted"):
            self.launch()
        self.assertEqual(self.calls, ["forward", "owned command reaped", "forward/teardown"])

    def test_expiry_immediately_before_atomic_link_leaves_no_receipt(self):
        before = datetime.now(timezone.utc)
        limit = before + timedelta(seconds=10)
        now = [before]
        write = grouped.write_record

        def delayed_write(path, value, **kwargs):
            if path.name == "smoke-receipt.json":
                now[0] = limit
            return write(path, value, **kwargs)

        with (patch.object(grouped, "write_record", side_effect=delayed_write),
              patch.object(grouped, "datetime") as clock):
            clock.now.side_effect = lambda _: now[0]
            with self.assertRaisesRegex(ValueError, "expired"):
                self.launch(not_after=limit)
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        self.assertTrue(self.marker().exists())

    def test_final_fsync_error_never_leaves_a_passing_receipt(self):
        fsync = os.fsync

        def fail_after_link(fd):
            if stat.S_ISDIR(os.fstat(fd).st_mode) and (self.batch / "smoke-receipt.json").exists():
                raise OSError("simulated receipt fsync failure")
            return fsync(fd)

        with patch.object(grouped.os, "fsync", side_effect=fail_after_link):
            with self.assertRaisesRegex(OSError, "simulated receipt"):
                self.launch()
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_failed_slot_completion_keeps_fence_and_durable_receipt_without_signing(self):
        fsync = os.fsync
        receipt = self.batch / "smoke-receipt.json"
        completion = self.slot / grouped.SLOT_COMPLETION

        def fail_completion(fd):
            if os.fstat(fd).st_ino == self.slot_pin.inode and completion.exists():
                raise OSError("simulated slot fsync failure")
            return fsync(fd)

        with patch.object(grouped.os, "fsync", side_effect=fail_completion):
            with self.assertRaisesRegex(OSError, "simulated slot"):
                self.launch()
        self.assertEqual(parse_receipt(receipt.read_bytes())["binding"], BINDING)
        self.assertTrue(self.marker().exists())
        self.assertFalse(completion.exists())
        self.assertFalse((self.batch / "result.json").exists())
        pending = json.loads((self.batch / "reconciliation.json").read_bytes())
        self.assertEqual(pending["status"], "slot-completion-unconfirmed")
        self.batch = self.root / "after-slot-failure"
        self.batch.mkdir(mode=0o700)
        with self.assertRaisesRegex(ValueError, "quarantined pending reconciliation"):
            self.launch()

    def test_another_started_run_cannot_be_overwritten(self):
        def competing_start():
            grouped.write_record(self.batch / "started.json", {"nonce": "another-run"})
            return True

        with self.assertRaisesRegex(ValueError, "must be fresh"):
            self.launch(check_idle=competing_start)
        self.assertFalse((self.batch / "result.json").exists())

    def test_invalid_leaf_verdict_and_replaced_retained_evidence_block_receipt(self):
        self.stages["forward"] = lambda run: self.proof(
            run, "stage", run.checks, observations=self.observed_stage(run), leaf_override={"result": "fail"},
        )
        with self.assertRaisesRegex(ValueError, "did not pass"):
            self.launch()
        self.batch = self.root / "changed-after-stage"
        self.batch.mkdir(mode=0o700)
        self.set_slot("changed-slot")
        self.stages["forward"] = self.stage

        def replace_after_check(run):
            self.teardown(run)
            path = run.directory / "stage-authn.json"
            if path.exists():
                path.unlink()

        with self.assertRaises(FileNotFoundError):
            self.launch(teardown=replace_after_check)
        self.assertFalse((self.batch / "smoke-receipt.json").exists())

    def test_stale_receipt_and_changed_proof_cannot_pass(self):
        for problem in ("stale", "changed"):
            with self.subTest(problem=problem):
                self.batch = self.root / problem
                self.batch.mkdir(mode=0o700)
                self.set_slot(f"{problem}-slot")

                def bad(run):
                    if problem == "stale":
                        self.proof(run, "stage", run.checks, nonce="old-run")
                    else:
                        self.stage(run)
                        (run.directory / "stage-authn.json").write_text('{"fixture":"changed"}')

                self.stages["forward"] = bad
                with self.assertRaisesRegex(ValueError, "match this run|digest mismatch"):
                    self.launch()
                self.assertFalse((self.batch / "smoke-receipt.json").exists())


if __name__ == "__main__":
    unittest.main()
