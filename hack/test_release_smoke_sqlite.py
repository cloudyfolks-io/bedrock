from copy import deepcopy
from dataclasses import replace
import base64
import fcntl
import json
import os
from datetime import datetime, timedelta, timezone
from pathlib import Path
import subprocess
import tempfile
import sys
from time import time_ns
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import release_core_runtime as runtime
from release_grouped_smoke import CHECKS, StageGuest, StageRun, write_record
from release_smoke_guest import GuestRunner
from release_smoke_forward import runtime_pod_image_ids
import release_smoke_sqlite as sqlite
import release_smoke_sqlite_collector as collector
import release_smoke_sqlite_runtime_guest as runtime_guest


def uid(number):
    return f"12345678-1234-1234-1234-{number:012x}"


def raw(doc):
    return sqlite.json_bytes(doc).decode()


def sha(doc):
    return sqlite.digest(raw(doc).encode())


def lease(seconds):
    return f"2026-11-29T00:00:{seconds:02}.123456Z"


def container(digit):
    return "containerd://" + digit * 64


def serial_proof():
    info = {"container_id": container("d"), "device": 1, "inode": 42, "restart_count": 0, "rotations": 0}
    return {"source": "guest-console-log/cri-v1", "offset": 0, "size_at_open": 0, "watch_before_vmi": True,
            "before": dict(info), "after": dict(info)}


def bracket(sample):
    runtime = {"source": "cri-v1", "boot_id": sample["boot_id"]}
    for role, namespace, name in (("agent", "kube-system", "konnectivity-agent"), ("workload", "default", "marker")):
        runtime[role] = {"namespace": namespace, "container_name": name, "state": "CONTAINER_RUNNING",
                         "container_id": sample[f"{role}_container_id"], "pod_uid": sample[f"{role}_pod_uid"]}
    projection = {key: val for key, val in sample.items() if key not in ("logs_sha256", "exec_sha256", "disk_sha256", "after")}
    return {**sample, "runtime": runtime, "after": deepcopy({**projection, "runtime": runtime})}


class SQLiteAdapter(unittest.TestCase):
    def setUp(self):
        scratch = self.enterContext(tempfile.TemporaryDirectory())
        self.directory = Path(scratch).resolve()
        self.guest = "storage-guest"
        self.lima_home = str(self.directory / "lima")
        self.guest_uid = uid(1)
        self.binding = {
            "repository": "cloudyfolks-io/bedrock", "tag": "v1.1.0", "source_sha": "a" * 40,
            "bundle_sha256": "b" * 64, "sha256sums_sha256": "c" * 64, "bedrock_index": "sha256:" + "d" * 64,
            "fabric_ref": f"ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:{'e' * 64}",
            "artifact_digest": "sha256:" + "f" * 64, "run_id": 48, "run_attempt": 2, "artifact_id": 18,
        }
        info = self.directory.stat()
        self.run = SimpleNamespace(
            nonce="1" * 32, binding_sha256=sha(self.binding), stage=sqlite.STAGE, directory=self.directory,
            directory_identity=(info.st_dev, info.st_ino), checks=CHECKS[sqlite.STAGE], lock_fds=(),
            not_after=datetime.now(timezone.utc) + timedelta(minutes=1),
            guest=SimpleNamespace(name=self.guest, lima_home=Path(self.lima_home)),
        )
        self.images = {
            "bedrock": {"ref": f"ghcr.io/cloudyfolks-io/bedrock:v1.1.0@{self.binding['bedrock_index']}",
                        "manifest": "sha256:" + "1" * 64, "config": "sha256:" + "2" * 64},
            "fabric": {"ref": self.binding["fabric_ref"], "manifest": "sha256:" + "3" * 64, "config": "sha256:" + "4" * 64},
        }
        self.assets = {"k0s_version": sqlite.TARGET_K0S, "k0s_sha256": "5" * 64, "airgap_sha256": "6" * 64,
                       "busybox_tar_sha256": "7" * 64, "busybox_digest": "sha256:" + "8" * 64,
                       "ubuntu_digest": "sha256:" + "9" * 64}
        self.identity = {"guest_uid": self.guest_uid}
        for number, (role, pin) in enumerate(self.images.items(), 2):
            self.identity[role] = {**pin, "deployment_uid": uid(number), "pod_uid": uid(number + 2),
                                   "container_id": container(str(number)), "runtime_config": pin["config"]}
        self.source = {"namespace": sqlite.NAMESPACE, "namespace_uid": uid(6), "cluster": "sqlite-source",
                       "cluster_uid": uid(7), "statefulset": "kmc-sqlite-source", "service": "sqlite-endpoint",
                       "api_endpoint": "https://192.0.2.1:6443", "konnectivity_endpoint": "192.0.2.1:8132",
                       "claim": sqlite.SOURCE_CLAIM, "claim_uid": uid(8), "volume": "pvc-source", "volume_uid": uid(9),
                       "marker": "bedrock-sqlite-continuity", "marker_uid": uid(10)}
        seed = sqlite.digest(uid(7).encode())[:10]
        disk = {"root_claim_uid": uid(11), "root_volume": "pvc-worker", "root_volume_uid": uid(12), "firmware_uuid": uid(13)}
        vm = {"vm_uid": uid(14), "vmi_uid": uid(15), **disk}
        self.service_uid = uid(16)
        self.worker = {**vm, "source_cluster_uid": uid(7), "worker": sqlite.WORKER, "node_uid": uid(17),
                       "mac_address": "02:" + ":".join(seed[i:i + 2] for i in range(0, 10, 2)),
                       "disk_serial": sqlite.ROOT, "root_claim": sqlite.ROOT, "lease_renew_time": lease(1),
                       "workload_pod_uid": uid(18), "ubuntu_digest": self.assets["ubuntu_digest"],
                       "k0s_sha256": self.assets["k0s_sha256"], "workload_image_digest": self.assets["busybox_digest"],
                       "workload_data_sha256": sqlite.MARKER}
        self.prejoin = {**vm, "version": 1, "scope": "synthetic-sqlite-worker-prejoin", "guest_uid": self.guest_uid,
                        "namespace_uid": uid(6), "source_cluster_uid": uid(7), "service_uid": self.service_uid,
                        "source_receipt_sha256": sha(self.source), "assets_receipt_sha256": sha(self.assets),
                         "mac_address": self.worker["mac_address"], "join_token_request_uid": uid(19),
                         "join_token_secret_uid": uid(20), "bootstrap_secret_uid": uid(21)}
        self.lease_identity = {"uid": uid(62), "owner_uid": uid(17), "holder_identity": sqlite.WORKER}
        self.handles = {"source": "a" * 64, "worker": "b" * 64}
        self.retained_handles = {**self.handles, "reference": "c" * 64, "target": "d" * 64}
        self.live = bracket({
            **vm, "node_uid": uid(17), "workload_pod_uid": uid(18), "cluster_uid": uid(7), "marker_uid": uid(10),
            "agent_endpoint": self.source["konnectivity_endpoint"], "service_uid": self.service_uid, "system_uuid": uid(13),
            "node_ready": True, "agent_ready": True, "workload_ready": True, "logs_sha256": sqlite.MARKER,
            "exec_sha256": sqlite.MARKER, "disk_sha256": sqlite.MARKER, "boot_id": uid(22), "child_cluster_uid": uid(23),
            "agent_pod_uid": uid(24), "agent_daemonset_uid": uid(25), "agent_container_id": container("a"),
            "workload_container_id": container("b"), "workload_image_digest": self.assets["busybox_digest"],
            "lease_renew_time": lease(2), "lease": dict(self.lease_identity), "handles": dict(self.handles),
        })
        self.runtime = dict(vmi_uid=uid(15), domain_type="kvm", launcher_pod_uid=uid(26), compute_container_id=container("6"))
        self.frozen = {"version": 1, "guest_uid": self.guest_uid, "namespace_uid": uid(6), "source_cluster_uid": uid(7),
                       "service_uid": self.service_uid, "source_receipt_sha256": sha(self.source),
                       "worker_receipt_sha256": sha(self.worker), "inventory_sha256": "2" * 64,
                       "kubeconfig_sha256": "3" * 64, "old_lease_renew_time": lease(3),
                       "certificate_refs": [{"type": role, "name": f"sqlite-{role}"} for role in ("ca", "proxy", "sa")],
                       "grouped": {"lease": dict(self.lease_identity), "handles": dict(self.handles)}}
        self.copied = {
            "version": 1, "scope": "synthetic-shared-snapshot", "frozen_receipt_sha256": sha(self.frozen),
            "snapshot": "sqlite-source-frozen", "snapshot_uid": uid(27), "snapshot_class": "sqlite-source-retain",
            "snapshot_class_uid": uid(28), "content": "snapcontent", "content_uid": uid(29), "storage_class_uid": uid(30),
            "ceph_fsid": uid(31), "source_volume_uid": uid(9), "reference_claim": "sqlite-source-reference",
            "reference_claim_uid": uid(32), "reference_volume": "pvc-reference", "reference_volume_uid": uid(33),
            "target_claim": sqlite.TARGET_CLAIM, "target_claim_uid": uid(34), "target_volume": "pvc-target",
            "target_volume_uid": uid(35), "datastore_sha256": "5" * 64, "pki_sha256": "6" * 64,
            "grouped": {"handles": dict(self.retained_handles)},
        }
        self.restored = {"version": 1, "target_cluster_uid": uid(36), "service_uid": self.service_uid,
                         "api_endpoint": self.source["api_endpoint"], "node_uid": uid(17), "lease_renew_time": lease(4),
                         "resumed_vmi_uid": uid(37), "workload_pod_uid": uid(18), "workload_data_sha256": sqlite.MARKER,
                          "retained_copy_sha256": sha(self.copied),
                          "grouped": {"lease": dict(self.lease_identity), "before_resume_renew_time": lease(3),
                                      "handles": dict(self.retained_handles)}}
        self.final_live = bracket({**self.live, "cluster_uid": uid(36), "vmi_uid": uid(37), "boot_id": uid(38),
                                   "workload_container_id": container("c"), "agent_container_id": container("e"),
                                   "lease_renew_time": lease(5), "handles": dict(self.retained_handles)})
        self.calls = []
        self.mutation = lambda name, result: None

    def collect(self, phase, request, *, max_bytes, deadline):
        self.assertEqual(max_bytes, sqlite.LIMIT)
        self.assertEqual(deadline, self.run.not_after)
        self.calls.append(phase)
        request = sqlite.read_json(request)
        self.assertEqual(request["binding"], self.binding)
        self.assertEqual(request["guest"], self.guest)
        self.assertEqual(request["lima_home"], self.lima_home)
        self.assertEqual(request["images"], self.images)
        self.assertEqual(request["assets"], self.assets)
        if phase in ("frozen", "copied", "restored"):
            self.assertEqual(request["service_uid"], self.service_uid)
            self.assertEqual(request["source_receipt_sha256"], sha(self.source))
            self.assertEqual(request["worker_receipt_sha256"], sha(self.worker))
            self.assertEqual(request["lease"], self.lease_identity)
            self.assertEqual(request["handles"], self.handles)
        if phase in ("copied", "restored"):
            self.assertEqual(request["frozen_receipt_sha256"], sha(self.frozen))
        if phase == "restored":
            self.assertEqual(request["retained_copy_sha256"], sha(self.copied))
            self.assertEqual(request["retained_handles"], self.retained_handles)
        boot = {**self.runtime, "boot_id": self.live["boot_id"], "serial_nonce": request["nonce"],
                "serial_binding_sha256": request["binding_sha256"],
                 "checkpoint": raw({"captureUtcNs": time_ns(), "native": [], "malformed": False, "records": []}),
                 "serial": {**serial_proof(), "bytes": 42, "sha256": "e" * 64, "kernel_start": True}}
        all_evidence = {
            "deployed": self.identity,
            "enrolled": {"source": raw(self.source), "assets": raw(self.assets), "prejoin": raw(self.prejoin),
                         "worker": raw(self.worker), "boot": boot, "live": self.live, "service_uid": self.service_uid},
            "frozen": {"receipt": raw(self.frozen)},
            "copied": {"receipt": raw(self.copied)},
            "restored": {"receipt": raw(self.restored), "live": self.final_live, "deployed": self.identity},
        }
        envelope = {key: request[key] for key in ("schema", "stage", "nonce", "binding_sha256", "guest", "lima_home", "guest_uid")}
        envelope.update(phase=phase, evidence=all_evidence[phase])
        self.mutation(phase, envelope)
        return sqlite.json_bytes(envelope)

    def adapter(self):
        with patch.object(sqlite, "read_observer"), patch.object(sqlite, "check_observer") as observer:
            got = sqlite.run_sqlite(self.run, {"binding": self.binding}, guest=self.guest, guest_uid=self.guest_uid,
                                   lima_home=self.lima_home, images=self.images, assets=self.assets,
                                   observer_dir=self.directory, collect=self.collect)
            observer.assert_called_once()
            return got

    def replay(self, records, bounds):
        with patch.object(sqlite, "read_observer"), patch.object(sqlite, "check_observer"):
            return sqlite.validate_sqlite_evidence(
                self.run, {"binding": self.binding}, guest=self.guest, guest_uid=self.guest_uid,
                lima_home=self.lima_home, images=self.images, assets=self.assets, observer_dir=self.directory, records=records,
                enrollment_bounds=bounds,
            )

    def prepare_fresh(self):
        self.guest = "br-1234567890abcdef"
        self.lima_home = "/var/tmp/brup.1234567890abcdef"
        self.run.guest = StageGuest(self.guest, Path(self.lima_home))
        self.run.replay = None
        self.run = StageRun(**vars(self.run))
        target = {role: image | {"digest": image["ref"].split("@")[1]} for role, image in self.images.items()}
        with patch.object(runtime, "fresh_bundle_image_graph", return_value=target):
            self.prepare_frames, _ = runtime.prepare_core_release_identity(
                None, expected_binding=self.binding, expected_k0s=sqlite.TARGET_K0S,
            )
        self.frames = self.prepare_frames(self.run)
        runner = object.__new__(GuestRunner)
        runner.ready = True
        runner.cleanup_attempted = runner.reap_unconfirmed = False
        runner.identity = self.run.guest
        runner.evidence = self.directory
        runner.evidence_info = self.directory.stat()
        runner.not_after = self.run.not_after
        runner.inputs = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        runner.input_files = frozenset(Path(name) for name in (sqlite.RUNTIME_SCRIPT, *self.frames))
        for name, (payload, _) in self.frames.items():
            path = runner.inputs / name
            path.write_bytes(payload)
            path.chmod(0o400)
        self.enterContext(patch.object(runner, "check_inputs"))
        self.capture = self.enterContext(patch.object(runner, "capture_sqlite_runtime", side_effect=self.capture_runtime))
        self.runner = runner

    def capture_runtime(self, phase, frame_pin, sampler_pin, *, seconds):
        self.calls.append(f"capture-{phase}")
        saved = self.directory / f"sqlite-{phase}.json"
        self.assertEqual(sqlite.read_json(saved.read_bytes())["phase"], phase)
        self.assertEqual(frame_pin, self.frames[f"core-runtime-inputs-{phase}.json"][1])
        self.assertEqual(sampler_pin, sqlite.GUEST_SCRIPT_SHA256)
        self.assertEqual(seconds, sqlite.RUNTIME_CAPTURE_SECONDS)
        return {f"work-release-identity-{phase}.log": "1" * 64, f"work-release-identity-{phase}-exit.json": "2" * 64}

    def fresh_adapter(self, collect_phase=None):
        def collect(runner, *args, **kwargs):
            self.assertIs(runner, self.runner)
            return self.collect(*args, **kwargs)

        with patch.object(sqlite, "read_observer"), patch.object(sqlite, "check_observer"):
            return sqlite.run_fresh_sqlite(
                self.run, {"binding": self.binding}, runner=self.runner, prepare_frames=self.prepare_frames,
                guest_uid=self.guest_uid, assets=self.assets, observer_dir=self.directory, collect=collect_phase or collect,
            )

    def test_deployed_collector_projects_owned_runtime_without_inventing_later_phases(self):
        self.prepare_fresh()
        frame_raw, frame_pin = self.frames[collector.DEPLOY_FRAME.name]
        frame = sqlite.read_json(frame_raw)
        target = frame.pop("target")
        observed_uid = self.guest_uid
        projection = self.identity
        evidence = {
            **frame, "schema": runtime.SCHEMA, "observations": [
                {"phase": "deployed", "role": role, "cluster_uid": observed_uid,
                 "ref": image["ref"], "index": image["digest"], "config": image["config"],
                 "manifest": image["manifest"],
                 "pod": {**{key: projection[role][key] for key in ("deployment_uid", "pod_uid", "container_id")},
                         "node": "install-node", "image_id": runtime_pod_image_ids(image["ref"].split(":")[0], image)[0]},
                 "task": {"container_id": projection[role]["container_id"], "pid": 42, "state": "RUNNING",
                          "image_config_digest": image["config"], "cri_digest_field": "imageId"}}
                for role, image in target.items()
            ],
        }

        def capture(phase, runtime_frame_pin, sampler_pin, *, seconds, deployment):
            self.assertTrue(deployment)
            self.assertEqual((phase, runtime_frame_pin, sampler_pin), ("deployed", frame_pin, sqlite.GUEST_SCRIPT_SHA256))
            self.assertEqual(seconds, sqlite.RUNTIME_CAPTURE_SECONDS)
            return {
                collector.DEPLOY_LOG: write_record(self.directory / collector.DEPLOY_LOG, evidence),
                collector.DEPLOY_EXIT: write_record(self.directory / collector.DEPLOY_EXIT, {
                    "exit": 0, "interrupted": False, "process_group": 42, "group_empty": True,
                }),
            }

        request = sqlite.sqlite_request(self.run, {"binding": self.binding}, self.guest, self.lima_home,
                                        self.guest_uid, self.images, self.assets)
        options = {"max_bytes": sqlite.LIMIT, "deadline": self.run.not_after}
        run_collect = collector.deployed_collector(
            self.run, {"binding": self.binding}, prepare_frames=self.prepare_frames, guest_uid=self.guest_uid,
            assets=self.assets, migrate_sha256="b" * 64,
        )
        with (patch.object(collector, "check_sqlite_mount") as layout,
              patch.object(self.runner, "capture_sqlite_runtime", side_effect=capture) as command):
            actual = run_collect(self.runner, "deployed", sqlite.json_bytes(request), **options)
            self.assertEqual(sqlite.read_json(actual), {
                **{key: request[key] for key in collector.COMMON}, "phase": "deployed", "evidence": self.identity,
            })
            layout.assert_called_once_with(self.runner, self.assets, "b" * 64)
            with self.assertRaisesRegex(ValueError, "already attempted"):
                run_collect(self.runner, "deployed", sqlite.json_bytes(request), **options)
            with self.assertRaisesRegex(ValueError, "only supports deployed"):
                run_collect(self.runner, "enrolled", sqlite.json_bytes(request), **options)
            command.assert_called_once()

    def test_sqlite_layout_rejects_writable_or_replaced_inputs(self):
        self.prepare_fresh()
        root = self.runner.inputs
        self.runner.input_files |= collector.SQLITE_FILES

        def fixture(path, content, mode=0o400):
            target = root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
            target.chmod(mode)
            return sqlite.digest(content)

        source = Path(__file__).parent
        observer_paths = {collector.OBSERVER_DIR / name for name in sqlite.OBSERVER}
        observer_pins = {path: fixture(path, path.name.encode()) for path in observer_paths}
        for path, digest in collector.STATIC_PINS.items():
            if path in observer_paths:
                continue
            if path.is_relative_to(collector.HARNESS_ROOT):
                original = Path(__file__).parents[1] / path.relative_to(collector.HARNESS_ROOT)
            else:
                original = source / path.name
            self.assertEqual(fixture(path, original.read_bytes()), digest)
        for name, field in collector.ASSET_HASHES.items():
            self.assets[field] = fixture(collector.ASSETS / name, name.encode())
        fixture(collector.ASSETS / "assets.json", sqlite.json_bytes(self.assets))
        migrate = fixture(collector.MIGRATE, b"test migration fixture", mode=0o500)
        with self.assertRaisesRegex(ValueError, "read-only handoff"):
            collector.check_sqlite_mount(self.runner, self.assets, migrate)
        with (patch.object(collector.os, "statvfs", return_value=SimpleNamespace(f_flag=os.ST_RDONLY)),
              patch.dict(collector.STATIC_PINS, observer_pins)):
            collector.check_sqlite_mount(self.runner, self.assets, migrate)
            busybox = root / collector.ASSETS / "busybox.tar"
            busybox.unlink()
            fixture(collector.ASSETS / "busybox.tar", b"different fixture")
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                collector.check_sqlite_mount(self.runner, self.assets, migrate)

    def prepare_custody(self):
        self.prepare_fresh()

        def delegated(runner, phase, payload, **options):
            self.assertIs(runner, self.runner)
            return self.collect(phase, payload, **options)

        def capture(phase, payload, manifest, migrate_pin):
            self.assertEqual(set(sqlite.read_json(manifest)), set(runtime_guest.CUSTODY_SCRIPTS))
            self.assertEqual(migrate_pin, "b" * 64)
            self.assertTrue((self.directory / "sqlite-enrolled.json").is_file())
            synthetic = sqlite.read_json(self.collect(phase, payload, max_bytes=sqlite.LIMIT, deadline=self.run.not_after))
            label = f"work-fresh-sqlite-{phase}"
            return {
                f"{label}.log": write_record(self.directory / f"{label}.log", {
                    "phase": phase, "request_sha256": sqlite.digest(payload), "receipt": synthetic["evidence"]["receipt"],
                }),
                f"{label}-exit.json": write_record(self.directory / f"{label}-exit.json", {
                    "exit": 0, "interrupted": False, "process_group": 42, "group_empty": True,
                }),
            }

        self.custody_capture = self.enterContext(patch.object(self.runner, "capture_sqlite_custody", side_effect=capture))
        with (patch.object(collector, "read_observer"),
              patch.object(collector, "deployed_collector", return_value=delegated)):
            return collector.custody_collector(
                self.run, {"binding": self.binding}, prepare_frames=self.prepare_frames, guest_uid=self.guest_uid,
                assets=self.assets, observer_dir=self.directory, migrate_sha256="b" * 64, collect=delegated,
            )

    def test_owned_custody_integrates_with_unchanged_native_validators(self):
        capture = self.prepare_custody()
        observed, _ = self.fresh_adapter(capture)
        records = {name: (self.directory / name).read_bytes() for name in sqlite.SQLITE_NATIVE_RECORDS}
        self.assertEqual(observed, self.replay(records, observed["cold_boot"]["enrollment_bounds_utc_ns"]))
        self.assertEqual([call.args[0] for call in self.custody_capture.call_args_list], ["frozen", "copied"])

    def test_owned_custody_rejects_unvalidated_enrollment_before_mutation(self):
        capture = self.prepare_custody()
        self.live["node_ready"] = False
        with self.assertRaisesRegex(ValueError, "live Node, agent, and workload"):
            self.fresh_adapter(capture)
        self.custody_capture.assert_not_called()

    def test_owned_custody_rejects_substituted_frozen_predecessor_before_copy(self):
        capture = self.prepare_custody()
        save = sqlite.write_record_at

        def replace_frozen(directory, name, record):
            if name == "sqlite-frozen.json":
                record = {**record, "evidence": {"receipt": "{}"}}
            return save(directory, name, record)

        with (patch.object(sqlite, "write_record_at", side_effect=replace_frozen),
              self.assertRaisesRegex(ValueError, "frozen predecessor was not saved from this capture")):
            self.fresh_adapter(capture)
        self.custody_capture.assert_called_once()

    def test_fresh_runtime_captures_after_validated_saves_and_replay_stays_read_only(self):
        self.prepare_fresh()
        observed, pins = self.fresh_adapter()
        self.assertEqual(self.calls, ["deployed", "capture-deployed", "enrolled", "frozen", "copied",
                                      "restored", "capture-restored"])
        self.assertEqual(pins, {f"work-release-identity-{phase}{suffix}": digit * 64
                                for phase in ("deployed", "restored")
                                for suffix, digit in ((".log", "1"), ("-exit.json", "2"))})
        with self.assertRaises(TypeError):
            pins["extra"] = "0" * 64
        records = {name: (self.directory / name).read_bytes() for name in sqlite.SQLITE_NATIVE_RECORDS}
        self.assertEqual(self.replay(records, observed["cold_boot"]["enrollment_bounds_utc_ns"]), observed)
        self.assertEqual(self.capture.call_count, 2)

    def test_fresh_runtime_stops_before_capture_on_invalid_restore(self):
        self.prepare_fresh()
        self.final_live["node_uid"] = uid(45)
        with self.assertRaisesRegex(ValueError, "live Node, agent, and workload"):
            self.fresh_adapter()
        self.assertEqual(self.calls, ["deployed", "capture-deployed", "enrolled", "frozen", "copied", "restored"])
        self.assertFalse((self.directory / "sqlite-restored.json").exists())

    def test_fresh_runtime_waits_for_save_and_capture_before_advancing(self):
        self.prepare_fresh()
        with patch.dict(self.identity["fabric"], {"runtime_config": "sha256:" + "a" * 64}):
            with self.assertRaisesRegex(ValueError, "fabric deployment pin"):
                self.fresh_adapter()
        self.assertEqual(self.calls, ["deployed"])
        self.capture.assert_not_called()
        self.calls.clear()
        with patch.object(sqlite, "write_record_at", side_effect=OSError("save failed")):
            with self.assertRaisesRegex(OSError, "save failed"):
                self.fresh_adapter()
        self.assertEqual(self.calls, ["deployed"])
        self.capture.assert_not_called()
        self.calls.clear()
        self.capture.side_effect = ValueError("capture failed")
        with self.assertRaisesRegex(ValueError, "capture failed"):
            self.fresh_adapter()
        self.assertEqual(self.calls, ["deployed"])
        self.assertTrue((self.directory / "sqlite-deployed.json").is_file())

    def test_fresh_runtime_rejects_foreign_runner_and_swapped_frame_before_collecting(self):
        self.prepare_fresh()
        with patch.object(self.runner, "identity", replace(self.run.guest, name="br-0000000000000000")):
            with self.assertRaisesRegex(ValueError, "exact ready, owned stage guest"):
                self.fresh_adapter()
        deployed, restored = self.frames
        restored_frame = self.runner.inputs / restored
        restored_frame.chmod(0o600)
        restored_frame.write_bytes(self.frames[deployed][0])
        restored_frame.chmod(0o400)
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.fresh_adapter()
        self.assertEqual(self.calls, [])

    def test_runs_five_gates_and_retains_bound_observations(self):
        got = self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled", "frozen", "copied", "restored"])
        self.assertEqual(set(got), {"release_identity", "cold_boot", "konnectivity", "worker_continuity"})
        self.assertTrue(all(observed["lima_home"] == self.lima_home for observed in got.values()))
        for observed, record, field in (("release_identity", "deployed", "deployed_sha256"),
                                        ("cold_boot", "enrolled", "enrolled_sha256"),
                                        ("worker_continuity", "copied", "copied_sha256")):
            saved = (self.directory / f"sqlite-{record}.json").read_bytes()
            self.assertEqual(got[observed][field], sqlite.digest(saved))
            self.assertEqual(sqlite.read_json(saved)["binding_sha256"], self.run.binding_sha256)
        records = {name: (self.directory / name).read_bytes() for name in sqlite.SQLITE_NATIVE_RECORDS}
        self.assertTrue(all(sqlite.read_json(saved)["lima_home"] == self.lima_home for saved in records.values()))
        bounds = got["cold_boot"]["enrollment_bounds_utc_ns"]
        self.assertEqual(self.replay(records, bounds), got)
        restored = sqlite.read_json(records["sqlite-restored.json"])
        restored["evidence"]["live"]["lease"]["uid"] = uid(66)
        restored["evidence"]["live"]["after"]["lease"]["uid"] = uid(66)
        records["sqlite-restored.json"] = sqlite.json_bytes(restored) + b"\n"
        with self.assertRaisesRegex(ValueError, "restored child cluster, Lease and disks"):
            self.replay(records, bounds)
        copied = sqlite.read_json(records["sqlite-copied.json"])
        inner = json.loads(copied["evidence"]["receipt"])
        inner["frozen_receipt_sha256"] = "5" * 64
        copied["evidence"]["receipt"] = raw(inner)
        records["sqlite-copied.json"] = sqlite.json_bytes(copied) + b"\n"
        with self.assertRaisesRegex(ValueError, "retained copy differs"):
            self.replay(records, bounds)
        with self.assertRaisesRegex(ValueError, "boot capture is outside"):
            self.replay(records, (bounds[1], bounds[1]))

    def test_wrong_runtime_pin_stops_before_fixture(self):
        self.identity["fabric"]["runtime_config"] = "sha256:" + "a" * 64
        with self.assertRaisesRegex(ValueError, "fabric deployment pin"):
            self.adapter()
        self.assertEqual(self.calls, ["deployed"])

    def test_kvm_without_ready_konnectivity_stops_before_freeze(self):
        self.live["agent_ready"] = False
        with self.assertRaisesRegex(ValueError, "live Node, agent, and workload"):
            self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled"])

    def test_emulation_stops_before_freeze(self):
        self.runtime["domain_type"] = "qemu"
        with self.assertRaisesRegex(ValueError, "cold boot identity or runtime"):
            self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled"])

    def test_serial_binding_must_match_the_coordinator(self):
        def stale(phase, value):
            if phase == "enrolled":
                value["evidence"]["boot"]["serial_nonce"] = "a" * 32
        self.mutation = stale
        with self.assertRaisesRegex(ValueError, "cold boot identity or runtime"):
            self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled"])

    def test_missing_workload_checksum_stops_before_freeze(self):
        self.live.pop("disk_sha256")
        with self.assertRaisesRegex(ValueError, "unexpected fields in SQLite live evidence"):
            self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled"])

    def test_foreign_collection_nonce_stops_before_using_evidence(self):
        self.mutation = lambda name, value: value.update(nonce="a" * 32)
        with self.assertRaisesRegex(ValueError, "deployed collection"):
            self.adapter()
        self.assertEqual(list(self.directory.iterdir()), [])

    def test_wrong_guest_or_home_stops_before_collecting(self):
        for field, value in (("guest", "other-guest"), ("lima_home", str(self.directory / "other-lima"))):
            with self.subTest(field=field), patch.object(self, field, value):
                with self.assertRaisesRegex(ValueError, "Lima home differs from the approved"):
                    self.adapter()
        self.assertEqual(self.calls, [])

    def test_noncanonical_approved_home_is_rejected(self):
        self.run.guest.lima_home = self.directory / "unused" / ".." / "lima"
        self.lima_home = str(self.run.guest.lima_home)
        with self.assertRaisesRegex(ValueError, "Lima home differs from the approved"):
            self.adapter()
        self.assertEqual(self.calls, [])

    def test_same_guest_in_other_lima_home_does_not_pass(self):
        def replace_home(phase, value):
            if phase == "copied":
                value["lima_home"] = str(self.directory / "other-lima")
        self.mutation = replace_home
        with self.assertRaisesRegex(ValueError, "copied collection"):
            self.adapter()
        self.assertEqual(self.calls[-1], "copied")

    def test_replay_rejects_other_home_even_with_canonical_wrapper_bytes(self):
        observed = self.adapter()
        records = {name: (self.directory / name).read_bytes() for name in sqlite.SQLITE_NATIVE_RECORDS}
        changed = sqlite.read_json(records["sqlite-restored.json"])
        changed["lima_home"] = str(self.directory / "other-lima")
        records["sqlite-restored.json"] = sqlite.json_bytes(changed) + b"\n"
        with self.assertRaisesRegex(ValueError, "restored collection"):
            self.replay(records, observed["cold_boot"]["enrollment_bounds_utc_ns"])

    def test_retained_copy_cannot_alias_worker_pvc(self):
        self.copied["target_claim_uid"] = self.worker["root_claim_uid"]
        with self.assertRaisesRegex(ValueError, "copy aliases"):
            self.adapter()
        self.assertEqual(self.calls[-1], "copied")

    def test_retained_copy_cannot_alias_worker_csi_handle(self):
        self.copied["grouped"]["handles"]["target"] = self.handles["worker"]
        with self.assertRaisesRegex(ValueError, "CSI handles alias"):
            self.adapter()
        self.assertEqual(self.calls[-1], "copied")

    def test_frozen_service_must_use_enrolled_uid(self):
        self.frozen["service_uid"] = uid(61)
        with self.assertRaisesRegex(ValueError, "frozen fixture"):
            self.adapter()
        self.assertEqual(self.calls[-1], "frozen")

    def test_lease_holder_and_uid_are_bracketed(self):
        self.live["after"]["lease"]["holder_identity"] = "another-node"
        with self.assertRaisesRegex(ValueError, "live bracket"):
            self.adapter()
        self.assertEqual(self.calls[-1], "enrolled")

    def test_lease_uid_cannot_change_at_freeze(self):
        self.frozen["grouped"]["lease"]["uid"] = uid(66)
        with self.assertRaisesRegex(ValueError, "frozen Lease and disk custody"):
            self.adapter()

    def test_restored_target_csi_handle_cannot_drift(self):
        self.restored["grouped"]["handles"]["target"] = "f" * 64
        with self.assertRaisesRegex(ValueError, "restored Lease and disk custody"):
            self.adapter()

    def test_restored_agent_and_workload_containers_must_be_fresh(self):
        self.final_live["agent_container_id"] = self.live["agent_container_id"]
        self.final_live["runtime"]["agent"]["container_id"] = self.live["agent_container_id"]
        self.final_live["after"]["agent_container_id"] = self.live["agent_container_id"]
        self.final_live["after"]["runtime"]["agent"]["container_id"] = self.live["agent_container_id"]
        with self.assertRaisesRegex(ValueError, "reused an enrolled container"):
            self.adapter()

    def test_logs_exec_and_checksum_must_use_one_running_container(self):
        self.final_live["after"]["workload_container_id"] = container("f")
        self.final_live["after"]["runtime"]["workload"]["container_id"] = container("f")
        with self.assertRaisesRegex(ValueError, "live bracket"):
            self.adapter()

    def test_stale_pod_status_cannot_supply_running_container_identity(self):
        self.final_live["after"]["runtime"]["workload"]["container_id"] = container("f")
        with self.assertRaisesRegex(ValueError, "workload current CRI identity"):
            self.adapter()

    def test_runtime_must_be_running(self):
        self.live["runtime"]["agent"]["state"] = "CONTAINER_EXITED"
        with self.assertRaisesRegex(ValueError, "agent current CRI identity"):
            self.adapter()

    def test_runtime_must_be_on_the_same_worker_boot(self):
        self.live["runtime"]["boot_id"] = uid(60)
        with self.assertRaisesRegex(ValueError, "worker runtime source and boot"):
            self.adapter()

    def test_restored_node_cannot_be_replaced(self):
        self.final_live["node_uid"] = uid(45)
        with self.assertRaisesRegex(ValueError, "live Node, agent, and workload"):
            self.adapter()
        self.assertFalse((self.directory / "sqlite-restored.json").exists())

    def test_restored_lease_must_renew_after_freeze(self):
        self.restored["lease_renew_time"] = self.frozen["old_lease_renew_time"]
        with self.assertRaisesRegex(ValueError, "Lease did not renew"):
            self.adapter()


class GuestCustody(unittest.TestCase):
    def helper(self, command, *args, doc=None):
        script = Path(sqlite.__file__).with_name("e2e") / "grouped-sqlite-custody.sh"
        return subprocess.run(["bash", "-ec", 'source "$1"; shift; ' + command, "bash", script, *args],
                              input=raw(doc) if doc else "", text=True, capture_output=True, timeout=5)

    def test_guard_rejects_service_replacement_before_dispatch(self):
        node, service = uid(17), uid(16)
        request = raw({"service_uid": service, "lease": {"owner_uid": node}})
        command = 'sqlite_service_guard "$@" && printf dispatched'
        self.assertEqual(self.helper(command, request, service, node).stdout, "dispatched")
        replacement = self.helper(command, request, uid(98), node)
        self.assertNotEqual(replacement.returncode, 0)
        self.assertEqual(replacement.stdout, "")
        recovery = Path(sqlite.__file__).with_name("e2e-managed-sqlite-recovery.sh").read_text()
        self.assertLess(recovery.index('sqlite_service_guard "$grouped"'), recovery.index('"$stage"'))

    def test_lease_uses_pinned_api_and_checks_uid_holder_and_owner(self):
        expected = {"uid": uid(62), "owner_uid": uid(17), "holder_identity": sqlite.WORKER}
        lease_obj = {
            "apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
            "metadata": {"name": sqlite.WORKER, "namespace": "kube-node-lease", "uid": expected["uid"],
                         "ownerReferences": [{"apiVersion": "v1", "kind": "Node", "name": sqlite.WORKER, "uid": uid(17)}]},
            "spec": {"holderIdentity": sqlite.WORKER, "renewTime": lease(3)},
        }
        command = 'sqlite_lease "$@"'
        result = self.helper(command, raw(expected), sqlite.WORKER, doc=lease_obj)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {**expected, "renew_time": lease(3)})
        for key, field, wrong in (("metadata", "uid", uid(45)), ("spec", "holderIdentity", "other"),
                                  ("metadata", "ownerReferences", [])):
            with self.subTest(field=field):
                forged = deepcopy(lease_obj)
                forged[key][field] = wrong
                self.assertNotEqual(self.helper(command, raw(expected), sqlite.WORKER, doc=forged).returncode, 0)

    def test_copy_alias_rejected_by_guest_handle_guard(self):
        source, worker, reference, target = (digit * 64 for digit in "abcd")
        command = 'sqlite_handles "$@"'
        self.assertEqual(self.helper(command, source, worker, reference, target).returncode, 0)
        self.assertNotEqual(self.helper(command, source, worker, reference, worker).returncode, 0)

    def vmi(self, number, version):
        return {"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
                "metadata": {"namespace": sqlite.NAMESPACE, "name": sqlite.WORKER, "uid": uid(number),
                             "resourceVersion": version,
                             "ownerReferences": [{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
                                                  "name": sqlite.WORKER, "uid": uid(14), "controller": True}]},
                "status": {"phase": "Running"}}

    def vmi_list(self, *items):
        return {"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstanceList",
                "metadata": {"resourceVersion": "100"}, "items": list(items)}

    def test_pre_halt_list_binds_the_running_enrolled_vmi(self):
        command = 'set -o pipefail; kubectl() { cat; }; sqlite_vmi_halt_version "$@"'
        args = ("url", sqlite.NAMESPACE, sqlite.WORKER, uid(14), uid(15))
        result = self.helper(command, *args, doc=self.vmi_list(self.vmi(15, "98")))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout.strip(), "100")
        for items in ([], [self.vmi(99, "99")]):
            with self.subTest(items=items):
                self.assertNotEqual(self.helper(command, *args, doc=self.vmi_list(*items)).returncode, 0)
        recovery = Path(sqlite.__file__).with_name("e2e-managed-sqlite-recovery.sh").read_text()
        self.assertLess(recovery.index("vmi_version=$(sqlite_vmi_halt_version"), recovery.index('--patch-file "$temp_dir/halt"'))

    def test_vmi_watch_rejects_transient_replacement_and_lost_history(self):
        with tempfile.TemporaryDirectory() as temp:
            command = """set -o pipefail
                events=$1; shift
                kubectl() {
                  case $4 in
                    'url&watch=true&resourceVersion=100&timeoutSeconds=8&allowWatchBookmarks=true') printf '%s\\n' "$events" ;;
                    *) return 1 ;;
                  esac
                }
                sqlite_wait_enrolled_vmi_gone "$@"
            """
            gone = {"type": "DELETED", "object": self.vmi(15, "101")}
            replacement = {"type": "ADDED", "object": self.vmi(99, "102")}
            replacement_gone = {"type": "DELETED", "object": self.vmi(99, "103")}
            lost = {"type": "ERROR", "object": {"kind": "Status", "code": 410}}
            args = ("url", "100", sqlite.NAMESPACE, sqlite.WORKER, uid(15), str(Path(temp) / "watch"))
            result = self.helper(command, raw(gone), *args)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "101")
            for events in ([gone, replacement, replacement_gone], [replacement_gone], [lost]):
                with self.subTest(events=events):
                    result = self.helper(command, "\n".join(raw(item) for item in events), *args)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("watch lost identity or continuity", result.stderr)

    def test_vmi_watch_covers_detachment_and_final_absence_from_original_cursor(self):
        with tempfile.TemporaryDirectory() as temp:
            command = """set -o pipefail
                gone=$1; detached=$2; final=$3; after_detach=$4; after_final=$5; shift 5
                url=$1; ns=$2; name=$3; uid=$4; file=$5
                watch_url() { printf '%s&watch=true&resourceVersion=%s&timeoutSeconds=8&allowWatchBookmarks=true' "$url" "$1"; }
                kubectl() {
                  case "$stage:$4" in
                    "halt:$(watch_url 100)") printf '%s\\n' "$gone" ;;
                    "detach:$url") printf '%s\\n' "$detached" ;;
                    "detach:$(watch_url 101)") printf '%s\\n' "$after_detach" ;;
                    "detach:$(watch_url 104)") printf '%s\\n' '{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"105"}}}' ;;
                    "final:$url") printf '%s\\n' "$final" ;;
                    "final:$(watch_url 105)") printf '%s\\n' "$after_final" ;;
                    *) return 1 ;;
                  esac
                }
                stage=halt
                cursor=$(sqlite_wait_enrolled_vmi_gone "$url" 100 "$ns" "$name" "$uid" "$file")
                stage=detach
                cursor=$(sqlite_confirm_vmi_absence "$url" "$cursor" "$ns" "$name" "$file")
                stage=final
                sqlite_confirm_vmi_absence "$url" "$cursor" "$ns" "$name" "$file"
            """
            gone = raw({"type": "DELETED", "object": self.vmi(15, "101")})
            detached, final = ({**self.vmi_list(), "metadata": {"resourceVersion": version}} for version in ("105", "110"))
            near, complete = (raw({"type": "BOOKMARK", "object": {"metadata": {"resourceVersion": version}}})
                              for version in ("104", "110"))
            args = ("url", sqlite.NAMESPACE, sqlite.WORKER, uid(15), str(Path(temp) / "watch"))
            result = self.helper(command, gone, raw(detached), raw(final), near, complete, *args)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.strip(), "110")
            for window in ("detach", "final"):
                with self.subTest(window=window):
                    versions = ("102", "103") if window == "detach" else ("107", "108")
                    transient = "\n".join(raw({"type": kind, "object": self.vmi(99, version)})
                                          for kind, version in zip(("ADDED", "DELETED"), versions))
                    samples = (transient, complete) if window == "detach" else (near, transient)
                    result = self.helper(command, gone, raw(detached), raw(final), *samples, *args)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("watch lost identity or continuity", result.stderr)
            lost = raw({"type": "ERROR", "object": {"kind": "Status", "code": 410}})
            result = self.helper(command, gone, raw(detached), raw(final), near, lost, *args)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("watch lost identity or continuity", result.stderr)


class SQLiteRuntimeGuest(unittest.TestCase):
    def test_guest_mount_rejects_root_overmount_nested_mounts_and_aliases(self):
        inputs = "/var/tmp/input"
        mount = f"31 20 0:44 / {inputs} ro,relatime - 9p brinputs ro\n"
        self.assertEqual(runtime_guest.input_mount(inputs, mount), "31")
        for extra in (
            f"32 31 0:45 / {inputs} ro - tmpfs tmpfs ro\n",
            f"32 31 0:51 / {inputs}/sqlite ro - tmpfs tmpfs ro\n",
            f"32 31 0:51 / {inputs}/{runtime_guest.SAMPLER} ro - tmpfs tmpfs ro\n",
            "32 20 0:44 / /var/tmp/alias ro - 9p brinputs ro\n",
            "32 20 0:57 / /var/tmp/alias rw - 9p brinputs rw\n",
        ):
            with self.subTest(extra=extra), self.assertRaises(ValueError):
                runtime_guest.input_mount(inputs, mount + extra)
        with self.assertRaises(ValueError):
            runtime_guest.input_mount(inputs, mount.replace("44 / ", "44 /some/bind/ "))

    @unittest.skipUnless(sys.platform == "linux", "requires Linux sealed memory files")
    def test_sampler_and_frame_are_pinned_to_original_mount_and_bytes(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        inputs = root / "input"
        inputs.mkdir(mode=0o700)
        sampler = inputs / runtime_guest.SAMPLER
        frame = inputs / collector.DEPLOY_FRAME
        sampler_bytes = b'test "$(<"$2/core-runtime-inputs-deployed.json")" = original\n'
        sampler.write_bytes(sampler_bytes)
        frame.write_bytes(b"original")
        frame_pin, sampler_pin = sqlite.digest(b"original"), sqlite.digest(sampler_bytes)
        fd = os.open(inputs, os.O_RDONLY | os.O_DIRECTORY)
        try:
            mount_id = next(line.split()[1] for line in Path(f"/proc/self/fdinfo/{fd}").read_text().splitlines()
                            if line.startswith("mnt_id:"))
            with self.assertRaisesRegex(ValueError, "descriptor differs"):
                runtime_guest.require_mount(fd, "0")
        finally:
            os.close(fd)
        mountinfo = root / "mountinfo"
        mountinfo.write_text(f"{mount_id} 20 0:44 / {inputs} ro - 9p brinputs ro\n")
        execute = subprocess.run
        scratch = tempfile.TemporaryDirectory

        def replace_before_exec(argv, **kwargs):
            (sealed,) = kwargs["pass_fds"]
            self.assertTrue(fcntl.fcntl(sealed, fcntl.F_GET_SEALS) & fcntl.F_SEAL_WRITE)
            self.assertEqual(os.pread(sealed, len(sampler_bytes), 0), sampler_bytes)
            sampler.write_bytes(b"exit 97\n")
            frame.write_bytes(b"changed")
            return execute(argv, **kwargs)

        with (patch.object(runtime_guest, "MOUNTINFO", mountinfo),
              patch.object(runtime_guest.tempfile, "TemporaryDirectory", side_effect=lambda **opts: scratch(dir=root)),
              patch.object(runtime_guest.subprocess, "run", side_effect=replace_before_exec) as run):
            with self.assertRaisesRegex(ValueError, "approval pin"):
                runtime_guest.run(str(inputs), "deployed", frame_pin, "0" * 64)
            run.assert_not_called()
            self.assertEqual(runtime_guest.run(str(inputs), "deployed", frame_pin, sampler_pin), 0)
            run.assert_called_once()

    @unittest.skipUnless(sys.platform == "linux", "requires Linux mount identity")
    def test_custody_executes_outside_noexec_state_and_exports_only_exact_receipt(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        run_state, exec_scratch = root / "run", root / "var-lib"
        for directory in (run_state, exec_scratch):
            directory.mkdir(mode=0o700)
        guest, nonce = "br-1234567890abcdef", "1" * 32
        home = "/var/tmp/brup.1234567890abcdef"
        state = root / f"bedrock-grouped-sqlite.{guest}.{nonce}"
        state.mkdir(mode=0o700)
        (state / "assets").mkdir(mode=0o700)
        proof = state / "proof"
        proof.mkdir(mode=0o700)
        for name in ("source", "worker", "frozen"):
            path = proof / f"{name}.json"
            path.write_bytes(name.encode())
            path.chmod(0o600)
        (proof / "original.kubeconfig").write_text("private fixture material")
        request = {
            "schema": "bedrock-grouped-sqlite/v1", "stage": "fresh_install_sqlite", "guest": guest, "lima_home": home,
            "nonce": nonce, "binding": {}, "binding_sha256": sqlite.digest(b"{}"),
            **{f"{name}_receipt_sha256": sqlite.digest(name.encode()) for name in ("source", "worker", "frozen")},
        }
        pins = {name: sqlite.digest(name.encode()) for name in runtime_guest.CUSTODY_SCRIPTS}
        raw_request = sqlite.json_bytes(request)
        fixture_output = '{ "test_fixture": true }\n'
        migrate_bytes = b"synthetic pinned migration binary"
        migrate_pin = sqlite.digest(migrate_bytes)
        deny_exec = False
        scratch = tempfile.TemporaryDirectory

        def make_scratch(*, dir, **options):
            parent = {"/run": run_state, Path("/var/lib"): exec_scratch}[dir]
            return scratch(dir=parent, **options)

        def flags(path):
            return os.ST_NOEXEC if path.is_relative_to(run_state) or deny_exec else 0

        def filesystem(fd):
            return SimpleNamespace(f_flag=flags(Path(f"/proc/self/fd/{fd}").readlink()))

        def mounted_input(_dir, _mount, name, pin, _limit):
            if name == "sqlite/bin/bedrock-migrate":
                data = migrate_bytes
            else:
                data = Path(name).relative_to("source-harness/hack").as_posix().encode()
            self.assertEqual(sqlite.digest(data), pin)
            return data

        def execute(argv, **kwargs):
            self.assertEqual(Path(argv[1]).name, "e2e-grouped-sqlite-fixture.sh")
            self.assertEqual(argv[2], "copied")
            request_file = Path(argv[3])
            self.assertEqual(request_file.read_bytes(), raw_request)
            self.assertEqual(request_file.stat().st_mode & 0o777, 0o600)
            self.assertEqual(flags(request_file), os.ST_NOEXEC)
            migrate = Path(kwargs["env"]["BEDROCK_MIGRATE"])
            self.assertTrue(migrate.is_relative_to(exec_scratch))
            self.assertEqual(flags(migrate), 0)
            self.assertEqual(migrate.parent.stat().st_mode & 0o777, 0o700)
            self.assertEqual(migrate.stat().st_mode & 0o777, 0o500)
            self.assertEqual(sqlite.digest(migrate.read_bytes()), kwargs["env"]["BEDROCK_MIGRATE_SHA256"])
            self.assertEqual(Path(argv[4]), proof)
            self.assertEqual(kwargs["stderr"], subprocess.DEVNULL)
            self.assertEqual(kwargs["stdout"], subprocess.DEVNULL)
            receipt = proof / "retained-copy.json"
            receipt.write_text(fixture_output)
            receipt.chmod(0o600)

        payload = base64.b64encode(raw_request).decode()
        manifest = base64.b64encode(sqlite.json_bytes(pins)).decode()
        with (patch.object(runtime_guest, "PROOF_PARENT", root),
              patch.object(runtime_guest, "pinned_mount") as mount,
              patch.object(runtime_guest, "pinned_member", side_effect=mounted_input),
              patch.object(runtime_guest.tempfile, "TemporaryDirectory", side_effect=make_scratch),
              patch.object(runtime_guest.os, "fstatvfs", side_effect=filesystem),
              patch.object(runtime_guest.subprocess, "run", side_effect=execute) as command,
              patch("builtins.print") as output):
            mount.return_value.__enter__.return_value = (1, "2")
            (proof / "frozen.json").write_bytes(b"substituted")
            with self.assertRaisesRegex(ValueError, "validated prerequisite"):
                runtime_guest.custody(str(root), "copied", guest, home, payload, manifest, migrate_pin)
            command.assert_not_called()
            (proof / "frozen.json").write_bytes(b"frozen")
            deny_exec = True
            with self.assertRaisesRegex(ValueError, "scratch does not permit execution"):
                runtime_guest.custody(str(root), "copied", guest, home, payload, manifest, migrate_pin)
            command.assert_not_called()
            self.assertEqual(list(exec_scratch.iterdir()), [])
            self.assertEqual(list(run_state.iterdir()), [])
            deny_exec = False
            runtime_guest.custody(str(root), "copied", guest, home, payload, manifest, migrate_pin)
            command.assert_called_once()
            self.assertEqual(list(exec_scratch.iterdir()), [])
            self.assertEqual(list(run_state.iterdir()), [])
            (native,), _ = output.call_args
            self.assertEqual(json.loads(native), {
                "phase": "copied", "request_sha256": sqlite.digest(raw_request), "receipt": fixture_output,
            })
            self.assertEqual((proof / "original.kubeconfig").read_text(), "private fixture material")


@unittest.skipUnless(os.environ.get("RETAINED_SQLITE"), "requires the pinned retained observer and evidence")
class RetainedSQLite(unittest.TestCase):
    def test_historical_kvm_does_not_pass(self):
        retained = Path(os.environ["RETAINED_SQLITE"])
        with tempfile.TemporaryDirectory() as scratch:
            folder = Path(scratch).resolve()
            for name in sqlite.OBSERVER:
                target = folder / name
                target.write_bytes((retained / "source/hack" / name).read_bytes())
                target.chmod(0o600)
            observer = sqlite.read_observer(folder)
            historical = (retained / "evidence/boot-checkpoint.json").read_bytes()
            self.assertEqual(sqlite.digest(historical), "d0a2be7b81f8a0d72435df039895e0a4811a0a2d33317fed91a5739350086706")
            with self.assertRaisesRegex(ValueError, "checkpoint did not pass"):
                sqlite.check_observer(observer, historical)
            self.check_positive_frame_and_seed(folder, observer)

    def check_positive_frame_and_seed(self, folder, observer):
        nonce, binding = "1" * 32, "2" * 64
        wall = datetime.now(timezone.utc).isoformat().encode() + b" "
        console = sqlite.run_observer(
            observer,
            """import boot_checkpoint as c
wall, witness = sys.stdin.buffer.read().splitlines()
active = {"default.target", "graphical.target", "local-fs.target", *c.MOUNTS, *c.CLOUD}
text = "\\n\\n".join(f"Id={unit}\\nLoadState=loaded\\nActiveState={'active' if unit in active else 'inactive'}\\n"
                   "Result=success\\nConditionResult=yes\\nAfter=cloud-config.service" for unit in c.UNITS)
rows = [["begin"], ["default", "graphical.target"], *c.unit_rows(text), ["jobs", True, 0, []],
        ["deviceJournal", True], *c.edge_rows(None), ["bootHistory", "unknown", 10, []],
        ["files", False, False, True, True], ["mounts", "vda1", "vda16", "vda15", True, True], ["end"]]
print(f"{wall.decode()} stdout F [    0.000000] Linux version 6.8.0-147")
print((wall + b" stdout F " + witness).decode())
for stamp, event in enumerate(("stage=bootcmd", "stage=final", "mount=clean", "asset=verified", "result=ok"), 1):
    print(f"{wall.decode()} stdout F SQLITE-COLDBOOT {stamp} {event}")
for row in rows:
    print(f"{wall.decode()} stdout F {c.PREFIX}{json.dumps([10, row])}")""",
            wall.rstrip() + f"\nSQLITE-COLDBOOT-BIND {nonce} {binding} {uid(8)}\n".encode(),
        )
        runtime = dict(vmi_uid=uid(1), domain_type="kvm", launcher_pod_uid=uid(7), compute_container_id=container("6"))
        options = dict(nonce=nonce, binding_sha256=binding, serial=serial_proof())
        boot = sqlite.capture_boot(folder, console, runtime, **options)
        self.assertEqual(boot["boot_id"], uid(8))
        sqlite.check_observer(observer, boot["checkpoint"].encode())
        with self.assertRaisesRegex(ValueError, "boot binding"):
            sqlite.capture_boot(folder, console + console, runtime, **options)
        with self.assertRaisesRegex(ValueError, "truncated"):
            sqlite.capture_boot(folder, console[:-1], runtime, **options)
        with self.assertRaisesRegex(ValueError, "initial kernel banner"):
            sqlite.capture_boot(folder, console.split(b"\n", 1)[1], runtime, **options)
        with self.assertRaisesRegex(ValueError, "malformed SQLite CRI"):
            sqlite.capture_boot(folder, console.replace(b"stdout F", b"stdout P", 1), runtime, **options)
        options["serial"]["after"]["rotations"] = 1
        with self.assertRaisesRegex(ValueError, "restart or rotation"):
            sqlite.capture_boot(folder, console, runtime, **options)

        seed = Path(sqlite.__file__).with_name("e2e") / "grouped-sqlite-boot.sh"
        cfg = subprocess.check_output(
            ["bash", "-ec", 'source "$1"; sqlite_boot_seed "$2" "$3" "$4"; printf "%s\\n" "$sqlite_bootcmd" "$sqlite_boot_begin"',
             "bash", seed, nonce, binding, folder / "boot_checkpoint.py"], text=True,
        )
        bootcmd, join = cfg.split("\n", 1)
        command, = json.loads(bootcmd.removeprefix("bootcmd: "))
        subprocess.run(["sh", "-n"], input=command, text=True, check=True)
        subprocess.run(["sh", "-n"], input=join, text=True, check=True)
        self.assertIn(f"'{nonce}' '{binding}'", command)
        self.assertIn("findmnt -n -o SOURCE -M /boot/efi", join)
        self.assertNotIn("recovered", join)


if __name__ == "__main__":
    unittest.main()
