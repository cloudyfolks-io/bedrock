import json
import shutil
import unittest
from dataclasses import replace
from datetime import datetime, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity
from release_core_runtime import FRAME_SCHEMA, PHASES, SCHEMA, core_release_identity_replay, prepare_core_release_identity
from release_grouped_smoke import StageGuest, StageRun
from test_ci_release_core_evidence import encoded
import release_smoke_support as support
from release_smoke_testlib import TARGET_VERSION, binding_for, make_bundle, sha


@unittest.skipUnless(shutil.which("zstd"), "requires zstd for a packed bundle fixture")
class CoreReleaseIdentityTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.enterContext(patch.object(support, "yaml_mapping", support.json_mapping))
        name, _, digest, sums, self.images = make_bundle(
            root, TARGET_VERSION, support.TARGET_K0S, target=True,
        )
        self.bundle = root / name
        self.binding = binding_for(self.images, digest, sums)
        self.frames, self.replay = prepare_core_release_identity(
            self.bundle, expected_binding=self.binding, expected_k0s=support.TARGET_K0S,
        )

    def prepare(self, binding):
        return core_release_identity_replay(self.bundle, expected_binding=binding, expected_k0s=support.TARGET_K0S)

    def capture(self, stage):
        identity = _attempt_identity(self.binding, "1" * 32)
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        run = StageRun(identity["nonce"], identity["binding_sha256"], stage, self.bundle.parent, (0, 0),
                       CORE_STAGE_CHECKS[stage], (), datetime.now(timezone.utc), guest, None)
        cluster_uid = "10000000-0000-0000-0000-000000000001"
        records = {}
        for phase in PHASES[stage]:
            observations = []
            for i, (role, graph) in enumerate(self.images.items(), 2):
                digest = graph["digest"] if role == "bedrock" else graph["manifest"]
                pod = {"deployment_uid": f"{i}0000000-0000-0000-0000-000000000001",
                       "pod_uid": f"{i}0000000-0000-0000-0000-000000000002",
                       "node": "desktop-guest", "image_id": f"{support.PRODUCTS[role]}@{digest}",
                       "container_id": "containerd://" + str(i) * 64}
                task = {"container_id": pod["container_id"], "pid": i, "state": "RUNNING",
                        "image_config_digest": graph["config"], "cri_digest_field": "imageId"}
                observations.append({
                    "phase": phase, "role": role, "cluster_uid": cluster_uid,
                    "ref": graph["ref"], "index": graph["digest"], "manifest": graph["manifest"],
                    "config": graph["config"], "pod": pod, "task": task,
                })
            label = f"work-release-identity-{phase}"
            records[f"{label}.log"] = encoded({
                "schema": SCHEMA, **identity, "stage": stage, "phase": phase, "guest": guest.name,
                "lima_home": str(guest.lima_home), "observations": observations,
            }) + b"\n"
            records[f"{label}-exit.json"] = encoded({
                "exit": 0, "interrupted": False, "process_group": 10, "group_empty": True,
            }) + b"\n"
        return run, cluster_uid, records

    def test_prepares_all_stage_frames_from_one_verified_graph_and_attempt(self):
        sqlite, _, _ = self.capture("fresh_install_sqlite")
        tenant, _, _ = self.capture("tenant_workloads")
        deployed = "core-runtime-inputs-deployed.json"
        restored = "core-runtime-inputs-restored.json"
        completed = "core-runtime-inputs-completed.json"
        for run, names in ((sqlite, (deployed, restored)), (tenant, (completed,))):
            with self.subTest(stage=run.stage):
                prepared = self.frames(run)
                self.assertEqual(prepared, self.frames(run))
                self.assertEqual(tuple(prepared), names)
                for phase, name in zip(PHASES[run.stage], names, strict=True):
                    raw, pin = prepared[name]
                    self.assertEqual(pin, sha(raw))
                    self.assertEqual(json.loads(raw), {
                        "schema": FRAME_SCHEMA, "nonce": run.nonce, "binding_sha256": run.binding_sha256,
                        "guest": run.guest.name, "lima_home": str(run.guest.lima_home), "stage": run.stage,
                        "phase": phase, "target": self.images,
                    })
                with self.assertRaises(TypeError):
                    prepared[names[0]] = (b"", "")
        self.assertNotEqual(self.frames(sqlite)[deployed][1], self.frames(sqlite)[restored][1])
        for run, reason in (
            (replace(sqlite, stage="forward"), "approved core stage"),
            (replace(sqlite, checks=()), "approved core stage"),
            (replace(sqlite, binding_sha256="2" * 64), "approved artifact"),
            (replace(sqlite, guest=StageGuest(sqlite.guest.name, Path("/var/tmp/unrelated"))), "approved core guest"),
        ):
            with self.subTest(reason=reason), self.assertRaisesRegex(ValueError, reason):
                self.frames(run)

    def test_requires_exact_owned_captures_for_both_stages(self):
        for stage in CORE_STAGE_CHECKS:
            with self.subTest(stage=stage):
                run, uid, records = self.capture(stage)
                pins = {name: sha(raw) for name, raw in records.items()}
                proof = self.replay(run, expected_guest_uid=uid, records=records, capture_sha256=pins)
                self.assertEqual(proof["native_sha256"], pins)
                with self.assertRaisesRegex(ValueError, "native release identity records"):
                    self.replay(run, expected_guest_uid=uid, records={"stage.json": b'{"result":"pass"}'},
                                capture_sha256=pins)
                with self.assertRaisesRegex(ValueError, "owned release identity capture pins"):
                    self.replay(run, expected_guest_uid=uid, records=records, capture_sha256={})
                path = next(iter(records))
                changed = records | {path: records[path] + b"\n"}
                with self.assertRaisesRegex(ValueError, "differs from the owned command capture"):
                    self.replay(run, expected_guest_uid=uid, records=changed, capture_sha256=pins)
                with self.assertRaisesRegex(ValueError, "differs from the approved run"):
                    self.replay(replace(run, nonce="2" * 32), expected_guest_uid=uid, records=records, capture_sha256=pins)
                with self.assertRaisesRegex(ValueError, "differs from the approved guest cluster"):
                    self.replay(run, expected_guest_uid="90000000-0000-0000-0000-000000000001", records=records,
                                capture_sha256=pins)

    def test_replays_graph_pod_task_and_exit_even_with_matching_capture_hashes(self):
        run, uid, records = self.capture("tenant_workloads")
        log_file, exit_file = records
        for field, value, reason in (
            ("manifest", self.images["bedrock"]["digest"], "does not match the checked OCI graph"),
            ("task", None, "running task"),
            ("pod", {}, "runtime Pod"),
        ):
            capture = json.loads(records[log_file])
            capture["observations"][0][field] = value
            changed = records | {log_file: encoded(capture)}
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, reason):
                self.replay(run, expected_guest_uid=uid, records=changed,
                            capture_sha256={name: sha(raw) for name, raw in changed.items()})

        status = json.loads(records[exit_file]) | {"exit": 1}
        changed = records | {exit_file: encoded(status)}
        with self.assertRaisesRegex(ValueError, "did not exit successfully"):
            self.replay(run, expected_guest_uid=uid, records=changed,
                        capture_sha256={name: sha(raw) for name, raw in changed.items()})
        with self.assertRaisesRegex(ValueError, "approved Fabric image"):
            self.prepare(self.binding | {"fabric_ref": f"{support.PRODUCTS['fabric']}:v1.2.7@sha256:{'5' * 64}"})
