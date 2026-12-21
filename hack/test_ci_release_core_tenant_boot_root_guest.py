import os
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from release_core_tenant_boot_root_guest import _observe


class TenantMountedRootTest(unittest.TestCase):
    challenge = "0" * 31 + "1"
    firmware = "10000000-0000-0000-0000-00000000000a"
    boot = "20000000-0000-0000-0000-00000000000b"
    root_serial = "fixture-root"

    def setUp(self):
        tmp = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.proc, self.sys, self.root = tmp / "proc", tmp / "sys", tmp
        dev = self.root.stat().st_dev
        self.major_minor = f"{os.major(dev)}:{os.minor(dev)}"
        self.mountinfo = self.proc / "self/mountinfo"
        self.root_row = f"31 1 {self.major_minor} / / rw shared:1 - ext4 /dev/root rw\n"
        self.write(self.mountinfo, self.root_row)
        self.write(self.proc / "sys/kernel/random/boot_id", self.boot + "\n")
        self.write(self.sys / "class/dmi/id/product_uuid", self.firmware.upper() + "\n")
        self.driver = self.sys / "bus/virtio/drivers/virtio_blk"
        self.driver.mkdir(parents=True)
        self.devlink = self.sys / "dev/block" / self.major_minor
        self.devlink.parent.mkdir(parents=True)
        self.root_id = self.disk("vda", "virtio1", self.root_serial)
        self.aux_id = self.disk("vdb", "virtio2", "fixture-data")

    def write(self, path, text):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")

    def disk(self, name, virtio, serial):
        path = self.sys / "devices/pci0000:00" / virtio
        identity = path / "block" / name / "serial"
        self.write(identity, serial)
        (path / "driver").symlink_to(self.driver)
        (self.driver / virtio).symlink_to(path)
        return identity

    def mounted_device(self, name, virtio, *, partition=True):
        device = self.sys / "devices/pci0000:00" / virtio / "block" / name
        if partition:
            device /= name + "1"
            self.write(device / "partition", "1\n")
        self.write(device / "dev", self.major_minor + "\n")
        self.devlink.symlink_to(device)

    def observe(self):
        return _observe(self.challenge, self.root_serial, proc=self.proc, sysfs=self.sys, root=self.root)

    def test_partition_uses_actual_device_and_parent_serial(self):
        self.mounted_device("vda", "virtio1")
        self.assertEqual(self.observe(), {
            "schema": "bedrock-tenant-mounted-root/v1", "challenge": self.challenge,
            "firmware_uuid": self.firmware, "boot_id": self.boot, "root_device": "vda1",
            "root_major_minor": self.major_minor, "disk_serial": self.root_serial,
        })

    def test_whole_disk_root(self):
        self.mounted_device("vda", "virtio1", partition=False)
        self.assertEqual(self.observe()["root_device"], "vda")

    def test_unrelated_unicode_mount_does_not_change_root(self):
        self.mounted_device("vda", "virtio1")
        other = "40 31 0:44 / /mnt/café\u0085\u00a0archive rw - tmpfs tmpfs rw\n"
        self.write(self.mountinfo, other + self.root_row)
        self.assertEqual(self.observe()["root_device"], "vda1")

    def test_auxiliary_disk_cannot_pass_even_with_expected_disk_attached(self):
        self.mounted_device("vdb", "virtio2")
        self.write(self.mountinfo, self.root_row.replace("/dev/root", "/dev/vda1"))
        with self.assertRaisesRegex(ValueError, "serial is not unique"):
            self.observe()

    def test_duplicate_serial_rejected_for_either_mounted_disk(self):
        self.aux_id.write_text(self.root_serial)
        for disk, virtio in (("vda", "virtio1"), ("vdb", "virtio2")):
            with self.subTest(disk=disk):
                self.mounted_device(disk, virtio)
                try:
                    with self.assertRaisesRegex(ValueError, "serial is not unique"):
                        self.observe()
                finally:
                    self.devlink.unlink()

    def test_serial_byte_limit_does_not_truncate(self):
        self.mounted_device("vda", "virtio1")
        self.root_serial = "x" * 20
        self.root_id.write_text(self.root_serial)
        self.assertEqual(self.observe()["disk_serial"], self.root_serial)
        self.aux_id.write_text(self.root_serial + "x")
        with self.assertRaisesRegex(ValueError, "oversized kernel observation"):
            self.observe()
        self.root_serial += "x"
        with self.assertRaisesRegex(ValueError, "invalid guest challenge or pinned virtio serial"):
            self.observe()

    def test_empty_serial_does_not_match_and_missing_serial_fails_closed(self):
        self.mounted_device("vda", "virtio1")
        self.aux_id.write_text("")
        self.assertEqual(self.observe()["disk_serial"], self.root_serial)
        self.root_id.write_text("")
        with self.assertRaisesRegex(ValueError, "serial is not unique"):
            self.observe()
        self.root_id.write_text(self.root_serial)
        self.aux_id.unlink()
        with self.assertRaises(FileNotFoundError):
            self.observe()

    def test_rejects_non_native_ambiguous_stacked_and_truncated_mounts(self):
        self.mounted_device("vda", "virtio1")
        for table in (
            '{"domain":{"devices":{"disks":[{"name":"rootdisk","bootOrder":1}]}}}\n',
            self.root_row + self.root_row.replace("31 ", "32 ", 1),
            self.root_row.replace(" - ext4 ", " - overlay "),
            self.root_row.replace(" / / ", " /subvolume / "),
            self.root_row.replace(self.major_minor, "0:0"),
            self.root_row.rstrip("\n"),
            self.root_row + " " * 65536,
        ):
            with self.subTest(table=table[:100]), self.assertRaises(ValueError):
                self.write(self.mountinfo, table)
                self.observe()

    def test_rejects_changed_mount(self):
        self.mounted_device("vda", "virtio1")
        with patch.object(Path, "stat", autospec=True, side_effect=self._change_mount_on_stat):
            with self.assertRaisesRegex(ValueError, "mount changed"):
                self.observe()

    def _change_mount_on_stat(self, path, *args, **kwargs):
        if path == self.root:
            self.write(self.mountinfo, self.root_row.replace("31 ", "32 ", 1))
        return os.stat(path, *args, **kwargs)
