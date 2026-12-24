"""Run in the image: ceph-volume must not read an rbd or an nbd device.

A read of such a device waits for the cluster that serves it, and the OSD that
ceph-volume prepares can be the one that is missing there.
"""
import sys
from unittest import mock

from ceph_volume.devices.raw import list as raw_list
from ceph_volume.objectstore import raw

devices = [{"NAME": f"/dev/{name}", "KNAME": f"/dev/{name}", "PKNAME": "", "TYPE": "disk"}
           for name in ("vda", "rbd0", "nbd0", "loop0")]
want = ["/dev/vda", "/dev/loop0"]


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
for name, got in (("raw activate", read_by_activate()), ("raw list", read_by_list())):
    if got != want:
        failed = True
        print(f"ceph-volume {name} reads {got}, want {want}")
if failed:
    sys.exit(1)
print("ceph-volume reads no network device")
