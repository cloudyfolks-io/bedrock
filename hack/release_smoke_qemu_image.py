"""Inspect the offline QEMU fixture's pinned base image without opening dependencies."""

import hashlib
import os
import re
import stat
import struct
import sys
from contextlib import ExitStack
from pathlib import Path


QCOW_MAGIC = b"QFI\xfb"
QCOW_HEADER = struct.Struct(">4sIQIIQIIQQIIQ")
QCOW_V3_FIELDS = struct.Struct(">QQQII")
QCOW_EXTENSION = struct.Struct(">II")
QCOW_FEATURE_NAMES = 0x6803F857
MIN_CLUSTER_BITS = 9
MAX_CLUSTER_BITS = 21
MAX_IMAGE_BYTES = 16 * 1024**3  # Same file-size cap as the grouped smoke launcher.
MAX_VIRTUAL_BYTES = 160 * 1024**3  # Smallest root disk allocated by the launcher.
HASH_CHUNK = 1024**2


def _check_qcow_extensions(cluster: bytes, offset: int) -> None:
    found_feature_names = False
    while offset + QCOW_EXTENSION.size <= len(cluster):
        kind, length = QCOW_EXTENSION.unpack_from(cluster, offset)
        offset += QCOW_EXTENSION.size
        if not kind:
            if length or any(cluster[offset:]):
                raise ValueError("invalid QCOW2 header extension terminator")
            return

        padded_end = offset + ((length + 7) & ~7)
        if padded_end > len(cluster):
            raise ValueError("QCOW2 header extension exceeds the first cluster")
        # The feature-name table describes available features; it enables none.
        if kind != QCOW_FEATURE_NAMES or found_feature_names:
            raise ValueError("unsupported or duplicate QCOW2 header extension")
        if not length or length % 48:
            raise ValueError("invalid QCOW2 feature-name table length")
        features = set()
        for entry in range(offset, offset + length, 48):
            feature = (cluster[entry], cluster[entry + 1])
            if feature[0] > 2 or feature[1] > 63 or feature in features:
                raise ValueError("invalid QCOW2 feature-name table entry")
            features.add(feature)
        found_feature_names = True
        offset = padded_end

    raise ValueError("missing QCOW2 header extension terminator")


def _check_qcow_header(prefix: bytes, file_size: int) -> None:
    if len(prefix) < QCOW_HEADER.size:
        raise ValueError("truncated QCOW2 header")
    (magic, version, backing_offset, backing_length, cluster_bits, virtual_size, crypt,
     l1_entries, l1_offset, refcount_offset, refcount_clusters, snapshots, snapshot_offset) = (
        QCOW_HEADER.unpack_from(prefix)
    )
    if magic != QCOW_MAGIC or version not in (2, 3):
        raise ValueError("unsupported QCOW2 magic or version")
    if backing_offset or backing_length:
        raise ValueError("QCOW2 backing files are forbidden")
    if crypt or snapshots or snapshot_offset:
        raise ValueError("QCOW2 encryption and snapshots are unsupported")
    if not MIN_CLUSTER_BITS <= cluster_bits <= MAX_CLUSTER_BITS:
        raise ValueError("invalid QCOW2 cluster size")
    cluster_size = 1 << cluster_bits
    if len(prefix) < cluster_size:
        raise ValueError("truncated QCOW2 first cluster")
    if not 0 < virtual_size <= MAX_VIRTUAL_BYTES or virtual_size % 512:
        raise ValueError("invalid QCOW2 virtual size")

    header_length = QCOW_HEADER.size
    if version == 3:
        incompatible, compatible, autoclear, refcount_order, header_length = QCOW_V3_FIELDS.unpack_from(
            prefix, QCOW_HEADER.size
        )
        # Only standard L2 entries and default compression are used by the retained image.
        if incompatible or compatible & ~1 or autoclear or refcount_order > 6:
            raise ValueError("unsupported QCOW2 features or reference count order")
        if header_length not in (104, 112) or any(prefix[104:header_length]):
            raise ValueError("unsupported QCOW2 v3 header length or optional fields")

    l1_size = l1_entries * 8
    refcount_size = refcount_clusters * cluster_size
    if (virtual_size > l1_entries * (cluster_size // 8) * cluster_size
            or l1_size > 32 * 1024**2 or not 0 < refcount_size <= 8 * 1024**2):
        raise ValueError("invalid QCOW2 metadata table size")
    if (l1_offset < cluster_size or l1_offset % cluster_size or l1_offset + l1_size > file_size
            or refcount_offset < cluster_size or refcount_offset % cluster_size
            or refcount_offset + refcount_size > file_size
            or (l1_offset < refcount_offset + refcount_size and refcount_offset < l1_offset + l1_size)):
        raise ValueError("invalid QCOW2 metadata table offsets")
    _check_qcow_extensions(prefix[:cluster_size], header_length)


def _file_state(info: os.stat_result) -> tuple:
    return (info.st_dev, info.st_ino, info.st_mode, info.st_uid, info.st_nlink, info.st_size,
            info.st_mtime_ns, info.st_ctime_ns)


def check_image(path: Path, image_format: str, expected_sha256: str) -> dict:
    """Return the v2 check-image object for an unchanged, standalone local base image.

    The caller must use the explicit checked format and protect the path through
    any later open. This check neither launches a helper nor grants a durable
    guarantee about a path after it returns.
    """
    if sys.platform != "linux" or not hasattr(os, "O_PATH"):
        raise ValueError("base image inspection requires Linux O_PATH and procfs")
    if image_format not in ("raw", "qcow2"):
        raise ValueError("unsupported base image format")
    if not isinstance(expected_sha256, str) or not re.fullmatch(r"[0-9a-f]{64}", expected_sha256):
        raise ValueError("invalid base image SHA-256 pin")
    if path.anchor != "/" or not path.name or ".." in path.parts:
        raise ValueError("base image path must be absolute without traversal")

    directory_flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    with ExitStack() as opened:
        parent = os.open(path.anchor, directory_flags)
        opened.callback(os.close, parent)
        directories = []
        for part in path.parts[1:-1]:
            child = os.open(part, directory_flags, dir_fd=parent)
            opened.callback(os.close, child)
            directories.append((parent, part, child))
            parent = child

        named = os.stat(path.name, dir_fd=parent, follow_symlinks=False)
        # O_PATH pins the entry without opening a substituted device for I/O.
        path_fd = os.open(path.name, os.O_PATH | os.O_NOFOLLOW, dir_fd=parent)
        opened.callback(os.close, path_fd)
        info = os.fstat(path_fd)
        original = _file_state(info)
        if original != _file_state(named):
            raise ValueError("base image changed before inspection")
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
                or info.st_nlink != 1 or not 0 < info.st_size <= MAX_IMAGE_BYTES):
            raise ValueError("base image must be an owned, bounded regular file with one link")

        fd = os.open(f"/proc/self/fd/{path_fd}", os.O_RDONLY)
        opened.callback(os.close, fd)
        if _file_state(os.fstat(fd)) != original:
            raise ValueError("base image changed before inspection")
        stream = opened.enter_context(os.fdopen(fd, "rb", closefd=False))

        # Inspect bytes from the same bounded stream that supplies the digest.
        prefix_limit = 1 << MAX_CLUSTER_BITS if image_format == "qcow2" else len(QCOW_MAGIC)
        prefix = stream.read(min(info.st_size, prefix_limit))
        digest = hashlib.sha256(prefix)
        remaining = info.st_size - len(prefix)
        while remaining:
            chunk = stream.read(min(remaining, HASH_CHUNK))
            if not chunk:
                raise ValueError("base image was truncated during inspection")
            digest.update(chunk)
            remaining -= len(chunk)
        actual_sha256 = digest.hexdigest()
        if actual_sha256 != expected_sha256:
            raise ValueError("base image SHA-256 mismatch")

        if image_format == "qcow2":
            _check_qcow_header(prefix, info.st_size)
        elif prefix == QCOW_MAGIC:
            raise ValueError("QCOW2 image cannot be checked as raw")

        if _file_state(os.stat(path.name, dir_fd=parent, follow_symlinks=False)) != original:
            raise ValueError("base image path changed during inspection")
        for directory, part, child in reversed(directories):
            named = os.stat(part, dir_fd=directory, follow_symlinks=False)
            if not os.path.samestat(os.fstat(child), named):
                raise ValueError("base image directory changed during inspection")
        if _file_state(os.fstat(fd)) != original:
            raise ValueError("base image changed during inspection")

    return {"format": image_format, "sha256": actual_sha256, "backing": None, "external_data": None}
