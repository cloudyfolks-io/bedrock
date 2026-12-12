"""Kernel tests. Set SQLITE_SERIAL_EXT4 to a fresh private ext4 loop root (nodev,nosuid,noexec)."""

from contextlib import ExitStack
import ctypes
import fcntl
import os
from pathlib import Path
import select
import shutil
import signal
import stat
import struct
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import release_smoke_sqlite_serial_broker as broker
import release_smoke_sqlite_serial_guest as serial
import release_smoke_sqlite_serial_identity as identity


ROOT = os.environ.get("SQLITE_SERIAL_EXT4")
OPEN_PERMISSION = 0x10000
MARK_FILESYSTEM = 0x101  # FAN_MARK_ADD | FAN_MARK_FILESYSTEM
REPORT_PIDFD = 0x80  # FAN_REPORT_PIDFD
INFO_PIDFD = 4  # FAN_EVENT_INFO_TYPE_PIDFD
EVENT = struct.Struct("=IBBHQii")
PIDFD_INFO = struct.Struct("=BBHi")
WRITER = """
import os, sys
if len(sys.argv) > 4:
    import socket
    listener = socket.socket(socket.AF_UNIX)
    listener.bind(sys.argv[4])
    listener.listen()
os.makedirs(os.path.dirname(sys.argv[1]), exist_ok=True)
try:
    fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | int(sys.argv[2]), 0o640)
except PermissionError:
    sys.exit(13)
if sys.argv[3] == "held":
    print("opened", flush=True)
    data = sys.stdin.buffer.read(6)
    assert len(data) == 6
else:
    data = b'first\\n'
os.write(fd, data)
os.close(fd)
"""


@unittest.skipUnless(ROOT and sys.platform == "linux", "requires a disposable ext4 loop mount")
class SerialGuestTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(ROOT)
        mounts = [line.split() for line in Path("/proc/self/mountinfo").read_text().splitlines()]
        (row,) = [row for row in mounts if row[4] == ROOT]
        cls.device = row[row.index("-", 6) + 2]
        if (os.geteuid() != 0 or root.resolve(strict=True) != root
                or not cls.device.startswith("/dev/loop") or not cls.device.removeprefix("/dev/loop").isdigit()
                or root.parent.stat().st_uid != 0 or stat.S_IMODE(root.parent.stat().st_mode) != 0o700):
            raise ValueError("refusing to mark anything except a fresh private ext4 test mount")

    def setUp(self):
        self.resources = ExitStack()
        self.processes = []
        self.addCleanup(self.cleanup_fixture)
        self.root_fd = os.open(ROOT, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        self.resources.callback(os.close, self.root_fd)
        self.device_fd = os.open(self.device, os.O_PATH | os.O_NOFOLLOW)
        self.resources.callback(os.close, self.device_fd)
        self.log_mount = serial.validate_fresh_log_mount(self.root_fd, self.device_fd, ROOT)
        self.work = Path(tempfile.mkdtemp(dir=ROOT))
        self.resources.callback(shutil.rmtree, self.work)
        self.path = self.work / "bedrock-e2e-sqlite-source_virt-launcher-sqlite-worker-test_uuid/guest-console-log/0.log"
        libc = ctypes.CDLL(None, use_errno=True)
        self.gate = libc.fanotify_init(0x7 | REPORT_PIDFD, os.O_RDONLY | os.O_CLOEXEC)
        self.assertGreaterEqual(self.gate, 0, ctypes.get_errno())
        self.resources.callback(os.close, self.gate)
        self.assertEqual(libc.fanotify_mark(self.gate, MARK_FILESYSTEM, ctypes.c_uint64(OPEN_PERMISSION),
                                            self.root_fd, None), 0, ctypes.get_errno())

    def cleanup_fixture(self):
        # Closing the mark allows pending opens. Reap all writers before any teardown.
        for writer in self.processes:
            if writer.poll() is None:
                writer.kill()
        for writer in self.processes:
            writer.wait(timeout=5)
        self.resources.close()

    def start_writer(self, flags, *, held=False, path=None, clone=False, endpoint=None):
        prefix = ("unshare", "--mount", "--propagation", "private", "--") if clone else ()
        endpoint_args = (endpoint,) if endpoint is not None else ()
        writer = subprocess.Popen(
            (*prefix, sys.executable, "-c", WRITER, path or self.path, str(flags),
             "held" if held else "write", *endpoint_args),
            stdin=subprocess.PIPE if held else subprocess.DEVNULL,
            stdout=subprocess.PIPE if held else subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        self.processes.append(writer)
        if held:
            self.resources.enter_context(writer.stdin)
            self.resources.enter_context(writer.stdout)
        return writer

    def pending(self, flags, **options):
        writer = self.start_writer(flags, **options)
        event, _ = self.read_permission_event(writer)
        return event, writer

    def read_permission_event(self, writer):
        self.assertTrue(select.select([self.gate], [], [], 5)[0], "no open permission event")
        size = EVENT.size + PIDFD_INFO.size
        raw = os.read(self.gate, size)
        length, version, reserved, metadata, mask, fd, pid = EVENT.unpack_from(raw)
        if fd >= 0:
            event = self.resources.enter_context(os.fdopen(fd, "rb", buffering=0))
        kind, pad, info_length, pidfd = PIDFD_INFO.unpack_from(raw, metadata)
        if pidfd >= 0:
            self.resources.callback(os.close, pidfd)
        self.assertEqual((length, version, reserved, metadata, mask, pid),
                         (len(raw), 3, 0, EVENT.size, OPEN_PERMISSION, writer.pid))
        self.assertEqual((length, kind, pad, info_length), (size, INFO_PIDFD, 0, PIDFD_INFO.size))
        self.assertGreaterEqual(fd, 0)
        self.assertGreaterEqual(pidfd, 0)
        self.assertIsNone(writer.poll())
        return event, pidfd

    def directory(self):
        fd = os.open(self.path.parent, os.O_PATH | os.O_DIRECTORY)
        self.resources.callback(os.close, fd)
        return fd

    def respond(self, event, allow):
        response = broker.RESPONSE.pack(event.fileno(), 1 if allow else broker.FAN_DENY)
        self.assertEqual(os.write(self.gate, response), len(response))

    def pin(self, directory, event):
        # Restore the scratch inode by descriptor; opening its path would block on the mark.
        restore_fd = os.dup(event.fileno())
        self.resources.callback(os.close, restore_fd)
        self.resources.callback(fcntl.ioctl, restore_fd, serial.SET_FLAGS, serial._flags(restore_fd), True)
        pinned = serial.pin_first_log(self.log_mount, directory, event.fileno())
        self.resources.callback(os.close, pinned)
        return pinned

    def result_helper(self):
        # No group, event, pidfd, filesystem argument or root credentials.
        helper = subprocess.Popen(
            (sys.executable, "-I", "-c",
             "import os; assert os.getuid() == 65534; os.write(1, os.read(0, 64))"),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, close_fds=True,
            cwd="/", env={}, user=65534, group=65534, extra_groups=(),
        )
        self.processes.append(helper)
        self.resources.enter_context(helper.stdin)
        self.resources.enter_context(helper.stdout)
        os.set_blocking(helper.stdout.fileno(), False)
        return helper

    def test_deadline_denies_before_stalled_helper_returns(self):
        helper = self.result_helper()
        writer = self.start_writer(os.O_APPEND)
        event, pidfd = self.read_permission_event(writer)
        start = time.monotonic_ns()
        budget = 100_000_000
        reason = broker.deny_held_open(self.gate, event.fileno(), pidfd, helper.stdout.fileno(),
                                       deadline_ns=start + budget)
        elapsed = time.monotonic_ns() - start
        self.assertEqual(reason, "deadline expired")
        self.assertGreaterEqual(elapsed, budget)
        self.assertLess(elapsed, 1_000_000_000)
        self.assertEqual(writer.wait(timeout=1), 13)
        self.assertIsNone(helper.poll())
        helper.stdin.write(broker.VERIFIED)
        helper.stdin.flush()
        self.assertEqual(helper.wait(timeout=2), 0)
        self.assertEqual(helper.stdout.read(), broker.VERIFIED)
        self.assertEqual(os.fstat(event.fileno()).st_size, 0)

    def test_only_exact_timely_reply_reaches_integration_boundary(self):
        for reply, budget, reason in (
                (b"", broker.DECISION_NS, "missing or invalid result"),
                (broker.VERIFIED * 2, broker.DECISION_NS, "missing or invalid result"),
                (broker.VERIFIED, -1, "deadline expired"),
                (broker.VERIFIED, broker.DECISION_NS, "verified reply requires integrated fence and queue owner")):
            with self.subTest(reply=reply, budget=budget):
                helper = self.result_helper()
                writer = self.start_writer(os.O_APPEND)
                event, pidfd = self.read_permission_event(writer)
                deadline = time.monotonic_ns() + budget
                helper.stdin.write(reply)
                helper.stdin.close()
                reason_seen = broker.deny_held_open(self.gate, event.fileno(), pidfd, helper.stdout.fileno(),
                                                    deadline_ns=deadline)
                self.assertEqual(reason_seen, reason)
                self.assertEqual(writer.wait(timeout=2), 13)
                self.assertEqual(helper.wait(timeout=2), 0)

    def test_unread_competitor_remains_blocked_until_fixture_fence(self):
        helper = self.result_helper()
        writer = self.start_writer(os.O_APPEND)
        event, pidfd = self.read_permission_event(writer)
        competitor = self.start_writer(os.O_APPEND)
        self.assertTrue(select.select([self.gate], [], [], 5)[0])
        reason = broker.deny_held_open(self.gate, event.fileno(), pidfd, helper.stdout.fileno(),
                                       deadline_ns=time.monotonic_ns() + broker.DECISION_NS)
        self.assertEqual(reason, "queue changed or writer lost")
        self.assertEqual(writer.wait(timeout=2), 13)
        self.assertIsNone(competitor.poll())
        self.assertEqual(os.fstat(event.fileno()).st_size, 0)
        self.cleanup_fixture()
        self.assertEqual(competitor.returncode, -signal.SIGKILL)

    def test_response_failure_retains_the_original_event_and_mark(self):
        helper = self.result_helper()
        writer = self.start_writer(os.O_APPEND)
        event, pidfd = self.read_permission_event(writer)
        with patch.object(broker.os, "write", side_effect=OSError("response failed")):
            with self.assertRaisesRegex(OSError, "response failed"):
                broker.deny_held_open(self.gate, event.fileno(), pidfd, helper.stdout.fileno(),
                                      deadline_ns=time.monotonic_ns())
        self.assertIsNone(writer.poll())
        self.respond(event, False)
        self.assertEqual(writer.wait(timeout=2), 13)

    def test_dead_event_writer_invalidates_a_complete_result(self):
        helper = self.result_helper()
        writer = self.start_writer(os.O_APPEND)
        event, pidfd = self.read_permission_event(writer)
        helper.stdin.write(broker.VERIFIED)
        helper.stdin.close()
        self.assertEqual(helper.wait(timeout=2), 0)
        writer.kill()
        self.assertEqual(writer.wait(timeout=2), -signal.SIGKILL)
        # The kernel can cancel the dead writer's event before a response.
        self.assertEqual(broker._check_reply(self.gate, pidfd, helper.stdout.fileno(),
                                             time.monotonic_ns() + broker.DECISION_NS),
                         "queue changed or writer lost")
        self.assertEqual(os.fstat(event.fileno()).st_size, 0)

    def test_requires_the_live_kernel_event_pidfd_for_the_socket_peer(self):
        pod_name = "virt-launcher-sqlite-worker"
        namespace = "bedrock-e2e-sqlite-source"
        pod_uid = "48d25f8a-370b-4ce8-92c7-fc5382124ca3"
        self.path = self.work / f"{namespace}_{pod_name}_{pod_uid}" / identity.SIDECAR / "0.log"
        socket_dir = self.resources.enter_context(tempfile.TemporaryDirectory(dir=Path(ROOT).parent))
        endpoint = str(Path(socket_dir) / "cri.sock")
        writer = self.start_writer(os.O_APPEND, endpoint=endpoint)
        event, pidfd = self.read_permission_event(writer)
        competitor = self.start_writer(os.O_APPEND)
        other_event, other_pidfd = self.read_permission_event(competitor)
        directory = self.directory()
        container_id = "c" * 64

        def verify(writer_pidfd):
            return identity.verify_first_log_identity(
                self.log_mount, directory, event.fileno(), event_pidfd=writer_pidfd, pod_name=pod_name,
                namespace=namespace, pod_uid=pod_uid, crictl_fd=-1)

        with (patch.object(identity, "CRI_SOCKET", endpoint), patch.object(identity, "LOG_ROOT", self.work),
              patch.object(identity, "_cri_identity", return_value=container_id) as query):
            with self.assertRaisesRegex(ValueError, "writer is not the local CRI socket peer"):
                verify(other_pidfd)
            query.assert_not_called()
            self.assertEqual(verify(pidfd), container_id)
            self.assertEqual(select.select([pidfd], [], [], 0)[0], [])
            self.respond(other_event, False)
            self.assertEqual(competitor.wait(timeout=5), 13)
            self.respond(event, False)
            self.assertEqual(writer.wait(timeout=5), 13)
            with self.assertRaisesRegex(ValueError, "writer pidfd is dead or invalid"):
                verify(pidfd)
            query.assert_called_once()

    def test_blocks_first_open_and_denies_an_already_pending_truncating_open(self):
        first, writer = self.pending(os.O_APPEND)
        competing, other = self.pending(os.O_TRUNC)
        directory = self.directory()
        pinned = self.pin(directory, first)
        self.assertEqual(os.fstat(pinned).st_size, 0)
        self.respond(competing, False)
        self.assertEqual(other.wait(timeout=5), 13)
        self.respond(first, True)
        self.assertEqual(writer.wait(timeout=5), 0)
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"first\n")
        for change in (lambda: os.truncate(self.path, 0),
                       lambda: self.path.rename(self.path.with_suffix(".1")),
                       lambda: self.path.unlink()):
            with self.assertRaises(PermissionError):
                change()
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"first\n")

    def test_cleanup_reaps_blocked_writers_before_restoring_flags_or_closing_gate(self):
        first, writer = self.pending(os.O_APPEND)
        pinned = self.pin(self.directory(), first)
        _, competing = self.pending(os.O_APPEND)

        def verify_teardown_order():
            self.assertEqual(writer.returncode, -signal.SIGKILL)
            self.assertEqual(competing.returncode, -signal.SIGKILL)
            self.assertTrue(serial._flags(pinned)[0] & serial.APPEND_ONLY)
            fcntl.fcntl(self.gate, fcntl.F_GETFD)

        self.resources.callback(verify_teardown_order)
        self.cleanup_fixture()

    def test_existing_nonappend_writer_can_overwrite_but_reopen_is_denied(self):
        earlier, existing = self.pending(0, held=True)
        self.respond(earlier, True)
        self.assertTrue(select.select([existing.stdout], [], [], 5)[0], "existing writer did not open")
        self.assertEqual(existing.stdout.readline(), b"opened\n")

        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        pinned = self.pin(directory, first)
        self.respond(first, True)
        self.assertEqual(writer.wait(timeout=5), 0)
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"first\n")
        self.assertEqual(self.start_writer(0).wait(timeout=5), 13)

        existing.communicate(b"prior\n", timeout=5)
        self.assertEqual(existing.returncode, 0)
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"prior\n")

    def test_reads_from_zero_without_moving_offset_after_event_close(self):
        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        pinned = self.pin(directory, first)
        self.respond(first, True)
        self.assertEqual(writer.wait(timeout=5), 0)
        os.lseek(first.fileno(), 3, os.SEEK_SET)
        first.close()
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"first\n")
        self.assertEqual(os.lseek(pinned, 0, os.SEEK_CUR), 3)

    def test_rejects_replaced_name_and_aliases_before_mutation(self):
        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        alias = self.path.with_suffix(".alias")
        os.link(self.path, alias)
        with self.assertRaisesRegex(ValueError, "original named inode"):
            serial.pin_first_log(self.log_mount, directory, first.fileno())
        alias.unlink()
        self.path.rename(alias)
        self.path.symlink_to(alias.name)
        with self.assertRaisesRegex(ValueError, "original named inode"):
            serial.pin_first_log(self.log_mount, directory, first.fileno())
        self.assertFalse(serial._flags(first.fileno())[0] & serial.APPEND_ONLY)
        self.respond(first, False)
        self.assertNotEqual(writer.wait(timeout=5), 0)

    def test_filesystem_mark_holds_bind_aliases_and_namespace_clones(self):
        self.path.parent.mkdir(parents=True)
        directory = self.directory()
        alias = self.work / "alias"
        alias.mkdir()
        subprocess.run(("mount", "--bind", self.path.parent, alias), check=True, timeout=5)
        self.resources.callback(subprocess.run, ("umount", alias), check=True, timeout=5)
        alias_directory = os.open(alias, os.O_PATH | os.O_DIRECTORY)
        self.resources.callback(os.close, alias_directory)
        for path, clone in ((alias / "0.log", False), (self.path, True), (alias / "0.log", True)):
            self.assertFalse(self.path.exists())
            event, writer = self.pending(os.O_APPEND, path=path, clone=clone)
            self.assertTrue(os.path.samestat(self.path.stat(), os.fstat(event.fileno())))
            self.assertEqual(os.fstat(event.fileno()).st_size, 0)
            with self.assertRaisesRegex(ValueError, "original named inode"):
                serial.pin_first_log(self.log_mount, directory, event.fileno())
            if not clone:
                self.assertEqual(serial._mount(alias_directory), serial._mount(event.fileno()))
            with self.assertRaisesRegex(ValueError, "outside the validated log mount"):
                serial.pin_first_log(self.log_mount, alias_directory, event.fileno())
            self.assertFalse(serial._flags(event.fileno())[0] & serial.APPEND_ONLY)
            self.respond(event, False)
            self.assertEqual(writer.wait(timeout=5), 13)
            self.assertEqual(self.path.stat().st_size, 0)
            self.path.unlink()

    def test_mount_validation_rejects_wrong_device_path_or_existing_content(self):
        with self.assertRaisesRegex(ValueError, "owned device"):
            serial.validate_fresh_log_mount(self.root_fd, self.root_fd, ROOT)
        with self.assertRaisesRegex(ValueError, "expected path"):
            serial.validate_fresh_log_mount(self.root_fd, self.device_fd, self.work)
        with self.assertRaisesRegex(ValueError, "not freshly formatted"):
            serial.validate_fresh_log_mount(self.root_fd, self.device_fd, ROOT)

    def test_mount_validation_rejects_an_existing_bind_mount(self):
        alias = self.work / "alias"
        alias.mkdir()
        subprocess.run(("mount", "--bind", ROOT, alias), check=True, timeout=5)
        self.resources.callback(subprocess.run, ("umount", alias), check=True, timeout=5)
        with self.assertRaisesRegex(ValueError, "aliased or detached"):
            serial.validate_fresh_log_mount(self.root_fd, self.device_fd, ROOT)

    def test_mount_validation_rejects_foreign_block_device_and_submount(self):
        private = self.resources.enter_context(tempfile.TemporaryDirectory(dir=Path(ROOT).parent))
        image = Path(private) / "foreign.ext4"
        with image.open("xb") as stream:
            stream.truncate(32 * 1024 * 1024)
        subprocess.run(("mkfs.ext4", "-q", "-F", image), check=True, timeout=5)
        device = subprocess.check_output(("losetup", "--find", "--show", image), text=True, timeout=5).strip()
        self.resources.callback(subprocess.run, ("losetup", "--detach", device), check=True, timeout=5)
        foreign = os.open(device, os.O_PATH | os.O_NOFOLLOW)
        self.resources.callback(os.close, foreign)
        info = os.fstat(foreign)
        self.assertTrue(stat.S_ISBLK(info.st_mode))
        self.assertNotEqual(info.st_rdev, os.fstat(self.device_fd).st_rdev)
        with self.assertRaisesRegex(ValueError, "owned device"):
            serial.validate_fresh_log_mount(self.root_fd, foreign, ROOT)

        submount = self.work / "foreign"
        submount.mkdir()
        subprocess.run(("mount", "-t", "ext4", "-o", "nodev,nosuid,noexec", device, submount),
                       check=True, timeout=5)
        self.resources.callback(subprocess.run, ("umount", submount), check=True, timeout=5)
        self.assertEqual(submount.stat().st_dev, info.st_rdev)
        with self.assertRaisesRegex(ValueError, "private unshadowed ext4 root"):
            serial.validate_fresh_log_mount(self.root_fd, self.device_fd, ROOT)

    def test_mount_validation_rejects_shared_propagation(self):
        subprocess.run(("mount", "--make-shared", ROOT), check=True, timeout=5)
        self.resources.callback(subprocess.run, ("mount", "--make-private", ROOT), check=True, timeout=5)
        with self.assertRaisesRegex(ValueError, "private unshadowed ext4 root"):
            serial.validate_fresh_log_mount(self.root_fd, self.device_fd, ROOT)

    def test_rejects_growth_during_closing_read(self):
        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        pinned = self.pin(directory, first)
        self.respond(first, True)
        self.assertEqual(writer.wait(timeout=5), 0)
        event, other = self.pending(os.O_APPEND)
        pread = os.pread

        def append_then_read(*args):
            self.respond(event, True)
            self.assertEqual(other.wait(timeout=5), 0)
            return pread(*args)

        with patch.object(serial.os, "pread", side_effect=append_then_read):
            with self.assertRaisesRegex(ValueError, "changed during the read"):
                serial.read_original_log(self.log_mount, directory, pinned)
        self.assertEqual(serial.read_original_log(self.log_mount, directory, pinned), b"first\nfirst\n")


if __name__ == "__main__":
    unittest.main()
