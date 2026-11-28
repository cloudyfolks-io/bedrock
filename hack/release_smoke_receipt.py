#!/usr/bin/env python3
"""Validate the JSON body of an authenticated Bedrock smoke receipt.

The caller verifies the annotated tag signature and target. Derive the receipt
hash and primary fingerprint from that verification. Build the expected binding
from the tag, qualified run/attempt metadata, and independently verified image
and asset bytes. Parsing alone only provides coordinates for read-only lookups.
The trusted signer attests the desktop results and evidence hashes after build.
The stage evidence lives outside the staged build artifact.
"""

import argparse
import hashlib
import json
import os
import re
import stat
import sys
from datetime import datetime, timezone

MAX_JSON_BYTES = 4096
REPOSITORY = "cloudyfolks-io/bedrock"
RELEASE_WORKFLOW = ".github/workflows/release.yml"
TAG = r"v[0-9][0-9A-Za-z_.-]{0,126}"
SHA256 = r"(?!0{64}$)[0-9a-f]{64}"
INDEX = "sha256:" + SHA256
FINGERPRINT = r"(?:[0-9A-F]{40}|[0-9A-F]{64})"
FABRIC_REF = re.compile(r"ghcr\.io/cloudyfolks-io/fabric:(" + TAG + ")@" + INDEX)
STRING_FIELDS = {
    "repository": re.escape(REPOSITORY),
    "tag": TAG,
    "source_sha": r"(?!0{40}$)[0-9a-f]{40}",
    "bedrock_index": INDEX,
    "fabric_ref": FABRIC_REF,
    "bundle_sha256": SHA256,
    "sha256sums_sha256": SHA256,
    "artifact_digest": INDEX,
}
ID_FIELDS = ("run_id", "run_attempt", "artifact_id")
STAGES = ("forward", "fresh_install_sqlite", "databases", "teardown")


def _unique(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("duplicate JSON field")
    return result


def _load_json(data):
    if not 0 < len(data) <= MAX_JSON_BYTES:
        raise ValueError("JSON size out of range")
    try:
        return json.loads(data.decode("utf-8"), object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError, RecursionError) as exc:
        raise ValueError("invalid UTF-8 JSON") from exc


def _require_fields(value, fields, name):
    if not isinstance(value, dict) or value.keys() != set(fields):
        raise ValueError(f"unexpected fields in {name}")


def _matches(pattern, value):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


def _check_tag(tag):
    if ".." in tag or tag.endswith((".", ".lock")):
        raise ValueError("invalid release tag")


def _check_binding(binding):
    _require_fields(binding, (*STRING_FIELDS, *ID_FIELDS), "release binding")
    for field, pattern in STRING_FIELDS.items():
        if not _matches(pattern, binding[field]):
            raise ValueError(f"invalid {field}")
    _check_tag(binding["tag"])
    _check_tag(FABRIC_REF.fullmatch(binding["fabric_ref"])[1])
    for field in ID_FIELDS:
        value = binding[field]
        if type(value) is not int or not 0 < value < 2**63:
            raise ValueError(f"invalid {field}")


def parse_receipt(data):
    """Parse a schema-v1 receipt; the Fabric tag and index share one OCI reference."""
    receipt = _load_json(data)
    _require_fields(receipt, ("schema", "binding", "stages"), "receipt")
    if type(receipt["schema"]) is not int or receipt["schema"] != 1:
        raise ValueError("unsupported receipt schema")
    _check_binding(receipt["binding"])
    _require_fields(receipt["stages"], STAGES, "stages")
    for name, stage in receipt["stages"].items():
        _require_fields(stage, ("result", "evidence_sha256"), name)
        if stage["result"] != "pass" or not _matches(SHA256, stage["evidence_sha256"]):
            raise ValueError(f"missing passing evidence for {name}")
    return receipt


def validate_receipt(data, *, expected, verified_receipt_sha256, verified_signer, allowed_signers):
    """Match the authenticated receipt to the caller's independently verified binding."""
    if type(data) is not bytes:
        raise ValueError("receipt must be immutable bytes")
    if (
        not _matches(SHA256, verified_receipt_sha256)
        or hashlib.sha256(data).hexdigest() != verified_receipt_sha256
    ):
        raise ValueError("receipt differs from authenticated bytes")
    allowed_signers = tuple(allowed_signers)
    if not allowed_signers or not all(_matches(FINGERPRINT, key) for key in allowed_signers):
        raise ValueError("invalid signer allowlist")
    if verified_signer not in allowed_signers:
        raise ValueError("receipt signer is not allowed")
    receipt = parse_receipt(data)
    _check_binding(expected)
    for field in expected:
        if receipt["binding"][field] != expected[field]:
            raise ValueError(f"receipt binding mismatch: {field}")
    return receipt


def _match_github(value, fields, label):
    if not isinstance(value, dict):
        raise ValueError(f"missing GitHub {label} object")
    for key, expected in fields.items():
        observed = value.get(key)
        if type(observed) is not type(expected) or observed != expected:
            raise ValueError(f"GitHub {label}.{key} mismatch")


def _github_time(value, key):
    stamp = value.get(key)
    if isinstance(stamp, str):
        try:
            timestamp = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
            if timestamp.utcoffset() is not None:
                return timestamp
        except ValueError:
            pass
    raise ValueError(f"invalid GitHub timestamp: {key}")


def verify_stage_provenance(binding, *, repository, main, attempt, jobs, artifact, now=None):
    """Return only the GitHub-backed portion of the expected receipt binding.

    The caller must fetch fresh, trusted GitHub REST responses from the receipt's
    repository: GET the repo, /branches/main, /actions/runs/{id}/attempts/{n},
    its /jobs (paginate and combine the jobs arrays), and /actions/artifacts/{id}.
    Do not use artifact contents, summary text, or response URLs as inputs.

    The API gives the dispatch's head branch/SHA and current branch protection,
    not the dispatch's full ref, inputs, or historical rules. The caller must
    admit the source commit on protected main with the reviewed prepare gate,
    which checks the full ref and protection at staging. Artifact metadata
    links to a run; the reviewed workflow's single attempt-specific upload and
    the matching upload step window correlate it to the release job. GitHub
    timestamps allow equal seconds. Keep tag/signer, image and checksum
    signatures, and downloaded byte verification separate.
    """
    _check_binding(binding)
    _match_github(repository, {"full_name": binding["repository"], "default_branch": "main"}, "repository")
    repository_id = repository.get("id")
    if type(repository_id) is not int or not 0 < repository_id < 2**63:
        raise ValueError("invalid GitHub repository.id")
    _match_github(main, {"name": "main", "protected": True}, "branch")

    head = {"head_branch": "main", "head_sha": binding["source_sha"]}
    run = {"id": binding["run_id"], **head}
    exact_attempt = {"run_attempt": binding["run_attempt"], "status": "completed", "conclusion": "success"}
    _match_github(
        attempt, {**run, **exact_attempt, "event": "workflow_dispatch", "path": RELEASE_WORKFLOW}, "attempt",
    )
    for key in ("repository", "head_repository"):
        _match_github(attempt.get(key), {"id": repository_id, "full_name": binding["repository"]}, f"attempt.{key}")

    if not isinstance(jobs, list):
        raise ValueError("missing GitHub attempt jobs array")
    release_jobs = [job for job in jobs if isinstance(job, dict) and job.get("name") == "release"]
    if len(release_jobs) != 1:
        raise ValueError("expected one GitHub release job in the exact attempt")
    release_job = release_jobs[0]
    _match_github(release_job, {"run_id": binding["run_id"], **head, **exact_attempt}, "release job")
    steps = release_job.get("steps")
    if not isinstance(steps, list):
        raise ValueError("missing GitHub release job steps array")
    staging_steps = []
    for name in ("Run actions/upload-artifact@v7", "Record staged artifact identity"):
        matches = [step for step in steps if isinstance(step, dict) and step.get("name") == name]
        if len(matches) != 1:
            raise ValueError(f"expected one GitHub staging step: {name}")
        _match_github(matches[0], {"status": "completed", "conclusion": "success"}, name)
        staging_steps.append(matches[0])
    upload, record = staging_steps

    _match_github(
        artifact, {
            "id": binding["artifact_id"], "name": f"assets-{binding['run_attempt']}",
            "digest": binding["artifact_digest"], "expired": False,
        }, "artifact",
    )
    _match_github(
        artifact.get("workflow_run"), {**run, "repository_id": repository_id, "head_repository_id": repository_id},
        "artifact.workflow_run",
    )
    now = datetime.now(timezone.utc) if now is None else now
    created = _github_time(artifact, "created_at")
    if not (
        _github_time(attempt, "run_started_at") <= _github_time(release_job, "started_at")
        <= _github_time(upload, "started_at") <= created <= _github_time(upload, "completed_at")
        <= _github_time(record, "started_at") <= _github_time(record, "completed_at")
        <= _github_time(release_job, "completed_at") <= _github_time(attempt, "updated_at") <= now
    ):
        raise ValueError("GitHub artifact creation is outside the exact attempt's staging window")
    if now >= _github_time(artifact, "expires_at"):
        raise ValueError("GitHub artifact is expired")
    return {
        "repository": repository["full_name"],
        "source_sha": attempt["head_sha"],
        "run_id": attempt["id"],
        "run_attempt": attempt["run_attempt"],
        "artifact_id": artifact["id"],
        "artifact_digest": artifact["digest"],
    }


def _read_json_file(path):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            raise ValueError("JSON input must be a regular file")
        return handle.read(MAX_JSON_BYTES + 1)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--receipt", required=True, help="JSON body extracted from the verified tag")
    parser.add_argument("--expected-binding", required=True, help="independently verified release binding as JSON")
    parser.add_argument("--verified-receipt-sha256", required=True, help="hash of the authenticated JSON bytes")
    parser.add_argument("--verified-signer", required=True, help="primary fingerprint from signature verification")
    parser.add_argument("--allow-signer", required=True, action="append", help="trusted primary fingerprint; repeatable")
    args = parser.parse_args()
    try:
        receipt = validate_receipt(
            _read_json_file(args.receipt),
            expected=_load_json(args.expected_binding.encode("utf-8")),
            verified_receipt_sha256=args.verified_receipt_sha256,
            verified_signer=args.verified_signer,
            allowed_signers=args.allow_signer,
        )
    except (OSError, ValueError) as exc:
        parser.exit(1, f"smoke receipt rejected: {exc}\n")
    print(json.dumps(receipt, sort_keys=True))


if __name__ == "__main__":
    main()
