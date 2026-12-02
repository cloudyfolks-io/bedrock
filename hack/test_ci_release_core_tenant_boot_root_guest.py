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
        self.disk("vda", "virtio1", self.root_serial)
        self.disk("vdb", "virtio2", "fixture-data")

    def write(self, path, text):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="ascii")

    def disk(self, name, virtio, serial):
        path = self.sys / "devices/pci0000:00" / virtio
        self.write(path / "block" / name / "serial", serial)
        (path / "driver").symlink_to(self.driver)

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

    def test_auxiliary_disk_cannot_pass_even_with_expected_disk_attached(self):
        self.mounted_device("vdb", "virtio2")
        self.write(self.mountinfo, self.root_row.replace("/dev/root", "/dev/vda1"))
        with self.assertRaisesRegex(ValueError, "serial differs"):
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
