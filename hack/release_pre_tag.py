"""Offline pre-tag checks for an independent verifier. No executable entry point."""

import base64
import hashlib
import json
import tempfile
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

from release_offline_staging import MAX_ZIP_SIZE
from release_promotion import (
    FINGERPRINTS, KEYRING, SOURCE_FINGERPRINTS, SOURCE_KEYRING, SourceReads,
    admitted_binding, commit_id, git, staged_attempt, trusted_keys, verify_protected_source,
    verify_source_approval, verify_staged_payload,
)
from release_smoke_receipt import _github_time, _require_fields, _unique, verify_smoke_tag_object
from release_stage_assets import private_scratch

EVIDENCE_LIMIT = 16 * 1024**2
ROOT_LIMIT = 1024**2


@dataclass(frozen=True)
class PreTagTrust:
    """Pins supplied by the independent verifier's protected configuration."""

    source_sha: str
    source_approval: str
    evidence_digest: str
    evidence_expires_at: datetime
    smoke_keyring_digest: str
    smoke_signers: tuple[str, ...]
    source_keyring_digest: str
    source_signers: tuple[str, ...]
    sigstore_root_digest: str


def check_pinned_bytes(raw, expected, limit, label):
    if type(raw) is not bytes or not 0 < len(raw) <= limit:
        raise ValueError(f"invalid {label} size")
    if f"sha256:{hashlib.sha256(raw).hexdigest()}" != expected:
        raise ValueError(f"{label} does not match independently pinned bytes")


def verify_pre_tag(repo, *, ref, tag_oid, archive, scratch_parent, evidence, sigstore_root, trust):
    """Return one exact broker frame after verifying a local tag and stage ZIP.

    A trusted launcher supplies `trust`, including the digest and expiry of
    evidence collected by its independent GitHub reader. Never derive these
    pins from the tag request or an unauthenticated evidence file. Run this
    code and its tools from a pinned installation with network denied. There
    is no caller-facing CLI, socket or write credential here. Verify anew for
    each handoff; the frame is not a reusable approval token.

    Evidence is exact UTF-8 JSON: schema=1, observed_at, api (relative GitHub
    endpoints mapped to complete responses, including slurped job pages), and
    ci_job (id and base64 log bytes). The archived stage ZIP stays unchanged.
    """
    source = commit_id(trust.source_sha)
    commit_id(tag_oid)
    check_pinned_bytes(evidence, trust.evidence_digest, EVIDENCE_LIMIT, "GitHub evidence")
    check_pinned_bytes(sigstore_root, trust.sigstore_root_digest, ROOT_LIMIT, "Sigstore root")
    recorded = json.loads(evidence, object_pairs_hook=_unique)
    _require_fields(recorded, ("schema", "observed_at", "api", "ci_job"), "pre-tag evidence")
    if type(recorded["schema"]) is not int or recorded["schema"] != 1:
        raise ValueError("unsupported pre-tag evidence schema")
    if not isinstance(recorded["api"], dict):
        raise ValueError("pre-tag evidence requires an endpoint map")
    _require_fields(recorded["ci_job"], ("id", "log"), "pre-tag CI evidence")
    if type(recorded["ci_job"]["id"]) is not int:
        raise ValueError("pre-tag evidence requires a CI job ID")
    deadline = trust.evidence_expires_at
    if deadline.utcoffset() is None or not _github_time(recorded, "observed_at") <= datetime.now(timezone.utc) < deadline:
        raise ValueError("pre-tag evidence is stale or future-dated")

    def read_api(endpoint, *args):
        if endpoint not in recorded["api"]:
            raise ValueError(f"missing pinned GitHub evidence for {endpoint}")
        return recorded["api"][endpoint]

    def read_log(job_id):
        ci = recorded["ci_job"]
        if job_id != ci["id"]:
            raise ValueError("missing pinned log for the approved CI job")
        return base64.b64decode(ci["log"], validate=True)

    def read_git(*args):
        return git(*args, repo=repo)

    reads = SourceReads(read_git, read_api, read_log)
    if set(trust.smoke_signers) & set(trust.source_signers):
        raise ValueError("source approval and smoke receipt require separate authorities")
    with tempfile.TemporaryDirectory(prefix="bedrock-pre-tag.", dir=private_scratch(scratch_parent)) as temp:
        scratch = Path(temp)
        for ring, names, expected_digest, expected_signers in (
            (KEYRING, FINGERPRINTS, trust.smoke_keyring_digest, trust.smoke_signers),
            (SOURCE_KEYRING, SOURCE_FINGERPRINTS, trust.source_keyring_digest, trust.source_signers),
        ):
            local_ring, signers = trusted_keys(source, scratch, ring, names, read_git=read_git)
            check_pinned_bytes(local_ring.read_bytes(), expected_digest, ROOT_LIMIT, ring)
            if tuple(signers) != expected_signers:
                raise ValueError(f"{names} do not match independently pinned fingerprints")

        main = verify_protected_source(source, reads=reads)
        approved = verify_source_approval(
            trust.source_approval, source=source, keyring=scratch / Path(SOURCE_KEYRING).name,
            fingerprints=trust.source_signers, reads=reads,
        )
        tag, receipt, digest, signer = verify_smoke_tag_object(
            repo, ref=ref, tag_oid=tag_oid, source_sha=source,
            keyring=scratch / Path(KEYRING).name, allowed_signers=trust.smoke_signers,
        )
        claimed = admitted_binding(receipt, read_git=read_git)
        _, artifact, provenance = staged_attempt(claimed, main, read_api=read_api)
        size = artifact.get("size_in_bytes")
        if type(size) is not int or not 0 < size <= MAX_ZIP_SIZE or archive.stat().st_size != size:
            raise ValueError("local stage ZIP does not match the pinned artifact size")

        root = scratch / "sigstore-trusted-root.json"
        root.write_bytes(sigstore_root)
        verify_staged_payload(
            archive, scratch, claimed=claimed, approved=approved, provenance=provenance, trusted_root=root,
            receipt=receipt, digest=digest, signer=signer, fingerprints=trust.smoke_signers,
        )
        if datetime.now(timezone.utc) >= min(deadline, _github_time(artifact, "expires_at")):
            raise ValueError("pre-tag evidence or staged artifact expired during verification")
        header = f"bedrock-tag-approval/v1\n{ref}\n{source}\n{tag_oid}\n".encode("ascii")
        return header + tag
