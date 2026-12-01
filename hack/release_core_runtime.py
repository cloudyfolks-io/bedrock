"""Replay fresh-core release identity from native captures made by the protected host.

The protected adapter must run the approved e2e-upgrade-exact-guest.sh
with --fresh-runtime <absolute-input-dir> <frame-sha256> through the
owned shell with label release-identity-<phase>. Run SQLite after deploy
and after restore; run tenant workloads after the workload checks.
Provision core-runtime-inputs.json (at most 4096 bytes) in the private
read-only input mount. The frame uses schema
bedrock-core-release-runtime-inputs/v1, the nonce, binding_sha256, guest,
lima_home, stage and phase from the protected attempt, and target set
to the image graph returned by fresh_bundle_image_graph. Pass the digest
of those approved bytes independently of the mount.

The adapter needs the installed k0s kubectl wrapper and local CRI.
Retain only stdout in the native log; keep diagnostics on stderr. Pin the
kube-system UID independently and retain hashes of each owned command's
original log and exit records outside the evidence directory. Never take
these pins from a stage summary or the collector's JSON. The runner must
stop and reap on cancellation or overflow. This verifier has no guest
access or authority to qualify the full stage.
"""

import hashlib

from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity, _json_bytes, fresh_bundle_image_graph
from release_grouped_smoke import StageRun
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, OBJECT_ID, RUNTIME_LIMIT, check_runtime_images, clean_guest_command_exit,
)
from release_smoke_receipt import _matches, _require_fields


SCHEMA = "bedrock-core-release-runtime/v1"
PHASES = {"fresh_install_sqlite": ("deployed", "restored"), "tenant_workloads": ("completed",)}


def core_release_identity_replay(bundle, *, expected_binding, expected_k0s):
    """Prepare a replay for both stages from one read of the approved archive."""
    binding = dict(expected_binding)
    images = fresh_bundle_image_graph(bundle, expected_binding=binding, expected_k0s=expected_k0s)

    def replay(run, *, expected_guest_uid, records, capture_sha256):
        if (not isinstance(run, StageRun) or run.stage not in PHASES
                or run.checks != CORE_STAGE_CHECKS[run.stage] or not _matches(OBJECT_ID, expected_guest_uid)):
            raise ValueError("release identity requires an approved core stage and guest UID")
        identity = _attempt_identity(binding, run.nonce)
        if run.binding_sha256 != identity["binding_sha256"]:
            raise ValueError("core release identity differs from the approved artifact")
        guest = {"guest": run.guest.name, "lima_home": str(run.guest.lima_home)}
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
            expected = {"schema": SCHEMA, **identity, **guest, "stage": run.stage, "phase": phase}
            _require_fields(native, (*expected, "observations"), "native release identity record")
            if any(native[key] != value for key, value in expected.items()):
                raise ValueError(f"release identity capture differs from the approved run: {phase}")
            if check_runtime_images(native["observations"], {phase: images}) != expected_guest_uid:
                raise ValueError(f"release identity runtime differs from the approved guest cluster: {phase}")

        return {
            "schema": "bedrock-core-release-runtime-proof/v1", **guest,
            "guest_uid": expected_guest_uid, "native_sha256": dict(capture_sha256),
        }

    return replay
