"""Capture and replay the fresh guest's single active Ceph OSD."""

import hashlib
from pathlib import Path
from types import MappingProxyType

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _json_bytes
from release_core_tenant_storage import UID
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_forward import FORWARD_EXIT_LIMIT, clean_guest_command_exit
from release_smoke_guest import GuestRunner, checked_file
from release_smoke_receipt import SHA256, _matches, _require_fields


STAGE = "fresh_install_sqlite"
SCHEMA = "bedrock-fresh-ceph-osd/v1"
CHECK = "ceph-osd"
SCRIPT = Path("e2e-fresh-ceph-osd.sh")
CAPTURE = f"work-fresh-{CHECK}"
LIMITS = {f"{CAPTURE}.log": 4096, f"{CAPTURE}-exit.json": FORWARD_EXIT_LIMIT}


def _identity(run, expected_guest_uid):
    if (not isinstance(run, StageRun) or run.stage != STAGE or run.checks != CORE_STAGE_CHECKS[STAGE]
            or not _matches(NONCE, run.nonce) or not _matches(SHA256, run.binding_sha256)
            or not isinstance(run.guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", run.guest.name)
            or run.guest.lima_home != Path("/var/tmp") / f"brup.{run.guest.name[3:]}"
            or not _matches(UID, expected_guest_uid)):
        raise ValueError("Ceph OSD capture requires an approved fresh stage and guest")
    return {
        "schema": SCHEMA, "nonce": run.nonce, "binding_sha256": run.binding_sha256,
        "guest": run.guest.name, "guest_uid": expected_guest_uid,
    }


def capture_ceph_osd(run, *, runner, expected_guest_uid, script_sha256):
    """Run after fresh install on the owned OSD guest; retain returned pins independently."""
    identity = _identity(run, expected_guest_uid)
    if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.not_after != run.not_after or runner.disk is None or SCRIPT not in runner.input_files
            or not runner.ready or runner.cleanup_attempted or runner.reap_unconfirmed
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity
            or not _matches(SHA256, script_sha256)):
        raise ValueError("Ceph OSD capture requires the owned single-OSD runner and approved script")
    runner.check_inputs()
    checked_file(runner.inputs / SCRIPT, script_sha256, 16 * 1024)
    return runner.capture_fresh_check(
        SCRIPT, tuple(identity[key] for key in ("guest_uid", "guest", "nonce", "binding_sha256")),
        seconds=90, check=CHECK,
    )


def replay_ceph_osd(run, *, expected_guest_uid, records, capture_sha256):
    """Require Ceph's monitor and the guest's ready CephCluster to agree on the backend."""
    identity = _identity(run, expected_guest_uid)
    if isinstance(capture_sha256, MappingProxyType):
        capture_sha256 = dict(capture_sha256)
    _require_fields(records, LIMITS, "native Ceph OSD records")
    _require_fields(capture_sha256, LIMITS, "owned Ceph OSD capture pins")
    for name, limit in LIMITS.items():
        raw = records[name]
        if (type(raw) is not bytes or not 0 < len(raw) <= limit
                or hashlib.sha256(raw).hexdigest() != capture_sha256[name]):
            raise ValueError("Ceph OSD record differs from the owned guest command")

    clean_guest_command_exit(records[f"{CAPTURE}-exit.json"])
    native = _json_bytes(records[f"{CAPTURE}.log"], limit=LIMITS[f"{CAPTURE}.log"])
    _require_fields(native, (*identity, "before", "osds", "after"), "native Ceph OSD record")
    if any(native[key] != value for key, value in identity.items()):
        raise ValueError("Ceph OSD record differs from the approved attempt")
    cluster, osds = native["before"], native["osds"]
    _require_fields(cluster, ("uid", "deleting", "phase", "fsid"), "fresh CephCluster")
    _require_fields(osds, ("fsid", "total", "up", "in"), "Ceph monitor OSD map")
    if (not _matches(UID, cluster["uid"]) or not _matches(UID, cluster["fsid"])
            or cluster["deleting"] is not None or cluster["phase"] != "Ready"
            or osds["fsid"] != cluster["fsid"]
            or any(type(osds[key]) is not int or osds[key] != 1 for key in ("total", "up", "in"))):
        raise ValueError("fresh CephCluster lacks one active OSD on the same backend")
    if native["after"] != cluster:
        raise ValueError("CephCluster changed during the monitor sample")
    return {**identity, "cluster_uid": cluster["uid"], "fsid": cluster["fsid"], "native_sha256": dict(capture_sha256)}
