import json
import unittest

from release_core_evidence import check_core_evidence_index
from release_smoke_receipt import parse_receipt
from test_ci_smoke_receipt import fixture, sha256


def encoded(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":")).encode()


class CoreEvidenceIndexTest(unittest.TestCase):
    def setUp(self):
        self.binding = fixture()["binding"]
        self.nonce = "1234567890abcdef" * 2
        self.identity = {"nonce": self.nonce, "binding_sha256": sha256(encoded(self.binding))}
        # Wire-format fixtures only. No native observation or successful run is fabricated.
        self.stages = {
            "forward": self.summary("forward", (
                "base_identity", "release_identity", "authn", "dns", "forward_upgrade", "encrypted_etcd_restore",
            )),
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
            "schema": "bedrock-core-release-evidence/v1",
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
            "stages": self.stages,
            "stage_teardowns": self.stage_teardowns,
            "teardown": teardown,
        }
        args.update(overrides)
        return check_core_evidence_index(**args)

    def test_exact_core_index_is_readable_offline_but_rejected_by_release_receipt_parser(self):
        self.assertIsNone(self.check())
        index = json.loads(self.index(self.teardown()))
        with self.assertRaises(ValueError):
            parse_receipt(encoded(index))
        with self.assertRaisesRegex(ValueError, "unsupported receipt schema"):
            parse_receipt(encoded({key: index[key] for key in ("schema", "binding", "stages")}))
        with self.assertRaises(ValueError):
            self.check(raw=encoded(fixture()))

    def test_rejects_another_artifact_or_attempt(self):
        with self.assertRaisesRegex(ValueError, "verified artifact or attempt"):
            self.check(expected_binding={**self.binding, "artifact_id": self.binding["artifact_id"] + 1})
        with self.assertRaisesRegex(ValueError, "verified artifact or attempt"):
            self.check(expected_nonce="a" * 32)
        sqlite = json.loads(self.stages["fresh_install_sqlite"])
        self.stages["fresh_install_sqlite"] = encoded({**sqlite, "nonce": "a" * 32})
        with self.assertRaisesRegex(ValueError, "passing attempt: fresh_install_sqlite"):
            self.check()  # Rehashing the stale summary still fails.

    def test_cannot_substitute_database_stage_or_drop_mandatory_checks(self):
        tenant = self.stages.pop("tenant_workloads")
        self.stages["databases"] = tenant
        with self.assertRaisesRegex(ValueError, "retained core stages"):
            self.check()
        del self.stages["databases"]
        checks = json.loads(tenant)["checks"]
        for missing in checks:
            with self.subTest(missing=missing):
                self.stages["tenant_workloads"] = self.summary("tenant_workloads", checks.keys() - {missing})
                with self.assertRaisesRegex(ValueError, "core tenant_workloads checks"):
                    self.check()

    def test_rejects_changed_stage_bytes_and_unbound_teardown(self):
        teardown = self.teardown()
        index = self.index(teardown)
        original = self.stages["forward"]
        self.stages["forward"] = original + b"\n"
        with self.assertRaisesRegex(ValueError, "stage bytes differ from index: forward"):
            self.check(raw=index)
        self.stages["forward"] = original
        self.stage_teardowns["forward"] += b"\n"
        with self.assertRaisesRegex(ValueError, "differs from the attempt or stage teardowns"):
            self.check(raw=index, teardown=teardown)
        teardown = self.teardown()
        index = self.index(teardown)
        with self.assertRaisesRegex(ValueError, "teardown bytes differ from index"):
            self.check(raw=index, teardown=teardown + b"\n")
        no_release = encoded({**json.loads(teardown), "locks_released": 1})
        with self.assertRaisesRegex(ValueError, "differs from the attempt or stage teardowns"):
            self.check(raw=self.index(no_release), teardown=no_release)


if __name__ == "__main__":
    unittest.main()
