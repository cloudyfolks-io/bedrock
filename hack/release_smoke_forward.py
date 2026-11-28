#!/usr/bin/env python3
"""Check the pinned inputs for the grouped smoke's forward upgrade. Never starts Lima."""

import argparse
import hashlib
import json
import os
import re
import shlex
import stat
import subprocess
import tarfile
import tempfile
from contextlib import contextmanager
from pathlib import Path

from release_bundle_contents import (
    BoundedBundleReader, BundleTarMember, json_mapping, small_member, tar_entries, yaml_mapping,
)
from release_smoke_receipt import INDEX, REPOSITORY, SHA256, _check_binding
from release_stage_assets import SIGNATURE, SUMS, _digest, _file_state

HARNESS = "4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a"
SIGNER = "C96BE1E772AAB912C6181D46C4185415A62D23FD"
SOURCE_VERSION = "v0.5.0"
SOURCE_TAG = "575d4c4572f8c6404c90d2882180a7196e0fbdf7"
SOURCE_COMMIT = "2a2a3cee0d3b64172c1bfae4905782e3d88c9b1c"
SOURCE_K0S = "v1.36.3+k0s.0"
TARGET_K0S = "v1.36.3+k0s.1"
SOURCE_SUMS = "880b886e1290441f5a309f4beeb2c1ff0ad9a4ba16f77f5a48967372242400a6"
SOURCE_SIGNATURE = "05252cc359e41d4a802c5b2d054e720d57c356997f2fddf7c4f7af124865c40f"
SOURCE_BINARY = "642119820150a1f252aaa5b5b70ec3a09f001f5e3f80eb98e912eaad8eba41e1"
SOURCE_SIGNATURE_SIZE = 10579
SOURCE_BINARY_SIZE = 90312611
SOURCE_ARCHIVE_SIZE = 11564797349
MAX_ARCHIVE_SIZE = 16 * 1024**3
METADATA = {"bundle.yaml", "release/release.yaml"}
FORWARD_NATIVE_TEARDOWN = "forward-native-teardown.json"


def names(version):
    prefix = f"bedrock-{version}"
    return f"{prefix}-bundle-amd64.tar.zst", [f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")]


def private_path(path, *, directory=False):
    if not path.is_absolute() or path.resolve(strict=True) != path:
        raise ValueError(f"expected an absolute canonical path: {path}")
    info = path.lstat()
    if directory:
        valid = stat.S_ISDIR(info.st_mode) and stat.S_IMODE(info.st_mode) == 0o700
    else:
        valid = stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and not info.st_mode & 0o077
    if not valid or info.st_uid != os.getuid():
        raise ValueError(f"expected an owner-only {'directory' if directory else 'file'}: {path}")
    return info


@contextmanager
def stable_file(path, maximum, *, size=None):
    info = private_path(path)
    if not 0 < info.st_size <= maximum or (size is not None and info.st_size != size):
        raise ValueError(f"invalid file size: {path}")
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(path, flags), "rb") as stream:
        original = _file_state(info)
        if original != _file_state(os.fstat(stream.fileno())):
            raise ValueError(f"file changed before verification: {path}")
        yield stream, info.st_size
        if original != _file_state(os.fstat(stream.fileno())) or original != _file_state(path.lstat()):
            raise ValueError(f"file changed during verification: {path}")


def checked_file(path, expected, maximum, *, size=None):
    with stable_file(path, maximum, size=size) as (stream, _):
        if not re.fullmatch(SHA256, expected) or _digest(stream) != expected:
            raise ValueError(f"digest mismatch: {path}")


def private_bytes(path, maximum, *, size=None):
    with stable_file(path, maximum, size=size) as (stream, original_size):
        raw = stream.read(maximum + 1)
        if len(raw) != original_size:
            raise ValueError(f"file changed during read: {path}")
    return raw


def checked_sums(path, expected, names, *, maximum=64 * 1024, size=None):
    raw = private_bytes(path, maximum, size=size)
    if hashlib.sha256(raw).hexdigest() != expected:
        raise ValueError(f"digest mismatch: {path}")
    checksums = {}
    for line in raw.decode("ascii").splitlines():
        match = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9_.-]+)", line)
        if not match or match[2] in checksums:
            raise ValueError("invalid or duplicate SHA256SUMS entry")
        checksums[match[2]] = match[1]
    if checksums.keys() != set(names):
        raise ValueError("unexpected or missing SHA256SUMS entry")
    return checksums


def native_teardown_proof(raw, *, nonce, binding_sha256, guest, lima_home):
    """Return typed coordinator teardown observations bound to the native bytes."""
    if (type(raw) is not bytes or not 0 < len(raw) <= 64 * 1024
            or not re.fullmatch(r"[0-9a-f]{32}", nonce) or not re.fullmatch(SHA256, binding_sha256)):
        raise ValueError("invalid forward native teardown binding")
    expected = {
        "schema": "bedrock-forward-native-teardown/v1", "nonce": nonce, "binding_sha256": binding_sha256,
        "guest": guest, "lima_home": str(lima_home), "delete_exit": 0, "list_exit": 0,
        "guest_absent": True, "lima_home_absent": True, "owned_disks": [], "owned_mounts": [], "owned_processes": [],
    }
    record = json_mapping(raw)
    if record != expected or any(type(record[key]) is not type(value) for key, value in expected.items()):
        raise ValueError("forward native teardown is incomplete or differs from this run")
    binding = {
        "schema": "bedrock-forward-native-teardown-proof/v1", "native_teardown_sha256": hashlib.sha256(raw).hexdigest(),
        "guest": guest, "lima_home": str(lima_home),
    }
    return {
        "guest_absent": {**binding, "guest_absent": True, "delete_exit": 0, "list_exit": 0},
        "disks_absent": {**binding, "owned_disks": []},
        "private_home_absent": {**binding, "lima_home_absent": True, "owned_mounts": []},
        "processes_absent": {**binding, "owned_processes": []},
    }


def verify_git(repo):
    env = {"PATH": os.environ.get("PATH", os.defpath), "LC_ALL": "C", "GIT_NO_REPLACE_OBJECTS": "1",
           "GIT_NO_LAZY_FETCH": "1", "GIT_OPTIONAL_LOCKS": "0", "GIT_CONFIG_NOSYSTEM": "1",
           "GIT_CONFIG_GLOBAL": os.devnull}

    def git(*args):
        return subprocess.run(
            ("git", "-C", str(repo), *args), check=True, capture_output=True, timeout=15, env=env,
        )

    # The compiled fingerprint authenticates the public key from the pinned object.
    with tempfile.TemporaryDirectory(prefix="forward-gpg.") as temp:
        keyring = Path(temp) / "trusted.gpg"
        keyring.write_bytes(git("show", f"{HARNESS}:release/trust/promotion.gpg").stdout)
        program = Path(temp) / "gpg"
        program.write_text(
            "#!/bin/sh\nexec gpg --no-options --batch --no-tty --no-autostart --disable-dirmngr "
            f"--homedir {shlex.quote(temp)} --no-default-keyring --keyring {shlex.quote(str(keyring))} "
            '--no-auto-key-retrieve --no-auto-key-import --weak-digest SHA1 "$@"\n',
            encoding="ascii",
        )
        program.chmod(0o700)
        for action, oid in (("verify-tag", SOURCE_TAG), ("verify-commit", HARNESS)):
            status = git("-c", "gpg.format=openpgp", "-c", f"gpg.openpgp.program={program}", action, "--raw", oid)
            fingerprints = [line.split()[-1] for line in status.stderr.splitlines()
                            if line.startswith(b"[GNUPG:] VALIDSIG ")]
            if fingerprints != [SIGNER.encode("ascii")]:
                raise ValueError(f"unexpected signer for {oid}")
    if git("rev-parse", "--verify", f"{SOURCE_TAG}^{{commit}}").stdout.strip() != SOURCE_COMMIT.encode("ascii"):
        raise ValueError("the signed published tag does not identify the pinned installer")


def require_forward_lock(path, fd):
    """Verify the existing Linux flock on the inherited open file description."""
    if path.name != ".bedrock-exact-upgrade.lock" or not path.is_absolute() or path.resolve(strict=True) != path:
        raise ValueError("expected the existing canonical forward lock path")
    info = path.lstat()
    if (
        fd < 3 or not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
        or info.st_nlink != 1 or info.st_mode & 0o022 or not os.path.samestat(info, os.fstat(fd))
    ):
        raise ValueError("inherited forward lock descriptor and path differ")
    stamp = f"{os.major(info.st_dev):02x}:{os.minor(info.st_dev):02x}:{info.st_ino}"
    fields = Path(f"/proc/self/fdinfo/{fd}").read_text(encoding="ascii").splitlines()
    pattern = rf"lock:\s+\d+:\s+FLOCK\s+ADVISORY\s+WRITE\s+-?\d+\s+{stamp}\s+0\s+EOF"
    if not any(re.fullmatch(pattern, line) for line in fields):
        raise ValueError("forward lock is not held exclusively on the inherited descriptor")


def bundle_metadata(path):
    # Both archives have already been authenticated. Read only the two YAML files.
    with subprocess.Popen(("zstd", "-dc", "-M128MB", "--", str(path)), stdout=subprocess.PIPE) as decoded:
        try:
            with tarfile.open(fileobj=BoundedBundleReader(decoded.stdout), mode="r|", tarinfo=BundleTarMember) as archive:
                metadata = {}
                for member in tar_entries(archive):
                    if member.name in METADATA:
                        metadata[member.name] = small_member(archive, member)
                if metadata.keys() != METADATA or decoded.wait(timeout=10):
                    raise ValueError(f"missing or unreadable metadata in {path}")
        finally:
            if decoded.poll() is None:
                decoded.kill()
    return yaml_mapping(metadata["bundle.yaml"]), yaml_mapping(metadata["release/release.yaml"])


def release_identity(metadata, version, k0s, binary_sha, *, target=None):
    bundle, release = metadata
    image = release["image"]
    repository = f"ghcr.io/{REPOSITORY}"
    index = bundle["imageDigest"]
    tagged = f"{repository}:{version}"
    if (
        bundle["arch"] != "amd64" or any(doc["version"] != version or doc["k0sVersion"] != k0s for doc in metadata)
        or bundle["image"] != image or not re.fullmatch(INDEX, index) or image not in (tagged, f"{tagged}@{index}")
    ):
        raise ValueError(f"bundle/release identity mismatch for {version}")

    def product(name, ref):
        images = [entry for entry in bundle["images"] if entry["ref"].split("@", 1)[0].rsplit(":", 1)[0] == name]
        if len(images) != 1 or images[0]["ref"] != ref or not re.fullmatch(INDEX, images[0]["digest"]):
            raise ValueError(f"bundle does not identify an exact {name} image")
        digest = images[0]["digest"]
        if "@" in ref and ref.rsplit("@", 1)[1] != digest:
            raise ValueError(f"bundle image pin differs from its stored digest: {ref}")
        return {"ref": ref, "digest": digest}

    fabric_repo = "ghcr.io/cloudyfolks-io/fabric"
    fabrics = [ref for ref in release["images"] if ref.split("@", 1)[0].rsplit(":", 1)[0] == fabric_repo]
    if len(fabrics) != 1:
        raise ValueError(f"release does not identify exactly one Fabric image: {version}")
    bedrock = product(repository, image)
    fabric = product(fabric_repo, fabrics[0])
    if bedrock["digest"] != index:
        raise ValueError("Bedrock image digest differs from its bundle index")
    if target is not None and (
        image != f"{tagged}@{target['bedrock_index']}" or fabric["ref"] != target["fabric_ref"]
        or SOURCE_VERSION not in release["upgradeFrom"]
        or release["bedrockChecksums"]["amd64"] != f"sha256:{binary_sha}"
    ):
        raise ValueError("target does not match the approved offline pair or admit the published upgrade")
    return {"version": version, "k0s": k0s, "bedrock": bedrock, "fabric": fabric}


def check_inputs(repo, published, staged, base, base_sha, binding):
    """Read the exact materialized bytes from the parent artifact verifier."""
    _check_binding(binding)
    version = binding["tag"]
    if version == SOURCE_VERSION or binding["source_sha"] == SOURCE_COMMIT:
        raise ValueError("the staged release must differ from the published upgrade source")
    for directory in (published, staged, base.parent):
        private_path(directory, directory=True)
    verify_git(repo)
    checked_file(base, base_sha, MAX_ARCHIVE_SIZE)

    source, source_binaries = names(SOURCE_VERSION)
    target, target_binaries = names(version)
    source_sums = checked_sums(published / SUMS, SOURCE_SUMS, [source, *source_binaries], maximum=288, size=288)
    checked_file(published / SIGNATURE, SOURCE_SIGNATURE, SOURCE_SIGNATURE_SIZE, size=SOURCE_SIGNATURE_SIZE)
    if source_sums[source_binaries[0]] != SOURCE_BINARY:
        raise ValueError("published binary pin differs from signed v0.5.0 checksums")
    checked_file(published / source_binaries[0], SOURCE_BINARY, SOURCE_BINARY_SIZE, size=SOURCE_BINARY_SIZE)
    checked_file(published / source, source_sums[source], SOURCE_ARCHIVE_SIZE, size=SOURCE_ARCHIVE_SIZE)

    target_sums = checked_sums(staged / SUMS, binding["sha256sums_sha256"], [target, *target_binaries])
    if target_sums[target] != binding["bundle_sha256"]:
        raise ValueError("staged checksum file does not name the approved bundle")
    checked_file(staged / target_binaries[0], target_sums[target_binaries[0]], MAX_ARCHIVE_SIZE)
    checked_file(staged / target, binding["bundle_sha256"], MAX_ARCHIVE_SIZE)

    old = release_identity(bundle_metadata(published / source), SOURCE_VERSION, SOURCE_K0S, SOURCE_BINARY)
    new = release_identity(bundle_metadata(staged / target), version, TARGET_K0S, target_sums[target_binaries[0]],
                           target=binding)
    return {
        "schema": "bedrock-forward-inputs/v1", "harness": HARNESS, "source_tag": SOURCE_TAG,
        "source_commit": SOURCE_COMMIT, "binding": binding, "base_sha256": base_sha,
        "source": {**old, "archive_sha256": source_sums[source], "binary_sha256": SOURCE_BINARY},
        "target": {**new, "archive_sha256": binding["bundle_sha256"], "binary_sha256": target_sums[target_binaries[0]]},
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--check", action="store_true", required=True)
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--published", type=Path, required=True)
    parser.add_argument("--staged", type=Path, required=True)
    parser.add_argument("--base-image", type=Path, required=True)
    parser.add_argument("--base-sha256", required=True, help="pin from the approved desktop inputs")
    parser.add_argument("--binding", type=Path, required=True, help="independently approved release binding")
    parser.add_argument("--forward-lock", type=Path)
    parser.add_argument("--forward-lock-fd", type=int)
    args = parser.parse_args()
    try:
        if (args.forward_lock is None) != (args.forward_lock_fd is None):
            raise ValueError("supply both the forward lock path and its inherited descriptor")
        if args.forward_lock is not None:
            require_forward_lock(args.forward_lock, args.forward_lock_fd)
        frame = check_inputs(args.repo, args.published, args.staged, args.base_image, args.base_sha256,
                             json_mapping(private_bytes(args.binding, 4096)))
        if args.forward_lock is not None:
            require_forward_lock(args.forward_lock, args.forward_lock_fd)
        print(json.dumps(frame, sort_keys=True))
    except (KeyError, OSError, TypeError, ValueError, subprocess.SubprocessError, tarfile.TarError) as exc:
        parser.exit(1, f"forward inputs rejected: {exc}\n")


if __name__ == "__main__":
    main()
