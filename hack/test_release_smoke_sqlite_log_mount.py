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
        self.target.mkdir(mode=0o700)
        self.units = root / "systemd"
        self.guard = root / "scripts/guard.py"
        self.guard.parent.mkdir(mode=0o700)
        self.mountinfo = root / "mountinfo"
        self.root = root
        self.has_anchor = True
        self.anchor_propagation = ""
        self.anchor_copy = False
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
        rows = [f"10 1 8:0 / {self.root} rw shared:9 - ext4 root rw"]
        if self.has_anchor:
            rows.append(f"11 10 0:7 / {self.target} rw{self.anchor_propagation} - tmpfs "
                        f"{mount.LOG_ANCHOR_SOURCE.decode()} rw")
        if self.anchor_copy:
            rows.append(f"12 10 0:7 / {self.root}/copy rw - tmpfs {mount.LOG_ANCHOR_SOURCE.decode()} rw")
        rows.extend(f"{self.attachment_id} 11 {device} / {target} rw - ext4 {self.source} rw"
                    for target, device in self.mounts.items())
        self.mountinfo.write_text("\n".join(rows) + "\n")

    def open_directory(self, path):
        fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        cover = "11" if self.has_anchor and path.is_relative_to(self.target) else "10"
        self.views[fd] = (path, self.attachment_id if path in self.mounts else cover)
        return fd

    def stat_fd(self, fd):
        info = self.fstat(fd)
        if fd == self.pinned_fd and stat.S_ISREG(info.st_mode):
            return self.device
        if self.views.get(fd, (None, None))[1] == self.attachment_id:
            return SimpleNamespace(st_dev=self.device.st_rdev, st_ino=info.st_ino)
        if self.views.get(fd) == (self.target, "11"):
            return SimpleNamespace(st_uid=0, st_gid=0, st_mode=stat.S_IFDIR | 0o700,
                                   st_dev=os.makedev(0, 7), st_ino=info.st_ino)
        return info

    def run_mount(self, args, *, pass_fds=(), **_):
        if args[0] == "/usr/bin/mount":
            fd, directory = pass_fds
            self.assertIn(b"shared:9", mount.mount_table()["10"].propagation)
            self.assertEqual(mount.mount_table()["11"].propagation, ())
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
        occupied = self.target / "preexisting"
        occupied.touch()
        with self.assertRaisesRegex(ValueError, "empty, unaliased and unshadowed"):
            mount.provision(LOG_UUID)
        occupied.unlink()
        with self.mountinfo.open("a") as stream:
            stream.write(f"20 11 0:9 / {self.target}/nested rw - tmpfs tmpfs rw\n")
        with self.assertRaisesRegex(ValueError, "empty, unaliased and unshadowed"):
            mount.provision(LOG_UUID)
        self.write_mountinfo()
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
        self.assertEqual(list(self.target.iterdir()), [])

    def test_existing_content_aborts_after_read_only_noload_mount(self):
        with patch.object(mount, "check_mount", side_effect=ValueError("not freshly formatted")) as verify:
            with self.assertRaisesRegex(ValueError, "not freshly formatted"):
                mount.provision(LOG_UUID)
        verify.assert_called_once_with(self.command.call_args.args[0][-1], self.pinned_fd,
                                       read_only=True, anchor_id=None)
        self.assertEqual(self.mounts, {})
        self.assertEqual(list(self.target.iterdir()), [])

    def test_anchor_is_private_before_both_mounts_and_descriptor_stays_pinned(self):
        def verify(_path, _device, *, read_only=False, anchor_id=None):
            self.assertEqual(anchor_id, None if read_only else "11")
            if read_only:
                self.alias.unlink()

        with patch.object(mount, "check_mount", side_effect=verify):
            mount.provision(LOG_UUID)
        read_only, unmount, writable = self.command.call_args_list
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

    def test_no_attach_on_shared_root_without_launcher_anchor(self):
        self.has_anchor = False
        self.write_mountinfo()
        with self.assertRaisesRegex(ValueError, "launcher must provide a private"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()
        self.command.assert_not_called()

    def test_no_attach_with_shared_anchor_or_local_anchor_copy(self):
        self.anchor_propagation = " shared:12"
        self.write_mountinfo()
        with self.assertRaisesRegex(ValueError, "launcher must provide a private"):
            mount.provision(LOG_UUID)
        self.anchor_propagation = ""
        self.anchor_copy = True
        self.write_mountinfo()
        with self.assertRaisesRegex(ValueError, "empty, unaliased and unshadowed"):
            mount.provision(LOG_UUID)
        self.probe.assert_not_called()
        self.command.assert_not_called()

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
                self.assertEqual(list(self.target.glob("inspect-*")), [])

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

        self.primary = root / "guest"
        self.primary.mkdir()
        subprocess.run(("/usr/bin/mount", "--bind", self.primary, self.primary), check=True)
        self.addCleanup(subprocess.run, ("/usr/bin/umount", "--recursive", "--", self.primary), check=True)
        self.target = self.primary / "pods"
        self.target.mkdir()
        subprocess.run(("/usr/bin/mount", "-t", "tmpfs", "-o", "mode=0700,nosuid,nodev,noexec",
                        mount.LOG_ANCHOR_SOURCE.decode(), self.target), check=True)
        self.anchor_device = self.target.stat().st_dev
        self.cni = self.primary / "opt/cni/bin"
        self.cni.mkdir(parents=True)
        subprocess.run(("/usr/bin/mount", "--bind", self.cni, self.cni), check=True)
        for path in (self.primary, self.cni):
            subprocess.run(("/usr/bin/mount", "--make-shared", path), check=True)
        self.multus = (self.propagation(self.primary), self.propagation(self.cni))
        self.assertTrue(all(flags[0].startswith(b"shared:") for flags in self.multus))
        self.guard = self.primary / "guard.py"
        self.enterContext(patch.multiple(mount, TARGET=self.target, GUARD=self.guard))
        self.enterContext(patch.object(mount, "admit", return_value=nullcontext(self.device)))

    def propagation(self, path):
        (entry,) = (entry for entry in mount.mount_table().values() if entry.target == path)
        return entry.propagation

    def open_peer(self):
        self.peer = self.enterContext(subprocess.Popen(
            ("/usr/bin/unshare", "--mount", "--propagation", "unchanged", "/bin/sh", "-ec",
             'mount --make-slave "$1"; printf "ready\\n"; exec cat >/dev/null', "peer", self.primary),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE,
        ))
        self.assertEqual(self.peer.stdout.readline(), b"ready\n")

    def in_peer(self, *args):
        return subprocess.check_output(("/usr/bin/nsenter", f"--mount=/proc/{self.peer.pid}/ns/mnt", "--", *args),
                                       timeout=15).strip()

    def assert_multus(self):
        self.assertEqual((self.propagation(self.primary), self.propagation(self.cni)), self.multus)

    def assert_multus_routes_work(self):
        host_route = self.primary / "host-route"
        host_route.mkdir()
        cni_route = self.cni / "cni-route"
        cni_route.mkdir()
        subprocess.run(("/usr/bin/mount", "-t", "tmpfs", "host-to-container", host_route), check=True)
        try:
            self.assertEqual(self.in_peer("/usr/bin/findmnt", "-rn", "-o", "SOURCE", "--mountpoint", host_route),
                             b"host-to-container")
        finally:
            subprocess.run(("/usr/bin/umount", "--", host_route), check=True)
        self.in_peer("/usr/bin/mount", "-t", "tmpfs", "cni-bidirectional", cni_route)
        try:
            self.assertTrue(any(entry.target == cni_route and entry.source == b"cni-bidirectional"
                                for entry in mount.mount_table().values()))
        finally:
            self.in_peer("/usr/bin/umount", "--", cni_route)
        self.assert_multus()

    def exercise(self, *, fail_mode=None):
        self.open_peer()
        self.assert_multus()
        perform_mount = mount.mount_device
        failures = {
            "ro": subprocess.CalledProcessError(32, "mount"),
            "rw": subprocess.TimeoutExpired("mount", 30),
        }

        def attach_then_check(device, target_fd, options):
            self.assertEqual(device, self.device)
            self.assert_multus()
            perform_mount(device, target_fd, options)
            path = Path(os.readlink(f"/proc/self/fd/{target_fd}"))
            fd = mount.open_directory(path)
            try:
                self.assertEqual(mount.mount_table()[mount.mount_id(fd)].propagation, ())
            finally:
                os.close(fd)
            self.assertEqual(int(self.in_peer("/usr/bin/stat", "-c", "%d", path)), self.anchor_device)
            self.assert_multus()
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
                self.assertEqual(mount.require_anchor().target, self.target)
        self.assertFalse(list(self.target.glob("inspect-*")))
        self.assert_multus()
        self.assert_multus_routes_work()

    def test_hides_filesystem_from_peer_namespace_and_keeps_it_visible_in_guest_namespace(self):
        anchor = mount.require_anchor()
        self.exercise()
        visible = subprocess.check_output(
            (sys.executable, "-c", "import os, sys; print(os.stat(sys.argv[1]).st_dev)", self.target), text=True,
        )
        self.assertEqual(int(visible), os.fstat(self.device).st_rdev)
        self.assertEqual(int(self.in_peer("/usr/bin/stat", "-c", "%d", self.target)), self.anchor_device)
        with self.assertRaisesRegex(ValueError, "differs from its owned anchor"):
            mount.check_mount(self.target, self.device, anchor_id="0")
        mount.check_mount(self.target, self.device, anchor_id=anchor.id)

    def test_refuses_shared_root_without_launcher_anchor_and_preserves_multus(self):
        subprocess.run(("/usr/bin/umount", "--", self.target), check=True)
        self.open_peer()
        with (patch.object(mount, "mount_device") as attach,
              self.assertRaisesRegex(ValueError, "launcher must provide a private")):
            mount.provision(LOG_UUID)
        attach.assert_not_called()
        self.assert_multus_routes_work()

    def test_late_tmpfs_then_private_leaves_an_anchor_copy_in_peer(self):
        subprocess.run(("/usr/bin/umount", "--", self.target), check=True)
        self.open_peer()
        subprocess.run(("/usr/bin/mount", "-t", "tmpfs", "-o", "mode=0700",
                        mount.LOG_ANCHOR_SOURCE.decode(), self.target), check=True)
        self.assertEqual(self.in_peer("/usr/bin/findmnt", "-rn", "-o", "SOURCE", "--mountpoint", self.target),
                         mount.LOG_ANCHOR_SOURCE)
        subprocess.run(("/usr/bin/mount", "--make-private", self.target), check=True)

        # Local validation cannot establish that the seed owned the topology before publication.
        anchor = mount.require_anchor()
        self.assertEqual(self.in_peer("/usr/bin/findmnt", "-rn", "-o", "MAJ:MIN", "--mountpoint", self.target),
                         anchor.device.encode())
        self.assert_multus_routes_work()

    def test_rolls_back_scratch_after_attach_error(self):
        self.exercise(fail_mode="ro")

    def test_rolls_back_final_after_attach_timeout(self):
        self.exercise(fail_mode="rw")


if __name__ == "__main__":
    unittest.main()
