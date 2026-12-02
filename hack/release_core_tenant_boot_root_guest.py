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
SERIAL = r"[A-Za-z0-9._-]{1,20}"


def _read(path, limit=64):
    with path.open("rb") as stream:
        raw = stream.read(limit + 1)
    if not raw or len(raw) > limit:
        raise ValueError("missing or oversized kernel observation")
    return raw.decode("ascii")


def _root_mount(proc, root):
    table = _read(proc / "self/mountinfo", 65536)
    if not table.endswith("\n"):
        raise ValueError("incomplete guest mount table")
    mounts = [line.split() for line in table.splitlines()]
    roots = [mount for mount in mounts if len(mount) >= 5 and mount[4] == "/"]
    if len(roots) != 1:
        raise ValueError("expected exactly one guest root mount")
    mount, = roots
    dev = root.stat().st_dev
    major_minor = f"{os.major(dev)}:{os.minor(dev)}"
    # shortcut: only direct ext4 on virtio-blk, until another fixture needs stacked storage.
    if len(mount) < 10 or mount[2:4] != [major_minor, "/"] or mount[-4:-2] != ["-", "ext4"]:
        raise ValueError("guest root is not the observed direct ext4 mount")
    return mount


def _observe(challenge, root_serial, *, proc, sysfs, root):
    if not re.fullmatch(r"[0-9a-f]{32}", challenge) or not re.fullmatch(SERIAL, root_serial):
        raise ValueError("invalid guest challenge or pinned virtio serial")
    mount = _root_mount(proc, root)
    device = (sysfs / "dev/block" / mount[2]).resolve(strict=True)
    disk = device.parent if (device / "partition").is_file() else device
    virtio = disk.parent.parent
    if (not disk.is_relative_to(sysfs / "devices") or not re.fullmatch(r"vd[a-z]{1,3}", disk.name)
            or disk.parent.name != "block" or not re.fullmatch(r"virtio[0-9]+", virtio.name)
            or (device != disk and not re.fullmatch(disk.name + r"[1-9][0-9]{0,2}", device.name))
            or (virtio / "driver").resolve(strict=True) != sysfs / "bus/virtio/drivers/virtio_blk"
            or _read(device / "dev") != mount[2] + "\n"):
        raise ValueError("guest root does not resolve to one virtio block disk")
    serial = _read(disk / "serial").removesuffix("\n")
    if serial != root_serial:
        raise ValueError("mounted root disk serial differs from the root pin")

    firmware = _read(sysfs / "class/dmi/id/product_uuid").removesuffix("\n").lower()
    boot = _read(proc / "sys/kernel/random/boot_id").removesuffix("\n")
    if any(not re.fullmatch(UUID, value) or value == "00000000-0000-0000-0000-000000000000"
           for value in (firmware, boot)):
        raise ValueError("missing guest firmware or boot identity")
    if _root_mount(proc, root) != mount:
        raise ValueError("guest root mount changed during observation")
    return {
        "schema": SCHEMA, "challenge": challenge, "firmware_uuid": firmware, "boot_id": boot,
        "root_device": device.name, "root_major_minor": mount[2], "disk_serial": serial,
    }


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit("usage: release_core_tenant_boot_root_guest.py <challenge> <root-serial>")
    try:
        observed = _observe(*sys.argv[1:], proc=Path("/proc"), sysfs=Path("/sys"), root=Path("/"))
    except (OSError, ValueError):
        sys.exit("tenant guest mounted root could not be observed")
    print(json.dumps(observed, separators=(",", ":")))
