#!/usr/bin/env python3
"""Check the complete OCI export against the Buildx result before staging."""

import argparse
import gzip
import hashlib
import json
import re
import stat
import zlib
from pathlib import Path

from release_bundle_contents import METADATA_LIMIT, json_mapping, layer_diff_ids
from release_smoke_receipt import INDEX
from release_stage_assets import CHUNK_SIZE, _digest

OCI_INDEX = "application/vnd.oci.image.index.v1+json"
OCI_IMAGE = "application/vnd.oci.image.manifest.v1+json"
OCI_CONFIG = "application/vnd.oci.image.config.v1+json"
OCI_LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"
ARCHITECTURES = {"amd64": {""}, "arm64": {"", "v8"}}
MAX_UNCOMPRESSED_BYTES = 2 * 1024**3


def exact_keys(value, *keys):
    canonical = {key.casefold(): key for key in keys}
    if any(canonical.get(key.casefold(), key) != key for key in value):
        raise ValueError("noncanonical OCI metadata field name")


def check_descriptor_keys(descriptor):
    exact_keys(descriptor, "digest", "size", "mediaType", "urls", "data", "platform", "annotations", "artifactType")
    if "data" in descriptor:
        raise ValueError("inline OCI descriptor data is not supported")


def verify_layout(layout, build_metadata, *, for_import=False):
    def directory(path):
        if not stat.S_ISDIR(path.lstat().st_mode):
            raise ValueError(f"not an OCI layout directory: {path}")

    for path in (layout, layout / "blobs", layout / "blobs/sha256"):
        directory(path)
    if set(path.name for path in (layout / "blobs").iterdir()) != {"sha256"}:
        raise ValueError("unexpected OCI blob stores")

    def read_json(path):
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= METADATA_LIMIT:
            raise ValueError(f"invalid OCI metadata file type or size: {path}")
        with path.open("rb") as stream:
            raw = stream.read(METADATA_LIMIT + 1)
        if len(raw) > METADATA_LIMIT:
            raise ValueError(f"OCI metadata exceeds the byte limit: {path}")
        return json_mapping(raw)

    checked = {}

    def blob(descriptor, media_type):
        check_descriptor_keys(descriptor)
        digest = descriptor["digest"]
        size = descriptor["size"]
        if (
            not re.fullmatch(INDEX, digest) or type(size) is not int or size <= 0
            or descriptor["mediaType"] != media_type or descriptor.get("urls")
        ):
            raise ValueError("invalid OCI descriptor")
        path = layout / "blobs/sha256" / digest.removeprefix("sha256:")
        if path in checked:
            if checked[path] != (size, media_type):
                raise ValueError(f"conflicting OCI descriptor: {digest}")
            return path
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_size != size:
            raise ValueError(f"invalid OCI blob type or size: {digest}")
        with path.open("rb") as stream:
            if f"sha256:{_digest(stream)}" != digest:
                raise ValueError(f"OCI blob digest mismatch: {digest}")
        checked[path] = (size, media_type)
        return path

    def document(raw, media_type):
        exact_keys(raw, "schemaVersion", "mediaType", "manifests", "config", "layers", "subject",
                   "annotations", "artifactType")
        if raw["schemaVersion"] != 2 or raw["mediaType"] != media_type:
            raise ValueError(f"unexpected OCI document type: {media_type}")
        if raw.get("subject") is not None:
            if for_import:
                raise ValueError("OCI subjects are not supported for promotion import")
            check_descriptor_keys(raw["subject"])
        return raw

    if read_json(layout / "oci-layout") != {"imageLayoutVersion": "1.0.0"}:
        raise ValueError("expected an OCI image layout version 1.0.0")
    # BuildKit v0.34.0 client/solve.go writes a layout wrapper around the exported index descriptor.
    outer = document(read_json(layout / "index.json"), OCI_INDEX)
    build = read_json(build_metadata)
    expected = build["containerimage.digest"]
    descriptor = build["containerimage.descriptor"]
    if (
        descriptor["digest"] != expected or len(outer["manifests"]) != 1
        or any(outer["manifests"][0][key] != descriptor[key] for key in ("digest", "size", "mediaType"))
    ):
        raise ValueError("OCI layout index differs from the Buildx output descriptor")
    check_descriptor_keys(outer["manifests"][0])
    index = document(read_json(blob(descriptor, OCI_INDEX)), OCI_INDEX)

    def architecture(platform):
        exact_keys(platform, "architecture", "os", "variant", "rootfs")
        arch = platform["architecture"]
        if platform["os"] != "linux" or platform.get("variant", "") not in ARCHITECTURES.get(arch, ()):
            raise ValueError(f"unexpected OCI platform: {platform}")
        return arch

    remaining = MAX_UNCOMPRESSED_BYTES
    decompressed = {}

    def uncompressed_digest(path):
        nonlocal remaining
        if path not in decompressed:
            digest = hashlib.sha256()
            try:
                with gzip.open(path, "rb") as payload:
                    while chunk := payload.read(min(CHUNK_SIZE, remaining + 1)):
                        remaining -= len(chunk)
                        if remaining < 0:
                            raise ValueError("OCI layers exceed the uncompressed byte limit")
                        digest.update(chunk)
            except (gzip.BadGzipFile, EOFError, zlib.error) as exc:
                raise ValueError(f"invalid gzip data for OCI layer sha256:{path.name}") from exc
            decompressed[path] = f"sha256:{digest.hexdigest()}"
        return decompressed[path]

    platforms = {}
    for child in index["manifests"]:
        arch = architecture(child["platform"])
        if f"linux/{arch}" in platforms:
            raise ValueError(f"duplicate OCI platform: linux/{arch}")
        image = document(read_json(blob(child, OCI_IMAGE)), OCI_IMAGE)
        config = read_json(blob(image["config"], OCI_CONFIG))
        layers = image.get("layers")
        if architecture(config) != arch:
            raise ValueError(f"OCI image config does not match Linux/{arch}")
        if isinstance(config.get("rootfs"), dict):
            exact_keys(config["rootfs"], "type", "diff_ids")
        diff_ids = layer_diff_ids(config, layers, f"linux/{arch}")
        if not layers:
            raise ValueError(f"empty OCI image layers: linux/{arch}")
        for layer, diff_id in zip(layers, diff_ids, strict=True):
            path = blob(layer, OCI_LAYER)
            if uncompressed_digest(path) != diff_id:
                raise ValueError(f"OCI layer diff ID mismatch for linux/{arch}: {layer['digest']}")
        platforms[f"linux/{arch}"] = child["digest"]
    if platforms.keys() != {f"linux/{arch}" for arch in ARCHITECTURES}:
        raise ValueError("expected one Linux image for each staged architecture")
    if set((layout / "blobs/sha256").iterdir()) != checked.keys():
        raise ValueError("unexpected unreferenced OCI blobs")
    return {"index": expected, "platforms": platforms}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("layout", type=Path)
    parser.add_argument("build_metadata", type=Path)
    args = parser.parse_args()
    try:
        print(json.dumps(verify_layout(args.layout, args.build_metadata), sort_keys=True))
    except (KeyError, OSError, TypeError, ValueError) as exc:
        parser.exit(1, f"staged OCI export rejected: {exc}\n")
