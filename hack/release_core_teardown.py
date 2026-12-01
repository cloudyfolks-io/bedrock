"""Replay signed core guest teardown from the protected runner's native records."""

import hashlib

from release_core_evidence import (
    CORE_STAGE_CHECKS, CORE_TEARDOWN_CHECKS, NONCE, _attempt_identity, _check_batch_teardown,
    _checked_leaf, _checked_summary, _json_bytes,
)
from release_grouped_smoke import StageGuest
from release_smoke_forward import FORWARD_NATIVE_TEARDOWN, native_teardown_proof
from release_smoke_guest import LIMA_ROOT
from release_smoke_receipt import SHA256, _matches, _require_fields, verify_detached_signature


DISK_TEARDOWN_FILES = ("guest-cleanup.json", "host-after-delete.json", "host-after-removal.json")


def _exact(value, expected):
    return value == expected and all(type(value[key]) is type(item) for key, item in expected.items())


def core_guest_teardown_observations(stage, guest, native, *, nonce, binding_sha256):
    """Derive check observations from retained bytes; this has no signing authority."""
    if (stage not in CORE_STAGE_CHECKS or not isinstance(guest, StageGuest)
            or not _matches(r"br-[0-9a-f]{16}", guest.name)
            or guest.lima_home != LIMA_ROOT / f"brup.{guest.name[3:]}"
            or not _matches(NONCE, nonce) or not _matches(SHA256, binding_sha256)):
        raise ValueError("invalid core guest teardown pins")
    if stage == "forward":
        _require_fields(native, (FORWARD_NATIVE_TEARDOWN,), "native forward teardown files")
        return native_teardown_proof(native[FORWARD_NATIVE_TEARDOWN], nonce=nonce, binding_sha256=binding_sha256,
                                     guest=guest.name, lima_home=guest.lima_home)

    _require_fields(native, DISK_TEARDOWN_FILES, "native disk guest teardown files")
    inventory = {"owned_processes": [], "owned_mounts": []}
    exits = {"delete_exit": 0, "disk_delete_exit": 0}
    identity = {"guest": guest.name, "lima_home": str(guest.lima_home)}
    expected = {
        "guest-cleanup.json": {
            "schema": "bedrock-guest-cleanup/v1", **identity, **inventory, **exits, "guest_absent": True,
            "owned_disks": [], "lima_home_absent": True, "list_exit": 0,
        },
        "host-after-delete.json": {
            **exits, "guest_absent": True, "disks_absent": True, "host": inventory,
            "errors": [], "reap_unconfirmed": False, "unexpected_home_entries": [],
        },
        "host-after-removal.json": inventory,
    }
    for name in DISK_TEARDOWN_FILES:
        if not _exact(_json_bytes(native[name]), expected[name]):
            raise ValueError(f"{stage} native guest teardown incomplete or mismatched: {name}")
    proof = {
        **identity, "schema": "bedrock-core-disk-teardown-proof/v1",
        "native_sha256": {name: hashlib.sha256(raw).hexdigest() for name, raw in native.items()},
    }
    return {
        "guest_absent": {**proof, "guest_absent": True, "delete_exit": 0, "list_exit": 0},
        "disks_absent": {**proof, "owned_disks": [], "disk_delete_exit": 0},
        "private_home_absent": {**proof, "lima_home_absent": True, "owned_mounts": []},
        "processes_absent": {**proof, "owned_processes": []},
    }


def replay_core_guest_teardown(aggregate, signature, *, expected_binding, expected_nonce, expected_teardown_sha256,
                               keyring, allowed_signers, guests, summaries, leaves, native):
    """Replay all runner guest cleanups against a signed aggregate from the core index.

    The protected caller independently pins the run's distinct, newly allocated
    guest identities, expected aggregate digest, and trusted collector keyring.
    Sign only after the runner has torn down the exact owned guests. Non-forward
    records have no native nonce: capture them from the owned evidence directory
    via the host's pinned descriptor and bind their exact bytes in the check leaves.
    Verify handoff removal and lock reacquisition on the host before signing;
    this replay cannot independently observe either or authorize publication.
    """
    identity = _attempt_identity(expected_binding, expected_nonce)
    if type(signature) is not bytes:
        raise ValueError("core teardown signature must be immutable bytes")
    for value, label in ((guests, "approved guests"), (summaries, "teardown summaries"),
                         (leaves, "teardown leaves"), (native, "native teardown records")):
        _require_fields(value, CORE_STAGE_CHECKS, f"core {label}")
    stage_digests, checks = {}, {}
    for stage, summary in summaries.items():
        stage_digests[stage], checks[stage] = _checked_summary(
            summary, identity=identity, stage=stage, checks=CORE_TEARDOWN_CHECKS,
        )
    _check_batch_teardown(aggregate, identity=identity, stage_digests=stage_digests, digest=expected_teardown_sha256)
    verify_detached_signature(aggregate, signature, keyring=keyring, allowed_signers=allowed_signers)

    names = set()
    for stage, guest in guests.items():
        observations = core_guest_teardown_observations(stage, guest, native[stage], **identity)
        if guest.name in names:
            raise ValueError("core stages must use distinct approved guests")
        names.add(guest.name)
        _require_fields(leaves[stage], CORE_TEARDOWN_CHECKS, f"{stage} teardown leaves")
        for check, want in observations.items():
            observed = _checked_leaf(leaves[stage][check], identity=identity, stage=stage, check=check,
                                     digest=checks[stage][check])
            if not _exact(observed, want):
                raise ValueError(f"{stage} {check} differs from native guest teardown")
