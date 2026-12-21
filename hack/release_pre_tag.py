"""Offline pre-tag checks for an independent verifier. No executable entry point."""

import base64
import hashlib
import json
import os
import stat
import tempfile
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path

from release_offline_staging import MAX_ZIP_SIZE
from release_promotion import (
    CI_LOG_LIMIT, FINGERPRINTS, KEYRING, SOURCE_FINGERPRINTS, SOURCE_KEYRING, SourceReads,
    admitted_binding, commit_id, staged_attempt, trusted_keys, verify_protected_source,
    verify_source_approval, verify_staged_payload,
)
from release_smoke_receipt import _bounded_output, _github_time, _require_fields, _unique, verify_smoke_tag_bytes
from release_stage_assets import private_scratch

EVIDENCE_LIMIT = 16 * 1024**2
ROOT_LIMIT = 1024**2
UNIX_EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)
SECOND = timedelta(seconds=1)


@dataclass(frozen=True)
class PreTagTrust:
    """Pins supplied by the independent verifier's protected configuration."""

    source_sha: str
    policy_objects: Path
    git_executable: Path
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


def policy_reader(objects, scratch, *, git_executable):
    """Read a verifier-owned SHA-1 object database through a private config-free view."""
    if not git_executable.is_absolute() or git_executable.resolve(strict=True) != git_executable:
        raise ValueError("pinned Git executable must be a canonical absolute path")
    tool = git_executable.stat()
    if (
        not stat.S_ISREG(tool.st_mode) or tool.st_uid not in (0, os.geteuid())
        or tool.st_mode & 0o022 or not os.access(git_executable, os.X_OK)
    ):
        raise ValueError("pinned Git executable must be a protected executable file")
    if not objects.is_absolute() or objects.resolve(strict=True) != objects:
        raise ValueError("policy object store must be a canonical absolute path")
    info = objects.stat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid not in (0, os.geteuid()) or info.st_mode & 0o022:
        raise ValueError("policy object store must be verifier-controlled")
    if any(os.path.lexists(objects / "info" / filename) for filename in ("alternates", "http-alternates")):
        raise ValueError("policy object store must not use alternates")

    # Ignore the candidate cwd and every repository, user and system config.
    view = scratch / "policy.git"
    (view / "refs").mkdir(parents=True)
    (view / "objects").mkdir()
    (view / "HEAD").write_text("ref: refs/heads/unused\n", encoding="ascii")
    (view / "config").write_text("[core]\n\tbare = true\n\trepositoryformatversion = 0\n", encoding="ascii")
    env = {
        "LC_ALL": "C", "HOME": str(scratch), "XDG_CONFIG_HOME": str(scratch),
        "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.devnull,
        "GIT_OBJECT_DIRECTORY": str(objects), "GIT_TERMINAL_PROMPT": "0",
    }

    def read_git(*args):
        return _bounded_output(
            (str(git_executable), "--no-replace-objects", "--no-lazy-fetch", f"--git-dir={view}", *args),
            limit=ROOT_LIMIT, env=env,
        )

    return read_git


def _pre_tag_inputs(*, ref, tag_oid, tag_bytes, scratch, trust, read_api, read_log):
    source = commit_id(trust.source_sha)
    commit_id(tag_oid)
    if set(trust.smoke_signers) & set(trust.source_signers):
        raise ValueError("source approval and smoke receipt require separate authorities")
    read_git = policy_reader(trust.policy_objects, scratch, git_executable=trust.git_executable)
    observed_jobs = set()

    def checked_api(endpoint, *args):
        if args not in ((), ("--paginate", "--slurp")):
            raise ValueError("unsupported GitHub evidence read")
        response = read_api(endpoint, *args)
        if args:
            _check_job_pages(response, observed_jobs)
        return response

    reads = SourceReads(read_git, checked_api, read_log)
    if read_git("cat-file", "-t", source) != b"commit\n":
        raise ValueError("policy source must be a direct commit")
    commit = scratch / "policy-commit"
    commit.write_bytes(read_git("cat-file", "commit", source))
    if read_git("hash-object", "-t", "commit", "--no-filters", "--", str(commit)) != source.encode("ascii") + b"\n":
        raise ValueError("policy commit bytes do not match the pinned source")
    policy_tree = commit_id(read_git("rev-parse", f"{source}^{{tree}}").strip().decode("ascii"))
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
    if policy_tree != approved["ci_tree_sha"]:
        raise ValueError("policy tree does not match the admitted source tree")
    tag, receipt, digest, signer = verify_smoke_tag_bytes(
        tag_bytes, ref=ref, tag_oid=tag_oid, source_sha=source,
        keyring=scratch / Path(KEYRING).name, allowed_signers=trust.smoke_signers,
        hash_tag=lambda path: read_git("hash-object", "-t", "tag", "--no-filters", "--", str(path)),
    )
    claimed = admitted_binding(receipt, read_git=read_git)
    _, artifact, provenance = staged_attempt(claimed, main, read_api=checked_api)
    return artifact, provenance, approved, claimed, tag, receipt, digest, signer


def _check_job_pages(pages, observed_jobs):
    if not isinstance(pages, list) or not pages or any(
        not isinstance(page, dict) or not isinstance(page.get("jobs"), list) for page in pages
    ):
        raise ValueError("invalid GitHub evidence job pages")
    count = sum(len(page["jobs"]) for page in pages)
    for page in pages:
        if type(page.get("total_count")) is not int or page["total_count"] != count:
            raise ValueError("incomplete GitHub evidence job pages")
        for job in page["jobs"]:
            job_id = job.get("id") if isinstance(job, dict) else None
            if type(job_id) is not int or job_id <= 0:
                raise ValueError("invalid GitHub evidence job ID")
            if job_id in observed_jobs:
                raise ValueError("duplicate GitHub evidence job ID")
            observed_jobs.add(job_id)


def _approval_expiry(deadline, artifact):
    return (min(deadline, _github_time(artifact, "expires_at")) - UNIX_EPOCH) // SECOND


def capture_pre_tag_evidence(*, ref, tag_oid, tag_bytes, scratch_parent, trust, get_json, get_ci_log):
    """Collect schema-1 evidence for offline replay. This never authorizes a tag write.

    The trusted launcher injects a GET-only transport fixed to GitHub and Bedrock.
    `get_json` receives a relative endpoint and `paginate`; it returns raw JSON
    bytes, with all job pages slurped into an array when paginating. `get_ci_log`
    receives the verified source-tree job ID and returns raw log bytes. Both
    readers must enforce the supplied byte limit and absolute deadline.
    Only the trusted launcher may pin the returned bytes for replay.
    """
    started_at = datetime.now(timezone.utc)
    deadline = trust.evidence_expires_at
    if deadline.utcoffset() is None or started_at >= deadline:
        raise ValueError("pre-tag evidence capture deadline is invalid or expired")
    remaining = EVIDENCE_LIMIT
    api = {}
    ci_job = {}

    def bounded_read(get, *args, limit, **kwargs):
        nonlocal remaining
        if datetime.now(timezone.utc) >= deadline:
            raise ValueError("pre-tag evidence capture deadline expired")
        limit = min(remaining, limit)
        if limit <= 0:
            raise ValueError("GitHub evidence exceeds the capture budget")
        raw = get(*args, limit=limit, deadline=deadline, **kwargs)
        if datetime.now(timezone.utc) >= deadline:
            raise ValueError("pre-tag evidence capture deadline expired")
        if type(raw) is not bytes or not 0 < len(raw) <= limit:
            raise ValueError("invalid GitHub evidence response size or type")
        remaining -= len(raw)
        return raw

    def read_api(endpoint, *args):
        if endpoint not in api:
            raw = bounded_read(get_json, endpoint, paginate=bool(args), limit=EVIDENCE_LIMIT)
            api[endpoint] = json.loads(raw.decode("utf-8"), object_pairs_hook=_unique)
        return api[endpoint]

    def read_log(job_id):
        if ci_job:
            raise ValueError("expected one source-tree job log")
        raw = bounded_read(get_ci_log, job_id, limit=CI_LOG_LIMIT)
        ci_job.update(id=job_id, log=base64.b64encode(raw).decode("ascii"))
        return raw

    with tempfile.TemporaryDirectory(prefix="bedrock-pre-tag.", dir=private_scratch(scratch_parent)) as temp:
        artifact, *_ = _pre_tag_inputs(
            ref=ref, tag_oid=tag_oid, tag_bytes=tag_bytes, scratch=Path(temp), trust=trust,
            read_api=read_api, read_log=read_log,
        )
    if not ci_job:
        raise ValueError("missing GitHub source-tree job log")
    evidence = json.dumps(
        {"schema": 1, "observed_at": started_at.isoformat(), "api": api, "ci_job": ci_job},
        separators=(",", ":"), ensure_ascii=False, allow_nan=False,
    ).encode("utf-8")
    if len(evidence) > EVIDENCE_LIMIT:
        raise ValueError("GitHub evidence exceeds the capture budget")
    now = datetime.now(timezone.utc)
    if now < started_at:
        raise ValueError("pre-tag evidence capture clock moved backward")
    if now >= UNIX_EPOCH + _approval_expiry(deadline, artifact) * SECOND:
        raise ValueError("pre-tag evidence or staged artifact expired before capture return")
    return evidence


def verify_pre_tag(*, ref, tag_oid, tag_bytes, archive, scratch_parent, evidence, sigstore_root, trust):
    """Return one exact broker frame after verifying a local tag and stage ZIP.

    A trusted launcher supplies `trust`, including the digest and expiry of
    evidence collected by its independent GitHub reader. Never derive these
    pins from the tag request or an unauthenticated evidence file. Deploy the
    tools and policy object store outside the candidate checkout, with network
    denied. Pin an absolute Git executable in protected configuration. The
    verifier must control the tool, the store's objects and their parent paths.
    Only raw tag bytes enter from the candidate. There is no caller-facing CLI,
    socket or write credential here.

    The v2 frame binds these exact bytes to the earlier authenticated evidence
    or artifact expiry, rounded down to a Unix second. Only the trusted verifier
    UID may deliver it. The broker checks that deadline at dispatch. No
    launcher or socket delivery is implemented here.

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

    with tempfile.TemporaryDirectory(prefix="bedrock-pre-tag.", dir=private_scratch(scratch_parent)) as temp:
        scratch = Path(temp)
        artifact, provenance, approved, claimed, tag, receipt, digest, signer = _pre_tag_inputs(
            ref=ref, tag_oid=tag_oid, tag_bytes=tag_bytes, scratch=scratch, trust=trust,
            read_api=read_api, read_log=read_log,
        )
        size = artifact.get("size_in_bytes")
        if type(size) is not int or not 0 < size <= MAX_ZIP_SIZE or archive.stat().st_size != size:
            raise ValueError("local stage ZIP does not match the pinned artifact size")

        root = scratch / "sigstore-trusted-root.json"
        root.write_bytes(sigstore_root)
        verify_staged_payload(
            archive, scratch, claimed=claimed, approved=approved, provenance=provenance, trusted_root=root,
            receipt=receipt, digest=digest, signer=signer, fingerprints=trust.smoke_signers,
        )
        not_after = _approval_expiry(deadline, artifact)
        header = f"bedrock-tag-approval/v2\n{ref}\n{source}\n{tag_oid}\n{not_after}\n".encode("ascii")
        frame = header + tag
    if datetime.now(timezone.utc) >= UNIX_EPOCH + not_after * SECOND:
        raise ValueError("pre-tag evidence or staged artifact expired before approval return")
    return frame
