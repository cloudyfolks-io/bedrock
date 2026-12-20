"""Assemble the fresh guest's known input tree in protected host custody."""

import hashlib
import os
import shutil
from collections.abc import Mapping
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType

import release_core_ceph_osd as ceph
import release_core_etcd_preload as etcd_preload
import release_core_fresh_install as install
import release_core_managed_etcd as etcd
import release_core_panel as panel
import release_core_panel_fixture as panel_fixture
from release_core_evidence import _attempt_identity, _json_bytes
from release_core_runtime import FRAME_SCHEMA, PHASES
from release_smoke_forward import (
    MAX_ARCHIVE_SIZE, SUMS, checked_sums, git_forward, names, private_path, stable_file, verify_git_signatures,
)
from release_smoke_guest import RECORD_LIMIT, SQLITE_CRI_UUID, SQLITE_CRI_UUID_FILE, safe_path, sqlite_cri_uuid_bytes
from release_smoke_inputs import _owned_directory, _snapshot
from release_smoke_receipt import SHA256, _matches, _require_fields
from release_smoke_sqlite import RUNTIME_SCRIPT
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, private_scratch


FIXTURE_LIMITS = MappingProxyType({
    Path(RUNTIME_SCRIPT): 128 * 1024,
    ceph.SCRIPT: 16 * 1024,
    panel.SCRIPT: 16 * 1024,
    panel.TEST_BIN: MAX_ARCHIVE_SIZE,
    **dict.fromkeys(panel_fixture.INPUTS, 1024 * 1024),
    **{Path(name): RECORD_LIMIT for name in etcd.INPUT_FILES},
    Path(etcd.MARKER_PROBE): 32 * 1024**2,
})
FIXTURE_EXECUTABLES = frozenset({
    Path(RUNTIME_SCRIPT), ceph.SCRIPT, panel.SCRIPT, panel.TEST_BIN,
    panel_fixture.SCRIPT, Path(etcd.SCRIPT), Path(etcd.MARKER_PROBE),
})


@dataclass(frozen=True)
class FreshGuestInputs:
    source: Path
    input_files: tuple[Path, ...]
    _digests: Mapping
    _state: Mapping

    def verify(self, root):
        """Check the exact inodes and bytes at a view. Mount isolation is a separate proof."""
        _snapshot(root, self._digests, expected=self._state)


@contextmanager
def own_fresh_guest_source(scratch, teardown_handoff):
    """Reserve an empty private source before the coordinator installs its stage handlers.

    The service must prove that its handoffs and helpers are gone on every exit.
    Keep the source if teardown cannot confirm this. The service owns the mount
    and must also remove it inside the coordinator's handoff context.
    """
    if not callable(teardown_handoff):
        raise ValueError("fresh guest source requires trusted handoff teardown")
    with _owned_directory(private_scratch(scratch), teardown_handoff) as (source, arm_handoff):
        arm_handoff()
        yield source


def _prepared_frames(run, frames, identity):
    frames = dict(frames)
    phases = {f"core-runtime-inputs-{phase}.json": phase for phase in PHASES[run.stage]}
    expected_names = set(phases)
    if SQLITE_CRI_UUID_FILE in frames:
        expected_names.add(SQLITE_CRI_UUID_FILE)
        raw, digest = frames[SQLITE_CRI_UUID_FILE]
        record = _json_bytes(raw, limit=RECORD_LIMIT)
        _require_fields(record, ("guest", "disk", "serial", "filesystem_uuid"), SQLITE_CRI_UUID_FILE)
        uuid = record["filesystem_uuid"]
        if (not _matches(SQLITE_CRI_UUID, uuid) or raw != sqlite_cri_uuid_bytes(run.guest.name, uuid)
                or hashlib.sha256(raw).hexdigest() != digest):
            raise ValueError("fresh SQLite CRI disk UUID launch data differs from its pin")
    _require_fields(frames, expected_names, "prepared fresh runtime frames")
    targets = []
    for name, phase in phases.items():
        raw, digest = frames[name]
        frame = _json_bytes(raw)
        expected = {
            "schema": FRAME_SCHEMA, **identity, "stage": run.stage, "phase": phase,
            "guest": run.guest.name, "lima_home": str(run.guest.lima_home),
        }
        _require_fields(frame, (*expected, "target"), name)
        if any(frame[key] != value for key, value in expected.items()) or hashlib.sha256(raw).hexdigest() != digest:
            raise ValueError(f"fresh runtime frame differs from its approved attempt or pin: {name}")
        targets.append(frame["target"])
        frames[name] = (raw, digest)
    if targets[0] != targets[1]:
        raise ValueError("fresh runtime frames differ in their release image graph")
    return frames


def assemble_fresh_guest_inputs(source, *, run, inputs, frames, repo, crictl, crictl_sha256, fixtures,
                                supplemental_etcd=None, etcd_preload_binary=None):
    """Populate an empty source owned by the service; discard partial trees on failure.

    Pass check_smoke_inputs's output from the protected artifact view and the
    coordinator's frames for this run, including its optional per-guest disk UUID.
    The trusted service supplies `repo`,
    an independent raw crictl pin, and `fixtures` (relative name to private host
    path and SHA-256). Supply `release/images.txt` from the exact bundle and
    the panel test binary built from the approved harness. The service
    separately approves the base, proves the read-only handoff, and verifies
    the mounted view before constructing a FreshGuestHandoff.
    For managed etcd, supply supplemental_etcd=(private archive path, approved
    SHA-256 from the verified supplemental graph) and etcd_preload_binary=
    (private loader path, independently approved loader SHA-256).
    """
    install._identity(run)
    binding = dict(inputs["binding"])
    identity = _attempt_identity(binding, run.nonce)
    if run.binding_sha256 != identity["binding_sha256"]:
        raise ValueError("fresh guest assembly differs from the approved artifact")
    deadline = min(run.not_after, inputs["expires_at"])

    def require_current():
        if datetime.now(timezone.utc) >= deadline:
            raise ValueError("fresh guest input assembly expired")

    require_current()
    if (supplemental_etcd is None) != (etcd_preload_binary is None):
        raise ValueError("fresh guest assembly requires both approved etcd tar and loader")
    artifact = inputs["directory"]
    private_path(source, directory=True)
    safe_path(source)
    if (any(source.iterdir()) or any(source.is_relative_to(path) or path.is_relative_to(source)
                                     for path in (artifact, run.directory))):
        raise ValueError("fresh guest input source must be empty and separate")

    assets = inputs["asset_directory"]
    safe_path(assets)
    relative_assets = assets.relative_to(artifact)
    archive, binaries = names(binding["tag"])
    binary = binaries[0]
    if (".." in relative_assets.parts or inputs["bundle"] != assets / archive
            or inputs["linux_binaries"]["amd64"] != assets / binary):
        raise ValueError("fresh guest assets differ from the checked handoff paths")
    sums = checked_sums(assets / SUMS, binding["sha256sums_sha256"], (archive, *binaries))
    if sums[archive] != binding["bundle_sha256"]:
        raise ValueError("signed checksums differ from the approved fresh bundle")

    prepared = _prepared_frames(run, frames, identity)
    fixtures = dict(fixtures)
    _require_fields(fixtures, FIXTURE_LIMITS, "approved fresh guest fixture files")
    source_sha = binding["source_sha"]
    commit = git_forward(repo, "cat-file", "commit", source_sha).stdout
    header = f"commit {len(commit)}\0".encode("ascii")
    if hashlib.sha1(header + commit, usedforsecurity=False).hexdigest() != source_sha:
        raise ValueError("fresh harness Git object does not match the bound source commit")
    verify_git_signatures(repo, (("verify-commit", source_sha),))
    harness = install.fresh_install_files(repo, binding)
    executables = FIXTURE_EXECUTABLES | {relative_assets / binary, install.CRICTL}
    executables |= {name for name, (_, executable) in harness.items() if executable}
    digests = {}

    @contextmanager
    def write_file(relative, digest):
        require_current()
        if relative in digests:
            raise ValueError(f"duplicate fresh guest input: {relative}")
        target = source / relative
        target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with os.fdopen(os.open(target, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600), "wb") as output:
            yield output
        digests[relative] = digest

    def copy_file(relative, path, digest, maximum):
        if not _matches(SHA256, digest):
            raise ValueError(f"invalid approved fresh guest digest: {relative}")
        checksum = hashlib.sha256()
        with stable_file(path, maximum) as (stream, size):
            if shutil.disk_usage(source).free < size + DISK_RESERVE:
                raise ValueError("insufficient disk space to assemble fresh guest inputs")
            with write_file(relative, digest) as output:
                remaining = size
                while remaining and (chunk := stream.read(min(CHUNK_SIZE, remaining))):
                    require_current()
                    output.write(chunk)
                    checksum.update(chunk)
                    remaining -= len(chunk)
                if remaining or stream.read(1) or checksum.hexdigest() != digest:
                    raise ValueError(f"fresh guest input digest or size mismatch: {relative}")

    for name, (raw, _) in sorted(harness.items()):
        with write_file(name, hashlib.sha256(raw).hexdigest()) as output:
            output.write(raw)
    for name, (raw, digest) in sorted(prepared.items()):
        with write_file(Path(name), digest) as output:
            output.write(raw)
    for name, (path, digest) in sorted(fixtures.items()):
        copy_file(name, path, digest, FIXTURE_LIMITS[name])
    if supplemental_etcd is not None:
        path, digest = supplemental_etcd
        script = etcd_preload.preload_script()
        with write_file(etcd_preload.SCRIPT, etcd_preload.SCRIPT_SHA256) as output:
            output.write(script)
        executables |= {etcd_preload.SCRIPT, etcd_preload.BINARY}
        copy_file(etcd_preload.ARCHIVE, path, digest, MAX_ARCHIVE_SIZE)
        path, digest = etcd_preload_binary
        copy_file(etcd_preload.BINARY, path, digest, etcd_preload.BINARY_LIMIT)
    copy_file(install.CRICTL, crictl, crictl_sha256, install.CRICTL_LIMIT)
    install.check_crictl(source / install.CRICTL, crictl_sha256)
    copy_file(relative_assets / SUMS, assets / SUMS, binding["sha256sums_sha256"], 64 * 1024)
    for name in (archive, binary):
        copy_file(relative_assets / name, assets / name, sums[name], MAX_ARCHIVE_SIZE)

    state = _snapshot(source, digests, executables=executables)
    require_current()
    return FreshGuestInputs(source, tuple(sorted(digests)), MappingProxyType(digests), MappingProxyType(state))
