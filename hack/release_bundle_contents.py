"""Verify the actual release bundle files and packed Bedrock/Fabric OCI graphs."""

import fcntl
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import tarfile
import tempfile
from pathlib import Path, PurePosixPath

from release_smoke_receipt import FABRIC_REF, INDEX, REPOSITORY, _bounded_output, _match_github, _unique
from release_stage_assets import CHUNK_SIZE, SUMS, _digest, _sums

METADATA_LIMIT = CHUNK_SIZE
OCI_INDEX = {"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
OCI_IMAGE = {"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}
OCI_CONFIG = {"application/vnd.oci.image.config.v1+json", "application/vnd.docker.container.image.v1+json"}
OCI_LAYER = {
    "application/vnd.oci.image.layer.v1.tar",
    "application/vnd.oci.image.layer.v1.tar+gzip",
    "application/vnd.oci.image.layer.v1.tar+zstd",
    "application/vnd.oci.image.layer.nondistributable.v1.tar",
    "application/vnd.oci.image.layer.nondistributable.v1.tar+gzip",
    "application/vnd.oci.image.layer.nondistributable.v1.tar+zstd",
    "application/vnd.docker.image.rootfs.diff.tar.gzip",
    "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip",
}
PLATFORM = {"os": "linux", "architecture": "amd64"}
IMAGE_REF = "org.opencontainers.image.ref.name"
IMAGE_NAME = "io.containerd.image.name"
FABRIC_VERIFIER = Path("/opt/bedrock-release-tools/bedrock")
MANIFESTS_LIMIT = 64 * CHUNK_SIZE
VERIFIER_LIMIT = 256 * CHUNK_SIZE
BUNDLE_TAR_LIMIT = 16 * 1024**3
TAR_MEMBER_LIMIT = 16384
# Bound the cumulative metadata retained in TarInfo objects and path checks.
TAR_METADATA_BUDGET = 16 * METADATA_LIMIT
PAX_TIMES = {b"atime", b"ctime", b"mtime"}
PAX_NUMBERS = PAX_TIMES | {b"size", b"uid", b"gid"}
PAX_STRINGS = {b"path", b"linkpath", b"uname", b"gname"}


def json_mapping(raw):
    value = json.loads(raw, object_pairs_hook=_unique)
    if not isinstance(value, dict):
        raise ValueError("expected a metadata mapping")
    return value


def yaml_mapping(raw):
    with tempfile.NamedTemporaryFile() as source:
        source.write(raw)
        source.flush()
        data = _bounded_output(("yq", "-o=json", ".", source.name), limit=METADATA_LIMIT, env=os.environ)
    return json_mapping(data)


def image_file(ref):
    # Matches release.ImageFileName in internal/release/bundlefile.go.
    return re.sub(r"[^A-Za-z0-9._-]", "_", ref)[:200] + ".tar"


def pax_integer(value):
    if not re.fullmatch(rb"[+-]?[0-9]{1,19}", value):
        raise ValueError("invalid PAX number")
    number = int(value)
    if not -(2**63) <= number < 2**63:
        raise ValueError("invalid PAX number")
    return number


def pax_overrides(data):
    # Parse only local PAX records. tarfile's PAX parser can consume an in-band sparse map.
    fields = {}
    offset = 0
    while offset < len(data):
        # A record cannot exceed the seven decimal digits in METADATA_LIMIT.
        separator = data.find(b" ", offset, offset + 8)
        if separator < 0 or not (length := data[offset:separator]).isdigit():
            raise ValueError("invalid PAX record length")
        end = offset + int(length)
        if end < separator + 4 or end > len(data) or data[end - 1] != 10:
            raise ValueError("invalid PAX record framing")
        key, equals, value = data[separator + 1:end - 1].partition(b"=")
        if not equals or not key or b"\0" in key or (key in PAX_STRINGS and b"\0" in value):
            raise ValueError("invalid PAX record")
        if key.startswith(b"GNU.sparse."):
            raise ValueError("GNU sparse PAX metadata is unsupported")
        if key == b"path" or key in PAX_NUMBERS:
            fields[key] = value
        offset = end

    size = None
    for key in PAX_NUMBERS & fields.keys():
        if not (value := fields[key]):
            continue  # Go keeps the base header value for an empty override.
        if key in PAX_TIMES:
            value, _, fraction = value.partition(b".")
            if fraction and not fraction.isdigit():
                raise ValueError("invalid PAX time")
        number = pax_integer(value)
        if key == b"size":
            if number < 0:
                raise ValueError("invalid PAX size")
            size = number
    return fields.get(b"path", b""), size


class BundleTarMember(tarfile.TarInfo):
    def _proc_member(self, archive):
        if self.type in (tarfile.XHDTYPE, tarfile.GNUTYPE_LONGNAME):
            return self._proc_extended(archive)
        return self._proc_plain(archive)

    def _proc_extended(self, archive):
        # Go caps a PAX or GNU long-name payload at 1 MiB.
        if not 0 <= self.size <= METADATA_LIMIT:
            raise ValueError("invalid tar metadata header size")
        padded = self._block(self.size)
        budget = getattr(archive, "_metadata_bytes", 0) + padded
        if budget > TAR_METADATA_BUDGET:
            raise ValueError("tar metadata exceeds the archive budget")
        archive._metadata_bytes = budget
        payload = archive.fileobj.read(padded)
        if len(payload) != padded:
            raise ValueError("truncated tar metadata")
        if self.type == tarfile.XHDTYPE:
            name, size = pax_overrides(payload[:self.size])
        else:
            name, size = payload[:self.size].split(b"\0", 1)[0], None

        raw = archive.fileobj.read(tarfile.BLOCKSIZE)
        try:
            member = self.frombuf(raw, archive.encoding, archive.errors)
        except tarfile.HeaderError as exc:
            raise ValueError("missing or invalid entry after tar metadata") from exc
        member.offset = self.offset
        if raw[156:157] in (tarfile.REGTYPE, tarfile.AREGTYPE) and not 0 <= member.size < 2**63:
            raise ValueError("invalid tar entry size")
        if name:
            member.name = name.decode("utf-8", archive.errors)
            # Go interprets the legacy regular type after applying the effective name.
            if raw[156:157] == tarfile.AREGTYPE:
                member.type = tarfile.DIRTYPE if name.endswith(b"/") else tarfile.REGTYPE
        if size is not None:
            member.size = size
        return member._proc_plain(archive)

    def _proc_plain(self, archive):
        # Go exposes global PAX headers to extractAll, which rejects them.
        if self.type == tarfile.XGLTYPE:
            raise ValueError("global PAX metadata is unsupported")
        if self.type not in (tarfile.REGTYPE, tarfile.AREGTYPE, tarfile.DIRTYPE):
            raise ValueError("invalid archive entry type")
        if self.isreg() and not 0 <= self.size < 2**63:
            raise ValueError("invalid tar entry size")
        return super()._proc_member(archive)


class BoundedBundleReader:
    def __init__(self, stream):
        self.stream = stream
        self.remaining = BUNDLE_TAR_LIMIT

    def read(self, size):
        data = self.stream.read(min(size, self.remaining + 1))
        self.remaining -= len(data)
        if self.remaining < 0:
            raise ValueError("decoded bundle exceeds the archive byte limit")
        return data


def tar_entries(archive, *, limit=TAR_MEMBER_LIMIT):
    seen = set()
    for member in archive:
        if len(seen) >= limit:
            raise ValueError("tar archive has too many entries")
        name = PurePosixPath(member.name)
        if str(name) != member.name or name.is_absolute() or ".." in name.parts or member.name in seen:
            raise ValueError("duplicate or invalid archive entry path")
        if not (member.isfile() or member.isdir()) or member.issparse():
            raise ValueError("invalid archive entry type")
        seen.add(member.name)
        yield member
    zeros = bytes(tarfile.BLOCKSIZE)
    if archive.fileobj.tell() != archive.offset + tarfile.BLOCKSIZE or archive.fileobj.read(len(zeros)) != zeros:
        raise ValueError("archive is missing its end markers")
    while chunk := archive.fileobj.read(CHUNK_SIZE):
        if chunk.rstrip(b"\0"):
            raise ValueError("unexpected data after archive end")


def small_member(archive, member):
    if not member.isfile() or not 0 < member.size <= METADATA_LIMIT:
        raise ValueError(f"invalid metadata file {member.name}")
    with archive.extractfile(member) as payload:
        return payload.read()


def layer_diff_ids(config, descriptors, label):
    if not isinstance(descriptors, list):
        raise ValueError(f"missing OCI image layers for {label}")
    rootfs = config.get("rootfs")
    diff_ids = rootfs.get("diff_ids") if isinstance(rootfs, dict) else None
    if (
        not isinstance(diff_ids, list) or rootfs.get("type") != "layers" or len(diff_ids) != len(descriptors)
        or any(not isinstance(item, str) or not re.fullmatch(INDEX, item) for item in diff_ids)
    ):
        raise ValueError(f"invalid OCI image root filesystem metadata for {label}")
    return diff_ids


def read_oci_layout(stream, label, *, allow_docker_manifest=False):
    metadata = {}
    sizes = {}
    json_blobs = {}
    cached = 0
    with tarfile.open(fileobj=stream, mode="r|", tarinfo=BundleTarMember, bufsize=CHUNK_SIZE) as archive:
        for member in tar_entries(archive):
            if member.isdir() and member.name in ("blobs", "blobs/sha256"):
                continue
            if member.name in ("oci-layout", "index.json"):
                metadata[member.name] = json_mapping(small_member(archive, member))
                continue
            if allow_docker_manifest and member.name == "manifest.json" and member.isfile():
                continue
            match = re.fullmatch(r"blobs/sha256/([0-9a-f]{64})", member.name)
            if not member.isfile() or not match:
                raise ValueError(f"invalid OCI layout entry for {label}")
            digest = f"sha256:{match[1]}"
            sizes[digest] = member.size
            with archive.extractfile(member) as payload:
                if member.size <= METADATA_LIMIT:
                    raw = payload.read()
                    actual = hashlib.sha256(raw).hexdigest()
                    if raw.lstrip().startswith(b"{"):
                        cached += len(raw)
                        if cached > 16 * METADATA_LIMIT:
                            raise ValueError("too much OCI JSON data")
                        json_blobs[digest] = raw
                else:
                    actual = _digest(payload)
            if digest != f"sha256:{actual}":
                raise ValueError(f"OCI blob hash mismatch for {label}")
    return metadata, sizes, json_blobs


def checked_descriptor(descriptor, sizes, media_types, label):
    if not isinstance(descriptor, dict):
        raise ValueError(f"invalid OCI descriptor for {label}")
    digest = descriptor.get("digest")
    size = descriptor.get("size")
    if (
        not isinstance(digest, str) or not re.fullmatch(INDEX, digest) or digest not in sizes
        or type(size) is not int or size <= 0 or descriptor.get("mediaType") not in media_types
    ):
        raise ValueError(f"missing or invalid OCI descriptor for {label}")
    if size != sizes[digest]:
        raise ValueError(f"OCI descriptor size mismatch for {label}")
    return digest


def descriptor_json(digest, json_blobs, media_type, label):
    if digest not in json_blobs:
        raise ValueError(f"missing OCI JSON blob for {label}")
    value = json_mapping(json_blobs[digest])
    if type(value.get("schemaVersion")) is not int or value["schemaVersion"] != 2 or value.get("mediaType", media_type) != media_type:
        raise ValueError(f"invalid OCI document type for {label}")
    return value


def amd64(platform):
    return all(platform.get(key) == value for key, value in PLATFORM.items()) and platform.get("variant", "") == ""


def amd64_manifest(descriptors, label):
    if not isinstance(descriptors, list) or not all(isinstance(item, dict) for item in descriptors):
        raise ValueError(f"invalid OCI manifest list for {label}")
    children = [item for item in descriptors
                if isinstance(item.get("platform"), dict) and amd64(item["platform"])]
    if len(children) != 1:
        raise ValueError(f"expected one Linux/amd64 manifest for {label}")
    return children[0]


def image_contents(manifest, sizes, json_blobs, label):
    config_digest = checked_descriptor(manifest["config"], sizes, OCI_CONFIG, label)
    if config_digest not in json_blobs:
        raise ValueError(f"missing OCI image config for {label}")
    config = json_mapping(json_blobs[config_digest])
    descriptors = manifest.get("layers")
    layer_diff_ids(config, descriptors, label)
    layers = {checked_descriptor(layer, sizes, OCI_LAYER, label) for layer in descriptors}
    return config, {config_digest, *layers}


def verify_oci_layout(stream, ref):
    repository = ref.split(":", 1)[0]
    tagged, _, index_digest = ref.partition("@")
    metadata, sizes, json_blobs = read_oci_layout(stream, repository)

    if metadata.get("oci-layout") != {"imageLayoutVersion": "1.0.0"}:
        raise ValueError(f"invalid OCI layout version for {repository}")
    local_index = metadata["index.json"]
    aliases = local_index["manifests"]
    if local_index["schemaVersion"] != 2 or len(aliases) != 2:
        raise ValueError(f"invalid OCI reference index for {repository}")
    names = set()
    for alias in aliases:
        annotations = alias["annotations"]
        name = annotations[IMAGE_REF]
        if annotations[IMAGE_NAME] != name or checked_descriptor(alias, sizes, OCI_INDEX, repository) != index_digest:
            raise ValueError(f"invalid pinned index alias for {repository}")
        names.add(name)
    if names != {tagged, f"{repository}@{index_digest}"}:
        raise ValueError(f"missing pinned OCI reference names for {repository}")

    upstream = descriptor_json(index_digest, json_blobs, aliases[0]["mediaType"], repository)
    if any(alias["mediaType"] != upstream["mediaType"] for alias in aliases):
        raise ValueError(f"invalid upstream OCI index for {repository}")
    children = [child for child in upstream["manifests"]
                if isinstance(child.get("platform"), dict)
                and all(child["platform"].get(key) == value for key, value in PLATFORM.items())]
    if len(children) != 1 or children[0]["mediaType"] not in OCI_IMAGE or children[0]["platform"].get("variant", ""):
        raise ValueError(f"expected one Linux/amd64 OCI manifest for {repository}")
    child = children[0]
    manifest_digest = checked_descriptor(child, sizes, OCI_IMAGE, repository)
    manifest = descriptor_json(manifest_digest, json_blobs, child["mediaType"], repository)
    config, image_blobs = image_contents(manifest, sizes, json_blobs, repository)
    if not amd64(config):
        raise ValueError(f"OCI image config does not match Linux/amd64 for {repository}")
    if set(sizes) != {index_digest, manifest_digest, *image_blobs}:
        raise ValueError(f"unexpected OCI layout blobs for {repository}")


def verify_airgap_graph(descriptors, sizes, json_blobs):
    label = "packed k0s airgap"
    active = set()
    checked = set()

    def visit(descriptor):
        if not isinstance(descriptor, dict):
            raise ValueError("invalid k0s airgap OCI graph entry")
        platform = descriptor.get("platform")
        if platform is not None and not isinstance(platform, dict):
            raise ValueError("invalid k0s airgap OCI platform")
        if platform is not None and not amd64(platform):
            return False
        media_type = descriptor["mediaType"]
        digest = checked_descriptor(descriptor, sizes, OCI_INDEX | OCI_IMAGE, label)
        if digest in active or len(active) >= 32:
            raise ValueError("cyclic or excessively nested k0s airgap OCI graph")
        if (digest, media_type) in checked:
            return True
        active.add(digest)
        value = descriptor_json(digest, json_blobs, media_type, label)
        if media_type in OCI_INDEX:
            children = value.get("manifests")
            if not isinstance(children, list):
                raise ValueError("invalid k0s airgap OCI index")
            matches = [visit(child) for child in children]
            if not any(matches):
                raise ValueError("k0s airgap index has no complete Linux/amd64 image")
        else:
            config, _ = image_contents(value, sizes, json_blobs, label)
            if not amd64(config):
                raise ValueError("k0s airgap image config does not match Linux/amd64")
        active.remove(digest)
        checked.add((digest, media_type))
        return True

    if not isinstance(descriptors, list) or not descriptors or not all(visit(descriptor) for descriptor in descriptors):
        raise ValueError("k0s airgap must contain complete Linux/amd64 index targets")


def verify_airgap(stream, expected):
    digest = hashlib.sha256()

    class HashingReader:
        def read(self, size):
            data = stream.read(size)
            digest.update(data)
            return data

    metadata, sizes, blobs = read_oci_layout(HashingReader(), "packed k0s airgap", allow_docker_manifest=True)
    if f"sha256:{digest.hexdigest()}" != expected:
        raise ValueError("packed k0s airgap bytes differ from the independently approved hash")
    index = metadata.get("index.json", {})
    descriptors = index.get("manifests")
    if metadata.get("oci-layout") != {"imageLayoutVersion": "1.0.0"} or index.get("schemaVersion") != 2:
        raise ValueError("packed k0s airgap is missing OCI layout metadata")
    verify_airgap_graph(descriptors, sizes, blobs)


def verify_packed_fabric(release_dir, fabric, expected_digest):
    try:
        fd = os.open(FABRIC_VERIFIER, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError as exc:
        raise ValueError("independently provisioned Fabric verifier is required") from exc
    with os.fdopen(fd, "rb") as binary:
        before = os.fstat(fd)
        if not stat.S_ISREG(before.st_mode) or before.st_mode & 0o022 or not 0 < before.st_size <= VERIFIER_LIMIT:
            raise ValueError("Fabric verifier must be a protected regular file")
        flags = os.MFD_ALLOW_SEALING | getattr(os, "MFD_EXEC", 0)
        with os.fdopen(os.memfd_create("bedrock-fabric-verifier", flags), "w+b") as copy:
            remaining = before.st_size
            while remaining:
                chunk = binary.read(min(remaining, CHUNK_SIZE))
                if not chunk:
                    raise ValueError("Fabric verifier changed during the copy")
                copy.write(chunk)
                remaining -= len(chunk)
            if binary.read(1):
                raise ValueError("Fabric verifier changed during the copy")
            copy.flush()
            os.fchmod(copy.fileno(), 0o500)
            seals = fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL
            fcntl.fcntl(copy.fileno(), fcntl.F_ADD_SEALS, seals)
            copy.seek(0)
            if f"sha256:{_digest(copy)}" != expected_digest:
                raise ValueError("trusted Fabric verifier digest mismatch")
            executable = os.open(f"/proc/self/fd/{copy.fileno()}", os.O_RDONLY)
    try:
        subprocess.run(
            (f"/proc/self/fd/{executable}", "release", "verify-fabric", "--release", str(release_dir), "--image", fabric),
            pass_fds=(executable,), check=True, timeout=60, env={"PATH": os.defpath},
        )
    finally:
        os.close(executable)


def scan_bundle(stream, images, release_dir, airgap_digest):
    small = {"bundle.yaml", "release/release.yaml", "release/images.txt"}
    binary_paths = {"bedrock/bedrock", "k0s/k0s"}
    metadata, binaries, files = {}, {}, set()
    manifest_bytes = 0
    with tarfile.open(fileobj=stream, mode="r|", tarinfo=BundleTarMember, bufsize=CHUNK_SIZE) as archive:
        for member in tar_entries(archive):
            if member.name in small:
                metadata[member.name] = small_member(archive, member)
                if member.name.startswith("release/"):
                    (release_dir / PurePosixPath(member.name).name).write_bytes(metadata[member.name])
            if member.isreg() and member.size > 0:
                files.add(member.name)
                if member.name.startswith("release/manifests/"):
                    manifest_bytes += member.size
                    if manifest_bytes > MANIFESTS_LIMIT:
                        raise ValueError("packed release manifests exceed the verification budget")
                    path = release_dir / member.name.removeprefix("release/")
                    path.parent.mkdir(parents=True, exist_ok=True)
                    with archive.extractfile(member) as payload, path.open("xb") as output:
                        shutil.copyfileobj(payload, output, CHUNK_SIZE)
                if member.name in binary_paths:
                    with archive.extractfile(member) as payload:
                        binaries[member.name] = f"sha256:{_digest(payload)}"
                if member.name in images:
                    with archive.extractfile(member) as payload:
                        verify_oci_layout(payload, images[member.name])
                if member.name == "images/k0s-airgap.tar":
                    with archive.extractfile(member) as payload:
                        verify_airgap(payload, airgap_digest)
    if metadata.keys() != small or binaries.keys() != binary_paths or not images.keys() <= files:
        raise ValueError("bundle is missing required metadata, binaries or OCI layouts")
    if "images/k0s-airgap.tar" not in files or not any(name.startswith("release/manifests/") for name in files):
        raise ValueError("bundle is missing airgap images or release manifests")
    return metadata, binaries, files


def verify_bundle(directory, binding, fabric, approved):
    version = binding["tag"]
    index = binding["bedrock_index"]
    bedrock = f"ghcr.io/{REPOSITORY}:{version}@{index}"
    images = {f"images/{image_file(ref)}": ref for ref in (bedrock, fabric)}
    prefix = f"bedrock-{version}"
    bundle = f"{prefix}-bundle-amd64.tar.zst"
    parts = sorted(directory.glob(f"{bundle}.part[0-9][0-9]"))
    with (
        tempfile.TemporaryDirectory(prefix="release-manifests.", dir=directory.parent) as release_dir,
        subprocess.Popen(("cat", *parts), stdout=subprocess.PIPE) as joined,
    ):
        with subprocess.Popen(("zstd", "-dc", "-M128MB"), stdin=joined.stdout, stdout=subprocess.PIPE) as decoded:
            joined.stdout.close()
            try:
                metadata, binaries, files = scan_bundle(
                    BoundedBundleReader(decoded.stdout), images, Path(release_dir), approved["k0s_airgap_digest"],
                )
            except BaseException:
                decoded.kill()
                raise
        if decoded.returncode != 0 or joined.wait() != 0:
            raise ValueError("could not decode the staged bundle")
        verify_bundle_metadata(directory, metadata, binaries, files, version, index, bedrock, fabric, approved)
        verify_packed_fabric(Path(release_dir), fabric, approved["fabric_verifier_digest"])


def verify_bundle_metadata(directory, metadata, binaries, files, version, index, bedrock, fabric, approved):
    offline = yaml_mapping(metadata["bundle.yaml"])
    release = yaml_mapping(metadata["release/release.yaml"])
    _match_github(offline, {"version": version, "arch": "amd64", "image": bedrock, "imageDigest": index,
                           "k0sVersion": approved["k0s_version"]}, "bundle metadata")
    _match_github(release, {"version": version, "image": bedrock, "k0sVersion": offline["k0sVersion"]}, "embedded release metadata")
    packed_paths = set()
    for image in offline["images"]:
        filename = image_file(image["ref"])
        if image["file"] != filename or filename in packed_paths:
            raise ValueError("invalid or duplicate bundle image file")
        packed_paths.add(filename)
    if {f"images/{filename}" for filename in packed_paths} | {"images/k0s-airgap.tar"} != {
        name for name in files if name.startswith("images/")
    }:
        raise ValueError("actual bundle image files differ from metadata")
    for ref in (bedrock, fabric):
        repository, digest = ref.split(":", 1)[0], ref.split("@")[1]
        matches = [entry for entry in offline["images"] if re.split(r"[:@]", entry["ref"], maxsplit=1)[0] == repository]
        if len(matches) != 1 or matches[0]["ref"] != ref or matches[0]["digest"] != digest:
            raise ValueError(f"bundle image metadata does not match {repository}")
    for inventory in (release["images"], metadata["release/images.txt"].decode("ascii").splitlines()):
        if [ref for ref in inventory if re.split(r"[:@]", ref, maxsplit=1)[0] == "ghcr.io/cloudyfolks-io/fabric"] != [fabric]:
            raise ValueError("embedded release inventory does not match the committed Fabric image")
    fabric_version = FABRIC_REF.fullmatch(fabric)[1].removeprefix("v")
    components = [component["version"] for component in release["components"] if component["name"] == "fabric"]
    if components != [fabric_version]:
        raise ValueError("embedded Fabric component version differs from the committed image tag")
    prefix = f"bedrock-{version}"
    bundle = f"{prefix}-bundle-amd64.tar.zst"
    names = {arch: f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")}
    sums = _sums(directory / SUMS, [*names.values(), bundle])
    bedrock_sums = {arch: f"sha256:{sums[name]}" for arch, name in names.items()}
    if release["bedrockChecksums"] != bedrock_sums:
        raise ValueError("embedded Bedrock binary checksums differ from staged assets")
    if binaries != {"bedrock/bedrock": bedrock_sums["amd64"], "k0s/k0s": release["k0sChecksums"]["amd64"]}:
        raise ValueError("embedded binary bytes differ from release checksums")
