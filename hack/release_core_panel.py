"""Own and replay the fresh SQLite guest's selected panel login and stream test."""

import hashlib
import json
from pathlib import Path

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _json_bytes
from release_grouped_smoke import StageGuest, StageRun, evidence_bytes, pinned_evidence
from release_smoke_forward import FORWARD_EXIT_LIMIT, LIVE_OBJECT_ID, checked_file, clean_guest_command_exit
from release_smoke_guest import GuestRunner
from release_smoke_receipt import SHA256, _matches, _require_fields


STAGE = "fresh_install_sqlite"
SCRIPT = Path("hack/e2e/tenant/panel.sh")
TEST_BIN = Path("dist/e2e-tenant.test")
TEST = "TestPanelLoginAndStream"
LOG = "work-fresh-panel.log"
EXIT = "work-fresh-panel-exit.json"
LIMITS = {LOG: 4096, EXIT: FORWARD_EXIT_LIMIT}


def _identity(run, expected_guest_uid, expected_vm_uid, test_sha256):
    if not isinstance(run, StageRun) or (run.stage, run.checks) != (STAGE, CORE_STAGE_CHECKS[STAGE]):
        raise ValueError("panel evidence requires the fresh core SQLite stage")
    guest = run.guest
    if (not isinstance(guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", guest.name)
            or guest.lima_home != Path("/var/tmp") / f"brup.{guest.name[3:]}"
            or not _matches(NONCE, run.nonce) or not _matches(SHA256, run.binding_sha256)
            or not _matches(SHA256, test_sha256)
            or not all(_matches(LIVE_OBJECT_ID, uid) for uid in (expected_guest_uid, expected_vm_uid))
            or expected_guest_uid == expected_vm_uid):
        raise ValueError("panel evidence requires exact guest, attempt and test binary pins")
    return {
        "schema": "bedrock-core-panel/v1", "stage": run.stage, "nonce": run.nonce,
        "binding_sha256": run.binding_sha256, "guest": guest.name, "lima_home": str(guest.lima_home),
        "guest_uid": expected_guest_uid, "test": TEST, "test_sha256": test_sha256,
    }


def replay_core_panel(run, *, expected_guest_uid, expected_vm_uid, test_sha256, records, capture_sha256):
    """Derive two check leaves from the runner's retained stdout and clean exit."""
    identity = _identity(run, expected_guest_uid, expected_vm_uid, test_sha256)
    _require_fields(records, LIMITS, "native panel evidence")
    digests = dict(capture_sha256)
    _require_fields(digests, LIMITS, "owned panel capture pins")
    for name, limit in LIMITS.items():
        raw = records[name]
        if (type(raw) is not bytes or not 0 < len(raw) <= limit
                or hashlib.sha256(raw).hexdigest() != digests[name]):
            raise ValueError(f"panel evidence differs from the owned command capture: {name}")
    clean_guest_command_exit(records[EXIT])
    native = _json_bytes(records[LOG], limit=LIMITS[LOG])
    _require_fields(native, (*identity, "panel_login", "streaming"), "native panel capture")
    if any(native[key] != value for key, value in identity.items()):
        raise ValueError("panel capture differs from the approved run or selected test")

    login = {
        "user": "admin", "admin": True, "csrf_length": 43, "vm_uid": expected_vm_uid,
        "without_csrf": 403, "with_csrf": 200,
    }
    streaming = {
        "protocol": "bedrock.stream.v1", "event": "MODIFIED", "setting": "loki.retention-days",
        "refusal": "resource_not_allowed", "foreign_origin": 403,
    }
    # Compare JSON types too: Python considers True == 1 and 200 == 200.0.
    if json.dumps(native["panel_login"], sort_keys=True) != json.dumps(login, sort_keys=True):
        raise ValueError("native panel login observations do not prove the approved session and fixture")
    stream_bytes = json.dumps(native["streaming"], sort_keys=True)
    if not any(stream_bytes == json.dumps(streaming | {"value": value}, sort_keys=True) for value in ("5", "6")):
        raise ValueError("native stream observations do not prove the authenticated watch and refusals")

    return {
        check: {**identity, "native_sha256": dict(digests), "observed": native[check]}
        for check in ("panel_login", "streaming")
    }


def capture_core_panel(run, runner, *, expected_guest_uid, expected_vm_uid, script_sha256, test_sha256):
    """Run the exact approved guest command, then replay its retained native records.

    Save the returned capture pins outside the evidence directory for later replay.
    """
    identity = _identity(run, expected_guest_uid, expected_vm_uid, test_sha256)
    if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.not_after != run.not_after
            or not _matches(SHA256, script_sha256)
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity
            or not {SCRIPT, TEST_BIN} <= runner.input_files):
        raise ValueError("panel capture requires the exact owned guest and approved inputs")
    runner.check_inputs()
    checked_file(runner.inputs / SCRIPT, script_sha256, 16 * 1024)
    pins = runner.capture_fresh_check(
        SCRIPT,
        ("--fresh-evidence", run.nonce, run.binding_sha256, identity["guest"], expected_guest_uid,
         expected_vm_uid, test_sha256),
        seconds=660,
        check="panel",
    )
    with pinned_evidence(run) as directory:
        records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in LIMITS.items()}
        return replay_core_panel(
            run, expected_guest_uid=expected_guest_uid, expected_vm_uid=expected_vm_uid,
            test_sha256=test_sha256, records=records, capture_sha256=pins,
        ), pins
