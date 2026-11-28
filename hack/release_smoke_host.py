"""Host-side grouped smoke entry point for a protected desktop service."""

import hashlib
import json
import os
import re
import shutil
import sys
from datetime import datetime, timezone
from pathlib import Path

from release_grouped_smoke import (
    CHECKS, SLOT_COMPLETION, SLOT_MARKER, StageRun, evidence_bytes, hold_slot,
    read_evidence, run_prepared_grouped_smoke,
)
from release_smoke_inputs import prepare_smoke_inputs
from release_smoke_receipt import STAGES, _matches, _require_fields, _unique, parse_receipt
from release_stage_assets import private_scratch


LOCK_NAMES = {".bedrock-exact-upgrade.lock", ".bedrock-storage-batch.lock", "pack.lock", "build.lock"}
GIB = 1024**3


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


def check_host_capacity(slot, memory_gib):
    available = next(
        (line.split() for line in Path("/proc/meminfo").read_text().splitlines()
         if line.startswith("MemAvailable:")),
        [],
    )
    if (len(os.sched_getaffinity(0)) < 28 or available[2:] != ["kB"]
            or int(available[1]) * 1024 < memory_gib * GIB
            or not os.access("/dev/kvm", os.R_OK | os.W_OK)
            or shutil.disk_usage(slot).free < 110 * GIB
            or shutil.disk_usage("/var/tmp").free < 190 * GIB):
        raise ValueError("desktop CPU, RAM, KVM or disk is below the grouped smoke floor")


def _completed_receipt(batch, binding, locks, slot_directory, not_after, forward_guest):
    """Read exact successful bytes while proving the controlling locks were released."""
    with hold_slot(locks):
        flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
        slot = os.open(slot_directory.path, flags)
        try:
            info = os.fstat(slot)
            if ((info.st_dev, info.st_ino) != (slot_directory.device, slot_directory.inode)
                    or not os.path.samestat(info, slot_directory.path.lstat())):
                raise ValueError("shared slot quarantine directory changed")
            marker = json.loads(evidence_bytes(SLOT_MARKER, slot), object_pairs_hook=_unique)
            completion = json.loads(evidence_bytes(SLOT_COMPLETION, slot), object_pairs_hook=_unique)
        finally:
            os.close(slot)

        directory = os.open(batch, flags)
        try:
            if os.path.lexists(batch / "reconciliation.json") or os.path.lexists(batch / "result.json"):
                raise ValueError("smoke batch recorded a failure")
            raw = evidence_bytes("smoke-receipt.json", directory)
            receipt = parse_receipt(raw)
            started = json.loads(evidence_bytes("started.json", directory), object_pairs_hook=_unique)
            _require_fields(started, ("nonce", "binding"), "started smoke")
            nonce = started["nonce"]
            binding_hash = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
            if (not _matches(r"[0-9a-f]{32}", nonce)
                    or marker != {"nonce": nonce, "batch": str(batch), "binding_sha256": binding_hash}
                    or completion != {"nonce": nonce, "receipt_sha256": hashlib.sha256(raw).hexdigest()}
                    or started["binding"] != binding or receipt["binding"] != binding):
                raise ValueError("smoke receipt does not match the completed slot attempt")

            teardown_raw = evidence_bytes("teardown.json", directory)
            if hashlib.sha256(teardown_raw).hexdigest() != receipt["stages"]["teardown"]["evidence_sha256"]:
                raise ValueError("smoke batch teardown differs from completed receipt")
            teardown = json.loads(teardown_raw, object_pairs_hook=_unique)
            observed = {}
            for stage in STAGES[:-1]:
                stage_dir = batch / "run" / stage
                info = stage_dir.lstat()
                run = StageRun(nonce, binding_hash, stage, stage_dir, (info.st_dev, info.st_ino), CHECKS[stage],
                               (), not_after, forward_guest if stage == "forward" else None)
                if read_evidence(run, "stage", run.checks) != receipt["stages"][stage]["evidence_sha256"]:
                    raise ValueError(f"smoke stage differs from completed receipt: {stage}")
                observed[stage] = read_evidence(run, "teardown", CHECKS["teardown"])
            expected = {"nonce": nonce, "binding_sha256": binding_hash, "stages": observed, "locks_released": True}
            if (teardown != expected or teardown["locks_released"] is not True
                    or not os.path.samestat(os.fstat(directory), batch.lstat())):
                raise ValueError("smoke batch teardown does not match the retained stage evidence")
            if datetime.now(timezone.utc) >= not_after:
                raise ValueError("smoke approval or staging artifact expired before completion")
        finally:
            os.close(directory)
    return raw


def launch_grouped_smoke(*, archive, scratch, approval, stage_evidence, trusted_root,
                         batch, handoff_root, not_after, locks, slot_directory, forward_guest,
                         authorize, check_idle, establish_handoff, prove_isolation, teardown_handoff,
                         stages, teardown):
    """Return unsigned receipt bytes only after the full host launch succeeds.

    This module has no CLI and must be installed outside the candidate checkout.
    A protected service supplies source approval, Sigstore and tool pins, callbacks
    and slot coordinates. The approval callback must authorize the exact staged
    artifact and all guest identities. Under the locks, check_idle must prove the
    prior terminal receipts, guest/disk absence and effective legacy fencing.

    The service mounts the handoff read-only in a private namespace. It must
    prevent other writers and hide the writable source, inherited descriptors,
    and mount privileges from stage subprocesses. Prove those properties before
    each adapter. The service confirms owned handoff teardown on every exit,
    including failure to establish it. The signer consumes the returned bytes
    from that service; it must not sign files found on disk directly.
    """
    if sys.platform != "linux":
        raise ValueError("grouped smoke host launcher requires Linux")
    _require_fields(stages, STAGES[:-1], "approved smoke adapters")
    stages = dict(stages)
    locks = tuple(locks)
    if len(locks) != 4 or {pin.path.name for pin in locks} != LOCK_NAMES:
        raise ValueError("the four approved desktop lock names are required")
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
        check_host_capacity(slot_directory.path, 36)
        return check_idle()

    def stage(run, inputs):
        check_host_capacity(slot_directory.path, 36 if run.stage == "forward" else 40)
        if check_readonly_handoff(prepared.directory, handoff_root, prove_isolation) != handoff_identity:
            raise ValueError("smoke handoff mount changed")
        stages[run.stage](run, inputs)

    with prepare_smoke_inputs(
        archive, out_parent=scratch, approval=approval, stage_evidence=stage_evidence,
        trusted_root=trusted_root, teardown_handoff=remove_handoff,
    ) as prepared:
        binding = dict(prepared.binding)
        deadline = min(not_after, prepared.expires_at)
        establish_handoff(prepared.directory, handoff_root)
        handoff_identity = check_readonly_handoff(prepared.directory, handoff_root, prove_isolation)
        run_prepared_grouped_smoke(
            prepared=prepared, handoff_root=handoff_root, batch=batch, not_after=deadline,
            locks=locks, slot_directory=slot_directory, forward_guest=forward_guest,
            authorize=authorize, check_idle=idle, stages=dict.fromkeys(stages, stage), teardown=teardown,
        )

    return _completed_receipt(batch, binding, locks, slot_directory, deadline, forward_guest)


if __name__ == "__main__":
    sys.exit("Grouped smoke requires a protected desktop service; no lab was started.")
