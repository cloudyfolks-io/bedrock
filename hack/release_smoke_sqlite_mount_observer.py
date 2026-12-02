"""One-shot mount-loss sentinel for the SQLite broker; no service readiness or allow path.

Run in a dedicated guest process in PID 1's mount namespace. validate() must
validate the fresh owned ext4 mount and return its retained _LogMount binding.
The custodian must retain that root and the fanotify group independently.
armed() is a bounded notification to the custodian, not permission to start k0s.

Linux latches namespace mount changes on each open proc mountinfo file. Fail
on *any* notification: even a replacement restored before we run is suspect.
This deliberately also rejects unrelated mounts; use only in a quiet interval.
The notification does not interlock writers, cover ancestor renames or detect
loss of the sentinel itself. The independent broker/fence must cover those
cases, revoke readiness on observer loss/error, and confirm writers are gone
and cannot restart before releasing custody. There is no such live caller yet.
"""

import os
import select

from release_smoke_sqlite_serial_guest import _mount


LOG_ROOT = "/var/log/pods"


def monitor_log_mount(validate, armed):
    """Notify once after validation. Any exit, including setup failure, requires confirmed fencing."""
    namespace = os.stat("/proc/1/ns/mnt")
    if not os.path.samestat(namespace, os.stat("/proc/thread-self/ns/mnt")):
        raise ValueError("SQLite mount observer requires PID 1's mount namespace")

    with open("/proc/1/mountinfo", "rb", buffering=0) as changes:
        watch = select.poll()
        watch.register(changes, select.POLLPRI)
        binding = validate()
        # O_PATH does not request another FAN_OPEN_PERM event.
        visible = os.open("/proc/1/root" + LOG_ROOT, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            if (_mount(binding.root_fd) != binding.mount_id or _mount(visible) != binding.mount_id
                    or not os.path.samestat(os.fstat(binding.root_fd), os.fstat(visible))):
                raise ValueError("SQLite mount differs from the retained validated root")
            if (not os.path.samestat(namespace, os.stat("/proc/1/ns/mnt"))
                    or not os.path.samestat(namespace, os.stat("/proc/thread-self/ns/mnt"))
                    or watch.poll(0)):
                raise ValueError("SQLite mount namespace changed during validation")
            armed()
            watch.poll()
            raise RuntimeError("SQLite mount observation lost; confirmed fencing required")
        finally:
            os.close(visible)
