"""One-shot mount-loss sentinel for the SQLite broker; no service readiness or allow path.

External custody must keep PID 1 and the dedicated observer in the same fixed
mount namespace and process root throughout. Descriptor pins preserve identity;
they do not prevent setns, chroot, ancestor renames or a change and restoration
between checks. validate() must validate the fresh owned ext4 mount and return
its retained _LogMount binding. The custodian retains it and the fanotify group
independently. on_observed() reports a past observation only. A change can race
delivery. The callback must be bounded and must never authorize readiness,
start k0s, admit a writer or release custody.

Linux latches namespace mount changes on each open proc mountinfo file. Fail
on *any* notification: even a replacement restored before we run is suspect.
This deliberately also rejects unrelated mounts; use only in a quiet interval.
A normal k0s gate needs a narrower reliable source covering changes to the
visible path and its ancestors. proc mountinfo does not identify what changed.
The notification does not interlock writers, cover ancestor renames or detect
loss of the sentinel itself. The independent broker/fence must cover those
cases, revoke readiness on observer loss/error, and confirm writers are gone
and cannot restart before releasing custody. There is no such live caller yet.
"""

import os
import select
from contextlib import contextmanager

from release_smoke_sqlite_serial_guest import _mount


LOG_ROOT = "/var/log/pods"


@contextmanager
def _pin(path):
    fd = os.open(path, os.O_PATH)
    try:
        yield fd
    finally:
        os.close(fd)


def _same_location(left, right):
    return os.path.samestat(os.fstat(left), os.fstat(right)) and _mount(left) == _mount(right)


def _require_context(namespace, root):
    for task in ("/proc/thread-self", "/proc/1"):
        if not os.path.samestat(os.fstat(namespace), os.stat(task + "/ns/mnt")):
            raise ValueError("SQLite mount observer requires PID 1's pinned mount namespace; confirmed fencing required")
        with _pin(task + "/root") as current:
            if not _same_location(root, current):
                raise ValueError("SQLite mount observer requires PID 1's pinned process root; confirmed fencing required")


def monitor_log_mount(validate, on_observed):
    """Report one observation. Any exit, including setup failure, requires confirmed fencing."""
    with _pin("/proc/thread-self/ns/mnt") as namespace, _pin("/") as root:
        _require_context(namespace, root)
        with open("/proc/thread-self/mountinfo", "rb", buffering=0) as changes:
            watch = select.poll()
            watch.register(changes, select.POLLPRI)
            binding = validate()

            def check_observation():
                _require_context(namespace, root)
                # O_PATH does not request another FAN_OPEN_PERM event.
                visible = os.open(LOG_ROOT.lstrip("/"), os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=root)
                try:
                    if _mount(binding.root_fd) != binding.mount_id or not _same_location(binding.root_fd, visible):
                        raise ValueError("SQLite mount differs from the retained validated root; confirmed fencing required")
                finally:
                    os.close(visible)
                if watch.poll(0):
                    raise RuntimeError("SQLite mount namespace changed; confirmed fencing required")

            check_observation()
            on_observed()
            check_observation()
            watch.poll()
            raise RuntimeError("SQLite mount observation lost; confirmed fencing required")
