import json
import shutil
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import release_promotion as promotion
from release_core_evidence import check_core_evidence_index, check_fresh_bundle
from release_smoke_receipt import parse_receipt
from test_ci_smoke_receipt import fixture, sha256
from test_release_smoke_forward import TARGET_VERSION, binding_for, forward, make_bundle


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


class CoreEvidenceIndexTest(unittest.TestCase):
    def setUp(self):
        self.binding = fixture()["binding"]
        self.nonce = "1234567890abcdef" * 2
        self.identity = {"nonce": self.nonce, "binding_sha256": sha256(encoded(self.binding))}
        self.bundle = Path("/fixture/verified-bundle.tar.zst")
        self.release = {"version": self.binding["tag"], "image": (
            f"ghcr.io/{self.binding['repository']}:{self.binding['tag']}@{self.binding['bedrock_index']}"
        )}
        self.read_bundle = self.enterContext(patch("release_core_evidence.bundle_metadata", autospec=True))
        self.read_bundle.return_value = (({}, self.release), {})
        # Wire-format fixtures only. No native observation or successful run is fabricated.
        self.stages = {
            "fresh_install_sqlite": self.summary("fresh_install_sqlite", (
                "release_identity", "panel_login", "streaming", "ceph_osd", "managed_etcd",
                "cold_boot", "konnectivity", "worker_continuity",
            )),
            "tenant_workloads": self.summary("tenant_workloads", (
                "release_identity", "tenant_vm", "tenant_container", "vm_storage", "container_storage",
            )),
        }
        self.stage_teardowns = {
            stage: self.summary(stage, ("guest_absent", "disks_absent", "private_home_absent", "processes_absent"))
            for stage in self.stages
        }

    def summary(self, stage, checks):
        return encoded({**self.identity, "stage": stage, "result": "pass",
                        "checks": {name: sha256(name.encode()) for name in checks}})

    def teardown(self):
        return encoded({**self.identity, "locks_released": True,
                        "stages": {stage: sha256(raw) for stage, raw in self.stage_teardowns.items()}})

    def index(self, teardown):
        return encoded({
            "schema": "bedrock-core-release-evidence/v2",
            "profile": "fresh-install-only",
            "upgrade_sources": [],
            "binding": self.binding,
            "nonce": self.nonce,
            "stages": {stage: sha256(raw) for stage, raw in self.stages.items()},
            "teardown_sha256": sha256(teardown),
        })

    def check(self, **overrides):
        teardown = self.teardown()
        args = {
            "raw": self.index(teardown),
            "expected_binding": self.binding,
            "expected_nonce": self.nonce,
            "bundle": self.bundle,
            "stages": self.stages,
            "stage_teardowns": self.stage_teardowns,
            "teardown": teardown,
        }
        args.update(overrides)
        return check_core_evidence_index(**args)

    def test_exact_core_index_is_readable_offline_but_rejected_by_release_receipt_parser(self):
        self.assertIsNone(self.check())
        self.read_bundle.assert_called_once_with(self.bundle, self.binding["bundle_sha256"])
        index = json.loads(self.index(self.teardown()))
        with self.assertRaises(ValueError):
            parse_receipt(encoded(index))
        with self.assertRaisesRegex(ValueError, "unsupported receipt schema"):
            parse_receipt(encoded({key: index[key] for key in ("schema", "binding", "stages")}))
        with self.assertRaises(ValueError):
            self.check(raw=encoded(fixture()))
        legacy = fixture()
        del legacy["stages"]["forward"]
        with self.assertRaisesRegex(ValueError, "unexpected fields in stages"):
            parse_receipt(encoded(legacy))

    def test_promotion_rejects_core_index_before_staging_or_writing_outputs(self):
        index = self.index(self.teardown())
        self.check(raw=index)
        core = json.loads(index)
        relabeled = encoded({
            "schema": 1,
            "binding": self.binding,
            "stages": {
                name: {"result": "pass", "evidence_sha256": digest}
                for name, digest in {**core["stages"], "teardown": core["teardown_sha256"]}.items()
            },
        })
        signer = "A" * 40
        with TemporaryDirectory() as temp:
            scratch = Path(temp)
            output = scratch / "github-output"
            for raw, error in ((index, "unexpected fields in receipt"), (relabeled, "unexpected fields in stages")):
                # Start after tag authentication to test the promotion boundary independently.
                admitted = ("b" * 40, self.binding["source_sha"], raw, sha256(raw), signer, (signer,), {})
                with (
                    self.subTest(error=error),
                    patch.object(promotion, "admission", return_value=admitted),
                    patch.object(promotion, "staged_attempt") as stage,
                    self.assertRaisesRegex(ValueError, error),
                ):
                    promotion.write_promotion_outputs({"GITHUB_OUTPUT": output}, scratch)
                stage.assert_not_called()
                self.assertFalse(output.exists())

    def test_requires_fresh_profile_and_no_offered_sources_in_exact_bundle(self):
        baseline = json.loads(self.index(self.teardown()))
        for field, value, reason in (
            ("schema", "bedrock-core-release-evidence/v1", "unsupported core evidence schema"),
            ("profile", "upgrade", "fresh-install-only profile"),
            ("upgrade_sources", ["v0.5.0"], "fresh-install-only profile"),
        ):
            with self.subTest(field=field), self.assertRaisesRegex(ValueError, reason):
                self.check(raw=encoded({**baseline, field: value}))
        for upgrade_from in (["v0.5.0"], ["ir-central-1"], None, "[]"):
            with self.subTest(upgrade_from=upgrade_from):
                self.release["upgradeFrom"] = upgrade_from
                with self.assertRaisesRegex(ValueError, "must not offer upgrade sources"):
                    self.check()
        self.release["upgradeFrom"] = []
        self.assertIsNone(self.check())
        self.release["image"] = self.release["image"].split("@")[0]
        with self.assertRaisesRegex(ValueError, "bundle metadata differs from the verified release"):
            self.check()

    def test_rejects_another_artifact_or_attempt(self):
        with self.assertRaisesRegex(ValueError, "verified artifact or attempt"):
            self.check(expected_binding={**self.binding, "artifact_id": self.binding["artifact_id"] + 1})
        with self.assertRaisesRegex(ValueError, "verified artifact or attempt"):
            self.check(expected_nonce="a" * 32)
        sqlite = json.loads(self.stages["fresh_install_sqlite"])
        self.stages["fresh_install_sqlite"] = encoded({**sqlite, "nonce": "a" * 32})
        with self.assertRaisesRegex(ValueError, "passing attempt: fresh_install_sqlite"):
            self.check()  # Rehashing the stale summary still fails.

    def test_cannot_add_forward_or_substitute_database_stage(self):
        self.stages["forward"] = self.summary("forward", ("forward_upgrade",))
        with self.assertRaisesRegex(ValueError, "retained core stages"):
            self.check()
        del self.stages["forward"]
        tenant = self.stages.pop("tenant_workloads")
        self.stages["databases"] = tenant
        with self.assertRaisesRegex(ValueError, "retained core stages"):
            self.check()

    def test_requires_every_fresh_and_tenant_check(self):
        for stage, original in self.stages.copy().items():
            checks = json.loads(original)["checks"]
            for missing in checks:
                with self.subTest(stage=stage, missing=missing), self.assertRaisesRegex(ValueError, f"core {stage} checks"):
                    self.stages[stage] = self.summary(stage, checks.keys() - {missing})
                    self.check()
            self.stages[stage] = original

    def test_rejects_changed_stage_bytes_and_unbound_teardown(self):
        teardown = self.teardown()
        index = self.index(teardown)
        stage = "fresh_install_sqlite"
        original = self.stages[stage]
        self.stages[stage] = original + b"\n"
        with self.assertRaisesRegex(ValueError, f"stage bytes differ from index: {stage}"):
            self.check(raw=index)
        self.stages[stage] = original
        self.stage_teardowns[stage] += b"\n"
        with self.assertRaisesRegex(ValueError, "differs from the attempt or stage teardowns"):
            self.check(raw=index, teardown=teardown)
        teardown = self.teardown()
        index = self.index(teardown)
        with self.assertRaisesRegex(ValueError, "teardown bytes differ from index"):
            self.check(raw=index, teardown=teardown + b"\n")
        no_release = encoded({**json.loads(teardown), "locks_released": 1})
        with self.assertRaisesRegex(ValueError, "differs from the attempt or stage teardowns"):
            self.check(raw=self.index(no_release), teardown=no_release)


class FreshBundleTest(unittest.TestCase):
    @unittest.skipUnless(shutil.which("zstd"), "requires zstd for a packed bundle fixture")
    def test_reads_upgrade_policy_from_authenticated_archive_bytes(self):
        with TemporaryDirectory() as temp, patch.object(forward, "yaml_mapping", forward.json_mapping):
            root = Path(temp).resolve()
            name, _, digest, sums, products = make_bundle(root, TARGET_VERSION, forward.TARGET_K0S, target=True)
            upgrade_binding = binding_for(products, digest, sums)
            with self.assertRaisesRegex(ValueError, "must not offer upgrade sources"):
                check_fresh_bundle(root / name, expected_binding=upgrade_binding)

            name, _, digest, sums, products = make_bundle(
                root, TARGET_VERSION, forward.TARGET_K0S, target=True, upgrade_sources=(),
            )
            check_fresh_bundle(root / name, expected_binding=binding_for(products, digest, sums))
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                check_fresh_bundle(root / name, expected_binding=upgrade_binding)


if __name__ == "__main__":
    unittest.main()
