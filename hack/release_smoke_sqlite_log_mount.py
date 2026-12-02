"""Admit and mount the prepared CRI log disk inside the owned fresh smoke guest."""

import os
import re
import stat
import subprocess
import sys
from pathlib import Path


SERIAL = "bedrock-sqlite-cri"
DEV = Path("/dev")
BY_ID = DEV / "disk/by-id" / f"virtio-{SERIAL}"
SYS_BLOCK = Path("/sys/class/block")
VIRTIO_DRIVER = Path("/sys/bus/virtio/drivers/virtio_blk")
MOUNTINFO = Path("/proc/self/mountinfo")
TARGET = Path("/var/log/pods")
UNITS = Path("/etc/systemd/system")
GUARD = Path("/etc/bedrock-smoke/sqlite-log-mount.py")
MOUNT_UNIT = "var-log-pods.mount"
ADMIT_UNIT = "bedrock-sqlite-cri-admit.service"
DEVICE_UNIT = r"dev-disk-by\x2did-virtio\x2dbedrock\x2dsqlite\x2dcri.device"


def serial(entry):
    try:
        return (entry / "serial").read_text().rstrip("\n")
    except FileNotFoundError:
        return None


def admit():
    if not BY_ID.is_symlink():
        raise ValueError("the dedicated CRI disk by-id link is missing")
    disk = BY_ID.resolve(strict=True)
    if disk.parent != DEV or not re.fullmatch(r"vd[a-z]+", disk.name):
        raise ValueError("the CRI disk link must name a whole virtio block device")
    entry = SYS_BLOCK / disk.name
    if ([candidate for candidate in SYS_BLOCK.iterdir() if serial(candidate) == SERIAL] != [entry]
            or (entry / "device/driver").resolve(strict=True) != VIRTIO_DRIVER
            or (entry / "ro").read_text() != "0\n"
            or any(entry.glob("*/partition")) or any((entry / "holders").iterdir())):
        raise ValueError("the CRI disk must be the unique, writable, unpartitioned virtio disk with its serial")
    mounts = [line.split()[4] for line in MOUNTINFO.read_text().splitlines()]
    if (TARGET.resolve() != TARGET
            or any(path == str(TARGET) or path.startswith(f"{TARGET}/") for path in mounts)
            or (TARGET.exists() and (not TARGET.is_dir() or any(TARGET.iterdir())))):
        raise ValueError("the CRI log mountpoint must be canonical, empty and unused")

    # O_EXCL refuses an in-use block device, including mounts outside this namespace.
    # Probe the exact open device. The owner must exclude hotplug and mount changes.
    if not stat.S_ISBLK(disk.lstat().st_mode):
        raise ValueError("the CRI disk path is not a block device")
    fd = os.open(disk, os.O_RDONLY | os.O_EXCL | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        major_minor = f"{os.major(info.st_rdev)}:{os.minor(info.st_rdev)}\n"
        if not stat.S_ISBLK(info.st_mode) or major_minor != (entry / "dev").read_text():
            raise ValueError("the CRI disk differs from the kernel device with the required serial")
        probe = subprocess.check_output(
            ("/usr/sbin/blkid", "-p", "-o", "export", f"/proc/self/fd/{fd}"),
            pass_fds=(fd,), timeout=10,
        ).splitlines()
        if (b"TYPE=ext4" not in probe or b"USAGE=filesystem" not in probe
                or any(line.startswith((b"PTTYPE=", b"PART_ENTRY_")) for line in probe)):
            raise ValueError("the CRI disk must already contain a whole-device ext4 filesystem")
    finally:
        os.close(fd)


def unit_files():
    dependency = f"[Unit]\nBindsTo={MOUNT_UNIT}\nAfter={MOUNT_UNIT}\n"
    return {
        UNITS / ADMIT_UNIT: f"""\
[Unit]
DefaultDependencies=no
Requires={DEVICE_UNIT}
After={DEVICE_UNIT}
RequiresMountsFor=/usr /var/log

[Service]
Type=oneshot
ExecStart=/usr/bin/python3 -IB {GUARD} --admit
TimeoutStartSec=15s
""",
        UNITS / MOUNT_UNIT: f"""\
[Unit]
Requires={ADMIT_UNIT}
After={ADMIT_UNIT}

[Mount]
What={BY_ID}
Where={TARGET}
Type=ext4
Options=rw,nosuid,nodev,noexec,private
DirectoryMode=0755
""",
        **{UNITS / f"k0s{role}.service.d/20-bedrock-sqlite-cri-mount.conf": dependency
           for role in ("controller", "worker")},
    }


def install():
    from release_smoke_sqlite_serial_guest import validate_fresh_log_mount

    admit()
    files = {GUARD: Path(__file__).read_text(), **unit_files()}
    for path, content in files.items():
        path.parent.mkdir(mode=0o755, exist_ok=True)
        if path.parent.resolve(strict=True) != path.parent:
            raise ValueError("SQLite CRI mount unit path is not canonical")
        with path.open("x", encoding="ascii") as output:
            output.write(content)
    for args in (("daemon-reload",), ("start", MOUNT_UNIT)):
        subprocess.run(("/usr/bin/systemctl", *args), check=True, timeout=120)

    device = os.open(BY_ID, os.O_PATH)
    try:
        directory = os.open(TARGET, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            validate_fresh_log_mount(directory, device, TARGET)
        finally:
            os.close(directory)
    finally:
        os.close(device)


if __name__ == "__main__":
    if os.geteuid() != 0:
        sys.exit("SQLite CRI mount setup requires guest root")
    if sys.argv[1:] == ["--admit"]:
        admit()
    elif len(sys.argv) == 1:
        install()
    else:
        sys.exit("unsupported SQLite CRI mount operation")
