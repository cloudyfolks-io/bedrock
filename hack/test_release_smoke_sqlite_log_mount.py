import errno
import os
import stat
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import patch

import release_smoke_sqlite_log_mount as mount


class SQLiteLogMountTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        dev = root / "dev"
        dev.mkdir()
        system = root / "block"
        system.mkdir()
        driver = root / "virtio_blk"
        driver.mkdir()
        self.entry = system / "vdb"
        (self.entry / "device").mkdir(parents=True)
        (self.entry / "device/driver").symlink_to(driver)
        (self.entry / "holders").mkdir()
        (self.entry / "serial").write_text(f"{mount.SERIAL}\n")
        (self.entry / "ro").write_text("0\n")
        (self.entry / "dev").write_text("252:16\n")
        self.disk = dev / "vdb"
        self.disk.write_bytes(b"test disk")
        self.alias = dev / f"virtio-{mount.SERIAL}"
        self.alias.symlink_to(self.disk)
        self.target = root / "pods"
        self.units = root / "systemd"
        self.guard = root / "scripts/guard.py"
        self.mountinfo = root / "mountinfo"
        self.mountinfo.touch()
        self.enterContext(patch.multiple(mount, DEV=dev, SYS_BLOCK=system, VIRTIO_DRIVER=driver,
                                         BY_ID=self.alias, TARGET=self.target, MOUNTINFO=self.mountinfo,
                                         UNITS=self.units, GUARD=self.guard))
        block = SimpleNamespace(st_mode=stat.S_IFBLK, st_rdev=os.makedev(252, 16))
        lstat = Path.lstat
        self.enterContext(patch.object(Path, "lstat", lambda path: block if path == self.disk else lstat(path)))
        self.device = self.enterContext(patch.object(mount.os, "fstat", return_value=block))
        self.probe = self.enterContext(patch.object(mount.subprocess, "check_output",
                                                  return_value=b"TYPE=ext4\nUSAGE=filesystem\n"))

    def test_admit_probes_only_the_pinned_read_only_descriptor(self):
        def verify_probe(args, *, pass_fds, timeout):
            fd, = pass_fds
            self.assertEqual(args, ("/usr/sbin/blkid", "-p", "-o", "export", f"/proc/self/fd/{fd}"))
            self.assertEqual(timeout, 10)
            self.assertEqual(os.read(fd, 64), b"test disk")
            with self.assertRaises(OSError) as error:
                os.write(fd, b"unexpected write")
            self.assertEqual(error.exception.errno, errno.EBADF)
            return self.probe.return_value

        self.probe.side_effect = verify_probe
        mount.admit()
        self.probe.assert_called_once()

    def test_missing_link_fails_before_installing_units(self):
        self.alias.unlink()
        with self.assertRaisesRegex(ValueError, "by-id link is missing"):
            mount.install()
        self.assertFalse(self.units.exists())
        self.assertFalse(self.guard.exists())
        self.probe.assert_not_called()

    def test_rejects_an_alias_to_another_whole_device(self):
        wrong = self.disk.with_name("vdc")
        wrong.touch()
        self.alias.unlink()
        self.alias.symlink_to(wrong)
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.admit()
        self.probe.assert_not_called()

    def test_rejects_duplicate_serial_and_a_partitioned_disk(self):
        duplicate = mount.SYS_BLOCK / "vdc"
        duplicate.mkdir()
        (duplicate / "serial").write_text(f"{mount.SERIAL}\n")
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.admit()
        (duplicate / "serial").unlink()
        part = self.entry / "vdb1"
        part.mkdir()
        (part / "partition").touch()
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.admit()
        self.probe.assert_not_called()

    def test_rejects_occupied_target_and_wrong_kernel_device(self):
        self.target.mkdir()
        occupied = self.target / "preexisting"
        occupied.touch()
        with self.assertRaisesRegex(ValueError, "canonical, empty and unused"):
            mount.admit()
        occupied.unlink()
        self.mountinfo.write_text(f"20 10 0:7 / {self.target}/nested rw - tmpfs tmpfs rw\n")
        with self.assertRaisesRegex(ValueError, "canonical, empty and unused"):
            mount.admit()
        self.mountinfo.write_text("")
        self.device.return_value = SimpleNamespace(st_mode=stat.S_IFBLK, st_rdev=os.makedev(252, 0))
        with self.assertRaisesRegex(ValueError, "kernel device"):
            mount.admit()
        self.probe.assert_not_called()

    def test_rejects_in_use_disk_and_unprepared_filesystems(self):
        with patch.object(mount.os, "open", side_effect=OSError(errno.EBUSY, "device busy")) as open_disk:
            with self.assertRaises(OSError) as error:
                mount.admit()
        self.assertEqual(error.exception.errno, errno.EBUSY)
        open_disk.assert_called_once_with(self.disk, os.O_RDONLY | os.O_EXCL | os.O_NOFOLLOW | os.O_NONBLOCK)
        self.probe.assert_not_called()
        for probe in (b"TYPE=xfs\nUSAGE=filesystem\n", b"TYPE=ext4\nUSAGE=filesystem\nPTTYPE=gpt\n"):
            with self.subTest(probe=probe), self.assertRaisesRegex(ValueError, "whole-device ext4"):
                self.probe.return_value = probe
                mount.admit()

    def test_mount_orders_admission_and_both_k0s_services(self):
        files = mount.unit_files()
        unit = files[self.units / mount.MOUNT_UNIT]
        self.assertIn(f"Requires={mount.ADMIT_UNIT}\nAfter={mount.ADMIT_UNIT}\n", unit)
        self.assertIn(f"What={self.alias}\nWhere={self.target}\n", unit)
        self.assertIn("Type=ext4\nOptions=rw,nosuid,nodev,noexec,private\n", unit)
        for role in ("controller", "worker"):
            dropin = files[self.units / f"k0s{role}.service.d/20-bedrock-sqlite-cri-mount.conf"]
            self.assertIn(f"BindsTo={mount.MOUNT_UNIT}\nAfter={mount.MOUNT_UNIT}\n", dropin)


if __name__ == "__main__":
    unittest.main()
