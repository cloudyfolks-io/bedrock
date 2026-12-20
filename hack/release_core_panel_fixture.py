"""Prepare the panel fixture inside the owned fresh-install guest."""

import hashlib
from pathlib import Path

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _json_bytes
from release_grouped_smoke import StageGuest, StageRun, evidence_bytes, pinned_evidence
from release_smoke_forward import FORWARD_EXIT_LIMIT, LIVE_OBJECT_ID, checked_file, clean_guest_command_exit
from release_smoke_guest import GuestRunner
from release_smoke_receipt import SHA256, _matches, _require_fields


STAGE = "fresh_install_sqlite"
CHECK = "panel-fixture"
SCRIPT = Path("hack/e2e/tenant/panel-fixture.sh")
INPUTS = frozenset({
    SCRIPT, Path("hack/e2e/lib.sh"), Path("hack/e2e/tenant/tenancy.sh"),
    Path("hack/e2e/tenant/images.sh"), Path("hack/e2e/tenant/compute.sh"), Path("release/images.txt"),
})
LOG = f"work-fresh-{CHECK}.log"
EXIT = f"work-fresh-{CHECK}-exit.json"
LIMITS = {LOG: 1024, EXIT: FORWARD_EXIT_LIMIT}


def prepare_panel_fixture(run, runner, *, expected_guest_uid, input_sha256):
    """Return the observed Bedrock VM UID and its runner-owned capture pins."""
    if (not isinstance(run, StageRun) or (run.stage, run.checks) != (STAGE, CORE_STAGE_CHECKS[STAGE])
            or not isinstance(run.guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", run.guest.name)
            or run.guest.lima_home != Path("/var/tmp") / f"brup.{run.guest.name[3:]}"
            or not _matches(NONCE, run.nonce) or not _matches(SHA256, run.binding_sha256)
            or not _matches(LIVE_OBJECT_ID, expected_guest_uid)):
        raise ValueError("panel fixture requires the fresh stage and independently pinned guest UID")
    if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.not_after != run.not_after or not runner.ready or runner.cleanup_attempted
            or runner.reap_unconfirmed or not INPUTS <= runner.input_files
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity):
        raise ValueError("panel fixture requires the exact owned runner and sealed inputs")
    approved = dict(input_sha256)
    _require_fields(approved, INPUTS, "independently approved panel fixture inputs")
    runner.check_inputs()
    for path in sorted(INPUTS):
        if not _matches(SHA256, approved[path]):
            raise ValueError("invalid panel fixture input digest")
        checked_file(runner.inputs / path, approved[path], 1024 * 1024)

    pins = runner.capture_fresh_check(
        SCRIPT, (expected_guest_uid, run.guest.name, run.nonce, run.binding_sha256),
        seconds=3600, check=CHECK,
    )
    digests = dict(pins)
    _require_fields(digests, LIMITS, "owned panel fixture capture pins")
    with pinned_evidence(run) as directory:
        records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in LIMITS.items()}
    if any(hashlib.sha256(raw).hexdigest() != digests[name] for name, raw in records.items()):
        raise ValueError("panel fixture evidence differs from the owned guest capture")
    clean_guest_command_exit(records[EXIT])
    record = _json_bytes(records[LOG], limit=LIMITS[LOG])
    identity = {
        "schema": "bedrock-fresh-panel-fixture/v1", "guest": run.guest.name, "guest_uid": expected_guest_uid,
        "nonce": run.nonce, "binding_sha256": run.binding_sha256,
    }
    _require_fields(record, (*identity, "vm_uid"), "native panel fixture capture")
    if (any(record[key] != value for key, value in identity.items()) or not _matches(LIVE_OBJECT_ID, record["vm_uid"])
            or record["vm_uid"] == expected_guest_uid):
        raise ValueError("native panel fixture capture differs from the owned run or lacks a VM UID")
    return record["vm_uid"], pins
