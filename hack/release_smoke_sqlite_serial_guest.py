"""Pin and read the original SQLite serial inode on Linux amd64.

The caller's permission barrier must be armed before VMI creation. It must
guarantee coverage of the first writer, no alias or mount route around the
barrier, and no lost permission events. Before releasing the first
O_CREAT|O_APPEND|O_WRONLY open, verify the Pod, attempt-zero CRI sidecar, and
pinned containerd writer. Pass the validated mount together with the event's
read-only descriptor and the independently resolved, retained log-directory
descriptor. Deny every competing open already in flight; closing a fanotify
group allows pending opens.

The inode checks cannot prove those barrier guarantees. An empty inode does
not rule out a writable descriptor acquired earlier, and a later append
reopen can use the same inode. The caller must reserve the ext4 log mount,
exclude mount and ancestor changes and other flag setters, and bracket the
read with live CRI and domain checks and continuous restart/rotation coverage.
On failure discard the proof and tear down the owned guest. This module does
not arm a gate, authorize a writer, clear append-only, or prove enrollment.
"""

import array
import fcntl
import os
import stat
from typing import NamedTuple


GET_FLAGS = 0x80086601  # FS_IOC_GETFLAGS on Linux amd64
SET_FLAGS = 0x40086602  # FS_IOC_SETFLAGS on Linux amd64
APPEND_ONLY = 0x20
MAX_SERIAL = 2 * 1024 * 1024
LOG_ANCHOR_SOURCE = b"bedrock-sqlite-cri-anchor"


class _LogMount(NamedTuple):
    root_fd: int
    mount_id: str


def _flags(fd):
    flags = array.array("L", [0])
    fcntl.ioctl(fd, GET_FLAGS, flags, True)
    return flags


def _mount(fd):
    with open(f"/proc/self/fdinfo/{fd}", encoding="ascii") as info:
        for line in info:
            if line.startswith("mnt_id:"):
                return line.split()[1]
    raise ValueError("SQLite serial descriptor has no mount identity")


def validate_fresh_log_mount(directory, device, mountpoint, *, read_only=False, anchor_id=None):
    """Return the validated mount binding for pinning and reading.

    Pass a readable directory descriptor and keep it open through the last
    read. The fixture owner must create the filesystem, hold it unexposed
    until the mark is armed, and exclude topology changes throughout use.
    Local mountinfo cannot attest prior opens or mounts in other namespaces.
    Pass the pinned anchor ID for the canonical log mount; standalone
    scratch mounts have no same-target anchor.
    """
    root = os.fstat(directory)
    block = os.fstat(device)
    # ext4 reserves inode 2 for the filesystem root.
    if (not stat.S_ISBLK(block.st_mode) or root.st_dev != block.st_rdev
            or root.st_ino != 2 or root.st_uid != 0 or root.st_gid != 0
            or root.st_mode != (stat.S_IFDIR | 0o755)):
        raise ValueError("SQLite serial mount is not the root of its owned device")

    identity = f"{os.major(root.st_dev)}:{os.minor(root.st_dev)}".encode("ascii")
    mount_id = _mount(directory)
    with open("/proc/self/mountinfo", "rb") as info:
        mounts = [line.split() for line in info]
    device_mounts = [row for row in mounts if row[2] == identity]
    if len(device_mounts) != 1 or device_mounts[0][0] != mount_id.encode("ascii"):
        raise ValueError("SQLite serial device has an aliased or detached mount")
    row = device_mounts[0]
    separator = row.index(b"-", 6)
    target = row[4]
    anchor = None
    if anchor_id is not None:
        anchors = [other for other in mounts if other[0] == anchor_id.encode("ascii")]
        if len(anchors) != 1:
            raise ValueError("SQLite serial mount differs from its owned anchor")
        anchor = anchors[0]
        if (row[1] != anchor[0] or anchor[3] != b"/" or anchor[4] != target
                or anchor[6:9] != [b"-", b"tmpfs", LOG_ANCHOR_SOURCE]
                or sum(other[2] == anchor[2] for other in mounts) != 1):
            raise ValueError("SQLite serial mount differs from its private owned anchor")
    access = b"ro" if read_only else b"rw"
    super_options = set(row[9].split(b","))
    if (row[3] != b"/" or target == b"/" or separator != 6 or row[7] != b"ext4"
            or not {access, b"nosuid", b"nodev", b"noexec"} <= set(row[5].split(b","))
            or access not in super_options
            or (read_only and not {b"noload", b"norecovery"} & super_options)
            or any(other[4] == target or other[4].startswith(target + b"/")
                   for other in mounts if other is not row and other is not anchor)):
        raise ValueError("SQLite serial mount must be a private unshadowed ext4 root")

    name = os.fspath(mountpoint)
    visible = os.open(name, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        if (os.path.realpath(name, strict=True) != name or _mount(visible) != mount_id
                or not os.path.samestat(root, os.fstat(visible))):
            raise ValueError("SQLite serial mount differs from the expected path")
    finally:
        os.close(visible)

    if os.listdir(directory) != ["lost+found"]:
        raise ValueError("SQLite serial mount is not freshly formatted")
    recovery = os.open("lost+found", os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory)
    try:
        info = os.fstat(recovery)
        if (info.st_uid != 0 or info.st_gid != 0 or stat.S_IMODE(info.st_mode) != 0o700
                or _mount(recovery) != mount_id or os.listdir(recovery)):
            raise ValueError("SQLite serial mount has an invalid recovery directory")
    finally:
        os.close(recovery)
    return _LogMount(directory, mount_id)


def _original(log_mount, directory, fd):
    mount = log_mount.mount_id
    if _mount(log_mount.root_fd) != mount or _mount(directory) != mount:
        raise ValueError("SQLite serial directory is outside the validated log mount")
    original = os.fstat(fd)
    # O_PATH checks the name without requesting another permission event.
    named = os.open("0.log", os.O_PATH | os.O_NOFOLLOW, dir_fd=directory)
    try:
        if (not stat.S_ISREG(original.st_mode) or original.st_nlink != 1 or original.st_uid != 0
                or not os.path.samestat(original, os.fstat(named))
                or _mount(fd) != mount or _mount(named) != mount):
            raise ValueError("SQLite serial descriptor differs from the original named inode")
    finally:
        os.close(named)
    return original


def pin_first_log(log_mount, directory, event_fd):
    """Return an owned descriptor only after protecting the still-held first open."""
    original = _original(log_mount, directory, event_fd)
    mode = fcntl.fcntl(event_fd, fcntl.F_GETFL)
    if original.st_size or mode & (os.O_ACCMODE | os.O_PATH):
        raise ValueError("SQLite serial first open is not an empty read-only event")
    flags = _flags(event_fd)
    if flags[0] & APPEND_ONLY:
        raise ValueError("SQLite serial first open is already protected")
    pinned = os.dup(event_fd)
    try:
        flags[0] |= APPEND_ONLY
        fcntl.ioctl(pinned, SET_FLAGS, flags, True)
        if _flags(pinned) != flags or _original(log_mount, directory, pinned).st_size:
            raise ValueError("SQLite serial origin changed during protection")
        return pinned
    except BaseException:
        os.close(pinned)
        raise


def read_original_log(log_mount, directory, pinned):
    """Read one bounded snapshot from offset zero without reopening for data."""
    before = _original(log_mount, directory, pinned)
    if not (_flags(pinned)[0] & APPEND_ONLY and 0 < before.st_size < MAX_SERIAL):
        raise ValueError("SQLite serial log is unprotected, empty, or oversized")
    raw = os.pread(pinned, before.st_size + 1, 0)
    after = _original(log_mount, directory, pinned)
    if not (_flags(pinned)[0] & APPEND_ONLY and len(raw) == before.st_size == after.st_size):
        raise ValueError("SQLite serial log changed during the read")
    return raw
