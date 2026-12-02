"""Kernel tests. Set SQLITE_SERIAL_EXT4 to a new private loop-mounted ext4 root."""

import ctypes
import fcntl
import os
from pathlib import Path
import select
import stat
import struct
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import release_smoke_sqlite_serial_guest as serial


ROOT = os.environ.get("SQLITE_SERIAL_EXT4")
OPEN_PERMISSION = 0x10000
RESPONSE = struct.Struct("=iI")
EVENT = struct.Struct("=IBBHQii")
WRITER = """
import os, sys
os.makedirs(os.path.dirname(sys.argv[1]), exist_ok=True)
fd = os.open(sys.argv[1], os.O_WRONLY | os.O_CREAT | int(sys.argv[2]), 0o640)
os.write(fd, b'first\\n')
os.close(fd)
"""


@unittest.skipUnless(ROOT and sys.platform == "linux", "requires a disposable ext4 loop mount")
class SerialGuestTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = Path(ROOT)
        mounts = [line.split() for line in Path("/proc/self/mountinfo").read_text().splitlines()]
        (row,) = [row for row in mounts if row[4] == ROOT]
        fs, source = row[row.index("-", 6) + 1:][:2]
        if (os.geteuid() != 0 or root.resolve(strict=True) != root or row[3] != "/" or fs != "ext4"
                or not source.startswith("/dev/loop") or [r for r in mounts if r[2] == row[2]] != [row]
                or root.parent.stat().st_uid != 0 or stat.S_IMODE(root.parent.stat().st_mode) != 0o700
                or {path.name for path in root.iterdir()} != {"lost+found"}):
            raise ValueError("refusing to mark anything except a fresh private ext4 test mount")

    def setUp(self):
        scratch = tempfile.TemporaryDirectory(dir=ROOT)
        self.addCleanup(scratch.cleanup)
        self.work = Path(scratch.name)
        self.path = self.work / "bedrock-e2e-sqlite-source_virt-launcher-sqlite-worker-test_uuid/guest-console-log/0.log"
        self.processes = []
        self.addCleanup(self.stop_writers)
        libc = ctypes.CDLL(None, use_errno=True)
        self.gate = libc.fanotify_init(0x7, os.O_RDONLY | os.O_CLOEXEC)
        self.assertGreaterEqual(self.gate, 0, ctypes.get_errno())
        self.addCleanup(os.close, self.gate)
        self.assertEqual(libc.fanotify_mark(self.gate, 0x11, ctypes.c_uint64(OPEN_PERMISSION),
                                            -100, os.fsencode(ROOT)), 0, ctypes.get_errno())

    def stop_writers(self):
        for writer in self.processes:
            if writer.poll() is None:
                writer.kill()
                writer.wait(timeout=5)

    def pending(self, flags):
        writer = subprocess.Popen((sys.executable, "-c", WRITER, self.path, str(flags)),
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        self.processes.append(writer)
        self.assertTrue(select.select([self.gate], [], [], 5)[0], "no open permission event")
        length, version, reserved, metadata, mask, fd, pid = EVENT.unpack(os.read(self.gate, EVENT.size))
        if fd >= 0:
            self.addCleanup(os.close, fd)
        self.assertEqual((length, version, reserved, metadata, mask, pid),
                         (EVENT.size, 3, 0, EVENT.size, OPEN_PERMISSION, writer.pid))
        self.assertGreaterEqual(fd, 0)
        self.assertIsNone(writer.poll())
        return fd, writer

    def directory(self):
        fd = os.open(self.path.parent, os.O_PATH | os.O_DIRECTORY)
        self.addCleanup(os.close, fd)
        return fd

    def respond(self, event, allow):
        self.assertEqual(os.write(self.gate, RESPONSE.pack(event, 1 if allow else 2)), RESPONSE.size)

    def pin(self, directory, event):
        # Restore the scratch inode by descriptor; opening its path would block on the mark.
        self.addCleanup(fcntl.ioctl, event, serial.SET_FLAGS, serial._flags(event), True)
        pinned = serial.pin_first_log(directory, event)
        self.addCleanup(os.close, pinned)
        return pinned

    def test_blocks_first_open_and_denies_an_already_pending_truncating_open(self):
        first, writer = self.pending(os.O_APPEND)
        competing, other = self.pending(os.O_TRUNC)
        directory = self.directory()
        pinned = self.pin(directory, first)
        self.assertEqual(os.fstat(pinned).st_size, 0)
        self.respond(competing, False)
        self.assertNotEqual(other.wait(timeout=5), 0)
        self.respond(first, True)
        self.assertEqual(writer.wait(timeout=5), 0)
        self.assertEqual(serial.read_original_log(directory, pinned), b"first\n")
        for change in (lambda: os.truncate(self.path, 0),
                       lambda: self.path.rename(self.path.with_suffix(".1")),
                       lambda: self.path.unlink()):
            with self.assertRaises(PermissionError):
                change()
        self.assertEqual(serial.read_original_log(directory, pinned), b"first\n")

    def test_rejects_replaced_name_and_aliases_before_mutation(self):
        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        alias = self.path.with_suffix(".alias")
        os.link(self.path, alias)
        with self.assertRaisesRegex(ValueError, "original named inode"):
            serial.pin_first_log(directory, first)
        alias.unlink()
        self.path.rename(alias)
        self.path.symlink_to(alias.name)
        with self.assertRaisesRegex(ValueError, "original named inode"):
            serial.pin_first_log(directory, first)
        self.assertFalse(serial._flags(first)[0] & serial.APPEND_ONLY)
        self.respond(first, False)
        self.assertNotEqual(writer.wait(timeout=5), 0)

    def test_rejects_the_same_inode_opened_through_a_bind_alias(self):
        first, writer = self.pending(os.O_APPEND)
        directory = self.directory()
        alias = self.work / "alias"
        alias.mkdir()
        subprocess.run(("mount", "--bind", self.path.parent, alias), check=True, timeout=5)
        self.addCleanup(subprocess.run, ("umount", alias), check=True, timeout=5)
        aliased = os.open(alias / "0.log", os.O_RDONLY)
        self.addCleanup(os.close, aliased)
        self.assertTrue(os.path.samestat(os.fstat(first), os.fstat(aliased)))
        with self.assertRaisesRegex(ValueError, "original named inode"):
            serial.pin_first_log(directory, aliased)
        self.respond(first, False)
        self.assertNotEqual(writer.wait(timeout=5), 0)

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
                serial.read_original_log(directory, pinned)


if __name__ == "__main__":
    unittest.main()
