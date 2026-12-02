import errno
import os
import stat
import subprocess
import sys
import unittest
from contextlib import nullcontext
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
        self.root = root
        self.shared = True
        self.views = {}
        self.mounts = {}
        self.attachment_id = "20"
        self.source = "unowned"
        self.fail_attach = {}
        self.write_mountinfo()
        self.enterContext(patch.multiple(mount, DEV=dev, SYS_BLOCK=system, VIRTIO_DRIVER=driver,
                                         BY_ID=self.alias, TARGET=self.target, MOUNTINFO=self.mountinfo,
                                         UNITS=self.units, GUARD=self.guard))
        block = SimpleNamespace(st_mode=stat.S_IFBLK, st_rdev=os.makedev(252, 16))
        lstat = Path.lstat
        self.enterContext(patch.object(Path, "lstat", lambda path: block if path == self.disk else lstat(path)))
        self.pinned_fd = None
        self.device = block
        self.fstat = os.fstat
        self.enterContext(patch.object(mount.os, "fstat", side_effect=self.stat_fd))
        self.signature = f"TYPE=ext4\nUSAGE=filesystem\nUUID={LOG_UUID}\n".encode()
        self.header = FRESH_HEADER
        self.probe = self.enterContext(patch.object(mount.subprocess, "check_output", side_effect=self.probe_disk))
        self.open_file = os.open
        self.claim = Mock(side_effect=os.dup)
        self.enterContext(patch.object(mount.os, "open", side_effect=self.open_disk))
        self.enterContext(patch.object(mount, "require_service_namespace"))
        self.enterContext(patch.object(mount, "mount_id", side_effect=lambda fd: self.views[fd][1]))
        self.enterContext(patch.object(mount, "open_directory", side_effect=self.open_directory))
        self.command = self.enterContext(patch.object(mount.subprocess, "run", side_effect=self.run_mount))

    def write_mountinfo(self):
        propagation = " shared:9" if self.shared else ""
        rows = [f"10 1 8:0 / {self.root} rw{propagation} - tmpfs tmpfs rw"]
        rows.extend(f"{self.attachment_id} 10 {device} / {target} rw - ext4 {self.source} rw"
                    for target, device in self.mounts.items())
        self.mountinfo.write_text("\n".join(rows) + "\n")

    def open_directory(self, path):
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        self.views[fd] = (path, self.attachment_id if path in self.mounts else "10")
        return fd

    def stat_fd(self, fd):
        if fd == self.pinned_fd:
            return self.device
        info = self.fstat(fd)
        if self.views.get(fd, (None, None))[1] == self.attachment_id:
            return SimpleNamespace(st_dev=self.device.st_rdev, st_ino=info.st_ino)
        return info

    def run_mount(self, args, *, pass_fds=(), **_):
        if "--make-private" in args:
            (fd,) = pass_fds
            self.assertEqual(self.views[fd], (self.root, "10"))
            self.shared = False
        elif args[0] == "/usr/bin/mount":
            fd, directory = pass_fds
            self.assertFalse(self.shared, "cover still shared at mount")
            self.assertEqual(fd, self.pinned_fd)
            target, _ = self.views[directory]
            self.mounts[target] = "252:16"
            self.source = args[-2]
            self.write_mountinfo()
            options = args[args.index("-o") + 1]
            failure = self.fail_attach.get(options.split(",")[0])
            if failure is not None:
                failure(target)
        else:
            self.assertEqual(args[0], "/usr/bin/umount")
            del self.mounts[args[-1]]
        self.write_mountinfo()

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
        with patch.object(mount, "check_mount", side_effect=ValueError("not freshly formatted")) as verify:
            with self.assertRaisesRegex(ValueError, "not freshly formatted"):
                mount.provision(LOG_UUID)
        verify.assert_called_once_with(self.command.call_args.args[0][-1], self.pinned_fd, read_only=True)
        self.assertEqual(self.mounts, {})
        self.assertFalse(self.target.exists())

    def test_cover_is_private_before_both_mounts_and_descriptor_stays_pinned(self):
        def verify(_path, _device, *, read_only=False):
            if read_only:
                self.alias.unlink()

        with patch.object(mount, "check_mount", side_effect=verify):
            mount.provision(LOG_UUID)
        isolate, read_only, unmount, writable = self.command.call_args_list
        self.assertIn("--make-private", isolate.args[0])
        fd, scratch_fd = read_only.kwargs["pass_fds"]
        self.assertEqual(writable.kwargs["pass_fds"][0], fd)
        self.assertEqual(read_only.args[0][1:8], (
            "--no-canonicalize", "--internal-only", "-t", "ext4", "-o",
            "ro,noload,nosuid,nodev,noexec", mount.device_source(fd),
        ))
        self.assertEqual(read_only.args[0][-1], f"/proc/self/fd/{scratch_fd}")
        self.assertEqual(unmount.args[0][0], "/usr/bin/umount")
        self.assertEqual(writable.args[0][-3:-1], ("rw,nosuid,nodev,noexec", mount.device_source(fd)))
        self.assertEqual(self.mounts, {self.target: "252:16"})

    def test_no_attach_if_cover_still_shared(self):
        self.command.side_effect = None
        with self.assertRaisesRegex(ValueError, "private covering mount"):
            mount.provision(LOG_UUID)
        self.command.assert_called_once()
        self.assertIn("--make-private", self.command.call_args.args[0])

    def test_attach_then_failure_rolls_back_scratch_and_final_preserving_original(self):
        for mode, error in (
            ("ro", subprocess.CalledProcessError(32, "mount")),
            ("rw", subprocess.TimeoutExpired("mount", 30)),
        ):
            with self.subTest(mode=mode), patch.object(mount, "check_mount"):
                def fail_after_attach(_target):
                    raise error

                self.fail_attach = {mode: fail_after_attach}
                with self.assertRaises(type(error)) as raised:
                    mount.provision(LOG_UUID)
                self.assertIs(raised.exception, error)
                self.assertEqual(self.mounts, {})
                self.assertEqual(list(self.guard.parent.glob("inspect-*")), [])

    def test_ambiguous_attach_preserves_original_and_does_not_unmount_foreign_mount(self):
        error = subprocess.TimeoutExpired("mount", 30)

        def replace_then_fail(_target):
            self.source = "foreign"
            self.write_mountinfo()
            raise error

        self.fail_attach = {"ro": replace_then_fail}
        with self.assertRaises(subprocess.TimeoutExpired) as raised:
            mount.provision(LOG_UUID)
        self.assertIs(raised.exception, error)
        self.assertIn("cleanup unconfirmed", error.__notes__[0])
        self.assertEqual(list(self.mounts.values()), ["252:16"])
        self.assertFalse(any(call.args[0][0] == "/usr/bin/umount" for call in self.command.call_args_list))

    def test_verification_failure_never_unmounts_a_replacement_with_the_same_device(self):
        error = ValueError("verification failed")

        def verify(*_, **__):
            self.attachment_id = "21"
            self.write_mountinfo()
            raise error

        with patch.object(mount, "check_mount", side_effect=verify), self.assertRaises(ValueError) as raised:
            mount.provision(LOG_UUID)
        self.assertIs(raised.exception, error)
        self.assertIn("attachment changed before cleanup", error.__notes__[0])
        self.assertFalse(any(call.args[0][0] == "/usr/bin/umount" for call in self.command.call_args_list))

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


@unittest.skipUnless(os.environ.get("BEDROCK_REQUIRE_SQLITE_MOUNT_KERNEL") == "1",
                     "requires root in an isolated PID and mount namespace")
class SQLiteLogMountKernelTest(unittest.TestCase):
    def setUp(self):
        self.assertEqual(os.getpid(), 1, "run with unshare --mount --pid --fork --mount-proc")
        self.assertEqual(os.geteuid(), 0)
        root = Path(self.enterContext(TemporaryDirectory(prefix="bedrock-cri-mount-kernel."))).resolve()
        image = root / "log.raw"
        with image.open("xb") as stream:
            stream.truncate(64 * 1024**2)
        subprocess.run(("/usr/sbin/mkfs.ext4", "-q", "-F", "-U", LOG_UUID, image), check=True)
        loop = subprocess.check_output(("/usr/sbin/losetup", "--find", "--show", image), text=True).strip()
        self.addCleanup(subprocess.run, ("/usr/sbin/losetup", "-d", loop), check=True)
        self.device = os.open(loop, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW)
        self.addCleanup(os.close, self.device)

        self.primary = root / "primary"
        self.peer = root / "peer"
        for path in (self.primary, self.peer):
            path.mkdir()
            subprocess.run(("/usr/bin/mount", "--bind", self.primary, path), check=True)
            self.addCleanup(subprocess.run, ("/usr/bin/umount", "--recursive", "--", path), check=True)
            if path == self.primary:
                subprocess.run(("/usr/bin/mount", "--make-shared", self.primary), check=True)
        self.target = self.primary / "pods"
        self.guard = self.primary / "guard.py"
        self.enterContext(patch.multiple(mount, TARGET=self.target, GUARD=self.guard))
        self.enterContext(patch.object(mount, "admit", return_value=nullcontext(self.device)))

    def propagation(self, path):
        (entry,) = (entry for entry in mount.mount_table().values() if entry.target == path)
        return entry.propagation

    def exercise(self, *, fail_mode=None):
        perform_mount = mount.mount_device
        failures = {
            "ro": subprocess.CalledProcessError(32, "mount"),
            "rw": subprocess.TimeoutExpired("mount", 30),
        }

        def attach_then_check(device, target_fd, options):
            self.assertEqual(device, self.device)
            self.assertEqual(self.propagation(self.primary), ())
            self.assertTrue(self.propagation(self.peer)[0].startswith(b"shared:"))
            perform_mount(device, target_fd, options)
            path = Path(os.readlink(f"/proc/self/fd/{target_fd}"))
            self.assertEqual(self.propagation(path), ())
            self.assertFalse(any(entry.target.is_relative_to(self.peer / path.relative_to(self.primary))
                                 for entry in mount.mount_table().values()))
            if options.split(",")[0] == fail_mode:
                raise failures[fail_mode]

        with patch.object(mount, "mount_device", side_effect=attach_then_check):
            if fail_mode is None:
                mount.provision(LOG_UUID)
            else:
                original = failures[fail_mode]
                with self.assertRaises(type(original)) as raised:
                    mount.provision(LOG_UUID)
                self.assertIs(raised.exception, original)
                self.assertFalse(any(entry.target.is_relative_to(self.target)
                                     for entry in mount.mount_table().values()))
        self.assertFalse(list(self.primary.glob("inspect-*")))

    def test_isolates_shared_parent_and_keeps_final_mount_visible_to_peer_process(self):
        self.exercise()
        visible = subprocess.check_output(
            (sys.executable, "-c", "import os, sys; print(os.stat(sys.argv[1]).st_dev)", self.target), text=True,
        )
        self.assertEqual(int(visible), os.fstat(self.device).st_rdev)
        self.assertNotEqual((self.peer / "pods").stat().st_dev, os.fstat(self.device).st_rdev)

    def test_rolls_back_scratch_after_attach_error(self):
        self.exercise(fail_mode="ro")

    def test_rolls_back_final_after_attach_timeout(self):
        self.exercise(fail_mode="rw")


if __name__ == "__main__":
    unittest.main()
