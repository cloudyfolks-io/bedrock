"""Emit one bounded mounted-root observation from inside the tenant VM.

Run the approved script in the VM's initial mount namespace using a fresh
challenge and a root serial pinned before launch. The output is a guest probe,
not a boot-root verdict. The collector still needs to bind it to the same live
launcher domain and that domain disk's reciprocal CSI PVC/PV binding.
"""

import json
import os
from pathlib import Path
import re
import sys


SCHEMA = "bedrock-tenant-mounted-root/v1"
UUID = r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
VIRTIO_DEVICE = r"virtio[0-9]+"
SERIAL_LIMIT = 20  # VIRTIO_BLK_ID_BYTES


def _read(path, limit=64):
    with path.open("rb") as stream:
        raw = stream.read(limit + 1)
    if len(raw) > limit:
        raise ValueError("oversized kernel observation")
    return raw


def _root_mount(proc, root):
    table = _read(proc / "self/mountinfo", 65536)
    if not table.endswith(b"\n"):
        raise ValueError("incomplete guest mount table")
    mounts = [line.split(b" ") for line in table.split(b"\n")]
    roots = [mount for mount in mounts if len(mount) >= 5 and mount[4] == b"/"]
    if len(roots) != 1:
        raise ValueError("expected exactly one guest root mount")
    mount, = roots
    dev = root.stat().st_dev
    major_minor = f"{os.major(dev)}:{os.minor(dev)}".encode("ascii")
    # shortcut: only direct ext4 on virtio-blk, until another fixture needs stacked storage.
    if len(mount) < 10 or mount[2:4] != [major_minor, b"/"] or mount[-4:-2] != [b"-", b"ext4"]:
        raise ValueError("guest root is not the observed direct ext4 mount")
    return mount


def _observe(challenge, root_serial, *, proc, sysfs, root):
    if (not re.fullmatch(r"[0-9a-f]{32}", challenge) or len(root_serial) > SERIAL_LIMIT
            or not re.fullmatch(r"[A-Za-z0-9._-]+", root_serial)):
        raise ValueError("invalid guest challenge or pinned virtio serial")
    mount = _root_mount(proc, root)
    major_minor = mount[2].decode("ascii")
    device = (sysfs / "dev/block" / major_minor).resolve(strict=True)
    disk = device.parent if (device / "partition").is_file() else device
    virtio = disk.parent.parent
    driver = sysfs / "bus/virtio/drivers/virtio_blk"
    if (not disk.is_relative_to(sysfs / "devices") or not re.fullmatch(r"vd[a-z]{1,3}", disk.name)
            or disk.parent.name != "block" or not re.fullmatch(VIRTIO_DEVICE, virtio.name)
            or (device != disk and not re.fullmatch(disk.name + r"[1-9][0-9]{0,2}", device.name))
            or (virtio / "driver").resolve(strict=True) != driver
            or _read(device / "dev") != mount[2] + b"\n"):
        raise ValueError("guest root does not resolve to one virtio block disk")

    matching = []
    expected_serial = root_serial.encode("ascii")
    for bound in driver.iterdir():
        if re.fullmatch(VIRTIO_DEVICE, bound.name):
            live_disk, = (bound / "block").iterdir()
            # The kernel exposes the exact identifier without a newline, or empty when unsupported.
            if _read(live_disk / "serial", SERIAL_LIMIT) == expected_serial:
                matching.append(live_disk.resolve(strict=True))
    if matching != [disk]:
        raise ValueError("pinned virtio serial is not unique to the mounted root disk")

    firmware = _read(sysfs / "class/dmi/id/product_uuid").decode("ascii").removesuffix("\n").lower()
    boot = _read(proc / "sys/kernel/random/boot_id").decode("ascii").removesuffix("\n")
    if any(not re.fullmatch(UUID, value) or value == "00000000-0000-0000-0000-000000000000"
           for value in (firmware, boot)):
        raise ValueError("missing guest firmware or boot identity")
    if _root_mount(proc, root) != mount:
        raise ValueError("guest root mount changed during observation")
    return {
        "schema": SCHEMA, "challenge": challenge, "firmware_uuid": firmware, "boot_id": boot,
        "root_device": device.name, "root_major_minor": major_minor, "disk_serial": root_serial,
    }


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit("usage: release_core_tenant_boot_root_guest.py <challenge> <root-serial>")
    try:
        observed = _observe(*sys.argv[1:], proc=Path("/proc"), sysfs=Path("/sys"), root=Path("/"))
    except (OSError, ValueError):
        sys.exit("tenant guest mounted root could not be observed")
    print(json.dumps(observed, separators=(",", ":")))
