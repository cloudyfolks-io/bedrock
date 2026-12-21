import fcntl
import hashlib
import json
import os
import shutil
import signal
import sys
import unittest
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from types import MappingProxyType, SimpleNamespace
from unittest.mock import Mock, patch

import release_fresh_smoke as fresh
import release_smoke_host as host
import test_release_smoke_sqlite as sqlite_fixture
from release_core_runtime import SCHEMA
from release_grouped_smoke import LockPin, SlotDirectoryPin
from release_smoke_support import PRODUCTS, TARGET_K0S
from release_smoke_guest import GuestRunner
from test_ci_release_core_managed_etcd import source_fixture
from test_ci_release_core_managed_etcd_images import fixture_image
import release_smoke_support as support
from release_smoke_testlib import TARGET_VERSION, binding_for, make_bundle, sha, tar_bytes


@unittest.skipUnless(sys.platform == "linux" and shutil.which("zstd"), "requires Linux guest paths and zstd")
class FreshInstallStageTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.slot = self.directory("slot")
        self.batch = self.directory("batch")
        self.artifact = self.directory("artifact")
        self.artifact_assets = self.directory("artifact/assets")
        self.source = self.directory("artifact-source")
        self.guest_root = self.directory("guest-inputs")
        self.guest_source = self.directory("guest-inputs-source")
        self.base = self.root / "base.qcow2"
        self.base.touch()
        info = self.slot.stat()
        self.slot_pin = SlotDirectoryPin(self.slot, info.st_dev, info.st_ino)
        self.locks = []
        for name in sorted(host.LOCK_NAMES):
            path = self.slot / name
            path.touch(mode=0o600)
            info = path.stat()
            self.locks.append(LockPin(path, info.st_dev, info.st_ino))
        token = "1234567890abcdef"
        self.guest = fresh.StageGuest(f"br-{token}", fresh.LIMA_ROOT / f"brup.{token}")
        self.deadline = datetime.now(timezone.utc) + timedelta(minutes=5)

        self.enterContext(patch.object(support, "yaml_mapping", support.json_mapping))
        name, _, digest, sums, self.images = make_bundle(
            self.artifact_assets, TARGET_VERSION, TARGET_K0S, target=True,
        )
        self.bundle = self.artifact_assets / name
        self.amd64 = self.artifact_assets / support.names(TARGET_VERSION)[1][0]
        self.binding = binding_for(self.images, digest, sums)
        self.prepared = SimpleNamespace(directory=self.source, binding=self.binding, expires_at=self.deadline)
        self.inputs = {
            "binding": self.binding, "asset_directory": self.artifact_assets, "bundle": self.bundle,
            "linux_binaries": {"amd64": self.amd64},
        }
        self.etcd_images = {
            role: {"ref": ref, "digest": f"sha256:{digit * 64}", "manifest": f"sha256:{digit * 64}",
                   "config": f"sha256:{digit * 64}", "archive_sha256": digest if role == "controller" else "e" * 64}
            for role, ref, digit in (("controller", fresh.etcd.IMAGES["controller"], "a"),
                                     ("etcd", fresh.etcd.IMAGES["etcd"], "b"))
        }
        etcd, files, _ = fixture_image(fresh.etcd.IMAGES["etcd"], bundled=False)
        supplement = tar_bytes(files)
        self.etcd_images["etcd"] = etcd | {"archive_sha256": sha(supplement)}
        self.phase_fixture = sqlite_fixture.SQLiteAdapter()
        self.addCleanup(self.phase_fixture.doCleanups)
        self.phase_fixture.setUp()
        self.guest_uid = self.phase_fixture.guest_uid
        self.vm_uid = sqlite_fixture.uid(90)
        self.fixture_bytes = {
            Path(name): f"approved fixture for {name}\n".encode()
            for name in (fresh.sqlite.RUNTIME_SCRIPT, fresh.ceph.SCRIPT, fresh.panel.SCRIPT, fresh.panel.TEST_BIN,
                         *fresh.etcd.INPUT_FILES)
        }
        self.fixture_bytes[fresh.etcd_preload.ARCHIVE] = supplement
        self.fixture_bytes[fresh.etcd_preload.SCRIPT] = fresh.etcd_preload.preload_script()
        self.fixture_bytes[fresh.etcd_preload.BINARY] = b"reviewed etcd loader fixture"
        self.pins = fresh.FreshProofPins(
            self.pin(fresh.sqlite.RUNTIME_SCRIPT), self.pin(fresh.ceph.SCRIPT), self.pin(fresh.panel.SCRIPT),
            self.pin(fresh.panel.TEST_BIN), {name: self.pin(name) for name in fresh.etcd.INPUT_FILES},
            self.etcd_images, self.pin(fresh.etcd_preload.BINARY), self.phase_fixture.assets, self.root,
        )
        self.calls = []
        self.start_error = None
        self.unlocked = None
        self.before_handoff = lambda: None
        self.after_handoff = lambda: None
        self.enterContext(patch.object(fresh, "check_protected_host"))
        self.enterContext(patch.object(fresh, "check_host_capacity"))
        self.enterContext(patch.object(fresh, "check_smoke_inputs", return_value=self.inputs))
        self.enterContext(patch.object(fresh, "check_readonly_handoff", side_effect=self.check_mount))
        self.enterContext(patch.object(fresh.os, "statvfs", return_value=SimpleNamespace(f_flag=os.ST_RDONLY)))
        self.enterContext(patch.object(fresh, "GuestRunner", side_effect=self.make_runner))
        self.enterContext(patch.object(fresh.sqlite, "read_observer"))
        self.enterContext(patch.object(fresh.sqlite, "check_observer"))

    def directory(self, name):
        path = self.root / name
        path.mkdir(mode=0o700)
        return path

    def pin(self, name):
        return sqlite_fixture.sqlite.digest(self.fixture_bytes[Path(name)])

    def assert_locks(self):
        for pin in self.locks:
            if pin == self.unlocked:
                continue
            with pin.path.open("rb") as probe, self.assertRaises(BlockingIOError):
                fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)

    def check_mount(self, source, root, prove):
        self.assert_locks()
        self.assertTrue(prove(source, root))
        return source, root

    @contextmanager
    def open_handoff(self, run, inputs, frames):
        self.assert_locks()
        self.assertEqual(inputs["bundle"], self.bundle)
        self.assertTrue((self.slot / fresh.SLOT_MARKER).is_file())
        self.calls.append("handoff")
        self.run = run
        self.frames = frames
        self.phase_fixture.run = run
        self.phase_fixture.binding = self.binding
        self.phase_fixture.images = {
            role: {key: image[key] for key in ("ref", "manifest", "config")} for role, image in self.images.items()
        }
        for role, image in self.phase_fixture.images.items():
            self.phase_fixture.identity[role].update(image, runtime_config=image["config"])
        self.phase_fixture.guest = run.guest.name
        self.phase_fixture.lima_home = str(run.guest.lima_home)
        files = self.fixture_bytes | {Path(name): raw for name, (raw, _) in frames.items()}
        for asset in (self.bundle, self.amd64, self.artifact_assets / support.SUMS):
            files[asset.relative_to(self.artifact)] = asset.read_bytes()
        for path, raw in files.items():
            destination = self.guest_root / path
            destination.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            destination.write_bytes(raw)
            destination.chmod(0o400)
        try:
            self.before_handoff()
            yield fresh.FreshGuestHandoff(self.guest_source, tuple(files), self.base, "a" * 64)
        finally:
            self.assert_locks()
            self.calls.append("unmount")
            for child in self.guest_root.iterdir():
                if child.is_dir():
                    shutil.rmtree(child)
                else:
                    child.unlink()
            self.after_handoff()

    def make_runner(self, **kwargs):
        self.assert_locks()
        self.assertEqual(kwargs["identity"], self.guest)
        self.assertTrue(kwargs["osd"])
        kwargs["input_files"] = frozenset(kwargs["input_files"])
        runner = self.runner = Mock(
            spec=GuestRunner, **kwargs, evidence_info=self.run.directory.stat(), ready=False,
            cleanup_attempted=False, reap_unconfirmed=False, disk="test-osd",
        )
        runner.start.side_effect = self.start
        runner.cleanup.side_effect = self.cleanup
        runner.capture_fresh_check.side_effect = self.capture_check
        runner.capture_sqlite_runtime.side_effect = self.capture_runtime
        return runner

    def start(self, *, verify_signed_attachment=None):
        self.assert_locks()
        if self.runner.sqlite_cri_uuid is not None:
            self.assertIs(verify_signed_attachment, self.verifier)
        self.calls.append("start")
        if self.start_error:
            raise self.start_error
        self.runner.ready = True

    def cleanup(self):
        self.assert_locks()
        self.calls.append("cleanup")
        self.runner.cleanup_attempted = True
        if not self.runner.ready:
            return None
        inventory = {"owned_processes": [], "owned_mounts": []}
        exits = {"delete_exit": 0, "disk_delete_exit": 0}
        cleanup = {
            "schema": "bedrock-guest-cleanup/v1", "guest": self.guest.name, "lima_home": str(self.guest.lima_home),
            **inventory, **exits, "guest_absent": True, "owned_disks": [], "lima_home_absent": True, "list_exit": 0,
        }
        self.runner.disk_cleanup_digests = self.save({
            "guest-cleanup.json": cleanup, "host-after-removal.json": inventory,
            "host-after-delete.json": {
                **exits, "guest_absent": True, "disks_absent": True, "host": inventory,
                "errors": [], "reap_unconfirmed": False, "unexpected_home_entries": [],
            },
        })
        return cleanup

    def save(self, records):
        paths = {name: fresh.write_record(self.run.directory / name, value) for name, value in records.items()}
        return MappingProxyType(paths)

    def command(self, label, value):
        self.assert_locks()
        self.calls.append(label)
        return self.save({
            f"work-{label}.log": value,
            f"work-{label}-exit.json": {"exit": 0, "interrupted": False, "process_group": 10, "group_empty": True},
        })

    def capture_check(self, script, args, *, seconds, check):
        run = self.run
        identity = {"nonce": run.nonce, "binding_sha256": run.binding_sha256, "guest": run.guest.name,
                    "guest_uid": self.guest_uid}
        if check == "ceph-osd":
            cluster = {"uid": sqlite_fixture.uid(91), "fsid": sqlite_fixture.uid(92), "phase": "Ready", "deleting": None}
            native = {"schema": fresh.ceph.SCHEMA, **identity, "before": cluster, "after": cluster,
                      "osds": {"fsid": cluster["fsid"], "total": 1, "in": 1, "up": 1}}
        elif check == "panel":
            native = {
                "schema": "bedrock-core-panel/v1", **identity, "stage": run.stage, "lima_home": str(run.guest.lima_home),
                "test": fresh.panel.TEST, "test_sha256": self.pins.panel_test_sha256,
                "panel_login": {"user": "admin", "admin": True, "csrf_length": 43, "vm_uid": self.vm_uid,
                                "without_csrf": 403, "with_csrf": 200},
                "streaming": {"protocol": "bedrock.stream.v1", "event": "MODIFIED", "setting": "loki.retention-days",
                              "value": "5", "refusal": "resource_not_allowed", "foreign_origin": 403},
            }
        elif check == "etcd-preload":
            image = self.etcd_images["etcd"]
            ref, manifest, archive_sha = image["ref"], image["manifest"], image["archive_sha256"]
            self.assertEqual(script, fresh.etcd_preload.SCRIPT)
            binary_sha = self.pins.etcd_preload_binary_sha256
            self.assertEqual(args, (run.guest.name, run.nonce, run.binding_sha256, self.guest_uid, archive_sha, manifest,
                                    image["config"], binary_sha))
            native = {"schema": fresh.etcd_preload.SCHEMA, **identity, "archive_sha256": archive_sha, "tag": ref,
                      "binary_sha256": binary_sha,
                      "source": ref.rsplit(":", 1)[0] + "@" + manifest, "source_digest": manifest, "tag_digest": manifest}
        elif check == "managed-etcd":
            native = source_fixture(self.etcd_images) | {"guest_uid": self.guest_uid}
        else:
            self.fail(f"unexpected owned command: {check}")
        return self.command(f"fresh-{check}", native)

    def capture_runtime(self, phase, frame_pin, sampler_pin, *, seconds):
        frame = self.guest_root / f"core-runtime-inputs-{phase}.json"
        self.assertEqual(frame_pin, hashlib.sha256(frame.read_bytes()).hexdigest())
        self.assertEqual(sampler_pin, fresh.sqlite.GUEST_SCRIPT_SHA256)
        self.assertTrue((self.run.directory / f"sqlite-{phase}.json").is_file())
        observations = []
        for number, (role, graph) in enumerate(self.images.items(), start=2):
            container = "containerd://" + str(number) * 64
            observations.append({
                "phase": phase, "role": role, "cluster_uid": self.guest_uid, "ref": graph["ref"],
                "index": graph["digest"], "manifest": graph["manifest"], "config": graph["config"],
                "pod": {"deployment_uid": sqlite_fixture.uid(number + 100), "pod_uid": sqlite_fixture.uid(number + 110),
                        "node": "desktop-guest", "image_id": f"{PRODUCTS[role]}@{graph['manifest']}",
                        "container_id": container},
                "task": {"container_id": container, "pid": number, "state": "RUNNING",
                         "image_config_digest": graph["config"], "cri_digest_field": "imageId"},
            })
        run = self.run
        return self.command(f"release-identity-{phase}", {
            "schema": SCHEMA, "nonce": run.nonce, "binding_sha256": run.binding_sha256, "stage": run.stage,
            "guest": run.guest.name, "lima_home": str(run.guest.lima_home), "phase": phase, "observations": observations,
        })

    def collect_sqlite(self, runner, phase, payload, **kwargs):
        self.assertIs(runner, self.runner)
        self.assert_locks()
        self.calls.append(phase)
        return self.phase_fixture.collect(phase, payload, **kwargs)

    def authorize(self, batch, binding, guests):
        self.assert_locks()
        self.assertEqual((batch, binding, guests), (self.batch, self.binding, {fresh.STAGE: self.guest}))
        return True

    def install(self, run, runner, inputs):
        self.assertIs(runner, self.runner)
        self.assertIs(run, self.run)
        self.assertTrue(runner.ready)
        self.assertEqual(inputs["binding"], self.binding)
        self.assertEqual(inputs["asset_directory"], self.guest_root / self.artifact_assets.relative_to(self.artifact))
        self.assertEqual(inputs["bundle"], self.guest_root / self.bundle.relative_to(self.artifact))
        self.assertEqual(inputs["linux_binaries"]["amd64"], self.guest_root / self.amd64.relative_to(self.artifact))
        self.calls.append("install")
        return self.guest_uid

    def setup_panel(self, run, runner, guest_uid):
        self.assertIs(runner, self.runner)
        self.assertEqual(guest_uid, self.guest_uid)
        self.calls.append("panel-setup")
        return self.vm_uid

    def launch(self, **override):
        options = dict(
            prepared=self.prepared, artifact_root=self.artifact, prove_artifact_isolation=lambda *_: True,
            batch=self.batch, not_after=self.deadline, locks=self.locks, slot_directory=self.slot_pin,
            guest=self.guest, fixture=object(), pins=self.pins, authorize=self.authorize, check_idle=lambda: True,
            guest_root=self.guest_root, open_guest_handoff=self.open_handoff, prove_guest_isolation=lambda *_: True,
            install=self.install, setup_panel=self.setup_panel, collect_sqlite=self.collect_sqlite,
        )
        return fresh.launch_fresh_install_stage(**(options | override))

    def test_refuses_missing_signed_attachment_verifier_before_start_or_handoff(self):
        with self.assertRaisesRegex(ValueError, "signed attachment verifier"):
            self.launch(sqlite_cri_disk=True)
        self.assertEqual(self.calls, [])

    def assert_no_stage_completion(self):
        self.assertTrue((self.slot / fresh.SLOT_MARKER).exists())
        self.assertFalse((self.slot / fresh.SLOT_COMPLETION).exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        self.assertFalse((self.batch / "run" / fresh.STAGE / "stage.json").exists())

    def test_trusted_opt_in_seals_the_generated_uuid_before_start(self):
        install = self.install

        def verify_uuid(run, runner, inputs, *, sqlite_log_uuid):
            allocated = runner.sqlite_cri_uuid
            self.assertEqual(sqlite_log_uuid, allocated)
            self.assertRegex(allocated, r"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab]")
            frame = self.guest_root / fresh.SQLITE_CRI_UUID_FILE
            raw = frame.read_bytes()
            self.assertIn(frame.relative_to(self.guest_root), runner.input_files)
            self.assertEqual(json.loads(raw), {
                "guest": run.guest.name, "disk": f"sqlite-cri-{run.guest.name[3:]}",
                "serial": "bedrock-sqlite-cri", "filesystem_uuid": allocated,
            })
            self.assertEqual(self.frames[frame.name], (raw, hashlib.sha256(raw).hexdigest()))
            return install(run, runner, inputs)

        self.verifier = Mock()
        self.launch(sqlite_cri_disk=True, verify_signed_attachment=self.verifier, install=verify_uuid)

    def test_runs_and_replays_every_canonical_check_before_reporting_stage_evidence(self):
        result = self.launch()
        self.assertIsNone(self.runner.sqlite_cri_uuid)
        self.assertNotIn(fresh.SQLITE_CRI_UUID_FILE, self.frames)
        self.assertEqual(self.calls, [
            "handoff", "start", "install", "fresh-ceph-osd", "panel-setup", "fresh-panel",
            "fresh-etcd-preload", "fresh-managed-etcd",
            "deployed", "release-identity-deployed", "enrolled", "frozen", "copied", "restored",
            "release-identity-restored", "cleanup", "unmount",
        ])
        self.assertEqual(result.directory, self.batch / "run" / fresh.STAGE)
        self.assertEqual(set(result.directory.parent.iterdir()), {result.directory})
        for name, digest in (("stage", result.stage_sha256), ("teardown", result.teardown_sha256)):
            raw = (result.directory / f"{name}.json").read_bytes()
            self.assertEqual(sqlite_fixture.sqlite.digest(raw), digest)
            evidence = json.loads(raw)
            self.assertEqual(evidence["nonce"], result.nonce)
            if name == "stage":
                self.assertEqual(set(evidence["checks"]), set(fresh.CORE_STAGE_CHECKS[fresh.STAGE]))
        self.assertFalse((self.slot / fresh.SLOT_COMPLETION).exists())
        self.assertFalse((self.batch / "smoke-receipt.json").exists())
        with self.assertRaisesRegex(ValueError, "quarantined"):
            self.launch()

    def test_rejects_native_log_replacement_during_handoff_removal(self):
        def replace_ceph():
            path = self.run.directory / fresh.ceph.CAPTURE
            log = path.with_suffix(".log")
            log.write_bytes(log.read_bytes() + b"\n")

        self.after_handoff = replace_ceph
        with self.assertRaisesRegex(ValueError, "Ceph OSD record differs"):
            self.launch()
        self.assertEqual(self.calls[-2:], ["cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_rejects_wrong_supplement_before_the_owned_preload_or_managed_probe(self):
        self.fixture_bytes[fresh.etcd_preload.ARCHIVE] = b"unapproved supplemental tar"
        with self.assertRaisesRegex(ValueError, "digest mismatch: .*supplemental-etcd.tar"):
            self.launch()
        self.assertNotIn("start", self.calls)
        self.assertNotIn("fresh-etcd-preload", self.calls)
        self.assertNotIn("fresh-managed-etcd", self.calls)
        self.assertEqual(self.calls[-2:], ["cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_rejects_missing_supplement_before_guest_start(self):
        del self.fixture_bytes[fresh.etcd_preload.ARCHIVE]
        with self.assertRaisesRegex(ValueError, "sealed supplemental etcd inputs"):
            self.launch()
        self.assertNotIn("start", self.calls)
        self.assert_no_stage_completion()

    def test_rejects_an_approved_hash_with_the_wrong_image_graph_before_preload(self):
        self.etcd_images["etcd"]["config"] = "sha256:" + "f" * 64
        with self.assertRaisesRegex(ValueError, "mounted supplemental etcd graph differs"):
            self.launch()
        self.assertNotIn("fresh-etcd-preload", self.calls)
        self.assertNotIn("fresh-managed-etcd", self.calls)
        self.assert_no_stage_completion()

    def test_rejects_replaced_preload_evidence_after_cleanup(self):
        def replace_preload():
            path = self.run.directory / fresh.etcd_preload.LOG
            path.write_bytes(path.read_bytes() + b"\n")

        self.after_handoff = replace_preload
        with self.assertRaisesRegex(ValueError, "etcd preload record differs"):
            self.launch()
        self.assert_no_stage_completion()

    def test_partial_start_still_cleans_the_guest_before_removing_handoff(self):
        self.start_error = RuntimeError("partial start")
        with self.assertRaisesRegex(RuntimeError, "partial start"):
            self.launch()
        self.assertEqual(self.calls, ["handoff", "start", "cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_admission_refuses_a_busy_or_unauthorized_slot(self):
        with self.locks[-1].path.open("rb") as competing:
            fcntl.flock(competing, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaises(BlockingIOError):
                self.launch()
        with self.assertRaisesRegex(ValueError, "not authorized"):
            self.launch(check_idle=lambda: False)
        self.assertEqual(self.calls, [])
        self.assertFalse((self.slot / fresh.SLOT_MARKER).exists())

    def test_refuses_unconfirmed_handoff_before_stage_completion(self):
        def retain_guest_input():
            (self.guest_root / "unexpected-residue").touch()

        self.after_handoff = retain_guest_input
        with self.assertRaisesRegex(ValueError, "handoff removal is unconfirmed"):
            self.launch()
        self.assert_no_stage_completion()

    def test_reacquires_every_lock_before_stage_completion(self):
        def retain_lock():
            duplicate = os.dup(self.run.lock_fds[-1][1])
            self.addCleanup(os.close, duplicate)

        self.after_handoff = retain_lock
        with self.assertRaises(BlockingIOError):
            self.launch()
        self.assert_no_stage_completion()

    def interrupt_handoff_registration(self, signum):
        created = []
        push_exit = fresh.ExitStack._push_cm_exit

        def open_handoff(*args):
            context = self.open_handoff(*args)
            created.append(context)  # Keep the context alive even if ExitStack never registers it.
            return context

        def interrupt(stack, context, exit_method):
            if created and context is created[-1]:
                signal.raise_signal(signum)
            return push_exit(stack, context, exit_method)

        with patch.object(fresh.ExitStack, "_push_cm_exit", interrupt):
            self.launch(open_guest_handoff=open_handoff)

    def test_abort_after_handoff_entry_still_removes_it_before_unlock(self):
        with self.assertRaisesRegex(InterruptedError, "smoke stage interrupted"):
            self.interrupt_handoff_registration(signal.SIGTERM)
        self.assertEqual(self.calls, ["handoff", "unmount"])
        self.assert_no_stage_completion()

    def test_alarm_after_handoff_entry_still_removes_it_before_unlock(self):
        with self.assertRaisesRegex(ValueError, "smoke stage exceeded its deadline"):
            self.interrupt_handoff_registration(signal.SIGALRM)
        self.assertEqual(self.calls, ["handoff", "unmount"])
        self.assert_no_stage_completion()

    def assert_rejects_replaced_asset(self, asset):
        def replace_asset():
            path = self.guest_root / asset.relative_to(self.artifact)
            path.chmod(0o600)
            path.write_bytes(b"substituted release bytes")
            path.chmod(0o400)

        self.before_handoff = replace_asset
        with self.assertRaisesRegex(ValueError, f"digest mismatch: .*{asset.name}"):
            self.launch()
        self.assertEqual(self.calls, ["handoff", "cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_rejects_substituted_guest_bundle_before_start(self):
        self.assert_rejects_replaced_asset(self.bundle)

    def test_rejects_substituted_guest_binary_before_start(self):
        self.assert_rejects_replaced_asset(self.amd64)

    def test_rejects_guest_binary_alias_to_verified_bytes_outside_mount(self):
        def alias_binary():
            path = self.guest_root / self.amd64.relative_to(self.artifact)
            path.unlink()
            path.symlink_to(self.amd64)

        self.before_handoff = alias_binary
        with self.assertRaisesRegex(ValueError, "expected an absolute canonical path"):
            self.launch()
        self.assertEqual(self.calls, ["handoff", "cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_rechecks_all_locks_after_final_input_check_before_start(self):
        def release_lock():
            self.unlocked, fd = self.run.lock_fds[-1]
            fcntl.flock(fd, fcntl.LOCK_UN)

        def make_runner(**kwargs):
            runner = self.make_runner(**kwargs)

            def recheck_inputs():
                if runner.check_inputs.call_count == 2:
                    release_lock()

            runner.check_inputs.side_effect = recheck_inputs
            return runner

        with patch.object(fresh, "GuestRunner", side_effect=make_runner):
            with self.assertRaisesRegex(ValueError, "lost a desktop slot lock"):
                self.launch()
        self.assertEqual(self.calls, ["handoff", "cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_rechecks_quarantine_after_final_input_check_before_start(self):
        def make_runner(**kwargs):
            runner = self.make_runner(**kwargs)

            def recheck_inputs():
                if runner.check_inputs.call_count == 2:
                    (self.slot / fresh.SLOT_MARKER).write_text("{}")

            runner.check_inputs.side_effect = recheck_inputs
            return runner

        with patch.object(fresh, "GuestRunner", side_effect=make_runner):
            with self.assertRaisesRegex(ValueError, "quarantine or evidence directory changed"):
                self.launch()
        self.assertEqual(self.calls, ["handoff", "cleanup", "unmount"])
        self.assert_no_stage_completion()

    def test_stage_summary_cannot_publish_after_deadline_during_write(self):
        write_record_at = host.write_record_at

        with patch.object(fresh, "datetime", wraps=datetime) as clock:
            clock.now.return_value = self.deadline - timedelta(minutes=4)

            def expire_before_summary_link(fd, name, value, **kwargs):
                if name == "stage.json":
                    clock.now.return_value = self.deadline
                return write_record_at(fd, name, value, **kwargs)

            with patch.object(host, "write_record_at", side_effect=expire_before_summary_link):
                with self.assertRaisesRegex(ValueError, "fresh smoke approval or artifact expired"):
                    self.launch()
        self.assertEqual(self.calls[-2:], ["cleanup", "unmount"])
        self.assertTrue((self.run.directory / "stage-release_identity.json").exists())
        self.assert_no_stage_completion()

    def test_stage_summary_cannot_publish_if_replay_replaces_the_marker(self):
        replay = fresh.sqlite.validate_sqlite_evidence

        def replace_marker(*args, **kwargs):
            if self.calls[-1] == "unmount":
                marker = self.slot / fresh.SLOT_MARKER
                original = self.slot / "original-marker"
                marker.rename(original)
                marker.write_bytes(original.read_bytes())
                marker.chmod(0o600)
            return replay(*args, **kwargs)

        with patch.object(fresh.sqlite, "validate_sqlite_evidence", side_effect=replace_marker):
            with self.assertRaisesRegex(ValueError, "quarantine or evidence directory changed"):
                self.launch()
        self.assertTrue((self.run.directory / "stage-release_identity.json").exists())
        self.assert_no_stage_completion()

    def test_stage_summary_cannot_publish_if_reacquired_lock_is_lost_during_write(self):
        hold_slot = fresh.hold_slot
        write_record_at = host.write_record_at
        held = ()

        @contextmanager
        def remember_locks(locks):
            nonlocal held
            with hold_slot(locks) as held:
                yield held

        def release_lock_before_summary_link(fd, name, value, **kwargs):
            if name == "stage.json":
                self.unlocked, lock_fd = held[-1]
                fcntl.flock(lock_fd, fcntl.LOCK_UN)
            return write_record_at(fd, name, value, **kwargs)

        with (patch.object(fresh, "hold_slot", remember_locks),
              patch.object(host, "write_record_at", side_effect=release_lock_before_summary_link)):
            with self.assertRaisesRegex(ValueError, "lost a desktop slot lock"):
                self.launch()
        self.assertTrue((self.run.directory / "stage-release_identity.json").exists())
        self.assert_no_stage_completion()
