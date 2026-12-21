"""Install the verified offline release in one owned fresh-stage guest."""

import hashlib
import os
from pathlib import Path

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _attempt_identity, _json_bytes
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, LIVE_OBJECT_ID, SUMS, checked_file, checked_sums, clean_guest_command_exit, names, private_bytes,
    stable_file,
)
from release_smoke_forward_stage import harness_files
from release_smoke_guest import GuestRunner, SQLITE_CRI_UUID_FILE, safe_path, sqlite_cri_uuid_bytes
from release_smoke_receipt import SHA256, _check_binding, _matches, _require_fields
from release_smoke_sqlite_log_mount import require_log_uuid


STAGE = "fresh_install_sqlite"
SCHEMA = "bedrock-fresh-install/v1"
CHECK = "install"
SCRIPT = Path("e2e-fresh-install-guest.sh")
SCRIPT_SHA256 = "29d2009312092d61e9fb8ad73e93ce599236f4dba82649249f2c2a63660fa20c"
GUEST_FILES = {
    SCRIPT: SCRIPT_SHA256,
    Path("release_smoke_sqlite_log_mount.py"): "2dad1ec38bf744a2464a84c27d15484b79c49fe675659852fc1dcea5e57a8926",
    Path("release_smoke_sqlite_serial_guest.py"): "6f52b3716ddc7c94ce71538fa4fd35da9711337840aba9764732f09297cd7dc1",
}
CRICTL = Path("crictl")
CRICTL_LIMIT = 128 * 1024**2
HARNESS_ROOT = Path("source-harness")
# Git modes and SHA-256 of the harness at the release source. All three files
# changed after the reviewed signed c6685466 source: hack/e2e-init.sh installs a
# k0s kubectl wrapper and expects the nmstate handler only with NetworkManager,
# and the shared egress e2e fixtures changed hack/e2e-init.sh, hack/e2e/lib.sh
# and hack/e2e/cluster.yaml.tmpl. The test of c6685466 pins its own bytes.
HARNESS = {
    "hack/e2e-init.sh": ("100755", "2a9db7ef71ee14aa48c5c39cf759462eec386318df789d6f4d234df55752cd09"),
    "hack/e2e/cluster.yaml.tmpl": ("100644", "908d47885f619f88013f7ba03d49cfe9254e1039152d5f2bb3f1886476ac16c2"),
    "hack/e2e/lib.sh": ("100644", "66398a877a951371cd4d6a72466815d651c7f5dc4c19db04409dabd2cda10ba1"),
}
LOG = "work-fresh-install.log"
EXIT = "work-fresh-install-exit.json"
LIMITS = {LOG: 4096, EXIT: FORWARD_EXIT_LIMIT}


def fresh_install_files(repo, binding):
    """Return exact harness files to seal with the verified assets before starting the guest."""
    _check_binding(binding)
    files = {}
    for path, digest in GUEST_FILES.items():
        raw = Path(__file__).with_name(path.name).read_bytes()
        if hashlib.sha256(raw).hexdigest() != digest:
            raise ValueError(f"installed fresh guest script differs from the reviewed bytes: {path}")
        files[path] = (raw, path == SCRIPT)
    return {
        **files,
        **harness_files(repo, binding["source_sha"], HARNESS_ROOT, HARNESS, HARNESS),
    }


def _identity(run):
    if (not isinstance(run, StageRun) or run.stage != STAGE or run.checks != CORE_STAGE_CHECKS[STAGE]
            or not _matches(NONCE, run.nonce) or not _matches(SHA256, run.binding_sha256)
            or not isinstance(run.guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", run.guest.name)
            or run.guest.lima_home != Path("/var/tmp") / f"brup.{run.guest.name[3:]}"):
        raise ValueError("fresh install requires an approved stage and guest")
    return {"schema": SCHEMA, "guest": run.guest.name, "nonce": run.nonce, "binding_sha256": run.binding_sha256}


def check_crictl(path, digest):
    if not _matches(SHA256, digest):
        raise ValueError("fresh install requires independently pinned crictl")
    with stable_file(path, CRICTL_LIMIT) as (tool, _):
        header = tool.read(20)
        if (header[:7] != b"\x7fELF\x02\x01\x01" or header[7:8] not in (b"\x00", b"\x03")
                or header[16:18] not in (b"\x02\x00", b"\x03\x00")
                or header[18:20] != b"\x3e\x00"):
            raise ValueError("crictl must be a Linux amd64 executable")
        tool.seek(0)
        if hashlib.file_digest(tool, "sha256").hexdigest() != digest:
            raise ValueError("crictl differs from its approval pin")


def capture_fresh_install(run, *, runner, inputs, crictl_sha256, sqlite_log_uuid=None):
    """Use the offline verifier's paths and SHA256SUMS in the isolated mount.

    The launcher supplies the independent digest of the mounted amd64 crictl binary.
    It supplies the UUIDv4 from the independently pinned host-owned disk attachment.
    The launcher owns the runner, its mount isolation proof, and cleanup.
    Retain the returned UID and native pins for subsequent checks and replay.
    """
    identity = _identity(run)
    binding = inputs["binding"]
    if (_attempt_identity(binding, run.nonce)["binding_sha256"] != run.binding_sha256
            or not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.not_after != run.not_after or runner.disk is None
            or not runner.ready or runner.cleanup_attempted or runner.reap_unconfirmed
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity
            or not os.statvfs(runner.inputs).f_flag & os.ST_RDONLY):
        raise ValueError("fresh install requires the owned single-OSD runner and read-only handoff")
    runner.check_inputs()
    disk_args = ()
    if runner.sqlite_cri_disk is not None:
        require_log_uuid(sqlite_log_uuid)
        if (runner.sqlite_cri_uuid != sqlite_log_uuid or runner.sqlite_cri_disk != f"sqlite-cri-{run.guest.name[3:]}"
                or Path(SQLITE_CRI_UUID_FILE) not in runner.input_files):
            raise ValueError("fresh install UUID or disk differs from the guest allocation")
        raw = sqlite_cri_uuid_bytes(run.guest.name, sqlite_log_uuid)
        checked_file(runner.inputs / SQLITE_CRI_UUID_FILE, hashlib.sha256(raw).hexdigest(), len(raw), size=len(raw))
        disk_args = (sqlite_log_uuid,)
    elif (sqlite_log_uuid is not None or runner.sqlite_cri_uuid is not None
          or Path(SQLITE_CRI_UUID_FILE) in runner.input_files):
        raise ValueError("fresh install received an unallocated SQLite CRI disk")
    if CRICTL not in runner.input_files:
        raise ValueError("fresh install requires an independently pinned mounted crictl")
    check_crictl(runner.inputs / CRICTL, crictl_sha256)

    version = binding["tag"]
    archive, binaries = names(version)
    assets = inputs["asset_directory"]
    safe_path(assets)
    if (not assets.is_relative_to(runner.inputs) or inputs["bundle"] != assets / archive
            or inputs["linux_binaries"]["amd64"] != assets / binaries[0]
            or any((assets / name).relative_to(runner.inputs) not in runner.input_files
                   for name in (archive, binaries[0], SUMS))):
        raise ValueError("fresh install paths differ from the verified artifact handoff")
    sums = checked_sums(assets / SUMS, binding["sha256sums_sha256"], [archive, *binaries])
    if sums[archive] != binding["bundle_sha256"]:
        raise ValueError("signed checksums differ from the approved fresh bundle")
    harness = {HARNESS_ROOT / name: digest for name, (_, digest) in HARNESS.items()}
    for path, digest in (GUEST_FILES | harness).items():
        if path not in runner.input_files:
            raise ValueError("fresh install requires the reviewed mounted harness")
        checked_file(runner.inputs / path, digest, 64 * 1024)
    pins = runner.capture_fresh_check(
        SCRIPT, (str(assets), version, sums[archive], sums[binaries[0]],
                 identity["guest"], identity["nonce"], identity["binding_sha256"], crictl_sha256, *disk_args),
        seconds=120 * 60, check=CHECK,
    )
    records = {name: private_bytes(run.directory / name, limit) for name, limit in LIMITS.items()}
    return replay_fresh_install(run, records=records, capture_sha256=pins), pins


def replay_fresh_install(run, *, records, capture_sha256):
    """Read only the native UID record and its original successful exit."""
    identity = _identity(run)
    _require_fields(records, LIMITS, "native fresh install records")
    _require_fields(dict(capture_sha256), LIMITS, "owned fresh install capture pins")
    for name, limit in LIMITS.items():
        raw = records[name]
        if (type(raw) is not bytes or not 0 < len(raw) <= limit
                or hashlib.sha256(raw).hexdigest() != capture_sha256[name]):
            raise ValueError("fresh install record differs from the owned guest command")
    clean_guest_command_exit(records[EXIT])
    record = _json_bytes(records[LOG], limit=LIMITS[LOG])
    _require_fields(record, (*identity, "guest_uid"), "native fresh install UID")
    if any(record[key] != value for key, value in identity.items()) or not _matches(LIVE_OBJECT_ID, record["guest_uid"]):
        raise ValueError("fresh install UID record differs from the approved attempt")
    return record["guest_uid"]
