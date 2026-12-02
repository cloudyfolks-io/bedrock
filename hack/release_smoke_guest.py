"""Run one disposable Linux guest for the trusted grouped smoke launcher."""

import base64
import hashlib
import json
import os
import platform
import re
import select
import shutil
import signal
import stat
import subprocess
import tempfile
import threading
import time
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from types import MappingProxyType
from uuid import uuid4

from release_bundle_contents import json_mapping
from release_core_runtime import PHASES
from release_grouped_smoke import STOP_SIGNALS, write_record, write_record_at
from release_smoke_forward import (
    FORWARD_NATIVE_TEARDOWN, MAX_ARCHIVE_SIZE, checked_file, native_teardown_proof,
    private_bytes, private_path,
)
from release_smoke_qemu_fixture import (
    SQLITE_CRI_GIB, SQLITE_CRI_SERIAL, SQLITE_CRI_UUID, SQLITE_CRI_UUID_FILE, owned_disk_file, sqlite_cri_manifest,
)
from release_smoke_receipt import SHA256, _unique
from release_smoke_sqlite_runtime_guest import CUSTODY_RECEIPTS, CUSTODY_SECONDS, REQUEST_LIMIT
from release_stage_assets import _file_state

LIMA_ROOT = Path("/var/tmp")
SIGNALS = {signal.SIGHUP, signal.SIGINT, signal.SIGTERM, signal.SIGALRM}
RECORD_LIMIT = 64 * 1024
OUTPUT_LIMIT = 16 * 1024**2
FIXTURE_LOG_LIMIT = 64 * 1024**2
DISK_STOP_BYTES = 25 * 1024**3
DISK_POLL_SECONDS = 1
PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
COMMAND_PATH = "/usr/bin:/bin"
FIXTURE_SCOPE = "bedrock-offline-single-qemu-guest/v3"
FIXTURE_NETWORK = "private-loopback-restricted-user"
IMAGE_POLICY = "pinned-format-no-backing-or-external-data"
PREFLIGHT_SECONDS = 90
START_SECONDS = 12 * 60
FORWARD_SECONDS = 210 * 60
CLEANUP_SECONDS = 90
STOP_GRACE = 5
REAP_SECONDS = 5
CAPTURE_EOF_SECONDS = 1


@dataclass(frozen=True)
class GuestIdentity:
    name: str
    lima_home: Path


def new_guest_identity():
    """Choose the identity for admission without creating any host state."""
    suffix = uuid4().hex[:16]
    return GuestIdentity(f"br-{suffix}", LIMA_ROOT / f"brup.{suffix}")


@dataclass(frozen=True)
class FixturePin:
    contract: Path
    contract_sha256: str
    executable: Path


def fixture_bytes(pin, *, sqlite_cri_disk=False):
    if not isinstance(pin, FixturePin):
        raise ValueError("an independently reviewed offline guest fixture is required")
    for path in (pin.contract, pin.executable):
        safe_path(path)
    raw = private_bytes(pin.contract, RECORD_LIMIT)
    if hashlib.sha256(raw).hexdigest() != pin.contract_sha256:
        raise ValueError("offline guest fixture contract differs from its approval pin")
    record = json_mapping(raw)
    expected = {
        "schema": FIXTURE_SCOPE,
        "host": "linux-amd64",
        "guest_limit": 1,
        "network": FIXTURE_NETWORK,
        "host_mounts": "one-read-only-input",
        "process_scope": "same-uid-private-home-token",
        "image_policy": IMAGE_POLICY,
        "image_format": record.get("image_format"),
        "fixture_log_limit_bytes": FIXTURE_LOG_LIMIT,
        "executable_sha256": record.get("executable_sha256"),
    }
    if sqlite_cri_disk or "sqlite_cri_disk" in record:
        expected["sqlite_cri_disk"] = SQLITE_CRI_SERIAL
    if (record != expected or type(record["guest_limit"]) is not int
            or type(record["fixture_log_limit_bytes"]) is not int or record["image_format"] not in ("raw", "qcow2")
            or not isinstance(expected["executable_sha256"], str)):
        raise ValueError("unsupported offline guest fixture contract")
    executable = private_bytes(pin.executable, 16 * 1024**2)
    if hashlib.sha256(executable).hexdigest() != expected["executable_sha256"]:
        raise ValueError("offline guest fixture executable differs from its approval pin")
    return executable, record["image_format"]


def sqlite_cri_uuid_bytes(guest, uuid):
    return (json.dumps(sqlite_cri_manifest(guest, uuid), separators=(",", ":")) + "\n").encode()


def absent(path, *, dir_fd=None):
    try:
        os.stat(path, dir_fd=dir_fd, follow_symlinks=False)
    except FileNotFoundError:
        return True
    return False


def private_entries(path):
    if absent(path):
        return []
    private_path(path, directory=True)
    return sorted(entry.name for entry in path.iterdir())


def safe_path(path):
    if not path.is_absolute() or not re.fullmatch(r"/[a-zA-Z0-9_./-]+", str(path)):
        raise ValueError(f"unsupported guest runner path: {path}")


def input_tree(root, expected):
    private_path(root, directory=True)
    files = {}
    for directory, dirs, names in os.walk(root, followlinks=False, onerror=_raise):
        for name in dirs:
            path = Path(directory, name)
            private_path(path, directory=True)
            prefix = path.relative_to(root)
            if not any(prefix in member.parents for member in expected):
                raise ValueError(f"unexpected guest input directory: {prefix}")
        for name in names:
            path = Path(directory, name)
            member = path.relative_to(root)
            safe_path(path)
            if member not in expected:
                raise ValueError(f"unexpected guest input: {member}")
            info = private_path(path)
            if stat.S_IMODE(info.st_mode) not in (0o400, 0o500):
                raise ValueError(f"guest input must be owner read-only: {member}")
            files[member] = _file_state(info)
    if files.keys() != expected:
        raise ValueError("guest inputs differ from the reviewed file list")
    return files


def _raise(error):
    raise error


def _reject_json_constant(value):
    raise ValueError(f"invalid JSON constant: {value}")


def host_inventory(token):
    """Read Linux process and mount state without consulting the fixture."""
    marker = re.compile(rb"(?<![a-zA-Z0-9])" + token.encode("ascii") + rb"(?![a-zA-Z0-9])")
    processes = []
    for path in sorted(Path("/proc").iterdir()):
        if not path.name.isdecimal():
            continue
        try:
            if path.stat().st_uid != os.getuid():
                continue
            before = (path / "stat").read_bytes().rsplit(b") ", 1)[1].split()
            argv = (path / "cmdline").read_bytes()
            after = (path / "stat").read_bytes().rsplit(b") ", 1)[1].split()
        except (FileNotFoundError, ProcessLookupError):
            continue
        if before[19] == after[19] and marker.search(argv):
            processes.append({"pid": int(path.name), "start_ticks": int(after[19]),
                              "argv": os.fsdecode(argv.rstrip(b"\0")).split("\0")})
    mounts = [
        os.fsdecode(line) for line in Path("/proc/self/mountinfo").read_bytes().splitlines()
        if marker.search(line)
    ]
    return {"owned_processes": processes, "owned_mounts": mounts}


@contextmanager
def defer_signals():
    previous = signal.pthread_sigmask(signal.SIG_BLOCK, SIGNALS)
    try:
        yield previous
    finally:
        signal.pthread_sigmask(signal.SIG_SETMASK, previous)


def exited(process):
    return os.waitid(os.P_PID, process.pid, os.WEXITED | os.WNOHANG | os.WNOWAIT) is not None


def send_group(process, signum):
    try:
        os.killpg(process.pid, signum)
    except ProcessLookupError:
        return False
    return True


def stop_command(process, completed):
    # Keep the leader waitable until after killpg so its PID cannot be reused.
    try:
        if not completed:
            send_group(process, signal.SIGTERM)
            grace = time.monotonic() + STOP_GRACE
            while not exited(process) and time.monotonic() < grace:
                time.sleep(0.05)
    finally:
        send_group(process, signal.SIGKILL)
    deadline = time.monotonic() + REAP_SECONDS
    process.wait(timeout=REAP_SECONDS)
    # Probe the entire group, including unmarked children, without sending a signal.
    while send_group(process, 0):
        if time.monotonic() >= deadline:
            raise ValueError("transient fixture process group did not empty")
        time.sleep(0.05)


class CommandOutput:
    """Drain fixture pipes without allowing the child to write to evidence storage."""

    def __init__(self, stdout, stderr, limit, discard_excess):
        self.poller = select.poll()
        self.pending = {}
        self.streams = {".log": bytearray()}
        self.limit = limit
        self.discard_excess = discard_excess
        self.truncated = set()
        if stderr is not None:
            self.streams[".stderr"] = bytearray()
        for stream, suffix in zip((stdout, stderr), self.streams):
            fd = stream.fileno()
            os.set_blocking(fd, False)
            self.poller.register(fd, select.POLLIN)
            self.pending[fd] = suffix

    def unregister(self, fd):
        self.poller.unregister(fd)
        del self.pending[fd]

    def drain(self, timeout):
        # selectors catches InterruptedError, including the coordinator's cancellation.
        ready = self.poller.poll(int(timeout * 1000)) if self.pending else []
        if not self.pending:
            time.sleep(timeout)
        for fd, _ in ready:
            chunk = os.read(fd, RECORD_LIMIT)
            if not chunk:
                self.unregister(fd)
                continue
            suffix = self.pending[fd]
            buffer = self.streams[suffix]
            room = self.limit - len(buffer)
            buffer.extend(chunk[:room])
            if len(chunk) > room:
                self.truncated.add(suffix)
                if suffix != self.discard_excess:
                    raise ValueError("fixture command output exceeded its limit")
        return bool(ready)

    def drain_remaining(self):
        while self.pending:
            for fd, suffix in tuple(self.pending.items()):
                if suffix in self.truncated:
                    self.unregister(fd)
            if self.pending and not self.drain(0):
                raise ValueError("fixture left command output open")


def check_host_runtime():
    if (platform.system() != "Linux" or platform.machine() != "x86_64"
            or os.getuid() == 0 or os.getuid() != os.geteuid()
            or threading.current_thread() is not threading.main_thread() or threading.active_count() != 1):
        raise ValueError("guest runner requires single-threaded unprivileged Linux amd64 desktop")


@contextmanager
def preflight_cancellation():
    previous = {signum: signal.getsignal(signum) for signum in STOP_SIGNALS}
    interrupted = False

    def stop(_signum, _frame):
        nonlocal interrupted
        interrupted = True

    def check():
        if interrupted:
            raise InterruptedError("fixture preflight interrupted")

    try:
        for signum in previous:
            signal.signal(signum, stop)
        yield check
    finally:
        for signum, handler in previous.items():
            signal.signal(signum, handler)
    check()


def fixture_preflight(executable):
    """Check the local backend prerequisites using the already approved bytes."""
    check_host_runtime()
    with (preflight_cancellation() as check_cancelled,
          tempfile.TemporaryDirectory(prefix="bedrock-fixture-preflight.", dir=LIMA_ROOT) as temp):
        program = Path(temp) / "fixture"
        fd = os.open(program, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o500)
        with os.fdopen(fd, "wb") as stream:
            stream.write(executable)
        env = {"PATH": COMMAND_PATH, "LC_ALL": "C", "HOME": temp, "TMPDIR": temp}
        process = None
        completed = False
        argv = (str(program), "preflight")
        deadline = time.monotonic() + PREFLIGHT_SECONDS
        try:
            with defer_signals() as mask:
                check_cancelled()
                process = subprocess.Popen(
                    argv, cwd=temp, env=env, umask=0o077, stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, close_fds=True, start_new_session=True,
                    preexec_fn=lambda: signal.pthread_sigmask(signal.SIG_SETMASK, mask),
                )
                output = CommandOutput(process.stdout, process.stderr, RECORD_LIMIT, discard_excess=None)
            while not exited(process):
                check_cancelled()
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise subprocess.TimeoutExpired(argv, PREFLIGHT_SECONDS)
                output.drain(min(remaining, 0.05))
            check_cancelled()
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(argv, PREFLIGHT_SECONDS)
            completed = True
        finally:
            if process is not None:
                with defer_signals(), process.stdout, process.stderr:
                    stop_command(process, completed)
                    if completed:
                        output.drain_remaining()
        check_cancelled()
        if process.returncode != 0:
            raise subprocess.CalledProcessError(
                process.returncode, "fixture preflight", stderr=bytes(output.streams[".stderr"]),
            )
        if json_mapping(bytes(output.streams[".log"])) != {"profile": FIXTURE_SCOPE, "network": FIXTURE_NETWORK}:
            raise ValueError("fixture preflight did not confirm the approved profile and network")


class GuestRunner:
    """One attempt. The launcher owns admission, stage proofs, and retry fencing."""

    def __init__(self, *, identity, evidence, inputs, input_files, base, base_sha256, fixture, not_after,
                 osd=False, sqlite_cri_uuid=None):
        check_host_runtime()
        match = re.fullmatch(r"br-([0-9a-f]{16})", identity.name)
        if not match or identity.lima_home != LIMA_ROOT / f"brup.{match[1]}":
            raise ValueError("invalid generated guest identity")
        if (not_after.utcoffset() is None or type(osd) is not bool
                or (sqlite_cri_uuid is not None and (not osd or not isinstance(sqlite_cri_uuid, str)
                                                    or not re.fullmatch(SQLITE_CRI_UUID, sqlite_cri_uuid)))):
            raise ValueError("guest runner requires an absolute expiry and explicit disk policy")
        self.identity = identity
        self.token = match[1]
        self.home = identity.lima_home
        self.control = self.home / ".runner"
        self.program = self.control / "fixture"
        self.config = self.control / "guest.json"
        self.disk = f"osd-{self.token}" if osd else None
        self.sqlite_cri_uuid = sqlite_cri_uuid
        self.sqlite_cri_disk = f"sqlite-cri-{self.token}" if sqlite_cri_uuid is not None else None
        self.evidence = evidence
        self.inputs = inputs
        self.input_files = frozenset(Path(path) for path in input_files)
        self.base = base
        self.base_sha256 = base_sha256
        self.fixture = fixture
        self.not_after = not_after
        self.home_info = None
        self.program_info = None
        self.start_attempted = False
        self.disks_attempted = {}
        self.ready = False
        self.reap_unconfirmed = False
        self.cleanup_attempted = False
        self._aborted_cleanup = None
        self.disk_cleanup_digests = None
        self.forward_digests = None
        self._capture_attempts = set()

        # Verify the reviewed contract before creating private state or running any command.
        self.executable, self.image_format = fixture_bytes(fixture, sqlite_cri_disk=sqlite_cri_uuid is not None)
        for path in (self.home, evidence, inputs, base):
            safe_path(path)
        if not self.input_files or any(
            path == inputs or path.is_relative_to(inputs) or inputs.is_relative_to(path)
            for path in (self.home, evidence, base, fixture.contract, fixture.executable)
        ):
            raise ValueError("the guest input mount must contain only separate approved assets")
        self.evidence_info = private_path(evidence, directory=True)
        self.input_info = input_tree(inputs, self.input_files)
        if sqlite_cri_uuid is not None:
            if Path(SQLITE_CRI_UUID_FILE) not in self.input_files:
                raise ValueError("SQLite CRI disk requires sealed UUID launch data")
            raw = sqlite_cri_uuid_bytes(identity.name, sqlite_cri_uuid)
            checked_file(inputs / SQLITE_CRI_UUID_FILE, hashlib.sha256(raw).hexdigest(), len(raw), size=len(raw))
        elif Path(SQLITE_CRI_UUID_FILE) in self.input_files:
            raise ValueError("unallocated SQLite CRI disk manifest")
        private_path(base.parent, directory=True)
        if stat.S_IMODE(private_path(base).st_mode) != 0o400:
            raise ValueError("base image must be an owner read-only local file")
        self.base_info = _file_state(base.lstat())
        checked_file(base, base_sha256, MAX_ARCHIVE_SIZE)
        self.check_inputs()

    def check_inputs(self):
        if (_file_state(self.base.lstat()) != self.base_info
                or input_tree(self.inputs, self.input_files) != self.input_info):
            raise ValueError("the checked guest inputs changed")

    def check_evidence(self):
        if not os.path.samestat(self.evidence_info, private_path(self.evidence, directory=True)):
            raise ValueError("guest evidence directory changed")

    def check_home(self):
        if self.home_info is not None and not os.path.samestat(
            self.home_info, private_path(self.home, directory=True)
        ):
            raise ValueError("private Lima home changed")

    def record(self, name, value):
        self.check_evidence()
        return write_record(self.evidence / name, value)

    def check_stop_floor(self):
        if self.disk is not None:
            for path in (self.evidence, LIMA_ROOT):
                free = shutil.disk_usage(path).free
                if free < DISK_STOP_BYTES:
                    raise ValueError(f"OSD stage disk space fell below 25 GiB: {path}")

    def save_command(self, label, output, process, completed, group_empty, *, capture_directory=None):
        self.check_evidence()
        for suffix, raw in output.streams.items():
            name = f"{label}{suffix}"
            path = self.evidence / name if capture_directory is None else name
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600,
                         dir_fd=capture_directory)
            with os.fdopen(fd, "wb") as stream:
                stream.write(raw)
        result = {"exit": process.returncode, "interrupted": not completed,
                  "process_group": process.pid, "group_empty": group_empty}
        if output.truncated:
            result["output_truncated"] = True
        name = f"{label}-exit.json"
        if capture_directory is None:
            exit_digest = self.record(name, result)
        else:
            exit_digest = write_record_at(capture_directory, name, result)
        if label == "upgrade" and completed and group_empty and process.returncode == 0 and not output.truncated:
            self.forward_digests = (hashlib.sha256(output.streams[".log"]).hexdigest(), exit_digest)
        return exit_digest

    def command(self, argv, seconds, label, *, cleanup_errors=None, collect=False):
        status, stdout, _ = self._run_command(argv, seconds, label, cleanup_errors=cleanup_errors, collect=collect)
        return status, stdout

    def _run_command(self, argv, seconds, label, *, cleanup_errors=None, collect=False, capture_directory=None):
        self.check_home()
        if self.home_info is None or self.program_info != _file_state(private_path(self.program)):
            raise ValueError("private fixture executable is missing or changed")
        collect = collect or capture_directory is not None
        deadline = time.monotonic() + seconds
        discard_excess = None
        if cleanup_errors is None:
            self.check_evidence()
            self.check_stop_floor()
            expiry = (self.not_after - datetime.now(timezone.utc)).total_seconds()
            if expiry <= 0:
                raise ValueError("guest approval expired")
            deadline = min(deadline, time.monotonic() + expiry)
        else:
            discard_excess = ".stderr" if collect else ".log"
        process = None
        completed = False
        next_disk_check = time.monotonic() + DISK_POLL_SECONDS
        env = {
            "PATH": COMMAND_PATH, "LC_ALL": "C", "LIMA_HOME": str(self.home),
            "HOME": str(self.control), "TMPDIR": str(self.control),
            "XDG_RUNTIME_DIR": str(self.control),
            **{f"XDG_{name}_HOME": str(self.control) for name in ("CONFIG", "CACHE", "DATA", "STATE")},
        }
        output = None
        try:
            with defer_signals() as mask:
                process = subprocess.Popen(
                    (str(self.program), *argv), cwd=self.control, env=env, umask=0o077,
                    stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, close_fds=True,
                    stderr=subprocess.PIPE if collect else subprocess.STDOUT,
                    start_new_session=True, preexec_fn=lambda: signal.pthread_sigmask(signal.SIG_SETMASK, mask),
                )
                output = CommandOutput(
                    process.stdout, process.stderr, RECORD_LIMIT if collect or cleanup_errors is not None else OUTPUT_LIMIT,
                    discard_excess=discard_excess,
                )
            while not exited(process):
                now = time.monotonic()
                if now >= deadline:
                    raise subprocess.TimeoutExpired(argv, seconds)
                if cleanup_errors is None and now >= next_disk_check:
                    self.check_stop_floor()
                    next_disk_check = now + DISK_POLL_SECONDS
                output.drain(min(deadline - now, 0.05))
            if capture_directory is not None:
                # SSH's proxy may still own stderr after the leader exits.
                drain_deadline = min(deadline, time.monotonic() + CAPTURE_EOF_SECONDS)
                while output.pending and (remaining := drain_deadline - time.monotonic()) > 0:
                    output.drain(remaining)
            if time.monotonic() >= deadline:
                raise subprocess.TimeoutExpired(argv, seconds)
            if capture_directory is not None and output.pending:
                raise ValueError("fixture left command output open")
            if cleanup_errors is None:
                self.check_stop_floor()
            completed = True
        finally:
            if process is not None:
                with defer_signals():
                    exit_digest = self.finish_command(
                        process, output, label, completed, cleanup_errors, capture_directory=capture_directory,
                    )
        return process.returncode, output.streams[".log"], exit_digest

    def finish_command(self, process, output, label, completed, cleanup_errors, *, capture_directory=None):
        group_empty = False
        exit_digest = None
        try:
            try:
                stop_command(process, completed)
            except (OSError, ValueError, subprocess.SubprocessError):
                self.reap_unconfirmed = True
                raise
            group_empty = True
            if output is not None and completed:
                output.drain_remaining()
        finally:
            process.stdout.close()
            if process.stderr is not None:
                process.stderr.close()
            if output is not None:
                try:
                    exit_digest = self.save_command(
                        label, output, process, completed, group_empty, capture_directory=capture_directory,
                    )
                except (OSError, ValueError) as error:
                    if cleanup_errors is None:
                        raise
                    cleanup_errors.append(str(error))
        return exit_digest

    def inventory(self, operation, label, *, cleanup_errors=None):
        status, raw = self.command((operation,), CLEANUP_SECONDS, label, cleanup_errors=cleanup_errors, collect=True)
        if status != 0:
            raise subprocess.CalledProcessError(status, operation)
        entries = json.loads(raw)
        expected = (self.identity.name,) if operation == "list" else tuple(self.disks_attempted)
        if (type(entries) is not list or any(entry not in expected for entry in entries)
                or entries != sorted(set(entries))):
            raise ValueError(f"unexpected {operation} inventory in the private Lima home")
        return entries

    def setup(self):
        with defer_signals():
            self.home.mkdir(mode=0o700)
            self.home_info = self.home.lstat()
        self.control.mkdir(mode=0o700)
        fd = os.open(self.program, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o500)
        with os.fdopen(fd, "wb") as stream:
            stream.write(self.executable)
        self.program_info = _file_state(private_path(self.program))
        config = {
            "schema": FIXTURE_SCOPE,
            "guest": self.identity.name,
            "vmType": "qemu", "arch": "x86_64",
            "images": [{"location": str(self.base), "arch": "x86_64", "digest": f"sha256:{self.base_sha256}",
                        "format": self.image_format}],
            "cpus": 24, "memory": "32GiB", "disk": "175GiB" if self.disk else "160GiB",
            "mounts": [{"location": str(self.inputs), "mountPoint": str(self.inputs), "writable": False}],
            "containerd": {"system": False, "user": False},
            "additionalDisks": [{"name": self.disk, "format": False}] if self.disk else [],
            "isolation": "isolated-control-only",
            "image_policy": IMAGE_POLICY,
            "fixture_log_limit_bytes": FIXTURE_LOG_LIMIT,
            "fixture_contract_sha256": self.fixture.contract_sha256,
        }
        if self.sqlite_cri_disk is not None:
            config["additionalDisks"].append({
                "name": self.sqlite_cri_disk, "format": False, "serial": SQLITE_CRI_SERIAL,
                "filesystem_uuid": self.sqlite_cri_uuid,
            })
        self.record("guest-config.json", config)
        self.config_sha256 = write_record(self.config, config)
        self.config.chmod(0o400)

    def start(self, *, verify_signed_attachment=None):
        """For an allocated CRI disk, require a protected verifier before QEMU starts.

        verify_signed_attachment(identity, image) authenticates the attachment under
        the service's independent signing policy, checks it binds this backing image,
        and returns the signed guest, disk, serial and filesystem_uuid fields.
        The service and fixture must exclude other writers until attachment.
        """
        if self.home_info is not None or self.cleanup_attempted:
            raise ValueError("guest runner is single-use")
        if self.sqlite_cri_disk is not None and not callable(verify_signed_attachment):
            raise ValueError("fresh SQLite CRI disk requires a signed attachment verifier")
        if datetime.now(timezone.utc) >= self.not_after:
            raise ValueError("guest approval expired")
        self.check_evidence()
        self.check_inputs()
        self.check_stop_floor()
        initial = host_inventory(self.token)
        self.record("host-before.json", initial)
        if any(initial.values()):
            raise ValueError("generated guest identity already has host resources")
        self.setup()
        checked_file(self.config, self.config_sha256, RECORD_LIMIT)
        status, raw = self.command(("check-image", str(self.config)), CLEANUP_SECONDS, "base-image-check", collect=True)
        if status != 0:
            raise subprocess.CalledProcessError(status, "check-image")
        if json_mapping(bytes(raw)) != {"format": self.image_format, "sha256": self.base_sha256,
                                        "backing": None, "external_data": None}:
            raise ValueError("fixture did not verify the pinned standalone base image")
        for disk, size, label in ((self.disk, "60GiB", "disk"),
                                  (self.sqlite_cri_disk, f"{SQLITE_CRI_GIB}GiB", "sqlite-cri-disk")):
            if disk is None:
                continue
            self.disks_attempted[disk] = label
            status, _ = self.command(("disk-create", disk, size), 300, f"{label}-create")
            if status != 0:
                raise subprocess.CalledProcessError(status, "disk-create")
        if self.sqlite_cri_disk is not None:
            image = self.home / "_disks" / self.sqlite_cri_disk / "data.raw"
            before = _file_state(owned_disk_file(image))
            signed = verify_signed_attachment(self.identity, image)
            if (signed != sqlite_cri_manifest(self.identity.name, self.sqlite_cri_uuid)
                    or _file_state(owned_disk_file(image)) != before):
                raise ValueError("signed attachment differs from the allocated SQLite CRI disk")
        self.check_inputs()
        checked_file(self.config, self.config_sha256, RECORD_LIMIT)
        self.start_attempted = True
        status, _ = self.command(("start", str(self.config)), START_SECONDS, "guest-start")
        if status != 0:
            raise subprocess.CalledProcessError(status, "start")
        self.check_inputs()
        expected_disks = sorted(self.disks_attempted)
        if (self.inventory("list", "guests-started") != [self.identity.name]
                or self.inventory("disk-list", "disks-started") != expected_disks
                or private_entries(self.home / "_disks") != expected_disks):
            raise ValueError("fixture did not start the exact single guest and requested disks")
        private_path(self.home / self.identity.name, directory=True)
        for disk in expected_disks:
            private_path(self.home / "_disks" / disk, directory=True)
        self.ready = True

    def shell(self, script, args, *, seconds, label):
        if not re.fullmatch(r"[a-z][a-z0-9-]{0,47}", label):
            raise ValueError("invalid guest script evidence label")
        return self._shell(script, args, seconds=seconds, label=f"work-{label}")

    def capture_release_identity(self, script, args, *, seconds, phase):
        """Return replay pins for one phase's JSON stdout and clean exit record."""
        if type(phase) is not str or not any(phase in phases for phases in PHASES.values()):
            raise ValueError("invalid guest release identity capture phase")
        if self.reap_unconfirmed:
            raise ValueError("guest command process group cleanup is unconfirmed")
        return self._shell(script, args, seconds=seconds, label=f"work-release-identity-{phase}", structured=True)

    def capture_fresh_check(self, script, args, *, seconds, check):
        """Return replay pins for a native fresh install check."""
        if check not in ("install", "ceph-osd", "etcd-preload", "managed-etcd", "panel-fixture", "panel"):
            raise ValueError("invalid fresh guest capture check")
        if self.reap_unconfirmed:
            raise ValueError("guest command process group cleanup is unconfirmed")
        return self._shell(script, args, seconds=seconds, label=f"work-fresh-{check}", structured=True)

    def capture_sqlite_runtime(self, phase, frame_pin, sampler_pin, *, seconds, deployment=False):
        """Use the mount-independent backend bootstrap for a SQLite runtime sample."""
        if (phase not in PHASES["fresh_install_sqlite"] or (deployment and phase != "deployed")
                or not all(isinstance(pin, str) and re.fullmatch(SHA256, pin) for pin in (frame_pin, sampler_pin))
                or type(seconds) is not int or not 20 < seconds <= 600):
            raise ValueError("invalid SQLite runtime capture")
        label = "work-fresh-sqlite-deployed" if deployment else f"work-release-identity-{phase}"
        return self._capture_sqlite("sqlite-runtime", (phase, frame_pin, sampler_pin), seconds, label)

    def capture_sqlite_custody(self, phase, payload, manifest, migrate_pin):
        """Transport a bounded, non-secret request and capture only its signed fixture receipt."""
        if (phase not in CUSTODY_RECEIPTS or not isinstance(migrate_pin, str) or not re.fullmatch(SHA256, migrate_pin)
                or not all(type(raw) is bytes and 0 < len(raw) <= REQUEST_LIMIT for raw in (payload, manifest))):
            raise ValueError("invalid SQLite custody capture")
        args = (phase, base64.b64encode(payload).decode("ascii"), base64.b64encode(manifest).decode("ascii"), migrate_pin)
        return self._capture_sqlite("sqlite-custody", args, CUSTODY_SECONDS, f"work-fresh-sqlite-{phase}")

    def _capture_sqlite(self, operation, args, seconds, label):
        if not self.ready or self.cleanup_attempted or self.reap_unconfirmed:
            raise ValueError("disposable guest is not ready for SQLite capture")
        seconds = min(seconds, int((self.not_after - datetime.now(timezone.utc)).total_seconds()))
        if seconds <= 20:
            raise ValueError("SQLite approval has insufficient time for capture")
        self.check_inputs()
        try:
            return self._capture_command(
                (operation, self.identity.name, "--", *args, str(seconds - 20)),
                seconds, label,
            )
        except BaseException as error:
            # A local pipe or SSH failure cannot establish guest command absence.
            with defer_signals():
                self.ready = False
                try:
                    result = self.cleanup()
                    if result is None:
                        raise ValueError("SQLite abort did not verify guest absence")
                    self._aborted_cleanup = MappingProxyType(result)
                except Exception as cleanup_error:
                    cleanup_error.add_note(f"SQLite capture failure: {type(error).__name__}")
                    raise ValueError("SQLite capture failed and owned guest teardown is unconfirmed") from cleanup_error
            raise

    def _capture_command(self, argv, seconds, label):
        if label in self._capture_attempts:
            raise ValueError("structured guest capture phase already attempted")
        self.check_evidence()
        directory = os.open(self.evidence, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            info = os.fstat(directory)
            if (not os.path.samestat(self.evidence_info, info)
                    or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o700):
                raise ValueError("guest evidence directory changed")
            if any(not absent(f"{label}{suffix}", dir_fd=directory) for suffix in (".log", ".stderr", "-exit.json")):
                raise ValueError("structured guest capture evidence already exists")
            self._capture_attempts.add(label)
            status, stdout, exit_digest = self._run_command(argv, seconds, label, capture_directory=directory)
            if status != 0:
                raise subprocess.CalledProcessError(status, "guest shell")
            self.check_inputs()
            self.check_home()
            self.check_evidence()
            try:
                record = json.loads(stdout.decode("utf-8"), object_pairs_hook=_unique,
                                    parse_constant=_reject_json_constant)
            except (ValueError, RecursionError) as error:
                raise ValueError("invalid structured guest command JSON") from error
            if not isinstance(record, dict):
                raise ValueError("structured guest command stdout must be a JSON object")
            return MappingProxyType({
                f"{label}.log": hashlib.sha256(stdout).hexdigest(),
                f"{label}-exit.json": exit_digest,
            })
        finally:
            os.close(directory)

    def _shell(self, script, args, *, seconds, label, structured=False):
        if not self.ready or self.cleanup_attempted:
            raise ValueError("disposable guest is not ready")
        script = Path(script)
        if (script not in self.input_files or not isinstance(args, (list, tuple))
                or not all(isinstance(arg, str) and "\0" not in arg for arg in args)
                or type(seconds) not in (int, float) or not 0 < seconds <= FORWARD_SECONDS):
            raise ValueError("invalid guest script invocation")
        self.check_inputs()
        argv = ("shell", self.identity.name, "--", "sudo", "/usr/bin/env", "-i", f"PATH={PATH}",
                "/bin/bash", str(self.inputs / script), *args)
        if structured:
            return self._capture_command(argv, seconds, label)
        status, _ = self.command(argv, seconds, label)
        if status != 0:
            raise subprocess.CalledProcessError(status, "guest shell")
        self.check_inputs()
        return self.evidence / f"{label}.log"

    def forward(self):
        self.forward_digests = None
        if self.disk is not None:
            raise ValueError("exact forward smoke must not attach an OSD")
        try:
            return self._shell("e2e-upgrade-exact-guest.sh", (str(self.inputs), str(int(time.time()))),
                               seconds=FORWARD_SECONDS, label="upgrade")
        except BaseException:
            self.forward_digests = None
            raise

    def cleanup(self):
        """Attempt deletion and attest absence. A failed cleanup is never reusable."""
        if self.cleanup_attempted:
            if self._aborted_cleanup is not None:
                # The outer stage still owns teardown. Reuse its once-only proof
                # after independently checking that the aborted guest stayed absent.
                proof = self._aborted_cleanup
                self._aborted_cleanup = None
                if self.home_info is not None or not absent(self.home) or any(host_inventory(self.token).values()):
                    raise ValueError("aborted SQLite guest resources reappeared")
                return dict(proof)
            raise ValueError("guest cleanup already attempted")
        self.cleanup_attempted = True
        self.check_home()
        if self.home_info is None:
            if not absent(self.home):
                raise ValueError("will not delete a Lima home the runner did not create")
            return None
        failures = []

        def attempt(action, *args, **kwargs):
            try:
                return action(*args, **kwargs)
            except (OSError, ValueError, subprocess.SubprocessError) as error:
                failures.append(str(error))
                return None

        delete = disk_delete = None
        guest_path = self.home / self.identity.name
        disks_path = self.home / "_disks"
        before = attempt(host_inventory, self.token)
        disks_before = attempt(private_entries, disks_path)
        if before is not None:
            attempt(self.record, "host-before-delete.json", {
                **before, "guest_path_present": not absent(guest_path), "disk_entries": disks_before,
            })
        if self.start_attempted:
            result = attempt(self.command, ("delete", self.identity.name), CLEANUP_SECONDS, "guest-delete",
                             cleanup_errors=failures)
            if result is not None:
                delete, _ = result
        if self.start_attempted or self.disks_attempted:
            guests = attempt(self.inventory, "list", "guests-deleted", cleanup_errors=failures)
            if (self.disks_attempted and guests == [] and absent(guest_path) and not self.reap_unconfirmed
                    and attempt(host_inventory, self.token) == {"owned_processes": [], "owned_mounts": []}
                    and attempt(private_entries, disks_path) is not None):
                exits = []
                for disk, label in reversed(self.disks_attempted.items()):
                    if attempt(private_entries, disks_path / disk) is not None:
                        result = attempt(self.command, ("disk-delete", disk), CLEANUP_SECONDS, f"{label}-delete",
                                         cleanup_errors=failures)
                        exits.append(result[0] if result is not None else None)
                    else:
                        exits.append(None)
                # The existing proof's zero denotes success for every attempted disk.
                disk_delete = next((status for status in exits if status != 0), 0)
            disks = attempt(self.inventory, "disk-list", "disks-deleted", cleanup_errors=failures)
        else:
            guests = disks = []
        guest_absent = guests == [] and absent(guest_path)
        disks_absent = disks == [] and attempt(private_entries, disks_path) == []
        residue = sorted(set(entry.name for entry in self.home.iterdir()) - {".runner", "_config", "_disks"})
        observation = attempt(host_inventory, self.token)
        after_delete = self.record("host-after-delete.json", {
            "delete_exit": delete, "disk_delete_exit": disk_delete,
            "guest_absent": guest_absent, "disks_absent": disks_absent, "host": observation,
            "errors": failures, "reap_unconfirmed": self.reap_unconfirmed, "unexpected_home_entries": residue,
        })
        if (failures or residue or not guest_absent or not disks_absent or observation is None or any(observation.values())
                or self.reap_unconfirmed or (self.start_attempted and delete != 0)
                or (self.disks_attempted and disk_delete != 0)):
            raise ValueError("disposable guest cleanup unconfirmed; retained private Lima home")
        if not shutil.rmtree.avoids_symlink_attacks:
            raise ValueError("safe private Lima home removal is unavailable")
        self.check_home()
        shutil.rmtree(self.home)
        self.home_info = None
        final = host_inventory(self.token)
        if not absent(self.home) or any(final.values()):
            raise ValueError("disposable guest resources remain after private home removal")
        after_removal = self.record("host-after-removal.json", final)
        result = {
            "guest": self.identity.name, "lima_home": str(self.home), "guest_absent": True,
            "owned_disks": [], "owned_mounts": [], "owned_processes": [], "lima_home_absent": True,
        }
        if self.start_attempted:
            cleanup = self.record("guest-cleanup.json", {"schema": "bedrock-guest-cleanup/v1", **result,
                                                        "delete_exit": delete, "disk_delete_exit": disk_delete,
                                                        "list_exit": 0})
            if self.disks_attempted:
                self.disk_cleanup_digests = MappingProxyType({
                    "guest-cleanup.json": cleanup,
                    "host-after-delete.json": after_delete,
                    "host-after-removal.json": after_removal,
                })
            return result
        return None

    def forward_teardown(self, *, nonce, binding_sha256):
        if self.disk is not None or not self.start_attempted:
            raise ValueError("forward teardown requires an exact forward start attempt")
        result = self.cleanup()
        record = {
            **result, "schema": "bedrock-forward-native-teardown/v1", "nonce": nonce,
            "binding_sha256": binding_sha256, "delete_exit": 0, "list_exit": 0,
        }
        raw = (json.dumps(record, sort_keys=True, separators=(",", ":")) + "\n").encode()
        proof = native_teardown_proof(raw, nonce=nonce, binding_sha256=binding_sha256,
                                      guest=self.identity.name, lima_home=self.home)
        self.record(FORWARD_NATIVE_TEARDOWN, record)
        return proof
