import errno
import os
import stat
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import Mock, patch

import release_smoke_sqlite_log_mount as mount


LOG_UUID = "4ac3a985-04e4-4a43-9c2d-b5de52d014bb"
FRESH_HEADER = b"Filesystem state: clean\nMount count: 0\nLast mount time: n/a\nFilesystem features: extent\n"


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
        self.guard.parent.mkdir(mode=0o700)
        self.mountinfo = root / "mountinfo"
        self.mountinfo.touch()
        self.enterContext(patch.multiple(mount, DEV=dev, SYS_BLOCK=system, VIRTIO_DRIVER=driver,
                                         BY_ID=self.alias, TARGET=self.target, MOUNTINFO=self.mountinfo,
                                         UNITS=self.units, GUARD=self.guard))
        block = SimpleNamespace(st_mode=stat.S_IFBLK, st_rdev=os.makedev(252, 16))
        lstat = Path.lstat
        self.enterContext(patch.object(Path, "lstat", lambda path: block if path == self.disk else lstat(path)))
        self.pinned_fd = None
        self.device = block
        fstat = os.fstat
        self.enterContext(patch.object(mount.os, "fstat", lambda fd: self.device if fd == self.pinned_fd else fstat(fd)))
        self.signature = f"TYPE=ext4\nUSAGE=filesystem\nUUID={LOG_UUID}\n".encode()
        self.header = FRESH_HEADER
        self.probe = self.enterContext(patch.object(mount.subprocess, "check_output", side_effect=self.probe_disk))
        self.open_file = os.open
        self.claim = Mock(side_effect=os.dup)
        self.enterContext(patch.object(mount.os, "open", side_effect=self.open_disk))

    def open_disk(self, path, flags, *args, **kwargs):
        if isinstance(path, str) and path.startswith("/proc/self/fd/"):
            self.assertEqual(flags, os.O_RDONLY | os.O_EXCL | os.O_NONBLOCK)
            return self.claim(int(path.rsplit("/", 1)[1]))
        fd = self.open_file(path, flags, *args, **kwargs)
        if path == self.disk:
            self.pinned_fd = fd
        return fd

    def probe_disk(self, args, *, pass_fds, timeout, env):
        fd, = pass_fds
        self.assertEqual(args[-1], f"/proc/self/fd/{fd}")
        self.assertEqual(env["LC_ALL"], "C")
        self.assertEqual(timeout, 10)
        self.assertEqual(os.pread(fd, 64, 0), b"test disk")
        with self.assertRaises(OSError) as error:
            os.write(fd, b"unexpected write")
        self.assertEqual(error.exception.errno, errno.EBADF)
        if args[0] == "/usr/sbin/blkid":
            self.assertEqual(args[1:-1], ("-p", "-o", "export"))
            return self.signature
        self.assertEqual(args[:-1], ("/usr/sbin/dumpe2fs", "-h"))
        return self.header

    def test_missing_link_fails_before_any_mount(self):
        self.alias.unlink()
        with self.assertRaisesRegex(ValueError, "by-id link is missing"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()

    def test_rejects_an_alias_to_another_whole_device(self):
        wrong = self.disk.with_name("vdc")
        wrong.touch()
        self.alias.unlink()
        self.alias.symlink_to(wrong)
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()

    def test_rejects_duplicate_serial_and_a_partitioned_disk(self):
        duplicate = mount.SYS_BLOCK / "vdc"
        duplicate.mkdir()
        (duplicate / "serial").write_text(f"{mount.SERIAL}\n")
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.provision(LOG_UUID)
        (duplicate / "serial").unlink()
        part = self.entry / "vdb1"
        part.mkdir()
        (part / "partition").touch()
        with self.assertRaisesRegex(ValueError, "unique, writable, unpartitioned"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()

    def test_rejects_occupied_target_and_wrong_kernel_device(self):
        self.target.mkdir()
        occupied = self.target / "preexisting"
        occupied.touch()
        with self.assertRaisesRegex(ValueError, "canonical, empty and unused"):
            mount.provision(LOG_UUID)
        occupied.unlink()
        self.mountinfo.write_text(f"20 10 0:7 / {self.target}/nested rw - tmpfs tmpfs rw\n")
        with self.assertRaisesRegex(ValueError, "canonical, empty and unused"):
            mount.provision(LOG_UUID)
        self.mountinfo.write_text("")
        self.device = SimpleNamespace(st_mode=stat.S_IFBLK, st_rdev=os.makedev(252, 0))
        with self.assertRaisesRegex(ValueError, "kernel device"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()

    def test_rejects_in_use_disk_and_unprepared_filesystems(self):
        self.claim.side_effect = OSError(errno.EBUSY, "device busy")
        with self.assertRaises(OSError) as error:
            mount.provision(LOG_UUID)
        self.assertEqual(error.exception.errno, errno.EBUSY)
        self.probe.assert_not_called()
        self.claim.side_effect = os.dup
        for probe in (b"TYPE=xfs\nUSAGE=filesystem\n", b"TYPE=ext4\nUSAGE=filesystem\nPTTYPE=gpt\n"):
            with self.subTest(probe=probe), self.assertRaisesRegex(ValueError, "whole-device ext4"):
                self.signature = probe
                mount.provision(LOG_UUID)

    def test_same_serial_wrong_uuid_or_used_filesystem_is_never_mounted(self):
        with patch.object(mount, "mount_device") as attach:
            with self.assertRaisesRegex(ValueError, "launcher attachment pin"):
                mount.provision("cff63bff-8553-42d2-bdbb-60b27b29174c")
            self.header = FRESH_HEADER.replace(b"Mount count: 0", b"Mount count: 1")
            with self.assertRaisesRegex(ValueError, "clean and never mounted"):
                mount.provision(LOG_UUID)
        attach.assert_not_called()
        self.assertFalse(self.target.exists())

    def test_existing_content_aborts_after_read_only_noload_mount(self):
        with (patch.object(mount, "mount_device") as attach, patch.object(mount, "unmount") as unmount,
              patch.object(mount, "check_mount", side_effect=ValueError("not freshly formatted")) as verify):
            with self.assertRaisesRegex(ValueError, "not freshly formatted"):
                mount.provision(LOG_UUID)
        attach.assert_called_once()
        device, inspection, options = attach.call_args.args
        self.assertEqual(options, "ro,noload")
        verify.assert_called_once_with(inspection, device, read_only=True)
        unmount.assert_called_once_with(inspection)
        self.assertFalse(self.target.exists())

    def test_both_mounts_use_the_same_descriptor_even_if_by_id_changes(self):
        def verify(_path, _device, *, read_only=False):
            if read_only:
                self.alias.unlink()

        with patch.object(mount, "check_mount", side_effect=verify), patch.object(mount.subprocess, "run") as run:
            mount.provision(LOG_UUID)
        read_only, unmount, writable = run.call_args_list
        (fd,) = read_only.kwargs["pass_fds"]
        self.assertEqual(writable.kwargs["pass_fds"], (fd,))
        self.assertEqual(read_only.args[0][1:8], (
            "--no-canonicalize", "--internal-only", "-t", "ext4", "-o",
            "ro,noload,nosuid,nodev,noexec,private", f"/proc/self/fd/{fd}",
        ))
        self.assertEqual(unmount.args[0], ("/usr/bin/umount", "--", read_only.args[0][-1]))
        self.assertEqual(writable.args[0][-3:], ("rw,nosuid,nodev,noexec,private", f"/proc/self/fd/{fd}", self.target))

    def test_unsafe_ancestor_guard_directory_and_existing_guard_are_rejected(self):
        path_info = Path.lstat
        parent = self.guard.parent
        ancestor = parent.parent
        unsafe = {ancestor: 0o777}

        def lstat(path):
            path_info(path)
            return SimpleNamespace(st_mode=stat.S_IFDIR | unsafe.get(path, 0o700), st_uid=0, st_gid=0)

        with patch.object(Path, "lstat", lstat), patch.object(mount.subprocess, "run") as run:
            for path in (ancestor, parent):
                unsafe.clear()
                unsafe[path] = 0o777
                with self.assertRaisesRegex(ValueError, "unsafe SQLite CRI guard directory"):
                    mount.install(LOG_UUID)
                self.assertFalse(self.guard.exists())
            unsafe.clear()
            self.guard.write_text("existing")
            with self.assertRaisesRegex(ValueError, "guard file already exists"):
                mount.install(LOG_UUID)
            self.assertEqual(self.guard.read_text(), "existing")
        run.assert_not_called()

    def test_both_k0s_services_require_guard_and_observed_mount(self):
        files = mount.unit_files(LOG_UUID)
        self.assertNotIn(self.units / mount.MOUNT_UNIT, files)
        self.assertIn(f"--mount {LOG_UUID}\n", files[self.units / mount.ADMIT_UNIT])
        for role in ("controller", "worker"):
            dropin = files[self.units / f"k0s{role}.service.d/20-bedrock-sqlite-cri-mount.conf"]
            units = f"{mount.ADMIT_UNIT} {mount.MOUNT_UNIT}"
            self.assertIn(f"BindsTo={units}\nAfter={units}\n", dropin)


if __name__ == "__main__":
    unittest.main()
