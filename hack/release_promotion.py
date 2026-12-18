#!/usr/bin/env python3
"""Read-only gate for the Bedrock tag job. Only verified assets leave scratch."""

import argparse
import base64
import hashlib
import json
import os
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
from typing import Callable

from release_bundle_contents import yaml_mapping
from release_offline_staging import MAX_ZIP_SIZE, TRUSTED_ROOT, verify_offline_staging
from release_smoke_receipt import (
    FABRIC_REF, FINGERPRINT, INDEX, RELEASE_WORKFLOW, REPOSITORY, STRING_FIELDS, TAG,
    _bounded_output, _check_tag, _github_time, _load_json, _match_github, _require_fields,
    _unique, parse_receipt, validate_receipt, verify_detached_signature, verify_smoke_tag,
    verify_stage_provenance,
)
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE

TRUST = "release/trust"
KEYRING = f"{TRUST}/promotion.gpg"
FINGERPRINTS = f"{TRUST}/promotion-fingerprints.txt"
SOURCE_KEYRING = f"{TRUST}/source-approval.gpg"
SOURCE_FINGERPRINTS = f"{TRUST}/source-approval-fingerprints.txt"
CI_WORKFLOW = ".github/workflows/ci.yml"
CI_APP_ID = 15368
CI_LOG_LIMIT = 512 * 1024
CI_RECEIPT_LINE = re.compile(
    rb"^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z) BEDROCK_CI_SOURCE_TREE_V1 (\{[^\r\n]*\})\r?$",
    re.MULTILINE,
)
REVIEWED_GATE = (
    RELEASE_WORKFLOW, CI_WORKFLOW, "hack/release_promotion.py", "hack/release_smoke_receipt.py",
    "hack/release_stage_assets.py", "hack/release_bundle_contents.py", "hack/release_verify_uploaded_assets.sh",
    "hack/release_offline_staging.py", "hack/release_stage_oci.py",
    KEYRING, FINGERPRINTS, SOURCE_KEYRING, SOURCE_FINGERPRINTS,
)
GH = ("gh", "api", "--hostname", "github.com", "--method", "GET")
API = f"repos/{REPOSITORY}"
METADATA_LIMIT = CHUNK_SIZE


def commit_id(value):
    if not isinstance(value, str) or not re.fullmatch(STRING_FIELDS["source_sha"], value):
        raise ValueError("expected a full Git object ID")
    return value


def git(*args, repo=None):
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    directory = ("-C", os.fspath(repo)) if repo is not None else ()
    return _bounded_output(("git", "--no-replace-objects", "--no-lazy-fetch", *directory, *args),
                           limit=METADATA_LIMIT, env=env)


def github(endpoint, *args):
    raw = _bounded_output((*GH, *args, endpoint), limit=16 * CHUNK_SIZE, env=os.environ)
    return json.loads(raw, object_pairs_hook=_unique)


@dataclass(frozen=True)
class SourceReads:
    git: Callable[..., bytes]
    api: Callable[..., object]
    job_log: Callable[[int], bytes]


def hosted_source_reads():
    return SourceReads(git, github, read_ci_log)


def trusted_keys(source, scratch, keyring_path, fingerprints_path, *, read_git=None):
    if read_git is None:
        read_git = git
    try:
        keyring_bytes = read_git("show", f"{source}:{keyring_path}")
        fingerprints = read_git("show", f"{source}:{fingerprints_path}").decode("ascii").splitlines()
    except ValueError as exc:
        raise ValueError(f"reviewed keyring and fingerprints are required: {keyring_path}, {fingerprints_path}") from exc
    if not keyring_bytes or not fingerprints or any(not re.fullmatch(FINGERPRINT, key) for key in fingerprints):
        raise ValueError(f"invalid keyring or primary fingerprints: {keyring_path}, {fingerprints_path}")
    keyring = scratch / Path(keyring_path).name
    keyring.write_bytes(keyring_bytes)
    return keyring, fingerprints


def verify_source_approval(envelope, *, source, keyring, fingerprints, reads=None):
    if reads is None:
        reads = hosted_source_reads()
    if not 0 < len(envelope) <= 32 * 1024:
        raise ValueError("independently signed exact-source approval is required")
    envelope = json.loads(envelope, object_pairs_hook=_unique)
    _require_fields(envelope, ("document", "signature"), "source approval envelope")
    document = base64.b64decode(envelope["document"], validate=True)
    signature = base64.b64decode(envelope["signature"], validate=True)
    approved = _load_json(document)
    ids = ("pull_request", "review_id", "reviewer_id", "ci_run_id", "ci_attempt", "ci_workflow_id",
           "ci_check_run_id", "ci_source_job_id")
    pins = ("fabric_verifier_digest", "k0s_airgap_digest", "ci_workflow_digest", "ci_receipt_digest")
    commits = ("pr_head_sha", "ci_base_sha", "ci_checkout_sha", "ci_tree_sha")
    _require_fields(approved, ("schema", "repository", "source_sha", "k0s_version", *commits, *ids, *pins),
                    "source approval")
    _match_github(approved, {"schema": 3, "repository": REPOSITORY, "source_sha": source}, "signed approval")
    for name in commits:
        commit_id(approved[name])
    head = approved["pr_head_sha"]
    if any(type(approved[key]) is not int or not 0 < approved[key] < 2**63 for key in ids):
        raise ValueError("invalid source approval PR or review IDs")
    if any(not isinstance(approved[key], str) or not re.fullmatch(INDEX, approved[key]) for key in pins):
        raise ValueError("approved CI evidence, Fabric verifier and k0s airgap digests are required")
    verify_detached_signature(document, signature, keyring=keyring, allowed_signers=fingerprints)
    config = yaml_mapping(reads.git("show", f"{source}:release/components.yaml"))
    if not isinstance(approved["k0s_version"], str) or not approved["k0s_version"] or config["k0sVersion"] != approved["k0s_version"]:
        raise ValueError("approved k0s airgap version differs from committed release configuration")

    commit = reads.api(f"{API}/git/commits/{source}")
    _match_github(commit, {"sha": source}, "signed source")
    _match_github(commit["verification"], {"verified": True, "reason": "valid"}, "source signature")
    _match_github(commit["tree"], {"sha": approved["ci_tree_sha"]}, "signed source tree")
    number = approved["pull_request"]
    pr = reads.api(f"{API}/pulls/{number}")
    _match_github(pr, {"number": number, "state": "closed", "merged": True, "merge_commit_sha": source}, "merged PR")
    _match_github(pr["base"], {"ref": "main"}, "PR base")
    _match_github(pr["base"]["repo"], {"full_name": REPOSITORY}, "PR base repository")
    _match_github(pr["head"], {"sha": head}, "reviewed PR head")
    review_id = approved["review_id"]
    review = reads.api(f"{API}/pulls/{number}/reviews/{review_id}")
    _match_github(review, {"id": review_id, "state": "APPROVED", "commit_id": head}, "PR review")
    _match_github(review["user"], {"id": approved["reviewer_id"]}, "PR reviewer")
    if pr["user"]["id"] == review["user"]["id"] or _github_time(review, "submitted_at") > _github_time(pr, "merged_at"):
        raise ValueError("PR approval must precede merge and come from an independent reviewer")
    verify_pr_ci(approved, pr, reads=reads)
    return approved


def read_ci_log(job_id):
    path = f"{API}/actions/jobs/{job_id}/logs"
    # GitHub job logs can contain ANSI escapes. Consume them only in the bounded parser.
    try:
        return _bounded_output((*GH, "--allow-escape-sequences", path), limit=CI_LOG_LIMIT, env=os.environ)
    except ValueError as exc:
        raise ValueError("CI job log unavailable; requires gh api --allow-escape-sequences and a bounded log") from exc


def verify_ci_receipt(approved, source_job, step, *, read_job_log):
    logs = read_job_log(source_job["id"])
    if type(logs) is not bytes or len(logs) > CI_LOG_LIMIT:
        raise ValueError("CI job log exceeds the receipt parser limit")
    receipts = CI_RECEIPT_LINE.findall(logs)
    if len(receipts) != 1:
        raise ValueError("exactly one GitHub CI merge checkout receipt is required")
    (stamp, raw), = receipts
    emitted_at = datetime.fromisoformat(stamp.decode("ascii").replace("Z", "+00:00")).replace(microsecond=0)
    if not _github_time(step, "started_at") <= emitted_at <= _github_time(step, "completed_at"):
        raise ValueError("CI merge checkout receipt was emitted outside its evidence step")
    if f"sha256:{hashlib.sha256(raw).hexdigest()}" != approved["ci_receipt_digest"]:
        raise ValueError("CI merge checkout receipt digest differs from the independent approval")
    receipt = _load_json(raw)
    expected = {
        "schema": 1, "repository": REPOSITORY, "ref": f"refs/pull/{approved['pull_request']}/merge",
        "run_id": approved["ci_run_id"], "attempt": approved["ci_attempt"],
        "checkout_sha": approved["ci_checkout_sha"], "tree_sha": approved["ci_tree_sha"],
        "base_sha": approved["ci_base_sha"], "head_sha": approved["pr_head_sha"],
        "workflow_digest": approved["ci_workflow_digest"],
    }
    _require_fields(receipt, expected, "CI merge checkout receipt")
    _match_github(receipt, expected, "CI merge checkout receipt")


def verify_pr_ci(approved, pr, *, reads=None):
    if reads is None:
        reads = hosted_source_reads()
    workflow = approved["ci_workflow_id"]
    run_id = approved["ci_run_id"]
    number = approved["pull_request"]
    head = approved["pr_head_sha"]
    base = approved["ci_base_sha"]
    checkout = approved["ci_checkout_sha"]
    check_id = approved["ci_check_run_id"]
    attempt_path = f"{API}/actions/runs/{run_id}/attempts/{approved['ci_attempt']}"
    workflow_info = reads.api(f"{API}/actions/workflows/{workflow}")
    _match_github(workflow_info, {"id": workflow, "path": CI_WORKFLOW}, "qualified workflow")
    reviewed_blob = reads.git("rev-parse", f"{approved['source_sha']}:{CI_WORKFLOW}").strip().decode("ascii")
    reviewed_bytes = reads.git("show", f"{approved['source_sha']}:{CI_WORKFLOW}")
    if f"sha256:{hashlib.sha256(reviewed_bytes).hexdigest()}" != approved["ci_workflow_digest"]:
        raise ValueError("CI workflow digest differs from the independent approval")
    for ref in (head, checkout):
        qualified = reads.api(f"{API}/contents/{CI_WORKFLOW}?ref={ref}")
        _match_github(qualified, {"path": CI_WORKFLOW, "type": "file", "sha": reviewed_blob}, "qualified PR workflow blob")
    merge = reads.api(f"{API}/git/commits/{checkout}")
    _match_github(merge, {"sha": checkout}, "qualified merge checkout")
    _match_github(merge["tree"], {"sha": approved["ci_tree_sha"]}, "qualified merge tree")
    if [parent["sha"] for parent in merge["parents"]] != [base, head]:
        raise ValueError("qualified merge checkout does not have the approved base/head parents")
    attempt = reads.api(attempt_path)
    success = {"status": "completed", "conclusion": "success"}
    _match_github(attempt, {
        **success, "id": run_id, "run_attempt": approved["ci_attempt"], "event": "pull_request",
        "path": CI_WORKFLOW, "workflow_id": workflow, "head_sha": head,
    }, "qualified PR attempt")
    _match_github(attempt["repository"], {"full_name": REPOSITORY}, "qualified workflow repository")
    repository_id = pr["base"]["repo"]["id"]
    _match_github(attempt["repository"], {"id": repository_id}, "qualified workflow repository ID")
    associated = attempt.get("pull_requests")
    if not isinstance(associated, list) or len(associated) > 1:
        raise ValueError("invalid PR association list in qualified workflow attempt")
    # GitHub may clear this list after merge. The exact PR receipt is mandatory either way.
    if associated:
        entry, = associated
        _match_github(entry, {"number": number}, "qualified PR association")
        _match_github(entry["head"], {"sha": head}, "qualified PR head")
        _match_github(entry["base"], {"ref": "main", "sha": base}, "qualified PR base")
        _match_github(entry["base"]["repo"], {"id": repository_id}, "qualified PR base repository")

    check = reads.api(f"{API}/check-runs/{check_id}")
    _match_github(check, {**success, "id": check_id, "name": "test", "head_sha": head}, "required PR check")
    _match_github(check["app"], {"id": CI_APP_ID}, "required PR check App")
    suite = attempt["check_suite_id"]
    if type(suite) is not int or suite <= 0:
        raise ValueError("missing check suite for qualified PR attempt")
    _match_github(check["check_suite"], {"id": suite}, "required PR check suite")
    pages = reads.api(f"{attempt_path}/jobs?per_page=100", "--paginate", "--slurp")
    jobs = [job for page in pages for job in page["jobs"]]
    aggregate = [job for job in jobs if job["name"] == "test"]
    evidence_jobs = [job for job in jobs if job["name"] == "source-tree"]
    if len(aggregate) != 1 or len(evidence_jobs) != 1:
        raise ValueError("qualified PR attempt must contain one test and one source-tree job")
    job, = aggregate
    evidence, = evidence_jobs
    job_binding = {
        **success, "run_id": run_id, "run_attempt": approved["ci_attempt"], "head_sha": head,
    }
    _match_github(job, {
        **job_binding,
        "check_run_url": f"https://api.github.com/{API}/check-runs/{check_id}",
    }, "required PR test job")
    _match_github(evidence, {**job_binding, "id": approved["ci_source_job_id"]}, "PR source-tree evidence job")
    steps = [step for step in evidence["steps"] if step["name"] == "Record the qualified merge tree"]
    if len(steps) != 1:
        raise ValueError("exactly one CI merge checkout evidence step is required")
    step, = steps
    _match_github(step, success, "PR source-tree evidence step")
    merged_at = _github_time(pr, "merged_at")
    if not (
        _github_time(attempt, "run_started_at") <= _github_time(evidence, "started_at")
        <= _github_time(step, "started_at") <= _github_time(step, "completed_at")
        <= _github_time(evidence, "completed_at") <= _github_time(job, "started_at")
        <= _github_time(job, "completed_at") <= merged_at
        and _github_time(job, "started_at") <= _github_time(check, "completed_at") <= merged_at
    ):
        raise ValueError("the required PR check must have passed in the approved attempt before merge")
    verify_ci_receipt(approved, evidence, step, read_job_log=reads.job_log)


def verify_protected_source(source, *, reads):
    main = reads.api(f"{API}/branches/main")
    _match_github(main, {"name": "main", "protected": True}, "branch")
    tip = commit_id(main["commit"]["sha"])
    compare = reads.api(f"{API}/compare/{source}...{tip}?per_page=1")
    if (compare["status"] not in ("ahead", "identical")
            or compare["base_commit"]["sha"] != source or compare["merge_base_commit"]["sha"] != source):
        raise ValueError("promotion source is not an ancestor of protected main")
    for path in REVIEWED_GATE:
        reviewed = reads.api(f"{API}/contents/{path}?ref={tip}")
        blob = reads.git("rev-parse", f"{source}:{path}").strip().decode("ascii")
        _match_github(reviewed, {"type": "file", "path": path, "sha": blob}, f"current main {path}")
    return main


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

    reads = hosted_source_reads()
    main = verify_protected_source(source, reads=reads)
    approved = verify_source_approval(
        env.get("BEDROCK_RELEASE_SOURCE_APPROVAL", ""), source=source, keyring=source_keyring, fingerprints=source_signers,
        reads=reads,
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
    return tag_oid, main, receipt, digest, signer, fingerprints, approved


def download_artifact(endpoint, path, size):
    if type(size) is not int or not 0 < size <= MAX_ZIP_SIZE:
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


def approved_fabric(source, *, read_git=None):
    if read_git is None:
        read_git = git
    values = yaml_mapping(read_git("show", f"{source}:release/values/fabric.yaml"))["global"]
    image = values["images"]["fabric"]
    ref = f'{values["registry"]["address"]}/{image["repository"]}:{image["tag"]}'
    if not FABRIC_REF.fullmatch(ref):
        raise ValueError("committed Fabric image must be pinned by tag and index")
    return ref


def staged_attempt(claimed, main, *, read_api=None):
    if read_api is None:
        read_api = github
    attempt = f"{API}/actions/runs/{claimed['run_id']}/attempts/{claimed['run_attempt']}"
    artifact = f"{API}/actions/artifacts/{claimed['artifact_id']}"
    try:
        metadata = read_api(artifact)
        pages = read_api(f"{attempt}/jobs?per_page=100", "--paginate", "--slurp")
        provenance = verify_stage_provenance(
            claimed, repository=read_api(API), main=main, attempt=read_api(attempt),
            jobs=[job for page in pages for job in page["jobs"]], artifact=metadata,
        )
    except (KeyError, TypeError, ValueError) as exc:
        raise ValueError(f"staging input rejected: {exc}") from exc
    return artifact, metadata, provenance


def admitted_binding(receipt, *, read_git=None):
    claimed = parse_receipt(receipt)["binding"]
    fabric = approved_fabric(claimed["source_sha"], read_git=read_git)
    if fabric != claimed["fabric_ref"]:
        raise ValueError("signed receipt Fabric image differs from committed values")
    return claimed


def verify_staged_payload(archive, scratch, *, claimed, approved, provenance, trusted_root,
                          receipt, digest, signer, fingerprints, retain_layout=False):
    assets = verify_offline_staging(
        archive, out_parent=scratch, binding=claimed, approved=approved, trusted_root=trusted_root,
        retain_layout=retain_layout,
    )
    try:
        validate_receipt(
            receipt, expected={"tag": claimed["tag"], "fabric_ref": claimed["fabric_ref"], **provenance, **assets["binding"]},
            verified_receipt_sha256=digest, verified_signer=signer, allowed_signers=fingerprints,
        )
    except BaseException:
        shutil.rmtree(assets["asset_directory"])
        if "oci_layout" in assets:
            shutil.rmtree(assets["oci_layout"])
        raise
    return assets


def verify_promotion(env, scratch):
    tag_oid, main, receipt, digest, signer, fingerprints, approved = admission(env, scratch)
    claimed = admitted_binding(receipt)
    artifact, metadata, provenance = staged_attempt(claimed, main)
    archive = scratch / "actions.zip"
    download_artifact(f"{artifact}/zip", archive, metadata["size_in_bytes"])
    try:
        assets = verify_staged_payload(
            archive, scratch, claimed=claimed, approved=approved, provenance=provenance, trusted_root=TRUSTED_ROOT,
            receipt=receipt, digest=digest, signer=signer, fingerprints=fingerprints, retain_layout=True,
        )
        return tag_oid, assets["asset_directory"], assets["binding"]["bedrock_index"], assets["oci_layout"]
    finally:
        archive.unlink()


def write_promotion_outputs(env, scratch):
    tag_oid, directory, index, layout = verify_promotion(env, scratch)
    with open(env["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
        print(f"tag-oid={tag_oid}\nasset-dir={directory}\ndigest={index}\noci-layout={layout}", file=output)


def recheck_tag(env, scratch, expected_oid):
    tag_oid, main, receipt, *_ = admission(env, scratch)
    if tag_oid != commit_id(expected_oid):
        raise ValueError("live tag object differs from the originally verified tag")
    _, artifact, _ = staged_attempt(parse_receipt(receipt)["binding"], main)
    return int(_github_time(artifact, "expires_at").timestamp())


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--recheck-tag", action="store_true", help="recheck the original ref, policy and live staging input")
    args = parser.parse_args()
    scratch = Path(tempfile.mkdtemp(prefix="bedrock-promotion.", dir=os.environ["RUNNER_TEMP"]))
    try:
        if args.recheck_tag:
            print(recheck_tag(os.environ, scratch, os.environ["VERIFIED_TAG_OID"]))
            shutil.rmtree(scratch)
        else:
            write_promotion_outputs(os.environ, scratch)
    except (
        OSError, KeyError, TypeError, ValueError, tarfile.TarError,
        zipfile.BadZipFile, subprocess.CalledProcessError, subprocess.TimeoutExpired,
    ) as exc:
        shutil.rmtree(scratch)
        raise SystemExit(f"promotion rejected: {exc}") from exc
