"""Shared input checks and bundle identity helpers for the release smoke."""

import hashlib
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
from release_smoke_receipt import INDEX, REPOSITORY, SHA256, _matches, _require_fields
from release_stage_assets import SUMS, _digest, _file_state

SIGNING_COMMIT = "4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a"
SIGNER = "C96BE1E772AAB912C6181D46C4185415A62D23FD"
TARGET_K0S = "v1.36.8+k0s.0"
MAX_ARCHIVE_SIZE = 16 * 1024**3
METADATA = {"bundle.yaml", "release/release.yaml"}
PRODUCTS = {"bedrock": f"ghcr.io/{REPOSITORY}", "fabric": "ghcr.io/cloudyfolks-io/fabric"}
FORWARD_LOG = "upgrade.log"
FORWARD_EXIT = "upgrade-exit.json"
FORWARD_EXIT_LIMIT = 64 * 1024
RUNTIME_LIMIT = 64 * 1024
OBJECT_ID = r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
# Kubernetes never assigns the nil UUID; evidence must not accept it as an object identity.
LIVE_OBJECT_ID = r"(?!00000000-0000-0000-0000-000000000000$)" + OBJECT_ID
FORWARD_NATIVE_TEARDOWN = "forward-native-teardown.json"
GUEST_SCRIPT = "e2e-upgrade-exact-guest.sh"
GUEST_SCRIPT_SHA256 = "92151ede0f85ad308467d0d73d48ebce201db37136faf21720918b31513ef1a4"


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


def git_run(repo, *args):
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
        keyring.write_bytes(git_run(repo, "show", f"{SIGNING_COMMIT}:release/trust/promotion.gpg").stdout)
        program = Path(temp) / "gpg"
        program.write_text(
            "#!/bin/sh\nexec gpg --no-options --batch --no-tty --no-autostart --disable-dirmngr "
            f"--homedir {shlex.quote(temp)} --no-default-keyring --keyring {shlex.quote(str(keyring))} "
            '--no-auto-key-retrieve --no-auto-key-import --weak-digest SHA1 "$@"\n',
            encoding="ascii",
        )
        program.chmod(0o700)
        for action, oid in objects:
            status = git_run(
                repo, "-c", "gpg.format=openpgp", "-c", f"gpg.openpgp.program={program}", action, "--raw", oid,
            )
            fingerprints = [line.split()[-1] for line in status.stderr.splitlines()
                            if line.startswith(b"[GNUPG:] VALIDSIG ")]
            if fingerprints != [SIGNER.encode("ascii")]:
                raise ValueError(f"unexpected signer for {oid}")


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
        or release["bedrockChecksums"]["amd64"] != f"sha256:{binary_sha}"
    ):
        raise ValueError("target does not match the approved offline pair")
    return {"version": version, "k0s": k0s, "bedrock": bedrock, "fabric": fabric}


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


def harness_files(repo, commit, prefix, pins, paths):
    """Verify names, modes and bytes independently of Git object integrity."""
    listing = git_run(repo, "ls-tree", "-rz", commit, "--", *paths).stdout
    if not listing.endswith(b"\0"):
        raise ValueError("missing or malformed harness listing")
    entries = {}
    for entry in listing[:-1].split(b"\0"):
        metadata, name = entry.decode("ascii").split("\t", 1)
        mode, kind, oid = metadata.split()
        if name not in pins or name in entries or kind != "blob" or mode != pins[name][0]:
            raise ValueError(f"unexpected harness entry or mode: {name}")
        entries[name] = oid
    if entries.keys() != pins.keys():
        raise ValueError("missing entry in the pinned harness")
    files = {}
    for name, oid in entries.items():
        mode, digest = pins[name]
        raw = git_run(repo, "cat-file", "blob", oid).stdout
        if hashlib.sha256(raw).hexdigest() != digest:
            raise ValueError(f"harness digest mismatch: {name}")
        files[Path(prefix) / name] = (raw, mode == "100755")
    return files
