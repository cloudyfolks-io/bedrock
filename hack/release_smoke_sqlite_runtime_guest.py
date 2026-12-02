"""Verify and run the SQLite sampler and custody fixtures inside the owned guest."""

import base64
from contextlib import contextmanager, ExitStack
import fcntl
import hashlib
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
from pathlib import Path


SAMPLER = "e2e-upgrade-exact-guest.sh"
MOUNTINFO = Path("/proc/self/mountinfo")
PROOF_PARENT = Path("/var/tmp")
MIGRATE_PARENT = Path("/var/lib")
OPEN_FILE = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
CUSTODY_RECEIPTS = {"frozen": "frozen.json", "copied": "retained-copy.json"}
CUSTODY_SCRIPTS = (
    "e2e-grouped-sqlite-fixture.sh", "e2e-managed-sqlite-recovery.sh", "e2e-managed-sqlite-copy.sh",
    "e2e/lib.sh", "e2e/grouped-sqlite-custody.sh",
)
SHA256 = r"[0-9a-f]{64}"
REQUEST_LIMIT = 4096
CUSTODY_SECONDS = 3600


def input_mount(inputs, mountinfo):
    rows = [line.split() for line in mountinfo.splitlines()]
    matches = [row for row in rows if row[4] == inputs]
    if len(matches) != 1:
        raise ValueError("SQLite input mount is absent or overmounted")
    (mount,) = matches
    kind, source = mount[mount.index("-", 6) + 1:][:2]
    aliases = [row for row in rows
               if row[2] == mount[2] or row[row.index("-", 6) + 1:][:2] == ["9p", "brinputs"]]
    if (mount[3] != "/" or kind != "9p" or source != "brinputs" or "ro" not in mount[5].split(",")
            or any(row[4].startswith(inputs + "/") for row in rows)
            or aliases != [mount]):
        raise ValueError("SQLite inputs require one read-only 9p mount without aliases or nested mounts")
    return mount[0]


def require_mount(fd, mount_id):
    info = Path(f"/proc/self/fdinfo/{fd}").read_text().splitlines()
    if [line.split()[1] for line in info if line.startswith("mnt_id:")] != [mount_id]:
        raise ValueError("SQLite input descriptor differs from the checked mount")


def member(directory, mount_id, name, maximum, *, private=False):
    with os.fdopen(os.open(name, OPEN_FILE, dir_fd=directory), "rb") as stream:
        require_mount(stream.fileno(), mount_id)
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or not 0 < info.st_size <= maximum:
            raise ValueError("SQLite runtime input is not a bounded regular file")
        if private and (info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o600):
            raise ValueError("SQLite proof file is not root-private")
        raw = stream.read(maximum + 1)
        if len(raw) != info.st_size:
            raise ValueError("SQLite input length changed")
        return raw


def pinned_member(directory, mount_id, name, pin, maximum):
    with ExitStack() as stack:
        path = Path(name)
        for parent in path.parts[:-1]:
            directory = os.open(parent, OPEN_FILE | os.O_DIRECTORY, dir_fd=directory)
            stack.callback(os.close, directory)
            require_mount(directory, mount_id)
        raw = member(directory, mount_id, path.name, maximum)
    if hashlib.sha256(raw).hexdigest() != pin:
        raise ValueError("SQLite runtime input differs from its approval pin")
    return raw


@contextmanager
def pinned_mount(inputs):
    if str(Path(inputs).resolve(strict=True)) != inputs:
        raise ValueError("SQLite input path is not canonical")
    mount_id = input_mount(inputs, MOUNTINFO.read_text())
    directory = os.open(inputs, OPEN_FILE | os.O_DIRECTORY)
    try:
        require_mount(directory, mount_id)
        yield directory, mount_id
        if input_mount(inputs, MOUNTINFO.read_text()) != mount_id:
            raise ValueError("SQLite input mount changed during verification")
    finally:
        os.close(directory)


def run(inputs, phase, frame_pin, sampler_pin):
    if phase not in ("deployed", "restored"):
        raise ValueError("SQLite runtime phase is invalid")
    frame_name = f"core-runtime-inputs-{phase}.json"
    with pinned_mount(inputs) as (directory, mount_id):
        sampler = pinned_member(directory, mount_id, SAMPLER, sampler_pin, 64 * 1024)
        frame = pinned_member(directory, mount_id, frame_name, frame_pin, REQUEST_LIMIT)

    # Bash reads only the sealed copy. Path changes cannot replace it after the check.
    fd = os.memfd_create("sqlite-runtime", os.MFD_CLOEXEC | os.MFD_ALLOW_SEALING)
    try:
        if os.write(fd, sampler) != len(sampler):
            raise OSError("short SQLite sampler write")
        fcntl.fcntl(fd, fcntl.F_ADD_SEALS,
                    fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL)
        os.lseek(fd, 0, os.SEEK_SET)
        with tempfile.TemporaryDirectory(prefix="bedrock-sqlite-runtime.", dir="/run") as tmp:
            path = Path(tmp) / frame_name
            with path.open("xb") as output:
                output.write(frame)
            path.chmod(0o400)
            return subprocess.run(
                ("/bin/bash", f"/proc/self/fd/{fd}", "--fresh-runtime", tmp, phase, frame_pin),
                stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, pass_fds=(fd,),
            ).returncode
    finally:
        os.close(fd)


def encoded_bytes(value, maximum):
    if len(value) > 4 * ((maximum + 2) // 3):
        raise ValueError("SQLite frame exceeds its byte cap")
    raw = base64.b64decode(value, validate=True)
    if not 0 < len(raw) <= maximum or base64.b64encode(raw).decode() != value:
        raise ValueError("SQLite frame is empty or noncanonical")
    return raw


def checked_custody_request(raw, phase, guest, home):
    request = json.loads(raw)
    if type(request) is not dict or raw != json.dumps(request, sort_keys=True, separators=(",", ":"), allow_nan=False).encode():
        raise ValueError("SQLite custody request is not canonical")
    expected = {"schema": "bedrock-grouped-sqlite/v1", "stage": "fresh_install_sqlite", "guest": guest, "lima_home": home}
    if (any(request.get(key) != value for key, value in expected.items())
            or not re.fullmatch(r"[0-9a-f]{32}", request.get("nonce", ""))
            or hashlib.sha256(json.dumps(request["binding"], sort_keys=True, separators=(",", ":")).encode()).hexdigest()
            != request.get("binding_sha256")):
        raise ValueError("SQLite custody request differs from the admitted attempt")
    fields = ("source_receipt_sha256", "worker_receipt_sha256")
    if phase == "copied":
        fields += ("frozen_receipt_sha256",)
    if not all(re.fullmatch(SHA256, request.get(key, "")) for key in fields):
        raise ValueError("SQLite custody request lacks validated prerequisite pins")
    return request


def proof_mount(root):
    rows = [line.split() for line in MOUNTINFO.read_text().splitlines()]
    if any(row[4] == str(root) or row[4].startswith(str(root) + "/") for row in rows):
        raise ValueError("SQLite guest proof has an unexpected mount")
    fd = os.open(root.parent, OPEN_FILE | os.O_DIRECTORY)
    try:
        return next(line.split()[1] for line in Path(f"/proc/self/fdinfo/{fd}").read_text().splitlines()
                    if line.startswith("mnt_id:"))
    finally:
        os.close(fd)


@contextmanager
def guest_private_dir(path, mount_id):
    if path.resolve(strict=True) != path:
        raise ValueError("SQLite guest proof path is not canonical")
    fd = os.open(path, OPEN_FILE | os.O_DIRECTORY)
    try:
        require_mount(fd, mount_id)
        info = os.fstat(fd)
        if info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
            raise ValueError("SQLite guest proof directory is not root-private")
        yield fd
        if not os.path.samestat(info, path.lstat()):
            raise ValueError("SQLite guest proof directory changed")
    finally:
        os.close(fd)


def custody(inputs, phase, guest, home, payload, manifest, migrate_pin):
    raw = encoded_bytes(payload, REQUEST_LIMIT)
    request = checked_custody_request(raw, phase, guest, home)
    pins = json.loads(encoded_bytes(manifest, REQUEST_LIMIT))
    if (type(pins) is not dict or pins.keys() != set(CUSTODY_SCRIPTS)
            or not all(re.fullmatch(SHA256, pin) for pin in (*pins.values(), migrate_pin))):
        raise ValueError("SQLite custody script or binary pins are invalid")
    root = PROOF_PARENT / f"bedrock-grouped-sqlite.{guest}.{request['nonce']}"
    proof = root / "proof"
    receipt_name = CUSTODY_RECEIPTS[phase]
    mount_id = proof_mount(root)
    with (guest_private_dir(root, mount_id), guest_private_dir(root / "assets", mount_id),
          guest_private_dir(proof, mount_id) as proof_fd,
          tempfile.TemporaryDirectory(prefix="bedrock-sqlite-custody.", dir="/run") as tmp,
          tempfile.TemporaryDirectory(prefix="bedrock-sqlite-migrate.", dir=MIGRATE_PARENT) as bin_dir):
        for role in ("source", "worker", "frozen") if phase == "copied" else ("source", "worker"):
            previous = member(proof_fd, mount_id, f"{role}.json", REQUEST_LIMIT, private=True)
            if hashlib.sha256(previous).hexdigest() != request[f"{role}_receipt_sha256"]:
                raise ValueError("SQLite guest proof differs from validated prerequisite")
        if os.path.lexists(proof / receipt_name):
            raise ValueError("SQLite custody phase was already attempted")
        work = Path(tmp)
        with pinned_mount(inputs) as (directory, input_id):
            for name, pin in pins.items():
                target = work / name
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                target.write_bytes(pinned_member(directory, input_id, f"source-harness/hack/{name}", pin, 64 * 1024))
            migrate = Path(bin_dir) / "bedrock-migrate"
            flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
            with os.fdopen(os.open(migrate, flags, 0o500), "wb") as binary:
                if os.fstatvfs(binary.fileno()).f_flag & os.ST_NOEXEC:
                    raise ValueError("SQLite migration scratch does not permit execution")
                binary.write(pinned_member(directory, input_id, "sqlite/bin/bedrock-migrate", migrate_pin, 128 * 1024**2))
        request_file = work / "request.json"
        request_file.write_bytes(raw)
        request_file.chmod(0o600)
        subprocess.run(
            ("/bin/bash", str(work / CUSTODY_SCRIPTS[0]), phase, str(request_file), str(proof),
             str(root / "assets"), str(root / "observer/boot_checkpoint.py")),
            env={**os.environ, "BEDROCK_MIGRATE": str(migrate), "BEDROCK_MIGRATE_SHA256": migrate_pin},
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True,
        )
        if proof_mount(root) != mount_id:
            raise ValueError("SQLite guest proof mount changed")
        receipt = member(proof_fd, mount_id, receipt_name, REQUEST_LIMIT, private=True).decode("utf-8")
    print(json.dumps({"phase": phase, "request_sha256": hashlib.sha256(raw).hexdigest(), "receipt": receipt}))
    return 0


if __name__ == "__main__":
    os.umask(0o077)
    try:
        if os.geteuid() != 0:
            raise ValueError("SQLite guest capture requires root")
        capture = custody if sys.argv[2] in CUSTODY_RECEIPTS else run
        raise SystemExit(capture(*sys.argv[1:]))
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        raise SystemExit("SQLite guest capture failed") from None
