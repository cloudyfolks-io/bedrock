import json
import os
from datetime import datetime, timedelta, timezone
from pathlib import Path
import subprocess
import tempfile
from time import time_ns
import unittest
from unittest.mock import patch

from release_grouped_smoke import CHECKS, StageRun
import release_smoke_sqlite as sqlite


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


class SQLiteAdapter(unittest.TestCase):
    def setUp(self):
        scratch = self.enterContext(tempfile.TemporaryDirectory())
        self.directory = Path(scratch).resolve()
        self.guest = "storage-guest"
        self.guest_uid = uid(1)
        self.binding = {
            "repository": "cloudyfolks-io/bedrock", "tag": "v1.1.0", "source_sha": "a" * 40,
            "bundle_sha256": "b" * 64, "sha256sums_sha256": "c" * 64, "bedrock_index": "sha256:" + "d" * 64,
            "fabric_ref": f"ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:{'e' * 64}",
            "artifact_digest": "sha256:" + "f" * 64, "run_id": 48, "run_attempt": 2, "artifact_id": 18,
        }
        info = self.directory.stat()
        self.run = StageRun("1" * 32, sha(self.binding), sqlite.STAGE, self.directory, (info.st_dev, info.st_ino),
                            CHECKS[sqlite.STAGE], (), datetime.now(timezone.utc) + timedelta(minutes=1), None)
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
        self.live = {
            **vm, "node_uid": uid(17), "workload_pod_uid": uid(18), "cluster_uid": uid(7), "marker_uid": uid(10),
            "agent_endpoint": self.source["konnectivity_endpoint"], "lease_owner_uid": uid(17), "system_uuid": uid(13),
            "node_ready": True, "agent_ready": True, "workload_ready": True, "logs_sha256": sqlite.MARKER,
            "exec_sha256": sqlite.MARKER, "disk_sha256": sqlite.MARKER, "boot_id": uid(22), "child_cluster_uid": uid(23),
            "agent_pod_uid": uid(24), "agent_daemonset_uid": uid(25), "agent_container_id": container("a"),
            "workload_container_id": container("b"), "workload_image_digest": self.assets["busybox_digest"],
            "lease_renew_time": lease(2),
        }
        self.runtime = dict(vmi_uid=uid(15), domain_type="kvm", launcher_pod_uid=uid(26), compute_container_id=container("6"))
        self.frozen = {"version": 1, "guest_uid": self.guest_uid, "namespace_uid": uid(6), "source_cluster_uid": uid(7),
                       "service_uid": self.service_uid, "source_receipt_sha256": sha(self.source),
                       "worker_receipt_sha256": sha(self.worker), "inventory_sha256": "2" * 64,
                       "kubeconfig_sha256": "3" * 64, "old_lease_renew_time": lease(3),
                       "certificate_refs": [{"type": role, "name": f"sqlite-{role}"} for role in ("ca", "proxy", "sa")]}
        self.copied = {
            "version": 1, "scope": "synthetic-shared-snapshot", "frozen_receipt_sha256": sha(self.frozen),
            "snapshot": "sqlite-source-frozen", "snapshot_uid": uid(27), "snapshot_class": "sqlite-source-retain",
            "snapshot_class_uid": uid(28), "content": "snapcontent", "content_uid": uid(29), "storage_class_uid": uid(30),
            "ceph_fsid": uid(31), "source_volume_uid": uid(9), "reference_claim": "sqlite-source-reference",
            "reference_claim_uid": uid(32), "reference_volume": "pvc-reference", "reference_volume_uid": uid(33),
            "target_claim": sqlite.TARGET_CLAIM, "target_claim_uid": uid(34), "target_volume": "pvc-target",
            "target_volume_uid": uid(35), "datastore_sha256": "5" * 64, "pki_sha256": "6" * 64,
        }
        self.restored = {"version": 1, "target_cluster_uid": uid(36), "service_uid": self.service_uid,
                         "api_endpoint": self.source["api_endpoint"], "node_uid": uid(17), "lease_renew_time": lease(4),
                         "resumed_vmi_uid": uid(37), "workload_pod_uid": uid(18), "workload_data_sha256": sqlite.MARKER,
                         "retained_copy_sha256": sha(self.copied)}
        self.final_live = {**self.live, "cluster_uid": uid(36), "vmi_uid": uid(37), "boot_id": uid(38),
                           "workload_container_id": container("c"), "lease_renew_time": lease(5)}
        self.calls = []
        self.mutation = lambda name, result: None

    def collect(self, phase, request):
        self.calls.append(phase)
        request = sqlite.read_json(request)
        self.assertEqual(request["binding"], self.binding)
        self.assertEqual(request["images"], self.images)
        self.assertEqual(request["assets"], self.assets)
        if phase in ("frozen", "copied", "restored"):
            self.assertEqual(request["service_uid"], self.service_uid)
            self.assertEqual(request["source_receipt_sha256"], sha(self.source))
            self.assertEqual(request["worker_receipt_sha256"], sha(self.worker))
        if phase in ("copied", "restored"):
            self.assertEqual(request["frozen_receipt_sha256"], sha(self.frozen))
        if phase == "restored":
            self.assertEqual(request["retained_copy_sha256"], sha(self.copied))
        boot = {**self.runtime, "boot_id": self.live["boot_id"], "serial_nonce": request["nonce"],
                "serial_binding_sha256": request["binding_sha256"],
                "checkpoint": raw({"captureUtcNs": time_ns(), "native": [], "malformed": False, "records": []})}
        all_evidence = {
            "deployed": self.identity,
            "enrolled": {"source": raw(self.source), "assets": raw(self.assets), "prejoin": raw(self.prejoin),
                         "worker": raw(self.worker), "boot": boot, "live": self.live, "service_uid": self.service_uid},
            "frozen": {"receipt": raw(self.frozen)},
            "copied": {"receipt": raw(self.copied)},
            "restored": {"receipt": raw(self.restored), "live": self.final_live, "deployed": self.identity},
        }
        envelope = {key: request[key] for key in ("schema", "stage", "nonce", "binding_sha256", "guest", "guest_uid")}
        envelope.update(phase=phase, evidence=all_evidence[phase])
        self.mutation(phase, envelope)
        return sqlite.json_bytes(envelope)

    def adapter(self):
        with patch.object(sqlite, "read_observer"), patch.object(sqlite, "check_observer") as observer:
            got = sqlite.run_sqlite(self.run, {"binding": self.binding}, guest=self.guest, guest_uid=self.guest_uid,
                                   images=self.images, assets=self.assets, observer_dir=self.directory, collect=self.collect)
            observer.assert_called_once()
            return got

    def test_runs_five_gates_and_retains_bound_observations(self):
        got = self.adapter()
        self.assertEqual(self.calls, ["deployed", "enrolled", "frozen", "copied", "restored"])
        self.assertEqual(set(got), {"release_identity", "cold_boot", "konnectivity", "worker_continuity"})
        for observed, record, field in (("release_identity", "deployed", "deployed_sha256"),
                                        ("cold_boot", "enrolled", "enrolled_sha256"),
                                        ("worker_continuity", "copied", "copied_sha256")):
            saved = (self.directory / f"sqlite-{record}.json").read_bytes()
            self.assertEqual(got[observed][field], sqlite.digest(saved))
            self.assertEqual(sqlite.read_json(saved)["binding_sha256"], self.run.binding_sha256)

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

    def test_retained_copy_cannot_alias_worker_pvc(self):
        self.copied["target_claim_uid"] = self.worker["root_claim_uid"]
        with self.assertRaisesRegex(ValueError, "copy aliases"):
            self.adapter()
        self.assertEqual(self.calls[-1], "copied")

    def test_restored_node_cannot_be_replaced(self):
        self.final_live["node_uid"] = uid(45)
        with self.assertRaisesRegex(ValueError, "live Node, agent, and workload"):
            self.adapter()
        self.assertFalse((self.directory / "sqlite-restored.json").exists())

    def test_restored_lease_must_renew_after_freeze(self):
        self.restored["lease_renew_time"] = self.frozen["old_lease_renew_time"]
        with self.assertRaisesRegex(ValueError, "Lease did not renew"):
            self.adapter()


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
print((wall + b" " + witness).decode())
for stamp, event in enumerate(("stage=bootcmd", "stage=final", "mount=clean", "asset=verified", "result=ok"), 1):
    print(f"{wall.decode()} SQLITE-COLDBOOT {stamp} {event}")
for row in rows:
    print(f"{wall.decode()} {c.PREFIX}{json.dumps([10, row])}")""",
            wall.rstrip() + f"\nSQLITE-COLDBOOT-BIND {nonce} {binding} {uid(8)}\n".encode(),
        )
        runtime = dict(vmi_uid=uid(1), domain_type="kvm", launcher_pod_uid=uid(7), compute_container_id=container("6"))
        boot = sqlite.capture_boot(folder, console, runtime, nonce=nonce, binding_sha256=binding)
        self.assertEqual(boot["boot_id"], uid(8))
        sqlite.check_observer(observer, boot["checkpoint"].encode())
        with self.assertRaisesRegex(ValueError, "boot binding"):
            sqlite.capture_boot(folder, console + console, runtime, nonce=nonce, binding_sha256=binding)
        with self.assertRaisesRegex(ValueError, "truncated"):
            sqlite.capture_boot(folder, console[:-1], runtime, nonce=nonce, binding_sha256=binding)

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
