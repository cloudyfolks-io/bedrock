"""Replay the two core tenant storage leaves against an independently pinned run."""

import hashlib

from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity, _checked_summary, _json_bytes
from release_smoke_receipt import SHA256, _matches, _require_fields


STAGE = "tenant_workloads"
SCHEMA = "bedrock-core-tenant-storage/v1"
UID = r"(?!00000000-0000-0000-0000-000000000000$)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
NAME = r"[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?"
HANDLE = r"0001-0009-rook-ceph-[0-9a-f]{16}-" + UID
RUNTIME_FIELDS = ("workload_uid", "runtime_uid", "execution_id", "claim", "target")
STORAGE = {
    "vm_storage": ("block", "Block", "rbd", {"pool": "bedrock-block"}),
    "container_storage": ("filesystem", "Filesystem", "cephfs", {"pool": "bedrock-fs-data0", "fsName": "bedrock-fs"}),
}


def _live_object(value, fields, label):
    _require_fields(value, (*fields, "uid", "deletionTimestamp"), label)
    if not _matches(UID, value["uid"]) or value["deletionTimestamp"] is not None:
        raise ValueError(f"{label} lacks a live object UID")


def _runtime_pair(runtime, *, check):
    _require_fields(runtime, ("write", "read"), f"{check} runtime pins")
    execution_id = UID if check == "vm_storage" else "containerd://" + SHA256
    for phase in runtime.values():
        _require_fields(phase, RUNTIME_FIELDS, f"{check} runtime pin")
        if (not all(_matches(UID, phase[key]) for key in ("workload_uid", "runtime_uid"))
                or not _matches(execution_id, phase["execution_id"]) or not _matches(NAME, phase["claim"])
                or (check == "vm_storage" and not _matches(r"[A-Za-z0-9._-]{1,20}", phase["target"]))
                or (check == "container_storage" and phase["target"] != "/data")):
            raise ValueError(f"invalid {check} runtime pin")
    before, after = runtime["write"], runtime["read"]
    if (any(before[field] != after[field] for field in ("workload_uid", "claim", "target"))
            or any(before[field] == after[field] for field in ("runtime_uid", "execution_id"))):
        raise ValueError(f"{check} requires the same workload in a new runtime")


def _storage_sample(sample, *, runtime, namespace, ceph_uid, ceph_fsid, identity, check, phase):
    _require_fields(sample, ("runtime", "pvc", "pv", "storageClass", "cephCluster", "exitCode", "stdout"),
                    f"{check} {phase}")
    if sample["runtime"] != runtime:
        raise ValueError(f"{check} {phase} does not match the pinned runtime and volume target")
    pvc, pv = sample["pvc"], sample["pv"]
    storage_class, ceph = sample["storageClass"], sample["cephCluster"]
    storage, mode, backend, parameters = STORAGE[check]
    driver = f"rook-ceph.{backend}.csi.ceph.com"
    _live_object(pvc, ("namespace", "name", "phase", "storageClassName", "volumeMode", "volumeName"), "tenant PVC")
    _live_object(pv, ("name", "phase", "storageClassName", "volumeMode", "claimRef", "csi"), "tenant PV")
    _live_object(storage_class, ("name", "provisioner", "parameters"), "tenant StorageClass")
    _live_object(ceph, ("namespace", "name", "phase", "fsid", "health"), "tenant CephCluster")

    if (pvc["namespace"] != namespace or pvc["name"] != runtime["claim"]
            or not _matches(NAME, pv["name"]) or pvc["volumeName"] != pv["name"]
            or len({pvc["uid"], pv["uid"], storage_class["uid"], ceph["uid"]}) != 4
            or pv["claimRef"] != {"namespace": namespace, "name": pvc["name"], "uid": pvc["uid"]}
            or any(obj["phase"] != "Bound" or obj["storageClassName"] != storage or obj["volumeMode"] != mode
                   for obj in (pvc, pv))):
        raise ValueError(f"{check} {phase} lacks the exact bound PVC/PV")
    _require_fields(pv["csi"], ("driver", "volumeHandle", "readOnly", "volumeAttributes"), "tenant CSI volume")
    handle = pv["csi"]["volumeHandle"]
    expected_parameters = {"clusterID": "rook-ceph", **parameters}
    # CephFS PVs expose fsName but need not repeat the StorageClass data pool.
    attributes = {"clusterID": "rook-ceph", "pool": parameters["pool"]} if backend == "rbd" else {
        "clusterID": "rook-ceph", "fsName": parameters["fsName"],
    }
    if (pv["csi"]["driver"] != driver or pv["csi"]["readOnly"] is not False or not _matches(HANDLE, handle)
            or pv["csi"]["volumeAttributes"] != attributes
            or storage_class["name"] != storage or storage_class["provisioner"] != driver
            or storage_class["parameters"] != expected_parameters
            or (ceph["namespace"], ceph["name"], ceph["phase"], ceph["uid"], ceph["fsid"], ceph["health"])
            != ("rook-ceph", "rook-ceph", "Ready", ceph_uid, ceph_fsid, "HEALTH_OK")):
        raise ValueError(f"{check} {phase} lacks pinned Ceph CSI backing")

    marker = "\n".join((SCHEMA, identity["nonce"], identity["binding_sha256"], check, pvc["uid"], pv["uid"], ""))
    if type(sample["exitCode"]) is not int or sample["exitCode"] != 0 or sample["stdout"] != marker:
        raise ValueError(f"{check} {phase} did not read back the attempt marker")
    return pvc["uid"], pv["name"], pv["uid"], handle, storage_class["uid"]


def replay_tenant_storage(summary, records, *, expected_binding, expected_nonce, expected_summary_sha256,
                          namespace, ceph_uid, ceph_fsid, runtimes):
    """Check storage custody, not acquisition or release admission.

    Supply the tenant summary digest from the checked core index, plus the
    tenant namespace, CephCluster UID/FSID and runtime pins from independent
    trusted observations. Runtime pins identify the Bedrock resource and
    either VMI UID plus guest boot ID, or Pod UID plus CRI container ID.
    The VM target is the observed disk serial; the container target is /data.

    A protected collector must project these fields from live API/CSI objects
    and the running VMI's PVC/disk mapping or the Pod's PVC/container mount.
    Select only the listed StorageClass parameters and PV CSI attributes,
    and normalize the API's omitted CSI readOnly default to false. Refuse
    ambiguous mappings. Use a disposable VM data disk with the pinned serial,
    or /data on the container's own PVC mount. Capture exit status and exact
    stdout from write, fsync and readback on that target. After VM reattachment
    and container replacement, capture a read without writing or reinitializing
    either volume. Preserve both original leaf bytes. Caller-created records
    cannot establish provenance.
    """
    identity = _attempt_identity(expected_binding, expected_nonce)
    if not _matches(NAME, namespace) or not all(_matches(UID, value) for value in (ceph_uid, ceph_fsid)):
        raise ValueError("invalid tenant storage namespace or Ceph pins")
    _require_fields(records, STORAGE, "tenant storage leaves")
    _require_fields(runtimes, STORAGE, "tenant storage runtime pins")
    digest, leaves = _checked_summary(summary, identity=identity, stage=STAGE, checks=CORE_STAGE_CHECKS[STAGE])
    if digest != expected_summary_sha256:
        raise ValueError("tenant stage summary differs from the checked core index")

    custody = {}
    for check, raw in records.items():
        runtime = runtimes[check]
        _runtime_pair(runtime, check=check)
        leaf = _json_bytes(raw)
        if hashlib.sha256(raw).hexdigest() != leaves[check]:
            raise ValueError(f"{check} bytes differ from the tenant stage summary")
        _require_fields(leaf, (*identity, "stage", "check", "result", "observed"), check)
        if any(leaf[key] != value for key, value in identity.items()) or (
            leaf["stage"], leaf["check"], leaf["result"]
        ) != (STAGE, check, "pass"):
            raise ValueError(f"{check} leaf differs from the current attempt")
        observed = leaf["observed"]
        _require_fields(observed, ("schema", "write", "read"), f"{check} observations")
        if observed["schema"] != SCHEMA:
            raise ValueError(f"unsupported {check} schema")
        before, after = (
            _storage_sample(observed[phase], runtime=runtime[phase], namespace=namespace, ceph_uid=ceph_uid,
                            ceph_fsid=ceph_fsid, identity=identity, check=check, phase=phase)
            for phase in ("write", "read")
        )
        if before != after:
            raise ValueError(f"{check} did not recover the original volume")
        custody[check] = before

    vm, container = custody["vm_storage"], custody["container_storage"]
    if any(left == right for left, right in zip(vm, container, strict=True)):
        raise ValueError("VM and container storage identities overlap")
