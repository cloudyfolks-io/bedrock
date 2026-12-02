"""Offline integrity checks for a fresh-install-only core release evidence index.

An index binds retained stage summaries to one exact artifact and smoke attempt.
It is not a promotion receipt: these checks do not replay native observations
or authorize signing. Active tag admission still accepts only its schema-1
grouped smoke receipt, which includes databases.
Regional adoption requires separate qualification and is not an upgrade source.
"""

import hashlib
import json

from release_smoke_forward import PRODUCTS, bundle_metadata, release_identity
from release_smoke_receipt import MAX_JSON_BYTES, REPOSITORY, SHA256, _check_binding, _load_json, _matches, _require_fields


CORE_EVIDENCE_SCHEMA = "bedrock-core-release-evidence/v2"
CORE_PROFILE = "fresh-install-only"
CORE_STAGE_CHECKS = {
    "fresh_install_sqlite": (
        "release_identity", "panel_login", "streaming", "ceph_osd", "managed_etcd",
        "cold_boot", "konnectivity", "worker_continuity",
    ),
    "tenant_workloads": ("release_identity", "tenant_vm", "tenant_container", "vm_storage", "container_storage"),
}
CORE_TEARDOWN_CHECKS = ("guest_absent", "disks_absent", "private_home_absent", "processes_absent")
NONCE = r"[0-9a-f]{32}"


def _json_bytes(raw, *, limit=MAX_JSON_BYTES):
    if type(raw) is not bytes:
        raise ValueError("core evidence must be immutable bytes")
    return _load_json(raw, limit=limit)


def _attempt_identity(binding, nonce):
    _check_binding(binding)
    if not _matches(NONCE, nonce):
        raise ValueError("invalid expected core attempt nonce")
    binding_bytes = json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()
    return {"nonce": nonce, "binding_sha256": hashlib.sha256(binding_bytes).hexdigest()}


def _checked_summary(raw, *, identity, stage, checks):
    record = _json_bytes(raw)
    _require_fields(record, (*identity, "stage", "result", "checks"), "core stage summary")
    if any(record[key] != value for key, value in identity.items()) or (
        record["stage"], record["result"]
    ) != (stage, "pass"):
        raise ValueError(f"core stage summary does not match the passing attempt: {stage}")
    _require_fields(record["checks"], checks, f"core {stage} checks")
    if not all(_matches(SHA256, digest) for digest in record["checks"].values()):
        raise ValueError(f"invalid core check digest: {stage}")
    return hashlib.sha256(raw).hexdigest(), record["checks"]


def _checked_leaf(raw, *, identity, stage, check, digest, limit=MAX_JSON_BYTES):
    leaf = _json_bytes(raw, limit=limit)
    if hashlib.sha256(raw).hexdigest() != digest:
        raise ValueError(f"{check} bytes differ from the stage summary")
    _require_fields(leaf, (*identity, "stage", "check", "result", "observed"), check)
    if any(leaf[key] != value for key, value in identity.items()) or (
        leaf["stage"], leaf["check"], leaf["result"]
    ) != (stage, check, "pass"):
        raise ValueError(f"{check} leaf differs from the current attempt")
    return leaf["observed"]


def _check_batch_teardown(raw, *, identity, stage_digests, digest):
    summary = _json_bytes(raw)
    _require_fields(summary, (*identity, "stages", "locks_released"), "core batch teardown")
    if summary["locks_released"] is not True or summary != {
        **identity, "stages": stage_digests, "locks_released": True,
    }:
        raise ValueError("core batch teardown differs from the attempt or stage teardowns")
    if hashlib.sha256(raw).hexdigest() != digest:
        raise ValueError("core teardown bytes differ from index")


def check_fresh_bundle(bundle, *, expected_binding):
    """Reject upgrade sources in release metadata from the exact approved archive."""
    _fresh_bundle_metadata(bundle, expected_binding=expected_binding)


def _fresh_bundle_metadata(bundle, *, expected_binding):
    _check_binding(expected_binding)
    metadata, platforms = bundle_metadata(bundle, expected_binding["bundle_sha256"])
    _, release = metadata
    version = expected_binding["tag"]
    image = f"ghcr.io/{REPOSITORY}:{version}@{expected_binding['bedrock_index']}"
    if release.get("version") != version or release.get("image") != image:
        raise ValueError("fresh core bundle metadata differs from the verified release")
    # ReleaseSpec omits upgradeFrom when it has no entries.
    if release.get("upgradeFrom", []) != []:
        raise ValueError("fresh core bundle must not offer upgrade sources")
    return metadata, platforms


def fresh_bundle_image_graph(bundle, *, expected_binding, expected_k0s):
    """Derive both Linux/amd64 image identities from the approved fresh bundle."""
    if not isinstance(expected_k0s, str) or not expected_k0s:
        raise ValueError("fresh core bundle requires an approved k0s version")
    metadata, platforms = _fresh_bundle_metadata(bundle, expected_binding=expected_binding)
    release = release_identity(metadata, expected_binding["tag"], expected_k0s, binary_sha=None)
    if release["fabric"]["ref"] != expected_binding["fabric_ref"]:
        raise ValueError("fresh core bundle does not identify the approved Fabric image")
    return {role: release[role] | platforms[role] for role in PRODUCTS}


def check_core_evidence_index(raw, *, expected_binding, expected_nonce, bundle, stages, stage_teardowns, teardown):
    """Check summaries against independent pins and each other; replay is still required.

    The caller supplies the verified staging binding and protected slot nonce,
    the exact approved archive, and the original immutable summary bytes.
    """
    identity = _attempt_identity(expected_binding, expected_nonce)
    index = _json_bytes(raw)
    _require_fields(index, ("schema", "profile", "upgrade_sources", "binding", "nonce", "stages", "teardown_sha256"),
                    "core evidence index")
    if index["schema"] != CORE_EVIDENCE_SCHEMA:
        raise ValueError("unsupported core evidence schema")
    if index["profile"] != CORE_PROFILE or index["upgrade_sources"] != []:
        raise ValueError("core evidence requires the fresh-install-only profile with no upgrade sources")
    _check_binding(index["binding"])
    if index["binding"] != expected_binding or index["nonce"] != expected_nonce:
        raise ValueError("core evidence index differs from the verified artifact or attempt")

    _require_fields(stages, CORE_STAGE_CHECKS, "retained core stages")
    _require_fields(stage_teardowns, CORE_STAGE_CHECKS, "retained core stage teardowns")
    _require_fields(index["stages"], CORE_STAGE_CHECKS, "indexed core stages")
    teardown_digests = {}
    for stage, checks in CORE_STAGE_CHECKS.items():
        stage_digest, _ = _checked_summary(stages[stage], identity=identity, stage=stage, checks=checks)
        if stage_digest != index["stages"][stage]:
            raise ValueError(f"core stage bytes differ from index: {stage}")
        teardown_digests[stage], _ = _checked_summary(
            stage_teardowns[stage], identity=identity, stage=stage, checks=CORE_TEARDOWN_CHECKS,
        )

    _check_batch_teardown(teardown, identity=identity, stage_digests=teardown_digests, digest=index["teardown_sha256"])
    check_fresh_bundle(bundle, expected_binding=expected_binding)
