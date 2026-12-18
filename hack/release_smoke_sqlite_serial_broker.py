"""Single held FAN_OPEN_PERM decision on Linux. No enrollment or allow path.

The sole responder borrows the nonblocking group, the validated event fd
and its FAN_REPORT_PIDFD pidfd without closing or transferring any of them.
A separate helper gets only the write end of a new, event-specific result
pipe. Start the helper outside the decision path. Set the absolute deadline
at event dispatch, before asking the helper to work. A result cannot extend
it. Linux may schedule the responder after expiry; it still rejects the
result and the kernel holds the open until a response or fenced teardown.

Before arming any mark, an independent custodian must retain the group
even if this responder dies. On *every* return or exception, keep the mark
and pending events under custody until an outer fence confirms all writers
are gone and no new ones can start. Sending a kill is not confirmation.
No live caller exists: until queue continuity, pinning and this fence are
integrated, even a complete, timely helper reply is denied.
"""

import os
import select
import struct
import time


RESPONSE = struct.Struct("=iI")
FAN_DENY = 2
DECISION_NS = 2_000_000_000
VERIFIED = b"verified\n"


def _check_reply(group, writer_pidfd, reply_fd, deadline_ns):
    """Read one bounded, final frame. A second frame invalidates the first."""
    watch = select.poll()
    watch.register(group, select.POLLIN)
    watch.register(writer_pidfd, select.POLLIN)
    # HUP seals the pipe contents. Waiting for POLLIN could spin on a prefix.
    watch.register(reply_fd, 0)
    while True:
        remaining_ns = deadline_ns - time.monotonic_ns()
        if remaining_ns <= 0:
            return "deadline expired"
        ready = dict(watch.poll((remaining_ns + 999_999) // 1_000_000))
        if time.monotonic_ns() >= deadline_ns:
            return "deadline expired"
        if group in ready or writer_pidfd in ready:
            return "queue changed or writer lost"
        if reply_fd in ready:
            if ready[reply_fd] != select.POLLHUP or os.read(reply_fd, len(VERIFIED) + 1) != VERIFIED:
                return "missing or invalid result"
            break

    watch.unregister(reply_fd)
    if watch.poll(0):
        return "queue changed or writer lost"
    if time.monotonic_ns() >= deadline_ns:
        return "deadline expired"
    return "verified reply requires integrated fence and queue owner"


def deny_held_open(group, event_fd, writer_pidfd, reply_fd, *, deadline_ns):
    """Return a reason only after the kernel accepted DENY for this event.

    Pass an absolute monotonic deadline set by the responder, and the
    nonblocking read end of a dedicated anonymous pipe. A failed response
    has unknown disposition: propagate the error with custody intact.
    """
    try:
        if (type(deadline_ns) is not int or deadline_ns > time.monotonic_ns() + DECISION_NS
                or os.get_blocking(reply_fd)):
            return "invalid deadline or result channel"
        return _check_reply(group, writer_pidfd, reply_fd, deadline_ns)
    finally:
        if os.write(group, RESPONSE.pack(event_fd, FAN_DENY)) != RESPONSE.size:
            raise OSError("short fanotify denial; retain custody until fenced")
