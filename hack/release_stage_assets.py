#!/usr/bin/env python3
"""Verify an Actions release archive with trusted provenance and extract its assets.

The caller supplies the source and ZIP digest from verified GitHub metadata,
and the OCI index selected for verification. This checks bytes and signatures;
the caller must still admit the source, Fabric pin, and smoke evidence.
"""

import argparse
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import tempfile
import zipfile
from pathlib import Path

from release_smoke_receipt import INDEX, RELEASE_WORKFLOW, REPOSITORY, TAG, _check_tag

CHUNK_SIZE = 1024 * 1024
MAX_PART_SIZE = 1900 * CHUNK_SIZE
DISK_RESERVE = 1024 * CHUNK_SIZE
SUMS = "SHA256SUMS"
SIGNATURE = SUMS + ".sigstore.json"


def _digest(stream):
    return hashlib.file_digest(stream, "sha256").hexdigest()


def _file_state(info):
    return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns


def _assets(archive, version, extra_caps=None):
    extra_caps = extra_caps or {}
    prefix = f"bedrock-{version}"
    binaries = [f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")]
    bundle = f"{prefix}-bundle-amd64.tar.zst"
    entries = archive.infolist()
    names = {entry.filename for entry in entries}
    part_count = len(names) - len(binaries) - 2 - len(extra_caps)
    if not 1 <= part_count <= 100:
        raise ValueError("invalid split bundle part count")
    parts = [f"{bundle}.part{i:02d}" for i in range(part_count)]
    if len(entries) != len(names) or names != {SUMS, SIGNATURE, *binaries, *parts, *extra_caps}:
        raise ValueError("unexpected, duplicated, or missing release archive entries")
    for entry in entries:
        cap = extra_caps.get(entry.filename, 64 * 1024 if entry.filename in (SUMS, SIGNATURE) else MAX_PART_SIZE)
        mode = entry.external_attr >> 16
        if (
            entry.orig_filename != entry.filename
            or stat.S_IFMT(mode) not in (0, stat.S_IFREG)
            or not 0 < entry.file_size <= cap
        ):
            raise ValueError("invalid release archive entry type or size")
    return binaries, bundle, parts


def _sums(path, names):
    checksums = {}
    for line in path.read_text(encoding="ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9_.-]+)", line)
        if not match or match[2] in checksums:
            raise ValueError("invalid or duplicate SHA256SUMS entry")
        checksums[match[2]] = match[1]
    if checksums.keys() != set(names):
        raise ValueError("unexpected or missing SHA256SUMS entry")
    return checksums


def private_scratch(out_parent):
    out_parent = out_parent.resolve(strict=True)
    scratch = out_parent.stat()
    if not stat.S_ISDIR(scratch.st_mode) or scratch.st_uid != os.getuid() or stat.S_IMODE(scratch.st_mode) != 0o700:
        raise ValueError("asset output requires an owner-only scratch directory")
    return out_parent


def verify_zip_digest(stream, artifact_digest):
    original = os.fstat(stream.fileno())
    if not stat.S_ISREG(original.st_mode) or original.st_uid != os.getuid() or original.st_mode & 0o022:
        raise ValueError("staged ZIP must be an owner-controlled regular file")
    if f"sha256:{_digest(stream)}" != artifact_digest:
        raise ValueError("staged ZIP differs from verified Actions artifact digest")
    stream.seek(0)
    return original


def verify_checksums(directory, binaries, bundle, parts):
    checksums = _sums(directory / SUMS, [*binaries, bundle])
    for binary in binaries:
        with (directory / binary).open("rb") as payload:
            if _digest(payload) != checksums[binary]:
                raise ValueError(f"checksum mismatch for {binary}")
    bundle_hash = hashlib.sha256()
    for part in parts:
        with (directory / part).open("rb") as payload:
            while chunk := payload.read(CHUNK_SIZE):
                bundle_hash.update(chunk)
    if bundle_hash.hexdigest() != checksums[bundle]:
        raise ValueError("reassembled bundle checksum mismatch")
    return {
        "bundle_sha256": checksums[bundle],
        "sha256sums_sha256": hashlib.sha256((directory / SUMS).read_bytes()).hexdigest(),
    }


def verify_assets(zip_path, *, out_parent, version, source_sha, artifact_digest, bedrock_index):
    if not re.fullmatch(TAG, version):
        raise ValueError("invalid release version")
    _check_tag(version)
    if not re.fullmatch(r"[0-9a-f]{40}", source_sha):
        raise ValueError("invalid source SHA")
    if not all(re.fullmatch(INDEX, digest) for digest in (artifact_digest, bedrock_index)):
        raise ValueError("invalid OCI index or artifact digest")

    out_parent = private_scratch(out_parent)
    with os.fdopen(os.open(zip_path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        original = verify_zip_digest(stream, artifact_digest)
        with zipfile.ZipFile(stream) as archive:
            binaries, bundle, parts = _assets(archive, version)
            if shutil.disk_usage(out_parent).free < DISK_RESERVE + sum(entry.file_size for entry in archive.infolist()):
                raise ValueError("insufficient disk space to extract the staged ZIP")
            directory = Path(tempfile.mkdtemp(prefix="bedrock-assets.", dir=out_parent))
            try:
                for entry in archive.infolist():
                    with archive.open(entry) as src, (directory / entry.filename).open("xb") as dst:
                        shutil.copyfileobj(src, dst, CHUNK_SIZE)
                if _file_state(original) != _file_state(os.fstat(stream.fileno())):
                    raise ValueError("staged ZIP changed during verification")
                identity = (
                    "--certificate-identity", f"https://github.com/{REPOSITORY}/{RELEASE_WORKFLOW}@refs/heads/main",
                    "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
                    "--certificate-github-workflow-sha", source_sha,
                )
                subprocess.run(
                    ["cosign", "verify-blob", *identity, "--bundle", SIGNATURE, SUMS],
                    cwd=directory, check=True, stdout=subprocess.DEVNULL,
                )
                checksums = verify_checksums(directory, binaries, bundle, parts)
                subprocess.run(
                    ["cosign", "verify", *identity, f"ghcr.io/{REPOSITORY}@{bedrock_index}"],
                    cwd=directory, check=True, stdout=subprocess.DEVNULL,
                )
                return {
                    "asset_directory": str(directory.resolve()),
                    "binding": {"bedrock_index": bedrock_index, **checksums},
                }
            except BaseException:
                shutil.rmtree(directory)
                raise


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--zip", type=Path, required=True)
    parser.add_argument("--out-parent", type=Path, required=True, help="trusted private scratch directory")
    parser.add_argument("--version", required=True)
    parser.add_argument("--source-sha", required=True)
    parser.add_argument("--artifact-digest", required=True)
    parser.add_argument("--bedrock-index", required=True)
    args = parser.parse_args()
    try:
        result = verify_assets(
            args.zip, out_parent=args.out_parent, version=args.version, source_sha=args.source_sha,
            artifact_digest=args.artifact_digest, bedrock_index=args.bedrock_index,
        )
    except (OSError, ValueError, zipfile.BadZipFile, subprocess.CalledProcessError) as exc:
        parser.exit(1, f"staged release assets rejected: {exc}\n")
    try:
        print(json.dumps(result, sort_keys=True), flush=True)
    except OSError as exc:
        shutil.rmtree(result["asset_directory"])
        parser.exit(1, f"staged release assets rejected: could not write verification result: {exc}\n")


if __name__ == "__main__":
    main()
