"""Disposable Linux checks: sudo unshare --mount --pid --fork --mount-proc --propagation private."""

import multiprocessing
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import release_smoke_sqlite_mount_observer as observer
import release_smoke_sqlite_serial_guest as serial


@unittest.skipUnless(os.environ.get("SQLITE_MOUNT_OBSERVER_TEST") == "1", "requires isolated root mount/PID namespaces")
class MountObserverTest(unittest.TestCase):
    def setUp(self):
        self.assertEqual(os.getpid(), 1)
        tmp = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        image = tmp / "ext4"
        with image.open("xb") as disk:
            disk.truncate(32 << 20)
        subprocess.run(("mkfs.ext4", "-q", image), check=True)
        anchor = tmp / "anchor"
        anchor.mkdir()
        subprocess.run(("mount", "-t", "tmpfs", "tmpfs", anchor), check=True)
        self.addCleanup(subprocess.run, ("umount", "-R", anchor), check=True)
        self.target = anchor / "pods"
        self.target.mkdir()
        self.underlying = self.target.stat()
        subprocess.run(("mount", "-o", "loop,nosuid,nodev,noexec", image, self.target), check=True)
        loop = subprocess.check_output(("findmnt", "-nro", "SOURCE", "--mountpoint", self.target), text=True).strip()
        self.assertRegex(loop, r"^/dev/loop\d+$")
        self.device = os.open(loop, os.O_PATH | os.O_NOFOLLOW)
        self.addCleanup(os.close, self.device)
        self.root = os.open(self.target, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        self.addCleanup(os.close, self.root)
        self.enterContext(patch.object(observer, "LOG_ROOT", str(self.target)))

    def validate(self):
        return serial.validate_fresh_log_mount(self.root, self.device, str(self.target))

    def watch(self, validate=None, after_armed=None):
        context = multiprocessing.get_context("fork")
        reader, writer = context.Pipe(duplex=False)
        self.addCleanup(reader.close)

        def armed():
            writer.send("armed")
            if after_armed is not None:
                after_armed()

        def run():
            try:
                observer.monitor_log_mount(validate or self.validate, armed)
            except Exception as error:
                writer.send(str(error))
            finally:
                writer.close()

        process = context.Process(target=run)
        process.start()
        writer.close()

        def reap():
            if process.is_alive():
                process.kill()
            process.join(5)
            self.assertFalse(process.is_alive())
            process.close()

        self.addCleanup(reap)
        return reader

    def message(self, reader):
        self.assertTrue(reader.poll(5), "observer did not respond")
        return reader.recv()

    def test_loss_exposing_tmpfs_ends_observation(self):
        reader = self.watch()
        self.assertEqual(self.message(reader), "armed")
        self.assertFalse(reader.poll(0))
        subprocess.run(("umount", "-l", self.target), check=True)
        self.assertTrue(os.path.samestat(self.target.stat(), self.underlying))
        self.assertNotEqual(self.underlying.st_dev, os.fstat(self.root).st_dev)
        self.assertIn("confirmed fencing required", self.message(reader))

    def test_replacement_same_inode_different_mount_id(self):
        binding = self.validate()
        subprocess.run(("mount", "--bind", self.target, self.target), check=True)
        self.assertTrue(os.path.samestat(self.target.stat(), os.fstat(self.root)))
        self.assertIn("differs from the retained validated root", self.message(self.watch(lambda: binding)))

    def test_transient_replacement_during_validation_prevents_arming(self):
        def replaced_and_restored():
            binding = self.validate()
            subprocess.run(("mount", "--bind", self.target, self.target), check=True)
            subprocess.run(("umount", self.target), check=True)
            return binding

        self.assertIn("changed during validation", self.message(self.watch(replaced_and_restored)))

    def test_transient_replacement_after_arming_before_wait_is_latched(self):
        def replaced_and_restored():
            subprocess.run(("mount", "--bind", self.target, self.target), check=True)
            subprocess.run(("umount", self.target), check=True)

        reader = self.watch(after_armed=replaced_and_restored)
        self.assertEqual(self.message(reader), "armed")
        self.assertIn("confirmed fencing required", self.message(reader))

    def test_namespace_mismatch_prevents_validation(self):
        script = ("import release_smoke_sqlite_mount_observer as o; "
                  "o.monitor_log_mount(None, None)")
        result = subprocess.run(("unshare", "--mount", "python3", "-c", script),
                                capture_output=True, text=True, cwd=Path(__file__).parent)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("requires PID 1's mount namespace", result.stderr)

    def test_validator_failure_never_arms(self):
        def invalid():
            raise OSError("validation unavailable")

        self.assertEqual(self.message(self.watch(invalid)), "validation unavailable")
