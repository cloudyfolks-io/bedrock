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
import base64
import hashlib
import json
import os
import re
import selectors
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone
from pathlib import Path

MAX_JSON_BYTES = 4096
MAX_TAG_BYTES = 16 * 1024
COMMAND_TIMEOUT_SECONDS = 15
PGP_BEGIN = b"-----BEGIN PGP SIGNATURE-----\n"
PGP_END = b"-----END PGP SIGNATURE-----\n"
PGP_ARMOR = re.compile(
    rb"(?:[A-Za-z0-9-]+: [^\x00\r\n]*\n)*\n"
    rb"((?:[A-Za-z0-9+/]{1,76}\n)*[A-Za-z0-9+/]{1,76}={0,2}\n)"
    rb"(?:=[A-Za-z0-9+/]{4}\n)?"
)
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


def _load_json(data, *, limit=MAX_JSON_BYTES):
    if not 0 < len(data) <= limit:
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


def _check_signer(verified_signer, allowed_signers):
    allowed_signers = tuple(allowed_signers)
    if not allowed_signers or not all(_matches(FINGERPRINT, key) for key in allowed_signers):
        raise ValueError("invalid signer allowlist")
    if verified_signer not in allowed_signers:
        raise ValueError("receipt signer is not allowed")


def validate_receipt(data, *, expected, verified_receipt_sha256, verified_signer, allowed_signers):
    """Match the authenticated receipt to the caller's independently verified binding."""
    if type(data) is not bytes:
        raise ValueError("receipt must be immutable bytes")
    if (
        not _matches(SHA256, verified_receipt_sha256)
        or hashlib.sha256(data).hexdigest() != verified_receipt_sha256
    ):
        raise ValueError("receipt differs from authenticated bytes")
    _check_signer(verified_signer, allowed_signers)
    receipt = parse_receipt(data)
    _check_binding(expected)
    for field in expected:
        if receipt["binding"][field] != expected[field]:
            raise ValueError(f"receipt binding mismatch: {field}")
    return receipt


def _bounded_output(command, *, limit, env):
    deadline = time.monotonic() + COMMAND_TIMEOUT_SECONDS
    output = bytearray()
    with subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, env=env) as process:
        try:
            with selectors.DefaultSelector() as selector:
                selector.register(process.stdout, selectors.EVENT_READ)
                while selector.select(max(0, deadline - time.monotonic())):
                    chunk = os.read(process.stdout.fileno(), limit + 1 - len(output))
                    if not chunk:
                        break
                    output.extend(chunk)
                    if len(output) > limit or time.monotonic() >= deadline:
                        raise ValueError(f"{command[0]} verification exceeded its limits")
                else:
                    raise ValueError(f"{command[0]} verification timed out")
            if process.wait(timeout=max(0, deadline - time.monotonic())) != 0:
                raise ValueError(f"{command[0]} verification failed")
        except subprocess.TimeoutExpired as exc:
            raise ValueError(f"{command[0]} verification timed out") from exc
        finally:
            if process.poll() is None:
                process.kill()
    return bytes(output)


def _one_signature_packet(armor):
    match = PGP_ARMOR.fullmatch(armor)
    if not match:
        return False
    encoded = match[1].replace(b"\n", b"")
    try:
        packet = base64.b64decode(encoded, validate=True)
    except ValueError:
        return False
    if len(packet) < 2 or base64.b64encode(packet) != encoded:
        return False

    # GPG can ignore extra OpenPGP packets. Accept one definite-length signature
    # packet (tag 2), in either the legacy or current packet header format.
    header, first_length = packet[:2]
    if header in (0x88, 0x89, 0x8A):
        end = 1 + (1, 2, 4)[header & 3]
        length = int.from_bytes(packet[1:end], "big")
    elif header == 0xC2 and first_length < 192:
        end, length = 2, first_length
    elif header == 0xC2 and first_length < 224 and len(packet) >= 3:
        end, length = 3, ((first_length - 192) << 8) + packet[2] + 192
    elif header == 0xC2 and first_length == 255:
        end, length = 6, int.from_bytes(packet[2:6], "big")
    else:
        return False
    return length > 0 and len(packet) == end + length


def _primary_signer(status):
    accepted = {b"NEWSIG", b"KEY_CONSIDERED", b"SIG_ID", b"GOODSIG", b"VALIDSIG",
                b"TRUST_UNDEFINED", b"TRUST_MARGINAL", b"TRUST_FULLY", b"TRUST_ULTIMATE"}
    records = {}
    for line in status.split(b"\n"):
        if not line:
            continue
        prefix, _, body = line.partition(b" ")
        kind, _, fields = body.partition(b" ")
        if prefix != b"[GNUPG:]" or kind not in accepted:
            raise ValueError("GPG reported an invalid or unusable signature")
        records.setdefault(kind, []).append(fields)
    if any(len(records.get(kind, ())) != 1 for kind in (b"NEWSIG", b"GOODSIG", b"VALIDSIG")):
        raise ValueError("expected exactly one valid GPG signature")
    valid = records[b"VALIDSIG"][0].decode("ascii").split()
    if len(valid) != 10 or valid[8] != "00" or not _matches(FINGERPRINT, valid[9]):
        raise ValueError("expected a binary GPG signature and a primary fingerprint")
    return valid[9]


def verify_detached_signature(data, signature, *, keyring, allowed_signers):
    if (
        len(signature) > MAX_TAG_BYTES or not signature.startswith(PGP_BEGIN)
        or not signature.endswith(PGP_END)
        or not _one_signature_packet(signature[len(PGP_BEGIN):-len(PGP_END)])
    ):
        raise ValueError("expected one detached GPG signature")
    with tempfile.TemporaryDirectory() as temp:
        scratch = Path(temp)
        signed = scratch / "signed"
        signed.write_bytes(data)
        sig = scratch / "signature"
        sig.write_bytes(signature)
        ring = scratch / "trusted.gpg"
        shutil.copyfile(keyring, ring)
        status = _bounded_output(
            ["gpg", "--no-options", "--homedir", temp, "--batch", "--no-tty", "--no-autostart", "--disable-dirmngr",
             "--no-default-keyring",
             "--keyring", str(ring), "--no-auto-key-retrieve", "--no-auto-key-import", "--auto-key-locate", "local",
             "--weak-digest", "SHA1", "--status-fd", "1", "--verify", str(sig), str(signed)],
            limit=16 * 1024, env={**os.environ, "LC_ALL": "C"},
        )
    signer = _primary_signer(status)
    _check_signer(signer, allowed_signers)
    return signer


def verify_smoke_tag(repo, *, ref, tag_oid, source_sha, keyring, allowed_signers):
    """Return (exact JSON bytes, SHA-256, primary signer) from a GPG-signed Git tag."""
    _, message, digest, signer = verify_smoke_tag_object(
        repo, ref=ref, tag_oid=tag_oid, source_sha=source_sha, keyring=keyring, allowed_signers=allowed_signers,
    )
    return message, digest, signer


def verify_smoke_tag_object(repo, *, ref, tag_oid, source_sha, keyring, allowed_signers):
    """Return the exact authenticated tag object along with its receipt and signer.

    The caller binds the direct object ID to the intended ref and independently
    admits the source commit. The local SHA-1 store must have both objects.
    No refs are resolved or updated. Use current trusted signer keys.
    """
    _check_tag_object_binding(ref, tag_oid, source_sha)
    git = ["git", "--no-replace-objects", "--no-lazy-fetch", "-C", os.fspath(repo)]
    git_env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    if _bounded_output([*git, "rev-parse", "--show-object-format"], limit=32, env=git_env) != b"sha1\n":
        raise ValueError("expected a SHA-1 Git object store")
    raw = _bounded_output([*git, "cat-file", "tag", tag_oid], limit=MAX_TAG_BYTES, env=git_env)
    if _bounded_output([*git, "cat-file", "-t", source_sha], limit=32, env=git_env) != b"commit\n":
        raise ValueError("expected a direct Git commit target")
    return verify_smoke_tag_bytes(
        raw, ref=ref, tag_oid=tag_oid, source_sha=source_sha, keyring=keyring, allowed_signers=allowed_signers,
        hash_tag=lambda path: _bounded_output(
            [*git, "hash-object", "-t", "tag", "--no-filters", "--", str(path)], limit=64, env=git_env,
        ),
    )


def _check_tag_object_binding(ref, tag_oid, source_sha):
    tag = ref.removeprefix("refs/tags/")
    if tag == ref or not _matches(TAG, tag):
        raise ValueError("expected a Bedrock version tag ref")
    _check_tag(tag)
    if not _matches(STRING_FIELDS["source_sha"], tag_oid) or not _matches(STRING_FIELDS["source_sha"], source_sha):
        raise ValueError("expected full Git tag and commit object IDs")
    return tag


def verify_smoke_tag_bytes(raw, *, ref, tag_oid, source_sha, keyring, allowed_signers, hash_tag):
    """Authenticate exact tag bytes against an independently admitted commit and Git hasher."""
    tag = _check_tag_object_binding(ref, tag_oid, source_sha)
    if type(raw) is not bytes or not 0 < len(raw) <= MAX_TAG_BYTES:
        raise ValueError("invalid annotated tag object size")
    headers, sep, body = raw.partition(b"\n\n")
    lines = headers.split(b"\n")
    expected_headers = [f"object {source_sha}".encode("ascii"), b"type commit", f"tag {tag}".encode("ascii")]
    if not sep or len(lines) != 4 or lines[:3] != expected_headers or not lines[3].startswith(b"tagger "):
        raise ValueError("tag headers do not match the expected commit and ref")
    message, marker, signature_tail = body.partition(PGP_BEGIN)
    if (
        not marker or not message.endswith(b"\n") or len(message) > MAX_JSON_BYTES
        or not signature_tail.endswith(PGP_END)
        or not _one_signature_packet(signature_tail[:-len(PGP_END)])
    ):
        raise ValueError("expected one terminal GPG signature after the bounded JSON message")
    signature = marker + signature_tail

    with tempfile.TemporaryDirectory() as temp:
        scratch = Path(temp)
        tag_object = scratch / "tag-object"
        tag_object.write_bytes(raw)
        if hash_tag(tag_object) != tag_oid.encode("ascii") + b"\n":
            raise ValueError("local Git tag object does not match the requested object ID")
    signer = verify_detached_signature(raw[:-len(signature)], signature, keyring=keyring, allowed_signers=allowed_signers)
    binding = parse_receipt(message)["binding"]
    if binding["tag"] != tag or binding["source_sha"] != source_sha:
        raise ValueError("signed receipt does not match its tag and commit")
    return raw, message, hashlib.sha256(message).hexdigest(), signer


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
    links to a run; the successful reusable CI aggregate must precede its
    release job. The single attempt-specific upload and matching upload step
    window correlate the artifact to that job. GitHub timestamps allow equal
    seconds. Keep tag/signer, attestation and checksum signatures, and
    downloaded byte verification separate.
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
    qualified_jobs = []
    for name in ("qualification / test", "release"):
        matches = [job for job in jobs if isinstance(job, dict) and job.get("name") == name]
        if len(matches) != 1:
            raise ValueError(f"expected one GitHub {name} job in the exact attempt")
        _match_github(matches[0], {"run_id": binding["run_id"], **head, **exact_attempt}, f"{name} job")
        qualified_jobs.append(matches[0])
    qualification, release_job = qualified_jobs
    steps = release_job.get("steps")
    if not isinstance(steps, list):
        raise ValueError("missing GitHub release job steps array")
    staging_steps = []
    for name in ("Sign the offline staging attestation", "Run actions/upload-artifact@v7",
                 "Record staged artifact identity"):
        matches = [step for step in steps if isinstance(step, dict) and step.get("name") == name]
        if len(matches) != 1:
            raise ValueError(f"expected one GitHub staging step: {name}")
        _match_github(matches[0], {"status": "completed", "conclusion": "success"}, name)
        staging_steps.append(matches[0])
    sign, upload, record = staging_steps

    _match_github(
        artifact, {
            "id": binding["artifact_id"], "name": f"offline-assets-{binding['run_attempt']}",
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
        _github_time(attempt, "run_started_at") <= _github_time(qualification, "started_at")
        <= _github_time(qualification, "completed_at") <= _github_time(release_job, "started_at")
        <= _github_time(sign, "started_at") <= _github_time(sign, "completed_at")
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
