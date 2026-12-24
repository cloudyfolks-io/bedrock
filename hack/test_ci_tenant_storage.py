import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# A fake kubectl answers the event and PV lists from files in $STATE.
PRELUDE = r"""
source hack/e2e/lib.sh
source hack/e2e/tenant/storage.sh
kubectl() {
  case "$*" in
    'get events -n default --field-selector reason=VolumeFailedDelete -o json')
      cat "$STATE/events.json" ;;
    'get pv -o json')
      cat "$STATE/pvs.json" ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}
"""


def event(pv, message, kind="PersistentVolume"):
    return {"involvedObject": {"kind": kind, "name": pv}, "reason": "VolumeFailedDelete", "message": message}


class TenantStorageTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = Path(self.directory.name)

    def run_script(self, script, events=(), pvs=()):
        (self.state / "events.json").write_text(json.dumps({"items": list(events)}))
        (self.state / "pvs.json").write_text(json.dumps({"items": list(pvs)}))
        result = subprocess.run(
            ["bash", "-c", PRELUDE + script],
            cwd=ROOT,
            env={**os.environ, "STATE": str(self.state)},
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout.splitlines()

    def test_a_driver_failure_of_a_deleted_volume_is_reported(self):
        out = self.run_script(
            "storage_failed_deletes pvc-a pvc-b",
            events=[
                event("pvc-a", "persistentvolume pvc-a is still attached to node e2e-0"),
                event("pvc-b", 'rpc error: code = Internal desc = failed to cleanup image "bedrock-block/csi-vol-1": image ID is empty, cannot remove bedrock-block/csi-vol-1 from trash'),
            ],
        )
        self.assertEqual(len(out), 1)
        self.assertTrue(out[0].startswith("pvc-b: rpc error"), out)

    def test_waiting_for_the_detach_and_other_volumes_are_not_failures(self):
        out = self.run_script(
            "storage_failed_deletes pvc-a",
            events=[
                event("pvc-a", "persistentvolume pvc-a is still attached to node e2e-2"),
                event("pvc-other", "rpc error: code = Internal desc = image ID is empty"),
                event("pvc-a", "rpc error: code = Internal", kind="PersistentVolumeClaim"),
            ],
        )
        self.assertEqual(out, [])

    def test_the_pvs_of_the_namespace_are_listed(self):
        out = self.run_script(
            "storage_parallel_pvs",
            pvs=[
                {"metadata": {"name": "pvc-2"}, "spec": {"claimRef": {"namespace": "storage-parallel-e2e"}}},
                {"metadata": {"name": "pvc-x"}, "spec": {"claimRef": {"namespace": "acme-web"}}},
                {"metadata": {"name": "pvc-1"}, "spec": {"claimRef": {"namespace": "storage-parallel-e2e"}}},
                {"metadata": {"name": "pvc-static"}, "spec": {}},
            ],
        )
        self.assertEqual(out, ["pvc-1", "pvc-2"])

    def test_the_step_runs_with_the_claims_and_pods_it_deletes(self):
        out = self.run_script("storage_parallel_count=2; storage_parallel_objects")
        text = "\n".join(out)
        self.assertEqual(text.count("kind: PersistentVolumeClaim"), 2)
        self.assertEqual(text.count("kind: Pod"), 2)
        self.assertIn("storageClassName: block", text)
        self.assertIn("claimName: v2", text)
        steps = (ROOT / "hack/e2e/tenant/storage.sh").read_text()
        self.assertLess(steps.index('record_namespace "$storage_parallel_namespace"'), steps.index('kubectl create namespace "$storage_parallel_namespace"'))
        shard = (ROOT / "hack/e2e/shards/core.sh").read_text()
        self.assertIn("  storage_parallel_delete\n  cascade_project\n", shard)

    def test_the_osds_restart_while_their_volumes_are_in_use(self):
        out = self.run_script("storage_osd_restart_objects")
        text = "\n".join(out)
        self.assertIn("volumeMode: Block", text)
        self.assertIn("volumeDevices:", text)
        self.assertIn("volumeMounts:", text)
        steps = (ROOT / "hack/e2e/tenant/storage.sh").read_text()
        step = steps[steps.index("\nstorage_osd_restart() {"):]
        scale = "kubectl -n rook-ceph scale deployment -l app=rook-ceph-osd --replicas="
        order = [
            f"  restore_record osds {scale}1",
            "wait --for=condition=Ready pod/volumes",
            f"\n  {scale}0",
            "/proc/sys/vm/drop_caches",
            f"\n  {scale}1",
            "rollout status",
            "storage_osd_restart_write\n  kubectl delete namespace",
        ]
        self.assertEqual(sorted(order, key=step.index), order)
        self.assertIn("  storage_osd_restart\n", (ROOT / "hack/e2e/shards/storage.sh").read_text())


if __name__ == "__main__":
    unittest.main()
