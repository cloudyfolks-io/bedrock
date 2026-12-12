"""Coordinate one grouped smoke from an independently trusted launcher."""

import fcntl
import hashlib
import json
import os
import signal
import stat
import sys
from collections.abc import Callable
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType
from uuid import uuid4

from release_smoke_forward import FORWARD_NATIVE_TEARDOWN, native_teardown_proof
from release_smoke_inputs import check_smoke_inputs
from release_smoke_receipt import SHA256, STAGES, _check_binding, _matches, _require_fields, _unique, parse_receipt
from release_stage_assets import private_scratch


CHECKS = {
    "forward": (
        "base_identity", "release_identity", "authn", "dns", "forward_upgrade", "encrypted_etcd_restore",
    ),
    "fresh_install_sqlite": (
        "release_identity", "panel_login", "streaming", "ceph_osd", "managed_etcd",
        "cold_boot", "konnectivity", "worker_continuity",
    ),
    "databases": (
        "release_identity", "postgres_backup_restore", "mysql_backup_restore",
        "postgres_rgw_policy", "mysql_rgw_policy", "postgres_endpoint", "mysql_endpoint",
    ),
    "teardown": ("guest_absent", "disks_absent", "private_home_absent", "processes_absent"),
}
RECORD_LIMIT = 64 * 1024
SQLITE_LIMIT = 2 * 1024 * 1024
SQLITE_NATIVE = {
    "release_identity": ("deployed", "restored"),
    "cold_boot": ("enrolled",),
    "konnectivity": ("enrolled", "restored"),
    "worker_continuity": ("enrolled", "frozen", "copied", "restored"),
}
SQLITE_PHASES = ("deployed", "enrolled", "frozen", "copied", "restored")
REPLAY_FILES = {
    "forward": {"upgrade.log": 64 * 1024**2, "upgrade-exit.json": RECORD_LIMIT},
    "fresh_install_sqlite": {f"sqlite-{phase}.json": SQLITE_LIMIT for phase in SQLITE_PHASES},
}
STOP_SIGNALS = (signal.SIGHUP, signal.SIGTERM, signal.SIGINT)
SLOT_MARKER = ".bedrock-grouped-smoke-active.json"
SLOT_COMPLETION = ".bedrock-grouped-smoke-completion.json"


@dataclass(frozen=True)
class LockPin:
    path: Path
    device: int
    inode: int


@dataclass(frozen=True)
class SlotDirectoryPin:
    path: Path
    device: int
    inode: int


@dataclass(frozen=True)
class StageGuest:
    name: str
    lima_home: Path


@dataclass(frozen=True)
class StageRun:
    nonce: str
    binding_sha256: str
    stage: str
    directory: Path
    directory_identity: tuple[int, int]
    checks: tuple[str, ...]
    lock_fds: tuple[tuple[LockPin, int], ...]
    not_after: datetime
    guest: StageGuest
    replay: Callable | None


@dataclass(frozen=True)
class CompletedSmoke:
    path: Path
    nonce: str
    receipt_sha256: str


def approved_guests(guests):
    guests = dict(guests)
    _require_fields(guests, STAGES[:-1], "approved stage guests")
    for guest in guests.values():
        if (not isinstance(guest, StageGuest) or not _matches(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", guest.name)
                or not guest.lima_home.is_absolute() or guest.lima_home.resolve() != guest.lima_home):
            raise ValueError("an independently approved stage guest identity is required")
    names = {guest.name for guest in guests.values()}
    homes = {guest.lima_home for guest in guests.values()}
    if len(names) != len(guests) or len(homes) != len(guests):
        raise ValueError("approved stage guests must have distinct names and homes")
    return MappingProxyType(guests)


def approved_replays(replays):
    replays = dict(replays)
    _require_fields(replays, REPLAY_FILES, "approved native evidence replays")
    if not all(callable(replay) for replay in replays.values()):
        raise ValueError("independently configured native evidence replay is required")
    return MappingProxyType(replays)


def write_record_at(directory, name, value, *, before_link=None):
    raw = json.dumps(value, sort_keys=True, separators=(",", ":")).encode() + b"\n"
    temp = f".bedrock-smoke-record-{uuid4().hex}"
    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
    fd = os.open(temp, flags, 0o600, dir_fd=directory)
    linked = False
    try:
        with os.fdopen(fd, "wb") as output:
            output.write(raw)
            output.flush()
            os.fsync(output.fileno())
        if before_link is not None:
            before_link()
        os.link(temp, name, src_dir_fd=directory, dst_dir_fd=directory, follow_symlinks=False)
        linked = True
        os.unlink(temp, dir_fd=directory)
        os.fsync(directory)
    except BaseException:
        if linked:
            os.unlink(name, dir_fd=directory)
        raise
    finally:
        try:
            os.unlink(temp, dir_fd=directory)
        except FileNotFoundError:
            pass
    return hashlib.sha256(raw).hexdigest()


def write_record(path, value, *, before_link=None):
    directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        return write_record_at(directory, path.name, value, before_link=before_link)
    finally:
        os.close(directory)


def evidence_bytes(name, directory, *, limit=RECORD_LIMIT):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(name, flags, dir_fd=directory), "rb") as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1
                or info.st_mode & 0o022 or not 0 < info.st_size <= limit):
            raise ValueError("unsafe smoke evidence file")
        raw = stream.read(limit + 1)
    after = os.stat(name, dir_fd=directory, follow_symlinks=False)
    if (len(raw) != info.st_size or not os.path.samestat(info, after)
            or (info.st_size, info.st_mtime_ns, info.st_ctime_ns) !=
            (after.st_size, after.st_mtime_ns, after.st_ctime_ns)):
        raise ValueError("smoke evidence changed during verification")
    return raw


def check_sqlite_native(run, check, observed, records):
    for phase in SQLITE_NATIVE.get(check, ()):
        raw = records[f"sqlite-{phase}.json"]
        if hashlib.sha256(raw).hexdigest() != observed.get(f"{phase}_sha256"):
            raise ValueError(f"SQLite native evidence digest mismatch: {phase}")
        native = json.loads(raw, object_pairs_hook=_unique)
        identity = {
            "schema": "bedrock-grouped-sqlite/v1", "stage": run.stage, "nonce": run.nonce,
            "binding_sha256": run.binding_sha256, "phase": phase,
            "guest": run.guest.name, "lima_home": str(run.guest.lima_home), "guest_uid": observed.get("guest_uid"),
        }
        _require_fields(native, (*identity, "evidence"), "SQLite native evidence")
        if (observed.get("guest") != run.guest.name or observed.get("lima_home") != str(run.guest.lima_home)
                or any(type(value) is not str or not value or native[field] != value for field, value in identity.items())
                or not isinstance(native["evidence"], dict) or not native["evidence"]):
            raise ValueError(f"SQLite native evidence differs from this run: {phase}")


def replay_native_stage(run, directory):
    records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in REPLAY_FILES[run.stage].items()}
    if run.stage == "forward":
        result = json.loads(records["upgrade-exit.json"], object_pairs_hook=_unique)
        _require_fields(result, ("exit", "interrupted", "process_group", "group_empty"), "forward guest exit")
        if (type(result["exit"]) is not int or result["exit"] != 0 or result["interrupted"] is not False
                or result["group_empty"] is not True or type(result["process_group"]) is not int
                or result["process_group"] <= 0):
            raise ValueError("forward guest did not exit cleanly")
    verified = run.replay(run, dict(records))
    _require_fields(verified, run.checks if run.stage == "forward" else SQLITE_NATIVE, "replayed native observations")
    if run.stage == "forward":
        exit_hash = hashlib.sha256(records["upgrade-exit.json"]).hexdigest()
        log_hash = hashlib.sha256(records["upgrade.log"]).hexdigest()
        if (any(value.get("upgrade_log_sha256") != log_hash for value in verified.values())
                or verified["forward_upgrade"].get("guest_exit_sha256") != exit_hash):
            raise ValueError("forward replay did not bind the retained guest log and exit")
    return records, verified


def checked_evidence(run, name, checks, directory, *, teardown_proof=None):
    raw = evidence_bytes(f"{name}.json", directory)
    record = json.loads(raw, object_pairs_hook=_unique)
    _require_fields(record, ("nonce", "binding_sha256", "stage", "result", "checks"), "smoke evidence")
    _require_fields(record["checks"], checks, "smoke checks")
    if ((record["nonce"], record["binding_sha256"], record["stage"], record["result"]) !=
            (run.nonce, run.binding_sha256, run.stage, "pass")
            or not all(_matches(SHA256, digest) for digest in record["checks"].values())):
        raise ValueError("smoke evidence does not match this run or misses a passing check")
    teardown_label = "core"
    native_records = {}
    native_observed = {}
    if name == "teardown" and run.stage == "forward":
        teardown_label = "forward"
        teardown_proof = native_teardown_proof(
            evidence_bytes(FORWARD_NATIVE_TEARDOWN, directory),
            nonce=run.nonce, binding_sha256=run.binding_sha256,
            guest=run.guest.name, lima_home=run.guest.lima_home,
        )
    if name == "stage" and run.stage in REPLAY_FILES:
        native_records, native_observed = replay_native_stage(run, directory)
    for check, digest in record["checks"].items():
        leaf_raw = evidence_bytes(f"{name}-{check}.json", directory)
        if hashlib.sha256(leaf_raw).hexdigest() != digest:
            raise ValueError(f"smoke check evidence digest mismatch: {check}")
        leaf = json.loads(leaf_raw, object_pairs_hook=_unique)
        _require_fields(leaf, ("nonce", "binding_sha256", "stage", "check", "result", "observed"), "smoke check")
        if ((leaf["nonce"], leaf["binding_sha256"], leaf["stage"], leaf["check"], leaf["result"]) !=
                (run.nonce, run.binding_sha256, run.stage, check, "pass")
                or not isinstance(leaf["observed"], dict) or not leaf["observed"]):
            raise ValueError(f"smoke check is stale or did not pass: {check}")
        if teardown_proof is not None:
            expected = teardown_proof[check]
            if (leaf["observed"] != expected
                    or any(type(leaf["observed"][key]) is not type(value) for key, value in expected.items())):
                raise ValueError(f"{teardown_label} teardown differs from native evidence: {check}")
        if check in native_observed:
            if run.stage == "fresh_install_sqlite":
                check_sqlite_native(run, check, leaf["observed"], native_records)
            if json.dumps(leaf["observed"], sort_keys=True) != json.dumps(native_observed[check], sort_keys=True):
                raise ValueError(f"native replay differs from stage evidence: {check}")
    return hashlib.sha256(raw).hexdigest()


@contextmanager
def pinned_evidence(run):
    directory = os.open(run.directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(directory)
        if (info.st_dev, info.st_ino) != run.directory_identity:
            raise ValueError("smoke evidence directory changed")
        yield directory
        if not os.path.samestat(info, run.directory.lstat()):
            raise ValueError("smoke evidence directory changed")
    finally:
        os.close(directory)


def read_evidence(run, name, checks):
    with pinned_evidence(run) as directory:
        return checked_evidence(run, name, checks, directory)


def check_lock(pin, info):
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_nlink != 1
            or info.st_mode & 0o022 or (info.st_dev, info.st_ino) != (pin.device, pin.inode)):
        raise ValueError("desktop slot lock differs from its approved inode")


@contextmanager
def hold_slot(pins):
    if len(pins) != 4 or len({(pin.device, pin.inode) for pin in pins}) != 4:
        raise ValueError("the four distinct desktop slot locks are required")
    with ExitStack() as stack:
        held = []
        for pin in sorted(pins, key=lambda item: str(item.path)):
            if pin.path.resolve(strict=True) != pin.path:
                raise ValueError("desktop slot lock path is not canonical")
            fd = os.open(pin.path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            stack.callback(os.close, fd)
            check_lock(pin, os.fstat(fd))
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            check_lock(pin, pin.path.lstat())
            held.append((pin, fd))
        yield tuple(held)


def check_held_slot(held):
    for pin, fd in held:
        check_lock(pin, pin.path.lstat())
        check_lock(pin, os.fstat(fd))
        probe = os.open(pin.path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
        try:
            check_lock(pin, os.fstat(probe))
            try:
                fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                # A different owner's lock must not stand in for ours.
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                continue
            raise ValueError("the grouped launcher lost a desktop slot lock")
        finally:
            os.close(probe)


def run_owned_stage(run, adapter, teardown, verify_stage, verify_teardown):
    signals = (*STOP_SIGNALS, signal.SIGALRM)
    previous = {item: signal.getsignal(item) for item in signals}
    if any(signal.getitimer(signal.ITIMER_REAL)):
        raise ValueError("grouped smoke needs an unused stage deadline timer")
    interrupted = False
    cleanup_interrupted = False
    stopping = False

    def stop_stage(signum, _frame):
        nonlocal interrupted, cleanup_interrupted
        if stopping:
            cleanup_interrupted = cleanup_interrupted or signum != signal.SIGALRM
            return
        if interrupted:
            return
        interrupted = True
        if signum == signal.SIGALRM:
            raise ValueError("smoke stage exceeded its deadline")
        raise InterruptedError("smoke stage interrupted")

    try:
        for item in signals:
            signal.signal(item, stop_stage)
        try:
            try:
                seconds = (run.not_after - datetime.now(timezone.utc)).total_seconds()
                if seconds <= 0:
                    raise ValueError("smoke approval or staging artifact expired")
                signal.setitimer(signal.ITIMER_REAL, seconds)
                adapter(run)
                if interrupted:
                    raise InterruptedError("smoke adapter ignored cancellation")
                verify_stage()
            finally:
                stopping = True
        finally:
            signal.setitimer(signal.ITIMER_REAL, 0)
            try:
                check_held_slot(run.lock_fds)
            finally:
                # A lost lock bars further stages and signing, not cleanup of the exact owned guest.
                teardown(run)
            verify_teardown()
            if cleanup_interrupted:
                raise InterruptedError("smoke interrupted during teardown")
    finally:
        for item, handler in previous.items():
            signal.signal(item, handler)


def run_stage(run, adapter, teardown, stage_hashes, teardown_hashes):
    def verify_stage():
        stage_hashes[run.stage] = read_evidence(run, "stage", run.checks)

    def verify_teardown():
        teardown_hashes[run.stage] = read_evidence(run, "teardown", CHECKS["teardown"])

    run_owned_stage(run, adapter, teardown, verify_stage, verify_teardown)


def run_grouped_smoke(*, batch, binding, not_after, locks, slot_directory, guests,
                      authorize, check_idle, stages, teardown, replays):
    """Run trusted adapters in order; this module never accepts a caller-supplied command.

    The launcher must verify and retain the immutable inputs, authorize this
    batch, its exact guests and four lock inodes, and bind adapters
    to those inputs.
    `check_idle` must prove the previous terminal receipt, current absence,
    and that lock-only legacy entry points cannot start while this launcher
    is in use. Keep the shared quarantine across attempts. A successful run
    adds a completion record but never removes the fence. Reuse requires
    independent reconciliation under all four locks. Do not pass controlling descriptors to guest or
    Lima processes. Adapters must stop and reap their owned commands in
    `finally` if interrupted. They write `stage.json` after checking native
    evidence. Teardown adapters must clean only the exact owned resources,
    even after lost locks. They write `teardown.json` only after independent
    owned cleanup and absence checks. Both files use the exact run
    identity and include hashes of the underlying `<record>-<check>.json` files.
    `replays` revalidates the retained native bytes with the original approved
    pins and host sampling bounds.
    """
    _check_binding(binding)
    binding = dict(binding)
    _require_fields(stages, STAGES[:-1], "approved smoke adapters")
    replays = approved_replays(replays)
    stages = dict(stages)
    guests = approved_guests(guests)
    locks = tuple(locks)
    if batch.resolve(strict=True) != batch or not_after.utcoffset() is None:
        raise ValueError("a canonical private batch and an absolute expiry are required")
    if any(os.environ.get(key) for key in ("LIMA_HOME", "LIMA_INSTANCE", "KUBECONFIG")):
        raise ValueError("grouped smoke requires a clean host lab environment")
    private_scratch(batch)
    forward_locks = [pin for pin in locks if pin.path.name == ".bedrock-exact-upgrade.lock"]
    if len(forward_locks) != 1:
        raise ValueError("the approved forward lock must identify the shared quarantine")
    quarantine = forward_locks[0].path.parent
    if (slot_directory.path != quarantine or private_scratch(quarantine) != quarantine
            or batch == quarantine or quarantine.is_relative_to(batch)):
        raise ValueError("the forward lock directory must be canonical and separate from the batch")
    if any(batch.iterdir()):
        raise ValueError("grouped smoke batch directory must be fresh")
    digest = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    nonce = uuid4().hex

    def fresh():
        if datetime.now(timezone.utc) >= not_after:
            raise ValueError("smoke approval or staging artifact expired")

    stage_hashes = {}
    teardown_hashes = {}
    runs = []
    started = False
    receipt_path = batch / "smoke-receipt.json"
    receipt_digest = None
    slot = os.open(quarantine, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        with hold_slot(locks) as held:
            fresh()
            slot_info = os.fstat(slot)
            if ((slot_info.st_dev, slot_info.st_ino) != (slot_directory.device, slot_directory.inode)
                    or not os.path.samestat(slot_info, quarantine.lstat())):
                raise ValueError("shared slot quarantine directory changed")
            for name in (SLOT_MARKER, SLOT_COMPLETION):
                try:
                    os.stat(name, dir_fd=slot, follow_symlinks=False)
                except FileNotFoundError:
                    continue
                raise ValueError("desktop slot is quarantined pending reconciliation")
            if authorize(batch, dict(binding), guests) is not True or check_idle() is not True:
                raise ValueError("the exact batch and idle desktop slot are not authorized")
            if any(batch.iterdir()):
                raise ValueError("grouped smoke batch directory must be fresh")
            # Persist the attempt before allowing an adapter to create resources.
            pending_digest = write_record_at(slot, SLOT_MARKER, {
                "nonce": nonce, "binding_sha256": digest, "batch": str(batch),
            })
            run_root = batch / "run"
            run_root.mkdir(mode=0o700)
            write_record(batch / "started.json", {"nonce": nonce, "binding": binding})
            started = True
            for stage in STAGES[:-1]:
                fresh()
                check_held_slot(held)
                if not os.path.samestat(os.fstat(slot), quarantine.lstat()):
                    raise ValueError("shared slot quarantine directory changed")
                directory = run_root / stage
                directory.mkdir(mode=0o700)
                info = directory.lstat()
                run = StageRun(
                    nonce, digest, stage, directory, (info.st_dev, info.st_ino), CHECKS[stage], held, not_after,
                    guests[stage], replays.get(stage),
                )
                runs.append(run)
                run_stage(run, stages[stage], teardown, stage_hashes, teardown_hashes)
            check_held_slot(held)
            for run in runs:
                if (read_evidence(run, "stage", run.checks) != stage_hashes[run.stage]
                        or read_evidence(run, "teardown", CHECKS["teardown"]) != teardown_hashes[run.stage]):
                    raise ValueError("retained smoke evidence differs from the checked stage")
            fresh()

        # A leaked child descriptor can keep a lock held after our close.
        with hold_slot(locks):
            pass
        # Never publish a passing receipt while holding the slot.
        teardown_digest = write_record(batch / "teardown.json", {
            "nonce": nonce, "binding_sha256": digest, "stages": teardown_hashes, "locks_released": True,
        })
        stage_hashes["teardown"] = teardown_digest
        receipt = {
            "schema": 1, "binding": binding,
            "stages": {stage: {"result": "pass", "evidence_sha256": saved} for stage, saved in stage_hashes.items()},
        }
        fresh()
        parse_receipt(json.dumps(receipt).encode())
        # The signer must require successful launcher completion, as well as
        # the receipt. A file may be visible before directory fsync completes.
        receipt_digest = write_record(receipt_path, receipt, before_link=fresh)
        # Preserve the fence even if the completion write or its fsync fails.
        with hold_slot(locks):
            if (not os.path.samestat(os.fstat(slot), quarantine.lstat())
                    or hashlib.sha256(evidence_bytes(SLOT_MARKER, slot)).hexdigest() != pending_digest):
                raise ValueError("shared slot quarantine changed")
            write_record_at(slot, SLOT_COMPLETION, {"nonce": nonce, "receipt_sha256": receipt_digest})
        return CompletedSmoke(receipt_path, nonce, receipt_digest)
    except BaseException:
        if receipt_digest is not None:
            # Completion is durable and the guest is absent. Keep the evidence
            # if the shared completion write failed; the signer still must stop.
            write_record(batch / "reconciliation.json", {
                "nonce": nonce, "receipt_sha256": receipt_digest, "status": "slot-completion-unconfirmed",
            })
        elif started:
            write_record(batch / "result.json", {
                "nonce": nonce, "status": "failed", "stages": stage_hashes, "teardown": teardown_hashes,
            })
        raise
    finally:
        os.close(slot)


def run_prepared_grouped_smoke(*, prepared, handoff_root, batch, not_after, locks, slot_directory, guests,
                               authorize, check_idle, stages, teardown, replays):
    """Bind every approved stage to the same verified read-only artifact handoff.

    `prepared` comes from prepare_smoke_inputs. The trusted launcher provides
    the private read-only mount, keeps it live through teardown, and hides
    writable aliases from its stage commands. Each stage receives the same
    checked paths and release binding. Slot approval can shorten the run.
    """
    _require_fields(stages, STAGES[:-1], "approved smoke adapters")
    stages = dict(stages)
    if not_after.utcoffset() is None:
        raise ValueError("a timezone-aware slot approval deadline is required")
    checked = check_smoke_inputs(prepared, handoff_root=handoff_root)
    for key in ("binding", "linux_binaries"):
        checked[key] = MappingProxyType(checked[key])
    inputs = MappingProxyType(checked)

    def stage(run):
        stages[run.stage](run, inputs)

    return run_grouped_smoke(
        batch=batch, binding=dict(inputs["binding"]), not_after=min(not_after, inputs["expires_at"]),
        locks=locks, slot_directory=slot_directory, guests=guests,
        authorize=authorize, check_idle=check_idle,
        stages=dict.fromkeys(STAGES[:-1], stage), teardown=teardown, replays=replays,
    )


if __name__ == "__main__":
    sys.exit("Grouped smoke requires a separately approved launcher and stage adapters; no lab was started.")
