"""Verify the actual release bundle files and packed Bedrock/Fabric OCI graphs."""

import hashlib
import json
import os
import re
import subprocess
import tarfile
import tempfile
from pathlib import PurePosixPath

from release_smoke_receipt import FABRIC_REF, INDEX, REPOSITORY, _bounded_output, _match_github, _unique
from release_stage_assets import CHUNK_SIZE, SUMS, _digest, _sums

METADATA_LIMIT = CHUNK_SIZE
OCI_INDEX = {"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
OCI_IMAGE = {"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}
PLATFORM = {"os": "linux", "architecture": "amd64"}
IMAGE_REF = "org.opencontainers.image.ref.name"
IMAGE_NAME = "io.containerd.image.name"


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


def tar_entries(archive):
    seen = set()
    for member in archive:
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


def verify_oci_layout(stream, ref):
    repository = ref.split(":", 1)[0]
    tagged, _, index_digest = ref.partition("@")
    metadata = {}
    sizes = {}
    json_blobs = {}
    cached = 0
    with tarfile.open(fileobj=stream, mode="r|", bufsize=CHUNK_SIZE) as archive:
        for member in tar_entries(archive):
            if member.isdir() and member.name in ("blobs", "blobs/sha256"):
                continue
            if member.name in ("oci-layout", "index.json"):
                metadata[member.name] = json_mapping(small_member(archive, member))
                continue
            match = re.fullmatch(r"blobs/sha256/([0-9a-f]{64})", member.name)
            if not member.isfile() or not match:
                raise ValueError(f"invalid OCI layout entry for {repository}")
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
                raise ValueError(f"OCI blob hash mismatch for {repository}")

    def descriptor_digest(descriptor):
        digest = descriptor["digest"]
        if not re.fullmatch(INDEX, digest) or digest not in sizes or type(descriptor["size"]) is not int:
            raise ValueError(f"missing or invalid OCI descriptor for {repository}")
        if descriptor["size"] != sizes[digest]:
            raise ValueError(f"OCI descriptor size mismatch for {repository}")
        return digest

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
        if annotations[IMAGE_NAME] != name or alias["mediaType"] not in OCI_INDEX or descriptor_digest(alias) != index_digest:
            raise ValueError(f"invalid pinned index alias for {repository}")
        names.add(name)
    if names != {tagged, f"{repository}@{index_digest}"}:
        raise ValueError(f"missing pinned OCI reference names for {repository}")

    upstream = json_mapping(json_blobs[index_digest])
    if upstream["schemaVersion"] != 2 or any(alias["mediaType"] != upstream["mediaType"] for alias in aliases):
        raise ValueError(f"invalid upstream OCI index for {repository}")
    children = [child for child in upstream["manifests"]
                if isinstance(child.get("platform"), dict)
                and all(child["platform"].get(key) == value for key, value in PLATFORM.items())]
    if len(children) != 1 or children[0]["mediaType"] not in OCI_IMAGE or children[0]["platform"].get("variant", ""):
        raise ValueError(f"expected one Linux/amd64 OCI manifest for {repository}")
    child = children[0]
    manifest_digest = descriptor_digest(child)
    manifest = json_mapping(json_blobs[manifest_digest])
    if manifest["schemaVersion"] != 2 or manifest.get("mediaType", child["mediaType"]) != child["mediaType"]:
        raise ValueError(f"invalid Linux/amd64 image manifest for {repository}")
    config_digest = descriptor_digest(manifest["config"])
    config = json_mapping(json_blobs[config_digest])
    if any(config.get(key) != value for key, value in PLATFORM.items()) or config.get("variant", ""):
        raise ValueError(f"OCI image config does not match Linux/amd64 for {repository}")
    layers = {descriptor_digest(layer) for layer in manifest["layers"]}
    if set(sizes) != {index_digest, manifest_digest, config_digest, *layers}:
        raise ValueError(f"unexpected OCI layout blobs for {repository}")


def scan_bundle(stream, images):
    small = {"bundle.yaml", "release/release.yaml", "release/images.txt"}
    binary_paths = {"bedrock/bedrock", "k0s/k0s"}
    metadata, binaries, files = {}, {}, set()
    with tarfile.open(fileobj=stream, mode="r|", bufsize=CHUNK_SIZE) as archive:
        for member in tar_entries(archive):
            if member.name in small:
                metadata[member.name] = small_member(archive, member)
            if member.isreg() and member.size > 0:
                files.add(member.name)
                if member.name in binary_paths:
                    with archive.extractfile(member) as payload:
                        binaries[member.name] = f"sha256:{_digest(payload)}"
                if member.name in images:
                    with archive.extractfile(member) as payload:
                        verify_oci_layout(payload, images[member.name])
    if metadata.keys() != small or binaries.keys() != binary_paths or not images.keys() <= files:
        raise ValueError("bundle is missing required metadata, binaries or OCI layouts")
    if "images/k0s-airgap.tar" not in files or not any(name.startswith("release/manifests/") for name in files):
        raise ValueError("bundle is missing airgap images or release manifests")
    return metadata, binaries, files


def verify_bundle(directory, binding, fabric):
    version = binding["tag"]
    index = binding["bedrock_index"]
    bedrock = f"ghcr.io/{REPOSITORY}:{version}@{index}"
    images = {f"images/{image_file(ref)}": ref for ref in (bedrock, fabric)}
    prefix = f"bedrock-{version}"
    bundle = f"{prefix}-bundle-amd64.tar.zst"
    parts = sorted(directory.glob(f"{bundle}.part[0-9][0-9]"))
    with subprocess.Popen(("cat", *parts), stdout=subprocess.PIPE) as joined:
        with subprocess.Popen(("zstd", "-dc"), stdin=joined.stdout, stdout=subprocess.PIPE) as decoded:
            joined.stdout.close()
            metadata, binaries, files = scan_bundle(decoded.stdout, images)
        if decoded.returncode != 0 or joined.wait() != 0:
            raise ValueError("could not decode the staged bundle")

    offline = yaml_mapping(metadata["bundle.yaml"])
    release = yaml_mapping(metadata["release/release.yaml"])
    _match_github(offline, {"version": version, "arch": "amd64", "image": bedrock, "imageDigest": index}, "bundle metadata")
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
    names = {arch: f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")}
    sums = _sums(directory / SUMS, [*names.values(), bundle])
    bedrock_sums = {arch: f"sha256:{sums[name]}" for arch, name in names.items()}
    if release["bedrockChecksums"] != bedrock_sums:
        raise ValueError("embedded Bedrock binary checksums differ from staged assets")
    if binaries != {"bedrock/bedrock": bedrock_sums["amd64"], "k0s/k0s": release["k0sChecksums"]["amd64"]}:
        raise ValueError("embedded binary bytes differ from release checksums")
