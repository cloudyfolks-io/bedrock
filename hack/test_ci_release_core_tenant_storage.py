import unittest
from copy import deepcopy

from release_core_tenant_storage import _replay_tenant_storage, storage_operation_digest
from test_ci_release_core_evidence import encoded
from test_ci_smoke_receipt import fixture, sha256


def uid(number):
    return f"12345678-9abc-4def-8123-{number:012x}"


class StorageFixture:
    def prepare_storage(self):
        self.binding = fixture()["binding"]
        self.nonce = "1234567890abcdef" * 2
        self.identity = {"nonce": self.nonce, "binding_sha256": sha256(encoded(self.binding))}
        self.runtimes = {}
        self.probes = {}
        self.leaves = {}
        self.pvc_uids = {}
        self.payload_sha256 = {}
        # Exercise the projected record format; these fixtures are not smoke evidence.
        self.make_storage("vm_storage", "disk-vm", "tenant-disk", 10, (
            "block", "Block", "rbd", "bedrock-block",
        ))
        self.make_storage("container_storage", "disk-container", "/data", 20, (
            "filesystem", "Filesystem", "cephfs", "bedrock-fs-data0",
        ))

    def make_storage(self, check, claim, target, offset, storage):
        name, mode, backend, pool = storage
        driver = f"rook-ceph.{backend}.csi.ceph.com"
        write = {
            "workload_uid": uid(offset),
            "runtime_uid": uid(offset + 1),
            "execution_id": uid(offset + 2) if backend == "rbd" else "containerd://" + "a" * 64,
            "claim": claim, "target": target,
        }
        read = {
            **write, "runtime_uid": uid(offset + 3),
            "execution_id": uid(offset + 4) if backend == "rbd" else "containerd://" + "b" * 64,
        }
        self.runtimes[check] = {"write": write, "read": read}
        claim_uid, volume_uid = uid(offset + 5), uid(offset + 6)
        self.pvc_uids[check] = claim_uid
        payload = sha256(f"independent protected fixture payload {check}".encode()) + "\n"
        self.payload_sha256[check] = sha256(payload.encode())
        volume_name = "pvc-" + claim_uid
        pvc = {
            "name": claim, "namespace": "acme-web", "uid": claim_uid,
            "phase": "Bound", "storageClassName": name, "volumeMode": mode,
            "deletionTimestamp": None, "volumeName": volume_name,
        }
        attributes = {"clusterID": "rook-ceph"}
        parameters = {**attributes, "pool": pool}
        if backend == "cephfs":
            attributes["fsName"] = parameters["fsName"] = "bedrock-fs"
        else:
            attributes["pool"] = pool
        pv = {
            "name": volume_name, "uid": volume_uid, "deletionTimestamp": None,
            "phase": "Bound", "storageClassName": name, "volumeMode": mode,
            "claimRef": {"namespace": "acme-web", "name": claim, "uid": claim_uid},
            "csi": {
                "driver": driver, "readOnly": False,
                "volumeHandle": f"0001-0009-rook-ceph-0000000000000001-{uid(offset + 7)}",
                "volumeAttributes": attributes,
            },
        }
        schema = "bedrock-core-tenant-storage/v3"
        sample = {
            "pvc": pvc, "pv": pv, "operation": {"exitCode": 0, "stdout": payload},
            "storageClass": {
                "name": name, "uid": uid(offset + 8), "deletionTimestamp": None,
                "provisioner": driver, "parameters": parameters,
            },
            "cephCluster": {
                "namespace": "rook-ceph", "name": "rook-ceph", "phase": "Ready",
                "uid": uid(1), "fsid": uid(2), "health": "HEALTH_OK", "deletionTimestamp": None,
            },
        }
        self.leaves[check] = {
            **self.identity, "stage": "tenant_workloads", "check": check, "result": "pass",
            "observed": {"schema": schema, "write": {**deepcopy(sample), "runtime": deepcopy(write)},
                         "read": {**deepcopy(sample), "runtime": deepcopy(read)}},
        }
        self.probes[check] = {}
        for phase in ("write", "read"):
            self.attach_probe(check, phase, self.runtimes[check][phase], pod_uid=uid(offset), task_id="fixture-task",
                              started_ns=1, finished_ns=2, challenge="a" * 32)

    def attach_probe(self, check, phase, runtime, *, pod_uid, task_id, started_ns, finished_ns, challenge):
        sample = self.leaves[check]["observed"][phase]
        sample["runtime"] = deepcopy(runtime)
        bracket = {"pod_uid": pod_uid, "task_id": task_id, "started_ns": started_ns, "finished_ns": finished_ns,
                   "challenge": challenge}
        kind, sync_exit = ("write_fsync_readback", 0) if phase == "write" else ("read_only", None)
        operation = {**sample["operation"], **bracket, "kind": kind, "fsync_exit": sync_exit}
        sample["operation"] = operation
        digest = storage_operation_digest(operation)
        self.probes[check][phase] = {**bracket, "runtime": runtime, "operation_sha256": digest}
        return digest

    def records(self):
        return {key: encoded(leaf) for key, leaf in self.leaves.items()}


class TenantStorageReplayTest(StorageFixture, unittest.TestCase):
    def setUp(self):
        self.prepare_storage()

    def replay(self, *, records=None, summary_records=None, **options):
        if records is None:
            records = self.records()
        committed = records if summary_records is None else summary_records
        args = {
            "identity": self.identity, "digests": {check: sha256(raw) for check, raw in committed.items()},
            "namespace": "acme-web", "ceph_uid": uid(1), "ceph_fsid": uid(2), "probes": self.probes,
            "pvc_uids": self.pvc_uids, "payload_sha256": self.payload_sha256,
        }
        args.update(options)
        _replay_tenant_storage(records, **args)

    def test_rejects_storage_bytes_that_differ_from_signed_summary(self):
        self.replay()
        committed = self.records()
        self.leaves["container_storage"]["observed"]["read"]["operation"]["stdout"] = "wrong"
        with self.assertRaisesRegex(ValueError, "bytes differ from the stage summary"):
            self.replay(summary_records=committed)

    def test_rejects_rehashed_stale_attempt_and_wrong_runtime(self):
        original = deepcopy(self.leaves["vm_storage"])
        self.leaves["vm_storage"]["nonce"] = "a" * 32
        with self.assertRaisesRegex(ValueError, "leaf differs from the current attempt"):
            self.replay()
        self.leaves["vm_storage"] = original
        self.leaves["vm_storage"]["observed"]["read"]["runtime"]["target"] = "root"
        with self.assertRaisesRegex(ValueError, "pinned runtime and volume target"):
            self.replay()
        self.probes["vm_storage"]["read"]["runtime"] = self.probes["vm_storage"]["write"]["runtime"]
        with self.assertRaisesRegex(ValueError, "requires the same workload in a new runtime"):
            self.replay()

    def test_rejects_unbound_fake_or_replaced_ceph_volume(self):
        read = self.leaves["container_storage"]["observed"]["read"]
        cases = (
            (read["pv"]["claimRef"], "uid", uid(99), "exact bound PVC/PV"),
            (read["pv"]["csi"], "driver", "rancher.io/local-path", "pinned Ceph CSI backing"),
            (read["pv"]["csi"], "volumeHandle", "local-path", "pinned Ceph CSI backing"),
            (read["pv"]["csi"], "readOnly", 0, "pinned Ceph CSI backing"),
            (read["pv"]["csi"], "volumeHandle", f"0001-0009-rook-ceph-0000000000000001-{uid(99)}",
             "did not recover the original volume"),
            (read["storageClass"], "uid", uid(99), "did not recover the original volume"),
            (read["cephCluster"], "fsid", uid(99), "pinned Ceph CSI backing"),
            (read["cephCluster"], "health", "HEALTH_WARN", "pinned Ceph CSI backing"),
            (read["operation"], "stdout", "a" * 64 + "\n", "protected random payload"),
            (read["operation"], "exitCode", False, "protected random payload"),
            (read["operation"], "exitCode", 1, "protected random payload"),
        )
        for obj, field, invalid, error in cases:
            with self.subTest(field=field, value=invalid):
                old = obj[field]
                obj[field] = invalid
                try:
                    with self.assertRaisesRegex(ValueError, error):
                        self.replay()
                finally:
                    obj[field] = old

    def test_rejects_consistent_substitute_pvc_and_predictable_payload(self):
        observed = self.leaves["vm_storage"]["observed"]
        original = deepcopy(observed)
        for phase in ("write", "read"):
            observed[phase]["pvc"]["uid"] = observed[phase]["pv"]["claimRef"]["uid"] = uid(99)
        with self.assertRaisesRegex(ValueError, "exact bound PVC/PV"):
            self.replay()
        self.leaves["vm_storage"]["observed"] = original
        for phase in ("write", "read"):
            original[phase]["operation"]["stdout"] = self.identity["binding_sha256"] + "\n"
        with self.assertRaisesRegex(ValueError, "protected random payload"):
            self.replay()
        original["schema"] = "bedrock-core-tenant-storage/v1"
        with self.assertRaisesRegex(ValueError, "unsupported vm_storage schema"):
            self.replay()

    def test_rejects_duplicate_and_oversize_leaf_bytes(self):
        original = self.records()
        for raw, error in (
            (original["vm_storage"].replace(b'{"binding_sha256"', b'{"nonce":"duplicate","binding_sha256"', 1),
             "duplicate JSON field"),
            (original["vm_storage"] + b" " * (16 * 1024), "JSON size out of range"),
        ):
            with self.subTest(error=error):
                with self.assertRaisesRegex(ValueError, error):
                    self.replay(records={**original, "vm_storage": raw})
