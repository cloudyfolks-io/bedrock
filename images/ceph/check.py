"""Run in the image: ceph-volume must not read a device that a network serves.

A read of such a device waits for the cluster that serves it, and the OSD that
ceph-volume prepares can be the one that is missing there.

With arguments, each `/dev/path=lower` says on which device a real one stands.
"""
import subprocess
import sys
from unittest import mock

from ceph_volume.devices.raw import list as raw_list
from ceph_volume.objectstore import raw
from ceph_volume.util import disk

# What each device stands on: a volume with a partition, a volume that kubelet
# holds with a loop device, an encrypted volume, and an OSD on a loop device.
lower = {"vda": [], "vda1": ["vda"], "dm-0": ["vda1"], "loop0": ["vda1"],
         "rbd0": [], "rbd0p1": ["rbd0"], "nbd0": [], "loop1": ["rbd0"],
         "dm-1": ["rbd0"], "loop2": ["dm-1"], "dm-2": ["loop2", "vda"]}
want = ["/dev/vda", "/dev/vda1", "/dev/dm-0", "/dev/loop0"]
devices = [{"NAME": f"/dev/{name}", "KNAME": f"/dev/{name}", "PKNAME": "", "TYPE": "disk"} for name in lower]


def read_by_activate():
    osd = raw.Raw.__new__(raw.Raw)
    osd.devices, osd.osd_id, osd.osd_fsid = ["/dev/vda"], "0", ""
    with mock.patch.object(raw.disk, "lsblk_all", return_value=devices), \
            mock.patch.object(raw.lvm_api, "ceph_volume_lvm_prepare_lv_paths", return_value=set()), \
            mock.patch.object(raw, "direct_report", return_value={}), \
            mock.patch.object(raw.encryption_utils, "CephLuks2") as luks:
        luks.return_value.is_ceph_encrypted = False
        try:
            osd.activate()
        except RuntimeError as error:
            assert "did not find any matching OSD" in str(error), error
    return [call.args[0] for call in luks.call_args_list]


def read_by_list():
    with mock.patch.object(raw_list.os.path, "exists", return_value=True):
        return [device["NAME"] for device in raw_list.List([]).exclude_invalid_devices(devices)]


failed = False


def expect(want, got, what):
    global failed
    if got != want:
        failed = True
        print(f"{what}: {got}, want {want}")


if len(sys.argv) > 1:
    for pair in sys.argv[1:]:
        device, below = pair.split("=")
        expect([below], disk.lower_devices(disk._kernel_name(device)), f"{device} stands on")
else:
    with mock.patch.object(disk, "lower_devices", side_effect=lower.get, create=True):
        expect(want, read_by_activate(), "ceph-volume raw activate reads")
        expect(want, read_by_list(), "ceph-volume raw list reads")
    # Rook adds its own devices/filter; LVM needs a device to pass both.
    lvm = subprocess.run(["lvmconfig", "devices/global_filter"], check=True, capture_output=True, text=True).stdout
    for device in ("rbd", "loop", "/dev/mapper/luks-rbd-"):
        expect(True, device in lvm, f"the LVM filter {lvm.strip()} has {device}")
if failed:
    sys.exit(1)
print("ok")
