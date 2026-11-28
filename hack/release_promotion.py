#!/usr/bin/env python3
"""Read-only gate for the Bedrock tag job. Only verified assets leave scratch."""

import argparse
import base64
import json
import os
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile
from pathlib import Path

from release_bundle_contents import verify_bundle, yaml_mapping
from release_smoke_receipt import (
    FABRIC_REF, FINGERPRINT, RELEASE_WORKFLOW, REPOSITORY, STRING_FIELDS, TAG,
    _bounded_output, _check_tag, _github_time, _load_json, _match_github, _require_fields,
    _unique, parse_receipt, validate_receipt, verify_detached_signature, verify_smoke_tag,
    verify_stage_provenance,
)
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, verify_assets

TRUST = "release/trust"
KEYRING = f"{TRUST}/promotion.gpg"
FINGERPRINTS = f"{TRUST}/promotion-fingerprints.txt"
SOURCE_KEYRING = f"{TRUST}/source-approval.gpg"
SOURCE_FINGERPRINTS = f"{TRUST}/source-approval-fingerprints.txt"
CI_WORKFLOW = ".github/workflows/ci.yml"
REVIEWED_GATE = (
    RELEASE_WORKFLOW, CI_WORKFLOW, "hack/release_promotion.py", "hack/release_smoke_receipt.py",
    "hack/release_stage_assets.py", "hack/release_bundle_contents.py", "hack/release_verify_uploaded_assets.sh",
    KEYRING, FINGERPRINTS, SOURCE_KEYRING, SOURCE_FINGERPRINTS,
)
GH = ("gh", "api", "--hostname", "github.com", "--method", "GET")
API = f"repos/{REPOSITORY}"
METADATA_LIMIT = CHUNK_SIZE


def commit_id(value):
    if not isinstance(value, str) or not re.fullmatch(STRING_FIELDS["source_sha"], value):
        raise ValueError("expected a full Git object ID")
    return value


def git(*args):
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    return _bounded_output(("git", "--no-replace-objects", "--no-lazy-fetch", *args),
                           limit=METADATA_LIMIT, env=env)


def github(endpoint, *args):
    raw = _bounded_output((*GH, *args, endpoint), limit=16 * CHUNK_SIZE, env=os.environ)
    return json.loads(raw, object_pairs_hook=_unique)


def trusted_keys(source, scratch, keyring_path, fingerprints_path):
    try:
        keyring_bytes = git("show", f"{source}:{keyring_path}")
        fingerprints = git("show", f"{source}:{fingerprints_path}").decode("ascii").splitlines()
    except ValueError as exc:
        raise ValueError(f"reviewed keyring and fingerprints are required: {keyring_path}, {fingerprints_path}") from exc
    if not keyring_bytes or not fingerprints or any(not re.fullmatch(FINGERPRINT, key) for key in fingerprints):
        raise ValueError(f"invalid keyring or primary fingerprints: {keyring_path}, {fingerprints_path}")
    keyring = scratch / Path(keyring_path).name
    keyring.write_bytes(keyring_bytes)
    return keyring, fingerprints


def verify_source_approval(envelope, *, source, keyring, fingerprints):
    if not 0 < len(envelope) <= 32 * 1024:
        raise ValueError("independently signed exact-source approval is required")
    envelope = json.loads(envelope, object_pairs_hook=_unique)
    _require_fields(envelope, ("document", "signature"), "source approval envelope")
    document = base64.b64decode(envelope["document"], validate=True)
    signature = base64.b64decode(envelope["signature"], validate=True)
    approved = _load_json(document)
    ids = ("pull_request", "review_id", "reviewer_id")
    _require_fields(approved, ("schema", "repository", "source_sha", "pr_head_sha", *ids), "source approval")
    _match_github(approved, {"schema": 1, "repository": REPOSITORY, "source_sha": source}, "signed approval")
    head = commit_id(approved["pr_head_sha"])
    if any(type(approved[key]) is not int or not 0 < approved[key] < 2**63 for key in ids):
        raise ValueError("invalid source approval PR or review IDs")
    verify_detached_signature(document, signature, keyring=keyring, allowed_signers=fingerprints)

    commit = github(f"{API}/git/commits/{source}")
    _match_github(commit, {"sha": source}, "signed source")
    _match_github(commit["verification"], {"verified": True, "reason": "valid"}, "source signature")
    number = approved["pull_request"]
    pr = github(f"{API}/pulls/{number}")
    _match_github(pr, {"number": number, "state": "closed", "merged": True, "merge_commit_sha": source}, "merged PR")
    _match_github(pr["base"], {"ref": "main"}, "PR base")
    _match_github(pr["base"]["repo"], {"full_name": REPOSITORY}, "PR base repository")
    _match_github(pr["head"], {"sha": head}, "reviewed PR head")
    review_id = approved["review_id"]
    review = github(f"{API}/pulls/{number}/reviews/{review_id}")
    _match_github(review, {"id": review_id, "state": "APPROVED", "commit_id": head}, "PR review")
    _match_github(review["user"], {"id": approved["reviewer_id"]}, "PR reviewer")
    if pr["user"]["id"] == review["user"]["id"] or _github_time(review, "submitted_at") > _github_time(pr, "merged_at"):
        raise ValueError("PR approval must precede merge and come from an independent reviewer")


def admission(env, scratch):
    ref = env["GITHUB_REF"]
    tag = env["GITHUB_REF_NAME"]
    source = commit_id(env["GITHUB_WORKFLOW_SHA"])
    if (
        env["GITHUB_EVENT_NAME"] != "push" or env["GITHUB_REPOSITORY"] != REPOSITORY
        or env["GITHUB_REF_PROTECTED"] != "true" or ref != f"refs/tags/{tag}"
        or env["GITHUB_WORKFLOW_REF"] != f"{REPOSITORY}/{RELEASE_WORKFLOW}@{ref}"
        or not re.fullmatch(TAG, tag)
    ):
        raise ValueError("promotion requires the release workflow on a protected Bedrock version tag")
    _check_tag(tag)
    if git("rev-parse", "HEAD").strip().decode("ascii") != source:
        raise ValueError("promotion checkout differs from the workflow commit")

    keyring, fingerprints = trusted_keys(source, scratch, KEYRING, FINGERPRINTS)
    source_keyring, source_signers = trusted_keys(source, scratch, SOURCE_KEYRING, SOURCE_FINGERPRINTS)
    if set(fingerprints) & set(source_signers):
        raise ValueError("source approval and smoke receipt require separate authorities")

    main = github(f"{API}/branches/main")
    _match_github(main, {"name": "main", "protected": True}, "branch")
    tip = commit_id(main["commit"]["sha"])
    compare = github(f"{API}/compare/{source}...{tip}?per_page=1")
    if (compare["status"] not in ("ahead", "identical")
            or compare["base_commit"]["sha"] != source or compare["merge_base_commit"]["sha"] != source):
        raise ValueError("promotion source is not an ancestor of protected main")
    for path in REVIEWED_GATE:
        reviewed = github(f"{API}/contents/{path}?ref={tip}")
        blob = git("rev-parse", f"{source}:{path}").strip().decode("ascii")
        _match_github(reviewed, {"type": "file", "path": path, "sha": blob}, f"current main {path}")
    verify_source_approval(
        env.get("BEDROCK_RELEASE_SOURCE_APPROVAL", ""), source=source, keyring=source_keyring, fingerprints=source_signers,
    )

    tag_ref = github(f"{API}/git/ref/tags/{tag}")
    _match_github(tag_ref, {"ref": ref}, "tag ref")
    tag_oid = commit_id(tag_ref["object"]["sha"])
    if (
        tag_ref["object"]["type"] != "tag" or env["GITHUB_SHA"] not in (source, tag_oid)
        or git("rev-parse", "--verify", ref).strip().decode("ascii") != tag_oid
    ):
        raise ValueError("promotion requires the exact annotated tag object from GitHub")
    receipt, digest, signer = verify_smoke_tag(
        Path.cwd(), ref=ref, tag_oid=tag_oid, source_sha=source, keyring=keyring, allowed_signers=fingerprints,
    )
    return tag_oid, main, receipt, digest, signer, fingerprints


def download_artifact(endpoint, path, size):
    if type(size) is not int or size <= 0:
        raise ValueError("staged artifact size is missing or invalid")
    if shutil.disk_usage(path.parent).free < size + DISK_RESERVE:
        raise ValueError("insufficient disk space to download the staged ZIP")
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "wb") as output, subprocess.Popen((*GH, endpoint), stdout=subprocess.PIPE) as download:
        try:
            remaining = size
            while chunk := download.stdout.read(min(CHUNK_SIZE, remaining + 1)):
                if len(chunk) > remaining:
                    raise ValueError("staged ZIP exceeds the Actions artifact size")
                output.write(chunk)
                remaining -= len(chunk)
            if download.wait() != 0 or remaining:
                raise ValueError("staged ZIP download failed or differs from the Actions artifact size")
        finally:
            if download.poll() is None:
                download.kill()


def approved_fabric(source):
    values = yaml_mapping(git("show", f"{source}:release/values/fabric.yaml"))["global"]
    image = values["images"]["fabric"]
    ref = f'{values["registry"]["address"]}/{image["repository"]}:{image["tag"]}'
    if not FABRIC_REF.fullmatch(ref):
        raise ValueError("committed Fabric image must be pinned by tag and index")
    return ref


def verify_promotion(env, scratch):
    tag_oid, main, receipt, digest, signer, fingerprints = admission(env, scratch)
    claimed = parse_receipt(receipt)["binding"]
    version = claimed["tag"]
    fabric = approved_fabric(claimed["source_sha"])
    if fabric != claimed["fabric_ref"]:
        raise ValueError("signed receipt Fabric image differs from committed values")

    attempt = f"{API}/actions/runs/{claimed['run_id']}/attempts/{claimed['run_attempt']}"
    artifact = f"{API}/actions/artifacts/{claimed['artifact_id']}"
    try:
        metadata = github(artifact)
        pages = github(f"{attempt}/jobs?per_page=100", "--paginate", "--slurp")
        provenance = verify_stage_provenance(
            claimed, repository=github(API), main=main, attempt=github(attempt),
            jobs=[job for page in pages for job in page["jobs"]], artifact=metadata,
        )
    except (KeyError, TypeError, ValueError) as exc:
        raise ValueError(f"staging input rejected: {exc}") from exc

    archive = scratch / "actions.zip"
    download_artifact(f"{artifact}/zip", archive, metadata["size_in_bytes"])
    assets = verify_assets(
        archive, out_parent=scratch, version=version, source_sha=provenance["source_sha"],
        artifact_digest=provenance["artifact_digest"], bedrock_index=claimed["bedrock_index"],
    )
    archive.unlink()
    directory = Path(assets["asset_directory"])
    verify_bundle(directory, claimed, fabric)
    validate_receipt(
        receipt, expected={"tag": version, "fabric_ref": fabric, **provenance, **assets["binding"]},
        verified_receipt_sha256=digest, verified_signer=signer, allowed_signers=fingerprints,
    )
    return tag_oid, directory, claimed["bedrock_index"]


def recheck_tag(env, scratch, expected_oid):
    tag_oid, *_ = admission(env, scratch)
    if tag_oid != commit_id(expected_oid):
        raise ValueError("live tag object differs from the originally verified tag")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--recheck-tag", action="store_true", help="recheck the originally verified ref and policy")
    args = parser.parse_args()
    scratch = Path(tempfile.mkdtemp(prefix="bedrock-promotion.", dir=os.environ["RUNNER_TEMP"]))
    try:
        if args.recheck_tag:
            recheck_tag(os.environ, scratch, os.environ["VERIFIED_TAG_OID"])
            shutil.rmtree(scratch)
        else:
            tag_oid, directory, index = verify_promotion(os.environ, scratch)
            with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
                print(f"tag-oid={tag_oid}\nasset-dir={directory}\ndigest={index}", file=output)
    except (
        OSError, KeyError, TypeError, ValueError, tarfile.TarError,
        zipfile.BadZipFile, subprocess.CalledProcessError,
    ) as exc:
        shutil.rmtree(scratch)
        raise SystemExit(f"promotion rejected: {exc}") from exc
