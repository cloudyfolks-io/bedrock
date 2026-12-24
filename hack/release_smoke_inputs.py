"""Prepare the verified offline bytes for a grouped Bedrock smoke run."""

import os
import shutil
import signal
import stat
import sys
import tempfile
import threading
import time
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType
from typing import Mapping

from release_bundle_contents import json_mapping
from release_offline_staging import verify_offline_staging
from release_pre_tag import EVIDENCE_LIMIT, check_pinned_bytes
from release_promotion import API, staged_attempt
from release_smoke_receipt import INDEX, _check_binding, _github_time, _matches, _require_fields
from release_stage_assets import CHUNK_SIZE, DISK_RESERVE, _digest, _file_state, private_scratch

# Matches release/values/fabric.yaml and the confirmed signed Fabric v1.2.9 receipt.
FABRIC_REF = (
    "ghcr.io/cloudyfolks-io/fabric:v1.2.9@"
    "sha256:2d267abc85b50db0664572771852f4e5223c48fcd7a19a1efe3081e945ace715"
)
BUNDLE_PINS = ("k0s_version", "k0s_airgap_digest", "fabric_verifier_digest")
STOP_SIGNALS = (signal.SIGTERM, signal.SIGHUP, signal.SIGINT)
THREAD_EXIT_SECONDS = 5


@dataclass(frozen=True)
class PreparedSmokeInputs:
    directory: Path
    binding: Mapping
    expires_at: datetime
    _paths: Mapping
    _digests: Mapping
    _state: Mapping


def _require_unexpired(expires_at):
    if datetime.now(timezone.utc) >= expires_at:
        raise ValueError("approved smoke staging artifact is expired")


def _verified_expiry(stage_evidence, digest, binding):
    check_pinned_bytes(stage_evidence, digest, EVIDENCE_LIMIT, "smoke stage evidence")
    evidence = json_mapping(stage_evidence)

    def read_api(endpoint, *_args):
        if endpoint not in evidence:
            raise ValueError(f"missing pinned GitHub evidence for {endpoint}")
        return evidence[endpoint]

    _, artifact, _ = staged_attempt(binding, read_api(f"{API}/branches/main"), read_api=read_api)
    return _github_time(artifact, "expires_at")


def _remove_owned_directory(directory, owner_fd, teardown_handoff):
    if teardown_handoff is not None:
        unconfirmed = f"smoke handoff teardown unconfirmed; retained source at {directory}"
        try:
            confirmed = teardown_handoff(directory) is True
        except Exception as exc:
            raise RuntimeError(unconfirmed) from exc
        if not confirmed:
            raise RuntimeError(unconfirmed)
    if not os.path.samestat(os.fstat(owner_fd), directory.lstat()):
        raise RuntimeError(f"smoke source directory changed; refused cleanup at {directory}")
    shutil.rmtree(directory)


def _interruption(signum):
    return InterruptedError(f"smoke inputs interrupted by {signal.Signals(signum).name}")


def _only_one_task():
    # A joined thread stays listed until the kernel has ended it.
    deadline = time.monotonic() + THREAD_EXIT_SECONDS
    while len(os.listdir("/proc/self/task")) != 1:
        if time.monotonic() >= deadline:
            return False
        time.sleep(0.001)
    return True


def require_single_threaded_launcher():
    if (threading.current_thread() is not threading.main_thread() or threading.active_count() != 1
            or (sys.platform == "linux" and not _only_one_task())):
        raise ValueError("smoke inputs require a single-threaded main launcher")


@contextmanager
def _owned_directory(parent, teardown_handoff):
    require_single_threaded_launcher()
    directory = None
    owner_fd = None
    armed = False
    cleaning = False
    first_signal = None
    interruption = None
    failure = None
    handlers = {}

    def arm_handoff():
        nonlocal armed
        armed = True

    def stop(signum, _frame):
        nonlocal first_signal, interruption
        if first_signal is None:
            first_signal = signum
            if not cleaning and sys.exception() is None:
                interruption = _interruption(signum)
                raise interruption

    # Arm deferral inside the outer cleanup guard so an interruption at the
    # body-to-cleanup transition still unwinds through owned teardown.
    try:
        try:
            previous_mask = signal.pthread_sigmask(signal.SIG_BLOCK, STOP_SIGNALS)
            try:
                for signum in STOP_SIGNALS:
                    handlers[signum] = signal.signal(signum, stop)
                directory = Path(tempfile.mkdtemp(prefix="bedrock-smoke.", dir=parent))
                owner_fd = os.open(directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            finally:
                signal.pthread_sigmask(signal.SIG_SETMASK, previous_mask)
            yield directory, arm_handoff
        finally:
            cleaning = True
    except BaseException as exc:
        failure = exc
        raise
    finally:
        try:
            if owner_fd is not None:
                try:
                    _remove_owned_directory(directory, owner_fd, teardown_handoff if armed else None)
                finally:
                    os.close(owner_fd)
        except Exception as exc:
            if failure is None or failure is interruption:
                failure = exc
                raise
            failure.add_note(f"Smoke input cleanup failed: {exc}")
        finally:
            for signum, handler in handlers.items():
                signal.signal(signum, handler)
            if first_signal is not None:
                pending = _interruption(first_signal)
                if failure is None:
                    raise pending
                if failure is not interruption:
                    failure.add_note(str(pending))


def _assemble_bundle(bundle, expected):
    parts = sorted(bundle.parent.glob(f"{bundle.name}.part[0-9][0-9]"))
    if shutil.disk_usage(bundle.parent).free < DISK_RESERVE + sum(part.stat().st_size for part in parts):
        raise ValueError("insufficient disk space to assemble the verified smoke bundle")
    with bundle.open("x+b") as output:
        for part in parts:
            with part.open("rb") as source:
                shutil.copyfileobj(source, output, CHUNK_SIZE)
        output.seek(0)
        if _digest(output) != expected:
            raise ValueError("assembled smoke bundle checksum mismatch")
        os.fchmod(output.fileno(), 0o400)


def _identity(info):
    return _file_state(info), info.st_mode, info.st_uid


def _snapshot(root, digests, *, executables=(), expected=None):
    if not root.is_absolute() or root.resolve(strict=True) != root:
        raise ValueError("smoke input root must be canonical")
    directories = {parent for path in digests for parent in path.parents}
    observed = {}

    def raise_walk_error(error):
        raise error

    for path, children, names, dir_fd in os.fwalk(root, onerror=raise_walk_error, follow_symlinks=False):
        relative = Path(path).relative_to(root)
        if relative not in directories or any(relative / child not in directories for child in children):
            raise ValueError("unexpected smoke input directory")
        if expected is None:
            os.fchmod(dir_fd, 0o700)
        info = os.fstat(dir_fd)
        observed[relative] = _identity(info)
        if expected is not None and observed[relative] != expected[relative]:
            raise ValueError(f"smoke input directory identity changed: {relative}")
        for name in names:
            key = relative / name
            if key not in digests:
                raise ValueError(f"unexpected smoke input file: {key}")
            fd = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=dir_fd)
            with os.fdopen(fd, "rb") as stream:
                info = os.fstat(fd)
                if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
                    raise ValueError(f"unsafe smoke input file: {key}")
                if expected is None:
                    os.fchmod(fd, 0o500 if key in executables else 0o400)
                    info = os.fstat(fd)
                observed[key] = _identity(info)
                if expected is not None and (observed[key] != expected[key] or _digest(stream) != digests[key]):
                    raise ValueError(f"smoke input identity or checksum changed: {key}")
                if (observed[key] != _identity(os.fstat(fd))
                        or observed[key] != _identity(os.stat(name, dir_fd=dir_fd, follow_symlinks=False))):
                    raise ValueError(f"smoke input changed during inspection: {key}")
    if observed.keys() != directories | digests.keys() or observed[Path(".")] != _identity(root.lstat()):
        raise ValueError("smoke input tree changed or is incomplete")
    return observed


@contextmanager
def prepare_smoke_inputs(zip_path, *, out_parent, approval, stage_evidence, trusted_root, teardown_handoff):
    """Own prepared inputs in a launcher that stays single-threaded.

    Supply approval and the Sigstore root from independent protected configuration.
    `stage_evidence` is authenticated GitHub GET evidence serialized as a JSON
    endpoint map (paginated jobs are slurped). Its digest is pinned by the approval.
    Expiry comes from the exact artifact accepted by the stage provenance verifier.
    The independently configured `teardown_handoff(source)` is armed before
    yield and runs on every subsequent exit, even when no handoff was made.
    It must stop and reap handoff operations and return exactly True only
    after proving every handoff is absent. Otherwise the source is retained
    and context exit fails.
    """
    if not callable(teardown_handoff):
        raise ValueError("smoke inputs require a trusted handoff teardown callback")
    _require_fields(approval, ("binding", "stage_evidence_digest", *BUNDLE_PINS), "smoke approval")
    _check_binding(approval["binding"])
    binding = approval["binding"].copy()
    if binding["fabric_ref"] != FABRIC_REF:
        raise ValueError("smoke binding must use the confirmed Fabric v1.2.9 index")
    approved = {field: approval[field] for field in BUNDLE_PINS}
    if not isinstance(approved["k0s_version"], str) or not approved["k0s_version"]:
        raise ValueError("an approved k0s version is required")
    if not all(_matches(INDEX, approved[field]) for field in BUNDLE_PINS[1:]):
        raise ValueError("approved k0s airgap and Fabric verifier digests are required")
    expires_at = _verified_expiry(stage_evidence, approval["stage_evidence_digest"], binding)
    _require_unexpired(expires_at)

    with _owned_directory(private_scratch(out_parent), teardown_handoff) as (directory, arm_handoff):
        verified = verify_offline_staging(
            zip_path, out_parent=directory, binding=binding, approved=approved, trusted_root=trusted_root, retain_oci=True,
        )
        _require_unexpired(expires_at)
        assets = verified["asset_directory"]
        prefix = f"bedrock-{binding['tag']}"
        bundle = assets / f"{prefix}-bundle-amd64.tar.zst"
        _assemble_bundle(bundle, binding["bundle_sha256"])
        binaries = {arch: assets / f"{prefix}-linux-{arch}" for arch in ("amd64", "arm64")}
        file_digests = verified["file_digests"] | {bundle: binding["bundle_sha256"]}
        for path in assets.iterdir():
            if path not in file_digests:
                path.unlink()
        digests = {path.relative_to(directory): digest for path, digest in file_digests.items()}
        paths = {
            "asset_directory": assets, "raw_oci": verified["raw_oci"],
            "oci_layout": verified["oci_layout"], "bundle": bundle,
        }
        paths.update({arch: path for arch, path in binaries.items()})
        relative = {name: path.relative_to(directory) for name, path in paths.items()}
        state = _snapshot(directory, digests, executables={relative[arch] for arch in binaries})
        _require_unexpired(expires_at)
        prepared = PreparedSmokeInputs(
            directory, MappingProxyType(binding), expires_at, MappingProxyType(relative),
            MappingProxyType(digests), MappingProxyType(state),
        )
        arm_handoff()
        yield prepared


def check_smoke_inputs(prepared, *, handoff_root):
    """Verify exact files at the launcher's private read-only handoff; return usable paths.

    The launcher must prevent stage processes and competing writers from reaching
    any writable alias to these inodes for the entire consumption lifetime.
    Use a private read-only bind with the writable source isolated, or separate
    producer/consumer permissions that exclude all other writers. These checks
    detect substitution and corruption; they do not establish that isolation.
    """
    _require_unexpired(prepared.expires_at)
    _snapshot(handoff_root, prepared._digests, expected=prepared._state)
    _require_unexpired(prepared.expires_at)
    paths = {name: handoff_root / path for name, path in prepared._paths.items()}
    binaries = {arch: paths.pop(arch) for arch in ("amd64", "arm64")}
    return {
        **paths, "directory": handoff_root, "linux_binaries": binaries,
        "binding": dict(prepared.binding), "expires_at": prepared.expires_at,
    }
