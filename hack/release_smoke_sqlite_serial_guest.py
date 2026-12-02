"""Pin and read the original SQLite serial inode on Linux amd64.

The caller's permission barrier must be armed before VMI creation. It must
guarantee coverage of the first writer, no alias or mount route around the
barrier, and no lost permission events. Before releasing the first
O_CREAT|O_APPEND|O_WRONLY open, verify the Pod, attempt-zero CRI sidecar, and
pinned containerd writer. Pass the event's read-only descriptor and the
independently resolved, retained log-directory descriptor. Deny every competing
open already in flight; closing a fanotify group allows pending opens.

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


GET_FLAGS = 0x80086601  # FS_IOC_GETFLAGS on Linux amd64
SET_FLAGS = 0x40086602  # FS_IOC_SETFLAGS on Linux amd64
APPEND_ONLY = 0x20
MAX_SERIAL = 2 * 1024 * 1024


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


def _original(directory, fd):
    original = os.fstat(fd)
    # O_PATH checks the name without requesting another permission event.
    named = os.open("0.log", os.O_PATH | os.O_NOFOLLOW, dir_fd=directory)
    try:
        mount = _mount(directory)
        if (not stat.S_ISREG(original.st_mode) or original.st_nlink != 1 or original.st_uid != 0
                or not os.path.samestat(original, os.fstat(named))
                or _mount(fd) != mount or _mount(named) != mount):
            raise ValueError("SQLite serial descriptor differs from the original named inode")
    finally:
        os.close(named)
    return original


def pin_first_log(directory, event_fd):
    """Return an owned descriptor only after protecting the still-held first open."""
    original = _original(directory, event_fd)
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
        if _flags(pinned) != flags or _original(directory, pinned).st_size:
            raise ValueError("SQLite serial origin changed during protection")
        return pinned
    except BaseException:
        os.close(pinned)
        raise


def read_original_log(directory, pinned):
    """Read one bounded snapshot from offset zero without reopening for data."""
    before = _original(directory, pinned)
    if not (_flags(pinned)[0] & APPEND_ONLY and 0 < before.st_size < MAX_SERIAL):
        raise ValueError("SQLite serial log is unprotected, empty, or oversized")
    raw = os.pread(pinned, before.st_size + 1, 0)
    after = _original(directory, pinned)
    if not (_flags(pinned)[0] & APPEND_ONLY and len(raw) == before.st_size == after.st_size):
        raise ValueError("SQLite serial log changed during the read")
    return raw
