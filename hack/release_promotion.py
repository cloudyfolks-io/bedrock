#!/usr/bin/env python3
"""Read-only gate for the Bedrock tag job. Only verified assets leave scratch."""

import json
import os
import re
import shutil
import subprocess
import tarfile
import tempfile
import zipfile
from pathlib import Path, PurePosixPath

from release_smoke_receipt import (
    FABRIC_REF, FINGERPRINT, RELEASE_WORKFLOW, REPOSITORY, STRING_FIELDS, TAG,
    _bounded_output, _check_tag, _match_github, _unique, parse_receipt, validate_receipt,
    verify_smoke_tag, verify_stage_provenance,
)
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, SUMS, _sums, verify_assets

TRUST = "release/trust"
KEYRING = f"{TRUST}/promotion.gpg"
FINGERPRINTS = f"{TRUST}/promotion-fingerprints.txt"
REVIEWED_GATE = (
    RELEASE_WORKFLOW, "hack/release_promotion.py", "hack/release_smoke_receipt.py",
    "hack/release_stage_assets.py", KEYRING, FINGERPRINTS,
)
FABRIC = "ghcr.io/cloudyfolks-io/fabric"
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

    try:
        keyring_bytes = git("show", f"{source}:{KEYRING}")
        fingerprints = git("show", f"{source}:{FINGERPRINTS}").decode("ascii").splitlines()
    except ValueError as exc:
        raise ValueError(f"reviewed promotion keyring and fingerprint files are required in {TRUST}/") from exc
    if not keyring_bytes or not fingerprints or any(not re.fullmatch(FINGERPRINT, key) for key in fingerprints):
        raise ValueError("reviewed promotion keyring or primary fingerprints are invalid")
    keyring = scratch / "promotion.gpg"
    keyring.write_bytes(keyring_bytes)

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
    return main, receipt, digest, signer, fingerprints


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


def yaml_mapping(raw):
    with tempfile.NamedTemporaryFile() as source:
        source.write(raw)
        source.flush()
        data = _bounded_output(("yq", "-o=json", ".", source.name), limit=METADATA_LIMIT, env=os.environ)
    value = json.loads(data, object_pairs_hook=_unique)
    if not isinstance(value, dict):
        raise ValueError("expected a release metadata mapping")
    return value


def approved_fabric(source):
    values = yaml_mapping(git("show", f"{source}:release/values/fabric.yaml"))["global"]
    image = values["images"]["fabric"]
    ref = f'{values["registry"]["address"]}/{image["repository"]}:{image["tag"]}'
    if not FABRIC_REF.fullmatch(ref):
        raise ValueError("committed Fabric image must be pinned by tag and index")
    return ref


def bundle_metadata(stream):
    fields = {"bundle.yaml", "release/release.yaml", "release/images.txt"}
    metadata = {}
    with tarfile.open(fileobj=stream, mode="r|", bufsize=CHUNK_SIZE) as archive:
        for member in archive:
            name = PurePosixPath(member.name)
            if str(name) != member.name or name.is_absolute() or ".." in name.parts:
                raise ValueError("invalid bundle entry path")
            if not (member.isfile() or member.isdir()):
                raise ValueError("invalid bundle entry type")
            if member.name not in fields:
                continue
            if member.name in metadata or not member.isfile() or not 0 < member.size <= METADATA_LIMIT:
                raise ValueError(f"duplicate or invalid embedded {member.name}")
            with archive.extractfile(member) as payload:
                metadata[member.name] = payload.read()
    if metadata.keys() != fields:
        raise ValueError("bundle metadata is missing")
    return metadata


def verify_bundle(directory, binding, fabric):
    version = binding["tag"]
    index = binding["bedrock_index"]
    bedrock = f"ghcr.io/{REPOSITORY}:{version}@{index}"
    prefix = f"bedrock-{version}"
    bundle = f"{prefix}-bundle-amd64.tar.zst"
    parts = sorted(directory.glob(f"{bundle}.part[0-9][0-9]"))
    with subprocess.Popen(("cat", *parts), stdout=subprocess.PIPE) as joined:
        with subprocess.Popen(("zstd", "-dc"), stdin=joined.stdout, stdout=subprocess.PIPE) as decoded:
            joined.stdout.close()
            metadata = bundle_metadata(decoded.stdout)
            while decoded.stdout.read(CHUNK_SIZE):
                pass
        if decoded.returncode != 0 or joined.wait() != 0:
            raise ValueError("could not decode the staged bundle")

    offline = yaml_mapping(metadata["bundle.yaml"])
    release = yaml_mapping(metadata["release/release.yaml"])
    _match_github(offline, {"version": version, "arch": "amd64", "image": bedrock, "imageDigest": index}, "bundle metadata")
    _match_github(release, {"version": version, "image": bedrock}, "embedded release metadata")
    packed = offline["images"]
    for ref in (bedrock, fabric):
        repository, digest = ref.split(":", 1)[0], ref.split("@")[1]
        images = [entry for entry in packed if re.split(r"[:@]", entry["ref"], maxsplit=1)[0] == repository]
        if len(images) != 1 or images[0]["ref"] != ref or images[0]["digest"] != digest:
            raise ValueError(f"bundle image metadata does not match {repository}")
    for inventory in (release["images"], metadata["release/images.txt"].decode("ascii").splitlines()):
        if [ref for ref in inventory if re.split(r"[:@]", ref, maxsplit=1)[0] == FABRIC] != [fabric]:
            raise ValueError("embedded release inventory does not match the committed Fabric image")
    fabric_version = FABRIC_REF.fullmatch(fabric)[1].removeprefix("v")
    components = [component["version"] for component in release["components"] if component["name"] == "fabric"]
    if components != [fabric_version]:
        raise ValueError("embedded Fabric component version differs from the committed image tag")
    binaries = {arch: f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")}
    sums = _sums(directory / SUMS, [*binaries.values(), bundle])
    if release["bedrockChecksums"] != {arch: sums[name] for arch, name in binaries.items()}:
        raise ValueError("embedded Bedrock binary checksums differ from staged assets")


def verify_promotion(env, scratch):
    main, receipt, digest, signer, fingerprints = admission(env, scratch)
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
    return directory, claimed["bedrock_index"]


if __name__ == "__main__":
    scratch = Path(tempfile.mkdtemp(prefix="bedrock-promotion.", dir=os.environ["RUNNER_TEMP"]))
    try:
        directory, index = verify_promotion(os.environ, scratch)
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
            print(f"asset-dir={directory}\ndigest={index}", file=output)
    except (
        OSError, KeyError, TypeError, ValueError, tarfile.TarError,
        zipfile.BadZipFile, subprocess.CalledProcessError,
    ) as exc:
        shutil.rmtree(scratch)
        raise SystemExit(f"promotion rejected: {exc}") from exc
