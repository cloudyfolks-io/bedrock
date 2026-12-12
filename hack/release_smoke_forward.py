#!/usr/bin/env python3
"""Check pinned inputs and offline host results for the grouped forward smoke."""

import argparse
import hashlib
import io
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
    BoundedBundleReader, BundleTarMember, IMAGE_NAME, IMAGE_REF, OCI_CONFIG, OCI_IMAGE, OCI_INDEX, amd64,
    amd64_manifest, checked_descriptor, descriptor_json, image_contents, image_file, json_mapping, read_oci_layout, small_member,
    tar_entries, yaml_mapping,
)
from release_smoke_receipt import INDEX, REPOSITORY, SHA256, _check_binding, _matches, _require_fields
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
PRODUCTS = {"bedrock": f"ghcr.io/{REPOSITORY}", "fabric": "ghcr.io/cloudyfolks-io/fabric"}
FORWARD_LOG = "upgrade.log"
FORWARD_EXIT = "upgrade-exit.json"
FORWARD_LOG_LIMIT = 64 * 1024**2
FORWARD_EXIT_LIMIT = 64 * 1024
RUNTIME_LIMIT = 64 * 1024
RUNTIME_SCHEMA = "bedrock-forward-runtime/v1"
HARNESS_MARKER = "e2e-upgrade passed"
ID128 = r"(?!0{32}$)[0-9a-f]{32}"
OBJECT_ID = r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
# Kubernetes never assigns the nil UUID; evidence must not accept it as an object identity.
LIVE_OBJECT_ID = r"(?!00000000-0000-0000-0000-000000000000$)" + OBJECT_ID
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


def git_forward(repo, *args):
    env = {"PATH": os.environ.get("PATH", os.defpath), "LC_ALL": "C", "GIT_NO_REPLACE_OBJECTS": "1",
           "GIT_NO_LAZY_FETCH": "1", "GIT_OPTIONAL_LOCKS": "0", "GIT_CONFIG_NOSYSTEM": "1",
           "GIT_CONFIG_GLOBAL": os.devnull}
    return subprocess.run(
        ("git", "-C", str(repo), *args), check=True, capture_output=True, timeout=15, env=env,
    )


def verify_git_signatures(repo, objects):
    # The compiled fingerprint authenticates the public key from the pinned object.
    with tempfile.TemporaryDirectory(prefix="forward-gpg.") as temp:
        keyring = Path(temp) / "trusted.gpg"
        keyring.write_bytes(git_forward(repo, "show", f"{HARNESS}:release/trust/promotion.gpg").stdout)
        program = Path(temp) / "gpg"
        program.write_text(
            "#!/bin/sh\nexec gpg --no-options --batch --no-tty --no-autostart --disable-dirmngr "
            f"--homedir {shlex.quote(temp)} --no-default-keyring --keyring {shlex.quote(str(keyring))} "
            '--no-auto-key-retrieve --no-auto-key-import --weak-digest SHA1 "$@"\n',
            encoding="ascii",
        )
        program.chmod(0o700)
        for action, oid in objects:
            status = git_forward(
                repo, "-c", "gpg.format=openpgp", "-c", f"gpg.openpgp.program={program}", action, "--raw", oid,
            )
            fingerprints = [line.split()[-1] for line in status.stderr.splitlines()
                            if line.startswith(b"[GNUPG:] VALIDSIG ")]
            if fingerprints != [SIGNER.encode("ascii")]:
                raise ValueError(f"unexpected signer for {oid}")


def verify_git(repo):
    verify_git_signatures(repo, (("verify-tag", SOURCE_TAG), ("verify-commit", HARNESS)))
    if git_forward(repo, "rev-parse", "--verify", f"{SOURCE_TAG}^{{commit}}").stdout.strip() != SOURCE_COMMIT.encode("ascii"):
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


def bundle_products(bundle, *, repositories=PRODUCTS):
    products = {}
    for role, repository in repositories.items():
        images = [entry for entry in bundle["images"]
                  if entry["ref"].split("@", 1)[0].rsplit(":", 1)[0] == repository]
        if len(images) != 1 or not _matches(INDEX, images[0]["digest"]):
            raise ValueError(f"bundle does not identify an exact {repository} image")
        products[role] = images[0]
    return products


def platform_identity(stream, image, *, complete=False):
    ref, index = image["ref"], image["digest"]
    metadata, sizes, blobs = read_oci_layout(stream, ref)
    layout = metadata["index.json"]
    aliases = layout["manifests"]
    tagged, pinned, _ = ref.partition("@")
    names = {tagged, f"{tagged.rsplit(':', 1)[0]}@{index}"} if pinned else {tagged}
    if (metadata.get("oci-layout") != {"imageLayoutVersion": "1.0.0"} or layout["schemaVersion"] != 2
            or not isinstance(aliases, list) or len(aliases) != len(names)):
        raise ValueError(f"bundle layout does not contain the exact descriptor for {ref}")
    media_types = set()
    for alias in aliases:
        if checked_descriptor(alias, sizes, OCI_INDEX | OCI_IMAGE, ref) != index:
            raise ValueError(f"bundle layout alias does not match the index for {ref}")
        annotations = alias["annotations"]
        name = annotations[IMAGE_REF]
        if not isinstance(name, str) or name not in names or annotations[IMAGE_NAME] != name:
            raise ValueError(f"bundle layout alias does not match the reference for {ref}")
        names.remove(name)
        media_types.add(alias["mediaType"])
    if len(media_types) != 1:
        raise ValueError(f"bundle layout has conflicting descriptor types for {ref}")
    media_type = media_types.pop()
    manifest = index
    document = descriptor_json(index, blobs, media_type, ref)
    if media_type in OCI_INDEX:
        child = amd64_manifest(document.get("manifests"), ref)
        manifest = checked_descriptor(child, sizes, OCI_IMAGE, ref)
        document = descriptor_json(manifest, blobs, child["mediaType"], ref)
    config = checked_descriptor(document["config"], sizes, OCI_CONFIG, ref)
    if complete:
        image_config, image_blobs = image_contents(document, sizes, blobs, ref)
        if set(sizes) != {index, manifest, *image_blobs}:
            raise ValueError(f"unexpected OCI layout blobs for {ref}")
    else:
        image_config = json_mapping(blobs[config]) if config in blobs else {}
    if not amd64(image_config):
        raise ValueError(f"invalid Linux/amd64 config for {ref}")
    return {"manifest": manifest, "config": config}


def bundle_metadata(path, expected, *, size=None, additional_products=()):
    additional_products = dict(additional_products)
    if PRODUCTS.keys() & additional_products.keys():
        raise ValueError("additional bundle products cannot replace Bedrock or Fabric")
    repositories = PRODUCTS | additional_products
    # Parse the authenticated archive from the same stable descriptor we hashed.
    with stable_file(path, MAX_ARCHIVE_SIZE, size=size) as (bundle, _):
        if not _matches(SHA256, expected) or _digest(bundle) != expected:
            raise ValueError(f"digest mismatch: {path}")
        bundle.seek(0)
        with subprocess.Popen(("zstd", "-dc", "-M128MB"), stdin=bundle, stdout=subprocess.PIPE) as decoded:
            try:
                metadata, images, platforms = {}, {}, {}
                stream = BoundedBundleReader(decoded.stdout)
                with tarfile.open(fileobj=stream, mode="r|", tarinfo=BundleTarMember) as archive:
                    for member in tar_entries(archive):
                        if member.name in METADATA:
                            metadata[member.name] = yaml_mapping(small_member(archive, member))
                            if member.name == "bundle.yaml":
                                for role, image in bundle_products(metadata[member.name], repositories=repositories).items():
                                    name = image_file(image["ref"])
                                    if image["file"] != name or f"images/{name}" in images:
                                        raise ValueError("invalid bundled product image path")
                                    images[f"images/{name}"] = role, image
                        elif member.name in images and member.isfile():
                            role, image = images[member.name]
                            with archive.extractfile(member) as payload:
                                    platforms[role] = platform_identity(payload, image, complete=role in additional_products)
                if metadata.keys() != METADATA or platforms.keys() != repositories.keys() or decoded.wait(timeout=10):
                    raise ValueError(f"missing or unreadable metadata or image graph in {path}")
            finally:
                if decoded.poll() is None:
                    decoded.kill()
    return (metadata["bundle.yaml"], metadata["release/release.yaml"]), platforms


def release_identity(metadata, version, k0s, binary_sha, *, target=None):
    bundle, release = metadata
    image = release["image"]
    repository = PRODUCTS["bedrock"]
    index = bundle["imageDigest"]
    tagged = f"{repository}:{version}"
    if (
        bundle["arch"] != "amd64" or any(doc["version"] != version or doc["k0sVersion"] != k0s for doc in metadata)
        or bundle["image"] != image or not re.fullmatch(INDEX, index) or image not in (tagged, f"{tagged}@{index}")
    ):
        raise ValueError(f"bundle/release identity mismatch for {version}")

    products = bundle_products(bundle)

    def product(role, ref):
        entry = products[role]
        if entry["ref"] != ref:
            raise ValueError(f"bundle does not identify an exact {role} image")
        digest = entry["digest"]
        if "@" in ref and ref.rsplit("@", 1)[1] != digest:
            raise ValueError(f"bundle image pin differs from its stored digest: {ref}")
        return {"ref": ref, "digest": digest}

    fabric_repo = PRODUCTS["fabric"]
    fabrics = [ref for ref in release["images"] if ref.split("@", 1)[0].rsplit(":", 1)[0] == fabric_repo]
    if len(fabrics) != 1:
        raise ValueError(f"release does not identify exactly one Fabric image: {version}")
    bedrock = product("bedrock", image)
    fabric = product("fabric", fabrics[0])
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

    target_sums = checked_sums(staged / SUMS, binding["sha256sums_sha256"], [target, *target_binaries])
    if target_sums[target] != binding["bundle_sha256"]:
        raise ValueError("staged checksum file does not name the approved bundle")
    checked_file(staged / target_binaries[0], target_sums[target_binaries[0]], MAX_ARCHIVE_SIZE)

    source_meta, source_platforms = bundle_metadata(published / source, source_sums[source], size=SOURCE_ARCHIVE_SIZE)
    target_meta, target_platforms = bundle_metadata(staged / target, binding["bundle_sha256"])
    old = release_identity(source_meta, SOURCE_VERSION, SOURCE_K0S, SOURCE_BINARY)
    new = release_identity(target_meta, version, TARGET_K0S, target_sums[target_binaries[0]], target=binding)
    for role in PRODUCTS:
        old[role].update(source_platforms[role])
        new[role].update(target_platforms[role])
    return {
        "schema": "bedrock-forward-inputs/v1", "harness": HARNESS, "source_tag": SOURCE_TAG,
        "source_commit": SOURCE_COMMIT, "binding": binding, "base_sha256": base_sha,
        "source": {**old, "archive_sha256": source_sums[source], "binary_sha256": SOURCE_BINARY},
        "target": {**new, "archive_sha256": binding["bundle_sha256"], "binary_sha256": target_sums[target_binaries[0]]},
    }


def _frame_bytes(frame, run):
    _require_fields(frame, ("schema", "harness", "source_tag", "source_commit", "binding", "base_sha256",
                            "source", "target"), "forward input frame")
    binding = frame["binding"]
    _check_binding(binding)
    binding_hash = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    if (
        run.stage != "forward" or not _matches(ID128, run.nonce)
        or run.binding_sha256 != binding_hash or not _matches(SHA256, frame["base_sha256"])
        or (frame["schema"], frame["harness"], frame["source_tag"], frame["source_commit"])
        != ("bedrock-forward-inputs/v1", HARNESS, SOURCE_TAG, SOURCE_COMMIT)
    ):
        raise ValueError("checked forward input frame does not match this run")
    for phase, version, k0s in (("source", SOURCE_VERSION, SOURCE_K0S), ("target", binding["tag"], TARGET_K0S)):
        release = frame[phase]
        _require_fields(release, ("version", "k0s", "archive_sha256", "binary_sha256", *PRODUCTS), phase)
        if ((release["version"], release["k0s"]) != (version, k0s)
                or not all(_matches(SHA256, release[key]) for key in ("archive_sha256", "binary_sha256"))):
            raise ValueError(f"invalid checked forward {phase} release")
        for role in PRODUCTS:
            image = release[role]
            _require_fields(image, ("ref", "digest", "manifest", "config"), f"forward {phase} {role}")
            tagged = rf"{re.escape(PRODUCTS[role])}:[0-9A-Za-z_][0-9A-Za-z_.-]{{0,127}}"
            if (not all(_matches(INDEX, image[key]) for key in ("digest", "manifest", "config"))
                    or not _matches(rf"{tagged}(?:@{image['digest']})?", image["ref"])):
                raise ValueError(f"invalid checked forward {phase} {role} graph")
    target = frame["target"]
    if (target["archive_sha256"] != binding["bundle_sha256"] or frame["source"]["binary_sha256"] != SOURCE_BINARY
            or target["bedrock"]["digest"] != binding["bedrock_index"] or target["fabric"]["ref"] != binding["fabric_ref"]
            or target["fabric"]["digest"] != binding["fabric_ref"].rsplit("@", 1)[1]
            or target["bedrock"]["ref"] != f"{PRODUCTS['bedrock']}:{binding['tag']}@{binding['bedrock_index']}"):
        raise ValueError("checked forward releases do not match their pins")
    return json.dumps(frame, sort_keys=True).encode() + b"\n"


def runtime_pod_image_ids(repository, image):
    """Return kubelet ImageRef spellings for a verified OCI image graph."""
    return (f"{repository}@{image['digest']}", f"{repository}@{image['manifest']}",
            image["config"], f"containerd://{image['config']}")


def check_runtime_task(task, container_id, config, *, label):
    """Bind the running task to the observed Pod container and platform config."""
    _require_fields(task, ("container_id", "pid", "state", "image_config_digest", "cri_digest_field"),
                    "running task")
    if (task["container_id"] != container_id or not _positive_int(task["pid"])
            or task["state"] != "RUNNING" or task["image_config_digest"] != config
            or task["cri_digest_field"] not in ("imageId", "imageRef")):
        raise ValueError(f"invalid {label} task identity")


def check_runtime_images(observations, phases):
    """Verify one Bedrock and Fabric runtime per phase; only legacy source omits the task."""
    pending = {(phase, role) for phase in phases for role in PRODUCTS}
    if not isinstance(observations, list) or len(observations) != len(pending):
        raise ValueError("runtime requires one observation per phase and product")
    cluster_uids = set()
    identities = set()
    for item in observations:
        _require_fields(item, ("phase", "role", "cluster_uid", "ref", "index", "manifest", "config", "pod", "task"),
                        "runtime image observation")
        phase, role = item["phase"], item["role"]
        if not isinstance(phase, str) or not isinstance(role, str) or (phase, role) not in pending:
            raise ValueError("unexpected or repeated runtime image observation")
        pending.remove((phase, role))
        image = phases[phase][role]
        if (item["ref"], item["index"], item["manifest"], item["config"]) != (
                image["ref"], image["digest"], image["manifest"], image["config"]):
            raise ValueError(f"{phase} {role} runtime does not match the checked OCI graph")
        pod = item["pod"]
        _require_fields(pod, ("deployment_uid", "pod_uid", "node", "image_id", "container_id"), "runtime Pod")
        # Kubelet publishes CRI ImageRef in Pod status; CRI ImageId is checked on the task.
        if (not all(_matches(OBJECT_ID, uid) for uid in (item["cluster_uid"], pod["deployment_uid"], pod["pod_uid"]))
                or not _matches(r"[a-z0-9][a-z0-9.-]{0,252}", pod["node"])
                or not _matches(r"containerd://" + SHA256, pod["container_id"])
                or pod["image_id"] not in runtime_pod_image_ids(PRODUCTS[role], image)):
            raise ValueError(f"invalid {phase} {role} Pod identity")
        cluster_uids.add(item["cluster_uid"])
        for field in ("deployment_uid", "pod_uid", "container_id"):
            identity = (phase, pod[field])
            if identity in identities:
                raise ValueError("repeated workload identity")
            identities.add(identity)
        task = item["task"]
        if phase == "source":
            if task is not None:
                raise ValueError(f"invalid source {role} runtime image")
            continue
        check_runtime_task(task, pod["container_id"], image["config"], label=f"{phase} {role}")
    if len(cluster_uids) != 1:
        raise ValueError("runtime observations do not identify the same cluster")
    return cluster_uids.pop()


def _positive_int(value):
    return type(value) is int and 0 < value < 2**63


def _check_journal(journal):
    counts = ("source_entries", "upgraded_entries", "restore_entries")
    epochs = ("source_controller", "upgraded_controller", "restored_controller")
    start, end = "replay_started_monotonic_us", "observed_until_monotonic_us"
    _require_fields(journal, (*counts, *epochs, start, end, "entries", "boot_id"), "forward journal")
    if (not _matches(ID128, journal["boot_id"])
            or not all(_positive_int(journal[field]) for field in (*counts, start, end, "entries"))
            or sum(journal[field] for field in counts) > journal["entries"]):
        raise ValueError("invalid forward journal boot, bounds or entry counts")
    invocations, active = set(), []
    boundary = "restore_boundary_monotonic_us"
    for epoch in epochs:
        controller = journal[epoch]
        fields = ("boot_id", "invocation_id", "active_at", "active_monotonic_us")
        _require_fields(controller, (*fields, boundary) if epoch == "upgraded_controller" else fields, epoch)
        if (controller["boot_id"] != journal["boot_id"] or not _matches(ID128, controller["invocation_id"])
                or not _matches(r"[ -~]{1,128}", controller["active_at"])
                or not _positive_int(controller["active_monotonic_us"])):
            raise ValueError(f"invalid forward journal {epoch} identity")
        invocations.add(controller["invocation_id"])
        active.append(controller["active_monotonic_us"])
    source, upgraded, restored = active
    before_restore = journal["upgraded_controller"][boundary]
    if (len(invocations) != 3 or not _positive_int(before_restore)
            or not journal[start] <= source < upgraded <= before_restore < restored <= journal[end]):
        raise ValueError("forward journal requires three ordered invocations in one replay boot")


def forward_runtime_proof(raw, *, run, frame, exit_code):
    """Validate exact log bytes against the checked input frame and build the six forward observations."""
    if type(exit_code) is not int or exit_code != 0:
        raise ValueError("forward guest did not exit successfully")
    if type(raw) is not bytes or not 0 < len(raw) <= FORWARD_LOG_LIMIT or not raw.endswith(b"\n"):
        raise ValueError("invalid or incomplete forward log")
    frame_raw = _frame_bytes(frame, run)
    runtime_start = raw.rfind(b"\n", 0, len(raw) - 1) + 1
    if not 1 < len(raw) - runtime_start <= RUNTIME_LIMIT + 1:
        raise ValueError("invalid terminal forward runtime size")
    runtime_raw = raw[runtime_start:]
    log = io.BytesIO(raw)
    marker = HARNESS_MARKER.encode() + b"\n"
    markers = 0
    while log.tell() < runtime_start:
        line = log.readline()
        if line == marker:
            markers += 1
        elif line.lstrip(b" \t\r").startswith(b"{"):
            try:
                candidate = json_mapping(line.decode("utf-8"))
            except (ValueError, RecursionError):
                continue
            if candidate.get("schema") == RUNTIME_SCHEMA:
                raise ValueError("forward log contains a nonterminal runtime record")
    if markers != 1:
        raise ValueError("forward log requires one signed harness pass and one terminal runtime record")
    try:
        runtime = json_mapping(runtime_raw.decode("utf-8"))
    except (ValueError, RecursionError) as exc:
        raise ValueError("invalid terminal forward runtime JSON") from exc
    _require_fields(runtime, ("schema", "observations", "journal"), "forward runtime")
    if runtime["schema"] != RUNTIME_SCHEMA:
        raise ValueError("unexpected terminal forward runtime schema")
    cluster_uid = check_runtime_images(runtime["observations"], {phase: frame[phase] for phase in ("source", "target")})
    journal = runtime["journal"]
    _check_journal(journal)
    common = {
        "schema": "bedrock-forward-runtime-proof/v1", "harness": HARNESS,
        "upgrade_log_sha256": hashlib.sha256(raw).hexdigest(),
        "input_frame_sha256": hashlib.sha256(frame_raw).hexdigest(),
        "runtime_sha256": hashlib.sha256(runtime_raw).hexdigest(),
    }
    return {
        "base_identity": {**common, "base_sha256": frame["base_sha256"], "boot_id": journal["boot_id"]},
        "release_identity": {**common, "input_frame": frame, "cluster_uid": cluster_uid,
                             "observations": runtime["observations"]},
        "authn": {**common, "assert_authn": True, "harness_marker": HARNESS_MARKER},
        "dns": {**common, "cluster_dns": True, "harness_marker": HARNESS_MARKER},
        "forward_upgrade": {**common, "exit_code": exit_code, "harness_marker": HARNESS_MARKER, "journal": journal},
        "encrypted_etcd_restore": {**common, "sealed_snapshot_restore": True, "cluster_uid": cluster_uid,
                                   "restored_controller": journal["restored_controller"]},
    }


def verify_forward_log(run, frame, exit_code, raw):
    """Validate already-read log bytes with a caller-verified exit status."""
    return forward_runtime_proof(raw, run=run, frame=frame, exit_code=exit_code)


def clean_guest_command_exit(raw):
    """Check the runner's exact exit schema for a successful, reaped command."""
    if type(raw) is not bytes or not 0 < len(raw) <= FORWARD_EXIT_LIMIT:
        raise ValueError("invalid guest exit record size or type")
    try:
        status = json_mapping(raw.decode("utf-8"))
    except (ValueError, RecursionError) as exc:
        raise ValueError("invalid guest exit JSON") from exc
    _require_fields(status, ("exit", "interrupted", "process_group", "group_empty"), "guest exit")
    if status["interrupted"] is not False or status["group_empty"] is not True or not _positive_int(status["process_group"]):
        raise ValueError("guest exit does not prove clean command completion")
    if type(status["exit"]) is not int or status["exit"] != 0:
        raise ValueError("guest did not exit successfully")
    return status["exit"]


def replay_forward_evidence(run, frame, records):
    """Rebuild observations from the exact native runner log and exit record."""
    _require_fields(records, (FORWARD_LOG, FORWARD_EXIT), "forward runner evidence")
    exit_raw = records[FORWARD_EXIT]
    exit_code = clean_guest_command_exit(exit_raw)
    observations = forward_runtime_proof(records[FORWARD_LOG], run=run, frame=frame, exit_code=exit_code)
    observations["forward_upgrade"]["guest_exit_sha256"] = hashlib.sha256(exit_raw).hexdigest()
    return observations


def forward_stage_observations(run, frame):
    """Read the closed, durable native runner evidence from the pinned stage directory."""
    from release_grouped_smoke import evidence_bytes

    directory = os.open(run.directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(directory)
        if (info.st_dev, info.st_ino) != run.directory_identity:
            raise ValueError("forward evidence directory changed")
        records = {
            FORWARD_LOG: evidence_bytes(FORWARD_LOG, directory, limit=FORWARD_LOG_LIMIT),
            FORWARD_EXIT: evidence_bytes(FORWARD_EXIT, directory, limit=FORWARD_EXIT_LIMIT),
        }
        if not os.path.samestat(info, run.directory.lstat()):
            raise ValueError("forward evidence directory changed")
        return replay_forward_evidence(run, frame, records)
    finally:
        os.close(directory)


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
