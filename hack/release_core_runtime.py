"""Replay fresh-core release identity from native captures made by the protected host.

The protected adapter must run the approved e2e-upgrade-exact-guest.sh
with --fresh-runtime <absolute-input-dir> <phase> <frame-sha256> through
the owned shell with label release-identity-<phase>. Materialize all
prepared core-runtime-inputs-<phase>.json files before sealing the
read-only input mount. Both SQLite frames belong in the same mount.
Pass the digest for the selected phase independently of the mount.
Frame selection binds each capture to its phase; it does not prove order.

The adapter needs the installed k0s kubectl wrapper and local CRI.
Retain only stdout in the native log; keep diagnostics on stderr. Pin the
kube-system UID independently and retain hashes of each owned command's
original log and exit records outside the evidence directory. Never take
these pins from a stage summary or the collector's JSON. The runner must
stop and reap on cancellation or overflow. This verifier has no guest
access or authority to qualify the full stage.
"""

import hashlib
import json
from pathlib import Path
from types import MappingProxyType

from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity, _json_bytes, fresh_bundle_image_graph
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, OBJECT_ID, RUNTIME_LIMIT, check_runtime_images, clean_guest_command_exit,
)
from release_smoke_receipt import MAX_JSON_BYTES, _matches, _require_fields


SCHEMA = "bedrock-core-release-runtime/v1"
FRAME_SCHEMA = "bedrock-core-release-runtime-inputs/v1"
PHASES = {"fresh_install_sqlite": ("deployed", "restored"), "tenant_workloads": ("completed",)}


def prepare_core_release_identity(bundle, *, expected_binding, expected_k0s):
    """Return frame preparation and replay functions using one verified bundle graph."""
    binding = dict(expected_binding)
    images = fresh_bundle_image_graph(bundle, expected_binding=binding, expected_k0s=expected_k0s)

    def stage_fields(run):
        if (not isinstance(run, StageRun) or run.stage not in PHASES
                or run.checks != CORE_STAGE_CHECKS[run.stage]):
            raise ValueError("release identity requires an approved core stage")
        identity = _attempt_identity(binding, run.nonce)
        if run.binding_sha256 != identity["binding_sha256"]:
            raise ValueError("core release identity differs from the approved artifact")
        guest = run.guest
        if (not isinstance(guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", guest.name)
                or guest.lima_home != Path("/var/tmp") / f"brup.{guest.name[3:]}"):
            raise ValueError("release identity requires an approved core guest")
        return {**identity, "stage": run.stage, "guest": guest.name, "lima_home": str(guest.lima_home)}

    def frames(run):
        """Return the immutable basename-to-(bytes, SHA-256) mapping for prelaunch assembly."""
        stage = stage_fields(run)
        prepared = {}
        for phase in PHASES[run.stage]:
            frame = {"schema": FRAME_SCHEMA, **stage, "phase": phase, "target": images}
            raw = json.dumps(frame, sort_keys=True, separators=(",", ":")).encode() + b"\n"
            if len(raw) > MAX_JSON_BYTES:
                raise ValueError("core release identity frame exceeds the guest limit")
            prepared[f"core-runtime-inputs-{phase}.json"] = (raw, hashlib.sha256(raw).hexdigest())
        return MappingProxyType(prepared)

    def replay(run, *, expected_guest_uid, records, capture_sha256):
        stage = stage_fields(run)
        if not _matches(OBJECT_ID, expected_guest_uid):
            raise ValueError("release identity requires an approved guest UID")
        phases = {phase: f"work-release-identity-{phase}" for phase in PHASES[run.stage]}
        limits = {
            f"{name}{suffix}": limit for name in phases.values()
            for suffix, limit in ((".log", RUNTIME_LIMIT), ("-exit.json", FORWARD_EXIT_LIMIT))
        }
        _require_fields(records, limits, "native release identity records")
        _require_fields(capture_sha256, limits, "owned release identity capture pins")
        for name, limit in limits.items():
            raw = records[name]
            if (type(raw) is not bytes or not 0 < len(raw) <= limit
                    or hashlib.sha256(raw).hexdigest() != capture_sha256[name]):
                raise ValueError(f"release identity differs from the owned command capture: {name}")

        for phase, name in phases.items():
            clean_guest_command_exit(records[f"{name}-exit.json"])
            native = _json_bytes(records[f"{name}.log"], limit=RUNTIME_LIMIT)
            expected = {"schema": SCHEMA, **stage, "phase": phase}
            _require_fields(native, (*expected, "observations"), "native release identity record")
            if any(native[key] != value for key, value in expected.items()):
                raise ValueError(f"release identity capture differs from the approved run: {phase}")
            if check_runtime_images(native["observations"], {phase: images}) != expected_guest_uid:
                raise ValueError(f"release identity runtime differs from the approved guest cluster: {phase}")

        return {
            "schema": "bedrock-core-release-runtime-proof/v1", "guest": stage["guest"], "lima_home": stage["lima_home"],
            "guest_uid": expected_guest_uid, "native_sha256": dict(capture_sha256),
        }

    return frames, replay


def core_release_identity_replay(bundle, *, expected_binding, expected_k0s):
    """Prepare a replay for both stages from one read of the approved archive."""
    _, replay = prepare_core_release_identity(bundle, expected_binding=expected_binding, expected_k0s=expected_k0s)
    return replay
