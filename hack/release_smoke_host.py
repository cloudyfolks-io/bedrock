"""Host-side grouped smoke entry point for a protected desktop service."""

import fcntl
import hashlib
import json
import os
import re
import shutil
import socket
import stat
import sys
from collections.abc import Callable, Mapping
from contextlib import ExitStack, contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path

from release_core_evidence import CORE_STAGE_CHECKS, CORE_TEARDOWN_CHECKS
from release_core_teardown import DISK_TEARDOWN_FILES, core_guest_teardown_observations
from release_grouped_smoke import (
    CHECKS, SLOT_COMPLETION, SLOT_MARKER, StageRun, approved_guests, approved_replays, checked_evidence,
    evidence_bytes, hold_slot, pinned_evidence, run_prepared_grouped_smoke, write_record_at,
)
from release_smoke_forward import FORWARD_EXIT, FORWARD_LOG
from release_smoke_forward_stage import ProtectedForward
from release_smoke_guest import GuestRunner, fixture_bytes, fixture_preflight
from release_smoke_inputs import prepare_smoke_inputs
from release_smoke_receipt import STAGES, _matches, _require_fields, _unique, parse_receipt
from release_stage_assets import private_scratch


LOCK_NAMES = {".bedrock-exact-upgrade.lock", ".bedrock-storage-batch.lock", "pack.lock", "build.lock"}
GIB = 1024**3
DIRECTORY = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
KVM_GET_API_VERSION = 0xAE00


@dataclass(frozen=True)
class GuestWorkload:
    forward: Callable[[], Path]
    shell: Callable[..., Path]


def readonly_mount(root, mountinfo):
    """Require one non-propagating read-only mount with no submounts."""
    mounts = []
    for line in mountinfo.splitlines():
        fields = line.split()
        separator = fields.index(b"-", 6)
        target = os.fsdecode(re.sub(rb"\\(040|011|012|134)", lambda m: bytes([int(m[1], 8)]), fields[4]))
        if target == str(root):
            mounts.append(fields)
        elif target.startswith(f"{root}/"):
            raise ValueError("smoke handoff contains a submount")
        else:
            continue
        if (b"ro" not in fields[5].split(b",")
                or any(field.startswith((b"shared:", b"master:", b"propagate_from:"))
                       for field in fields[6:separator])):
            raise ValueError("smoke handoff mount must be private and read-only")
    if len(mounts) != 1:
        raise ValueError("smoke handoff must be exactly one mount")
    return int(mounts[0][0])


def check_readonly_handoff(source, root, prove_isolation):
    if root.resolve(strict=True) != root or not os.statvfs(root).f_flag & os.ST_RDONLY:
        raise ValueError("smoke handoff is not a canonical read-only filesystem view")
    with open("/proc/self/mountinfo", "rb") as mounts:
        mount_id = readonly_mount(root, mounts.read())
    if prove_isolation(source, root) is not True:
        raise ValueError("smoke stage access to writable aliases is not excluded")
    info = root.lstat()
    return mount_id, info.st_dev, info.st_ino


def check_host_capacity(batch, slot, stage):
    available = next(
        (line.split() for line in Path("/proc/meminfo").read_text().splitlines()
         if line.startswith("MemAvailable:")),
        [],
    )
    disk_floors = ((slot, 110), ("/var/tmp", 190)) if stage == "forward" else ((batch, 40), ("/var/tmp", 40))
    if (len(os.sched_getaffinity(0)) < 28 or available[2:] != ["kB"]
            or int(available[1]) * 1024 < 36 * GIB
            or any(shutil.disk_usage(path).free < floor * GIB for path, floor in disk_floors)):
        raise ValueError("desktop CPU, RAM or disk is below the grouped smoke floor")
    kvm = os.open("/dev/kvm", os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not stat.S_ISCHR(os.fstat(kvm).st_mode) or fcntl.ioctl(kvm, KVM_GET_API_VERSION) != 12:
            raise ValueError("desktop KVM does not support the required API")
    finally:
        os.close(kvm)


@contextmanager
def pinned_slot(pin):
    fd = os.open(pin.path, DIRECTORY)
    try:
        info = os.fstat(fd)
        if ((info.st_dev, info.st_ino) != (pin.device, pin.inode)
                or not os.path.samestat(info, pin.path.lstat())):
            raise ValueError("shared slot quarantine directory changed")
        yield fd
        if not os.path.samestat(info, pin.path.lstat()):
            raise ValueError("shared slot quarantine directory changed")
    finally:
        os.close(fd)


def record_exists(directory, name):
    try:
        os.stat(name, dir_fd=directory, follow_symlinks=False)
    except FileNotFoundError:
        return False
    return True


def check_protected_host(fixture, *, sqlite_cri_disk=False):
    if sys.platform != "linux":
        raise ValueError("grouped smoke host launcher requires Linux")
    if [name for _, name in socket.if_nameindex()] != ["lo"]:
        raise ValueError("grouped smoke requires a loopback-only network namespace")
    executable, _ = fixture_bytes(fixture, sqlite_cri_disk=sqlite_cri_disk)
    fixture_preflight(executable)


def approved_slot_locks(locks, slot_directory):
    locks = tuple(locks)
    if len(locks) != 4 or {pin.path.name for pin in locks} != LOCK_NAMES:
        raise ValueError("the four approved desktop lock names are required")
    if not any(pin.path == slot_directory.path / ".bedrock-exact-upgrade.lock" for pin in locks):
        raise ValueError("the slot directory must contain the approved forward lock")
    return locks


def write_observations(run, record, required, observations, *, forward_digests=None, before_link=None):
    """Write evidence only when every required check has observations."""
    if not isinstance(observations, Mapping):
        raise ValueError(f"completed {record} observations must be a mapping")
    observations = dict(observations)
    _require_fields(observations, required, f"completed {record} observations")
    if any(not isinstance(value, dict) or not value for value in observations.values()):
        raise ValueError(f"completed {record} observations must be nonempty objects")
    if forward_digests is not None:
        log_digest, exit_digest = forward_digests
        if (any(value.get("upgrade_log_sha256") != log_digest for value in observations.values())
                or observations["forward_upgrade"].get("guest_exit_sha256") != exit_digest):
            raise ValueError("forward observations differ from the owned guest command")

    fd = os.open(run.directory, DIRECTORY)
    try:
        info = os.fstat(fd)
        if (info.st_dev, info.st_ino) != run.directory_identity:
            raise ValueError("smoke evidence directory changed")
        binding = {"nonce": run.nonce, "binding_sha256": run.binding_sha256, "stage": run.stage, "result": "pass"}
        checks = {}
        for check, value in observations.items():
            checks[check] = write_record_at(fd, f"{record}-{check}.json", {**binding, "check": check, "observed": value})
        return write_record_at(fd, f"{record}.json", {**binding, "checks": checks}, before_link=before_link)
    finally:
        os.close(fd)


def _core_teardown_proof(run, directory):
    if run.stage not in CORE_STAGE_CHECKS or run.checks != CORE_STAGE_CHECKS[run.stage]:
        raise ValueError("core teardown requires an approved fresh core stage")
    native = {name: evidence_bytes(name, directory) for name in DISK_TEARDOWN_FILES}
    return core_guest_teardown_observations(
        run.stage, run.guest, native, nonce=run.nonce, binding_sha256=run.binding_sha256,
    )


def record_core_guest_teardown(run, runner):
    """Bind the owned runner's successful disk cleanup to this core attempt.

    The protected coordinator owns admission, cleanup, handoff removal and
    lock checks. Call this after cleanup, with the original StageRun and
    GuestRunner, and retain its returned digest outside the evidence directory.
    """
    if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.disk_cleanup_digests is None
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity):
        raise ValueError("core teardown requires completed cleanup of the exact owned disk guest")
    with pinned_evidence(run) as directory:
        observations = _core_teardown_proof(run, directory)
        if observations["guest_absent"]["native_sha256"] != runner.disk_cleanup_digests:
            raise ValueError("core native teardown differs from the owned cleanup")
        return write_observations(run, "teardown", CORE_TEARDOWN_CHECKS, observations)


def check_core_guest_teardown(run, *, expected_summary_sha256):
    """Replay the retained cleanup against the digest saved by the protected host."""
    with pinned_evidence(run) as directory:
        observations = _core_teardown_proof(run, directory)
        digest = checked_evidence(run, "teardown", CORE_TEARDOWN_CHECKS, directory, teardown_proof=observations)
        if digest != expected_summary_sha256:
            raise ValueError("core teardown differs from the owned stage summary")


def _completed_receipt(batch, binding, locks, slot_directory, not_after, guests, replays, completed):
    """Read exact successful bytes while proving the controlling locks were released."""
    with hold_slot(locks), pinned_slot(slot_directory) as slot, ExitStack() as fds:
        directory = os.open(batch, DIRECTORY)
        fds.callback(os.close, directory)
        if any(record_exists(directory, name) for name in ("reconciliation.json", "result.json")):
            raise ValueError("smoke batch recorded a failure")
        marker = json.loads(evidence_bytes(SLOT_MARKER, slot), object_pairs_hook=_unique)
        completion = json.loads(evidence_bytes(SLOT_COMPLETION, slot), object_pairs_hook=_unique)
        raw = evidence_bytes("smoke-receipt.json", directory)
        receipt = parse_receipt(raw)
        started = json.loads(evidence_bytes("started.json", directory), object_pairs_hook=_unique)
        _require_fields(started, ("nonce", "binding"), "started smoke")
        nonce = completed.nonce
        binding_hash = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
        if (completed.path != batch / "smoke-receipt.json"
                or not _matches(r"[0-9a-f]{32}", nonce) or started["nonce"] != nonce
                or hashlib.sha256(raw).hexdigest() != completed.receipt_sha256
                or marker != {"nonce": nonce, "batch": str(batch), "binding_sha256": binding_hash}
                or completion != {"nonce": nonce, "receipt_sha256": completed.receipt_sha256}
                or started["binding"] != binding or receipt["binding"] != binding):
            raise ValueError("smoke receipt does not match the completed slot attempt")

        teardown_raw = evidence_bytes("teardown.json", directory)
        if hashlib.sha256(teardown_raw).hexdigest() != receipt["stages"]["teardown"]["evidence_sha256"]:
            raise ValueError("smoke batch teardown differs from completed receipt")
        teardown = json.loads(teardown_raw, object_pairs_hook=_unique)
        observed = {}
        run_root = os.open("run", DIRECTORY, dir_fd=directory)
        fds.callback(os.close, run_root)
        for stage in STAGES[:-1]:
            stage_fd = os.open(stage, DIRECTORY, dir_fd=run_root)
            fds.callback(os.close, stage_fd)
            stage_dir = batch / "run" / stage
            info = os.fstat(stage_fd)
            run = StageRun(nonce, binding_hash, stage, stage_dir, (info.st_dev, info.st_ino), CHECKS[stage],
                           (), not_after, guests[stage], replays.get(stage))
            if checked_evidence(run, "stage", run.checks, stage_fd) != receipt["stages"][stage]["evidence_sha256"]:
                raise ValueError(f"smoke stage differs from completed receipt: {stage}")
            observed[stage] = checked_evidence(run, "teardown", CHECKS["teardown"], stage_fd)
        expected = {"nonce": nonce, "binding_sha256": binding_hash, "stages": observed, "locks_released": True}
        if (teardown != expected or teardown["locks_released"] is not True
                or not os.path.samestat(os.fstat(directory), batch.lstat())):
            raise ValueError("smoke batch teardown does not match the retained stage evidence")
        if datetime.now(timezone.utc) >= not_after:
            raise ValueError("smoke approval or staging artifact expired before completion")
    return raw


def launch_grouped_smoke(*, archive, scratch, approval, stage_evidence, trusted_root,
                         batch, handoff_root, not_after, locks, slot_directory, guests, fixture,
                         authorize, check_idle, establish_handoff, prove_isolation, teardown_handoff,
                         stages, replays, forward=None):
    """Return unsigned receipt bytes only after the full host launch succeeds.

    This module has no CLI and must be installed outside the candidate checkout.
    A protected service in a root-provisioned loopback-only network namespace
    supplies source approval, Sigstore and tool pins, the reviewed fixture pin,
    callbacks and slot coordinates. The approval callback must authorize the
    exact staged artifact and all guest identities. Under the locks, check_idle
    must prove the prior terminal receipts, guest/disk absence and effective
    legacy fencing.

    Stage adapters take (run, inputs, start_guest). They supply the pinned guest
    input directory, relative file list, base image and digest to start_guest,
    which exposes only forward and shell. The forward stage must run forward
    successfully. Adapters return validated observations for every required
    check. The launcher owns the guest lifecycle and stage and teardown
    evidence. Forward and SQLite replays use retained bytes and host-owned
    input pins.

    Supply a ProtectedForward from the protected service to assemble the exact
    forward stage. Omit "forward" from stages and replays in that case; the
    launcher installs the paired adapter and replay and owns its handoff lifetime.

    The service mounts the handoff read-only in a private namespace. It must
    prevent other writers and hide the writable source, inherited descriptors,
    and mount privileges from stage subprocesses. Prove those properties before
    each adapter. The service confirms owned handoff teardown on every exit,
    including failure to establish it. The signer consumes the returned bytes
    from that service; it must not sign files found on disk directly.
    """
    check_protected_host(fixture)
    stages = dict(stages)
    replays = dict(replays)
    if forward is not None:
        if not isinstance(forward, ProtectedForward) or "forward" in stages or "forward" in replays:
            raise ValueError("protected forward must supply both the forward stage and replay")
        _require_fields(stages, STAGES[1:-1], "approved smoke adapters")
        _require_fields(replays, ("fresh_install_sqlite",), "approved native evidence replays")
    else:
        _require_fields(stages, STAGES[:-1], "approved smoke adapters")
        approved_replays(replays)
    guests = approved_guests(guests)
    locks = approved_slot_locks(locks, slot_directory)
    if not_after.utcoffset() is None or datetime.now(timezone.utc) >= not_after:
        raise ValueError("a current absolute slot approval expiry is required")
    for directory in (scratch, batch, handoff_root):
        if private_scratch(directory) != directory:
            raise ValueError("grouped smoke host directories must be canonical")
    for other in (scratch, batch, slot_directory.path):
        if handoff_root.is_relative_to(other) or other.is_relative_to(handoff_root):
            raise ValueError("smoke handoff must be separate from scratch, evidence and slot locks")
    if any(handoff_root.iterdir()):
        raise ValueError("smoke handoff target must be fresh")
    handoff_target = handoff_root.lstat()

    def remove_handoff(source):
        if teardown_handoff(source) is not True:
            return False
        return os.path.samestat(handoff_target, handoff_root.lstat())

    def idle():
        check_host_capacity(batch, slot_directory.path, "forward")
        return check_idle()

    runners = {}
    owned_forward_digests = None

    def replay_owned_forward(run, records):
        digests = (
            hashlib.sha256(records[FORWARD_LOG]).hexdigest(),
            hashlib.sha256(records[FORWARD_EXIT]).hexdigest(),
        )
        if digests != owned_forward_digests:
            raise ValueError("retained forward evidence differs from the owned guest command")
        return replays["forward"](run, records)

    def stage(run, inputs):
        nonlocal owned_forward_digests
        check_host_capacity(batch, slot_directory.path, run.stage)
        if check_readonly_handoff(prepared.directory, handoff_root, prove_isolation) != handoff_identity:
            raise ValueError("smoke handoff mount changed")
        available = True
        started = False

        def start_guest(*, inputs, input_files, base, base_sha256):
            nonlocal available, started
            if not available:
                raise ValueError("stage guest factory is single-use")
            available = False
            if forward is not None and run.stage == "forward":
                check_host_capacity(batch, slot_directory.path, run.stage)
            info = run.directory.lstat()
            if (info.st_dev, info.st_ino) != run.directory_identity:
                raise ValueError("smoke evidence directory changed")
            runner = GuestRunner(
                identity=run.guest, evidence=run.directory, inputs=inputs, input_files=input_files,
                base=base, base_sha256=base_sha256, fixture=fixture, not_after=run.not_after,
                osd=run.stage in ("fresh_install_sqlite", "databases"),
            )
            runners[run.stage] = runner
            runner.start()
            started = True

            def run_forward():
                return runner.forward()

            def shell(script, args, *, seconds, label):
                return runner.shell(script, args, seconds=seconds, label=label)

            return GuestWorkload(run_forward, shell)

        try:
            observations = stages[run.stage](run, inputs, start_guest)
        finally:
            available = False
        runner = runners.get(run.stage)
        if not started or not runner.ready or runner.cleanup_attempted:
            raise ValueError("stage has no ready launcher-owned guest")
        forward_digests = None
        if run.stage == "forward":
            forward_digests = runner.forward_digests
            if forward_digests is None:
                raise ValueError("forward stage did not complete the owned guest workload")
            owned_forward_digests = forward_digests
        write_observations(run, "stage", run.checks, observations, forward_digests=forward_digests)

    def teardown(run):
        runner = runners.pop(run.stage, None)
        observations = None
        if runner is not None:
            if run.stage == "forward" and runner.start_attempted:
                observations = runner.forward_teardown(nonce=run.nonce, binding_sha256=run.binding_sha256)
            else:
                result = runner.cleanup()
                if result is not None:
                    identity = {"guest": result["guest"], "lima_home": result["lima_home"]}
                    observations = {
                        "guest_absent": {**identity, "guest_absent": result["guest_absent"]},
                        "disks_absent": {**identity, "owned_disks": result["owned_disks"]},
                        "private_home_absent": {
                            **identity, "lima_home_absent": result["lima_home_absent"],
                            "owned_mounts": result["owned_mounts"],
                        },
                        "processes_absent": {**identity, "owned_processes": result["owned_processes"]},
                    }
        if observations is None:
            # Keep the stage error if it failed before there was a guest to attest.
            if sys.exception() is not None:
                raise
            raise ValueError("owned guest teardown did not confirm absence")
        write_observations(run, "teardown", CHECKS["teardown"], observations)

    with ExitStack() as admission:
        admission.enter_context(hold_slot(locks))
        slot = admission.enter_context(pinned_slot(slot_directory))
        if any(record_exists(slot, name) for name in (SLOT_MARKER, SLOT_COMPLETION)):
            raise ValueError("desktop slot is quarantined pending reconciliation")
        if any(batch.iterdir()):
            raise ValueError("grouped smoke batch directory must be fresh")
        if authorize(batch, dict(approval["binding"]), guests) is not True or idle() is not True:
            raise ValueError("the exact batch and idle desktop slot are not authorized")
        if datetime.now(timezone.utc) >= not_after:
            raise ValueError("the slot approval expired before input preparation")

        with prepare_smoke_inputs(
            archive, out_parent=scratch, approval=approval, stage_evidence=stage_evidence,
            trusted_root=trusted_root, teardown_handoff=remove_handoff,
        ) as prepared, ExitStack() as stage_handoffs:
            admission.close()
            binding = dict(prepared.binding)
            deadline = min(not_after, prepared.expires_at)
            establish_handoff(prepared.directory, handoff_root)
            handoff_identity = check_readonly_handoff(prepared.directory, handoff_root, prove_isolation)
            if forward is not None:
                stages["forward"], replays["forward"] = stage_handoffs.enter_context(forward.adapters(
                    scratch=scratch, reserved=(batch, handoff_root, slot_directory.path),
                    check_handoff=check_readonly_handoff,
                ))
            checked_replays = {**replays, "forward": replay_owned_forward}
            completed = run_prepared_grouped_smoke(
                prepared=prepared, handoff_root=handoff_root, batch=batch, not_after=deadline,
                locks=locks, slot_directory=slot_directory, guests=guests,
                authorize=authorize, check_idle=idle, stages=dict.fromkeys(stages, stage), teardown=teardown,
                replays=checked_replays,
            )

    return _completed_receipt(batch, binding, locks, slot_directory, deadline, guests, checked_replays, completed)


if __name__ == "__main__":
    sys.exit("Grouped smoke requires a protected desktop service; no lab was started.")
