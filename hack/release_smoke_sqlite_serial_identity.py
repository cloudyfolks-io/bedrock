"""Verify the guest-local CRI identity of a still-held SQLite serial open."""

from contextlib import contextmanager, ExitStack
import fcntl
import json
import math
import os
from pathlib import Path
import re
import select
import socket
import stat
import struct
import subprocess
import time

from release_smoke_sqlite_runtime_guest import pinned_member, pinned_mount
from release_smoke_sqlite_serial_guest import _mount, _original


CRI_SOCKET = "/run/k0s/containerd.sock"
LOG_ROOT = Path("/var/log/pods")
SIDECAR = "guest-console-log"
CHECK_SECONDS = 2
REPLY_LIMIT = 512 * 1024
MFD_EXEC = 0x0010  # Linux memfd_create executable flag
SO_PEERPIDFD = 77  # Linux amd64
PIDFD_GET_INFO = 0xC040FF0B  # Linux amd64, struct pidfd_info v0 (64 bytes)
DNS_LABEL = r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?"
UID = r"[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}"
CRI_ID = r"[0-9a-f]{64}"
CREATED = "CONTAINER_CREATED"


@contextmanager
def pinned_crictl(inputs, pin):
    """Prepare the approved crictl from the read-only mount before holding any opens."""
    with pinned_mount(inputs) as (directory, mount_id):
        raw = pinned_member(directory, mount_id, "crictl", pin, 128 * 1024**2)
    if raw[:7] != b"\x7fELF\x02\x01\x01" or raw[16:20] not in (b"\x02\x00\x3e\x00", b"\x03\x00\x3e\x00"):
        raise ValueError("SQLite serial check requires Linux amd64 crictl")
    fd = os.memfd_create("sqlite-crictl", os.MFD_CLOEXEC | os.MFD_ALLOW_SEALING | MFD_EXEC)
    try:
        if os.write(fd, raw) != len(raw):
            raise OSError("short SQLite crictl write")
        os.fchmod(fd, 0o500)
        fcntl.fcntl(fd, fcntl.F_ADD_SEALS,
                    fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL)
        del raw
        yield fd
    finally:
        os.close(fd)


def _remaining(deadline):
    seconds = deadline - time.monotonic()
    if seconds <= 0:
        raise TimeoutError("SQLite serial CRI identity deadline expired")
    return seconds


def _cri(crictl_fd, socket_fd, deadline, *args):
    _remaining(deadline)
    endpoint = f"unix:///proc/self/fd/{socket_fd}"
    command = (f"/proc/self/fd/{crictl_fd}", "--config", "/dev/null", "--timeout", "1s",
               "--runtime-endpoint", endpoint, "--image-endpoint", endpoint, *args)
    with subprocess.Popen(command, env={}, pass_fds=(crictl_fd, socket_fd), stdin=subprocess.DEVNULL,
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as child:
        try:
            output = bytearray()
            pipe = child.stdout.fileno()
            ready = select.poll()
            ready.register(pipe, select.POLLIN)
            while True:
                if not ready.poll(math.ceil(_remaining(deadline) * 1000)):
                    raise TimeoutError("SQLite serial CRI identity deadline expired")
                chunk = os.read(pipe, min(65536, REPLY_LIMIT + 1 - len(output)))
                if not chunk:
                    break
                output.extend(chunk)
                if len(output) > REPLY_LIMIT:
                    raise ValueError("SQLite serial CRI reply exceeds its byte cap")
            if child.wait(timeout=_remaining(deadline)) != 0:
                raise ValueError("SQLite serial CRI query failed")
            return bytes(output)
        finally:
            if child.poll() is None:
                child.kill()


def _attempt_zero(entry):
    attempt = entry["metadata"].get("attempt")
    return type(attempt) is int and attempt == 0


def _cri_identity(query, pod_name, namespace, pod_uid, log_path):
    version = query("version").splitlines()
    if (b"RuntimeName:  containerd" not in version or b"RuntimeApiVersion:  v1" not in version
            or not {b"RuntimeVersion:  2.3.3", b"RuntimeVersion:  v2.3.3"}.intersection(version)):
        raise ValueError("SQLite serial runtime is not the pinned containerd v2.3.3 CRI v1")
    pod_labels = {"io.kubernetes.pod.name": pod_name, "io.kubernetes.pod.namespace": namespace,
                  "io.kubernetes.pod.uid": pod_uid}
    sandboxes = json.loads(query("pods", "--output", "json"))["items"]
    matches = [item for item in sandboxes if item["metadata"]["uid"] == pod_uid
               or (item["metadata"]["name"], item["metadata"]["namespace"]) == (pod_name, namespace)]
    if len(matches) != 1:
        raise ValueError("SQLite serial CRI sandbox is missing or ambiguous")
    (sandbox,) = matches
    metadata = sandbox["metadata"]
    sandbox_id = sandbox["id"]
    if ((metadata["name"], metadata["namespace"], metadata["uid"]) != (pod_name, namespace, pod_uid)
            or not _attempt_zero(sandbox) or sandbox["state"] != "SANDBOX_READY"
            or not re.fullmatch(CRI_ID, sandbox_id)):
        raise ValueError("SQLite serial CRI sandbox identity differs or has restarted")

    labels = {**pod_labels, "io.kubernetes.container.name": SIDECAR}
    containers = json.loads(query("ps", "--all", "--pod", sandbox_id, "--output", "json"))["containers"]
    matches = [item for item in containers if item["metadata"]["name"] == SIDECAR
               or item["labels"].get("io.kubernetes.container.name") == SIDECAR]
    if len(matches) != 1:
        raise ValueError("SQLite serial CRI sidecar is missing or ambiguous")
    (container,) = matches
    container_id = container["id"]
    if (not re.fullmatch(CRI_ID, container_id) or container["podSandboxId"] != sandbox_id
            or container["metadata"]["name"] != SIDECAR or not _attempt_zero(container)
            or container["state"] != CREATED or not labels.items() <= container["labels"].items()):
        raise ValueError("SQLite serial CRI sidecar identity differs or has restarted")

    status = json.loads(query("inspect", "--quiet", "--output", "json", container_id))["status"]
    if (status["id"] != container_id or status["metadata"]["name"] != SIDECAR
            or not _attempt_zero(status) or status["state"] != CREATED
            or status["logPath"] != str(log_path) or not labels.items() <= status["labels"].items()):
        raise ValueError("SQLite serial CRI status does not bind the created sidecar to the exact log")
    return container_id


def verify_first_log_identity(log_mount, directory, event_fd, *,
                              event_pidfd, pod_name, namespace, pod_uid, crictl_fd):
    """Return the full attempt-zero sidecar ID while its open stays held.

    Pass independent launcher Pod metadata, pinned_crictl(), and the pidfd
    supplied by FAN_REPORT_PIDFD for this unanswered FAN_OPEN_PERM event.
    The broker must retain the event pidfd through the permission decision.
    This deadline limits acceptance only. The broker owns queue continuity
    and the response. It must deny or fence on its own independent deadline
    even if this helper is stuck in subprocess or kernel I/O.
    """
    deadline = time.monotonic() + CHECK_SECONDS
    if (len(pod_name) > 253 or not re.fullmatch(rf"{DNS_LABEL}(?:\.{DNS_LABEL})*", pod_name)
            or not re.fullmatch(DNS_LABEL, namespace) or not re.fullmatch(UID, pod_uid)):
        raise ValueError("invalid SQLite serial Pod identity")
    if type(event_pidfd) is not int or event_pidfd < 0:
        raise ValueError("SQLite serial permission event is missing its writer pidfd")
    try:
        # Require pidfs: legacy anon-inode pidfds do not have per-process inode identities.
        fcntl.ioctl(event_pidfd, PIDFD_GET_INFO, bytes(64))
    except OSError as err:
        raise ValueError("SQLite serial event writer pidfd is dead or invalid") from err
    exited = select.poll()
    exited.register(event_pidfd, select.POLLIN)
    if exited.poll(0):
        raise ValueError("SQLite serial event writer pidfd is dead or invalid")
    log_path = LOG_ROOT / f"{namespace}_{pod_name}_{pod_uid}" / SIDECAR / "0.log"
    with ExitStack() as stack:
        socket_fd = os.open(CRI_SOCKET, os.O_PATH | os.O_NOFOLLOW)
        stack.callback(os.close, socket_fd)
        listener = os.fstat(socket_fd)
        if not stat.S_ISSOCK(listener.st_mode) or listener.st_uid != 0:
            raise ValueError("SQLite serial CRI endpoint is not a root-owned Unix socket")
        # Connect crictl through this same inode; replacing the pathname cannot retarget it.
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as peer:
            peer.settimeout(_remaining(deadline))
            peer.connect(f"/proc/self/fd/{socket_fd}")
            credentials = struct.Struct("=iII")
            _, uid, gid = credentials.unpack(peer.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, credentials.size))
            peer_pidfd, = struct.unpack("=i", peer.getsockopt(socket.SOL_SOCKET, SO_PEERPIDFD, struct.calcsize("=i")))
            stack.callback(os.close, peer_pidfd)
            if ((uid, gid) != (0, 0) or exited.poll(0)
                    or not os.path.samestat(os.fstat(event_pidfd), os.fstat(peer_pidfd))):
                raise ValueError("SQLite serial writer is not the local CRI socket peer")

        def query(*args):
            return _cri(crictl_fd, socket_fd, deadline, *args)

        container_id = _cri_identity(query, pod_name, namespace, pod_uid, log_path)
        canonical = os.open(log_path, os.O_PATH | os.O_NOFOLLOW)
        stack.callback(os.close, canonical)
        if (os.path.realpath(log_path, strict=True) != str(log_path) or _mount(canonical) != log_mount.mount_id
                or not os.path.samestat(_original(log_mount, directory, event_fd), os.fstat(canonical))):
            raise ValueError("SQLite serial event does not match the canonical CRI log inode")
        if not os.path.samestat(listener, os.lstat(CRI_SOCKET)):
            raise ValueError("SQLite serial CRI peer changed during identity check")
    if exited.poll(0):
        raise ValueError("SQLite serial writer exited during identity check")
    _remaining(deadline)
    return container_id
