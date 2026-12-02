"""Admit and mount the prepared CRI log disk inside the owned fresh smoke guest."""

import os
import re
import stat
import subprocess
import sys
from contextlib import contextmanager
from pathlib import Path
from tempfile import mkdtemp
from typing import NamedTuple

from release_smoke_sqlite_serial_guest import LOG_ANCHOR_SOURCE, _mount as mount_id


SERIAL = "bedrock-sqlite-cri"
DEV = Path("/dev")
BY_ID = DEV / "disk/by-id" / f"virtio-{SERIAL}"
SYS_BLOCK = Path("/sys/class/block")
VIRTIO_DRIVER = Path("/sys/bus/virtio/drivers/virtio_blk")
MOUNTINFO = Path("/proc/self/mountinfo")
TARGET = Path("/var/log/pods")
UNITS = Path("/etc/systemd/system")
GUARD = Path("/etc/bedrock-smoke/sqlite-log-mount.py")
VALIDATOR = "release_smoke_sqlite_serial_guest.py"
MOUNT_UNIT = "var-log-pods.mount"
ADMIT_UNIT = "bedrock-sqlite-cri-admit.service"
DEVICE_UNIT = r"dev-disk-by\x2did-virtio\x2dbedrock\x2dsqlite\x2dcri.device"
MOUNT_OPTIONS = "nosuid,nodev,noexec"


class Mount(NamedTuple):
    id: str
    parent: str
    device: str
    root: bytes
    target: Path
    propagation: tuple[bytes, ...]
    filesystem: bytes
    source: bytes


def mount_table():
    mounts = {}
    for line in MOUNTINFO.read_bytes().splitlines():
        fields = line.split()
        separator = fields.index(b"-", 6)
        path = re.sub(rb"\\([0-7]{3})", lambda match: bytes((int(match[1], 8),)), fields[4])
        mount_id, parent, device = (part.decode("ascii") for part in fields[:3])
        entry = Mount(mount_id, parent, device, fields[3], Path(os.fsdecode(path)),
                      tuple(fields[6:separator]), fields[separator + 1], fields[separator + 2])
        if entry.id in mounts:
            raise ValueError("ambiguous SQLite CRI mount table")
        mounts[entry.id] = entry
    return mounts


def require_log_uuid(value):
    if not isinstance(value, str) or not re.fullmatch(
        r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}", value
    ):
        raise ValueError("the launcher must supply the dedicated CRI disk's canonical UUIDv4")


def serial(entry):
    try:
        return (entry / "serial").read_text().rstrip("\n")
    except FileNotFoundError:
        return None


def require_anchor():
    if TARGET.resolve() != TARGET or not TARGET.is_dir():
        raise ValueError("the launcher must provide a private SQLite CRI tmpfs anchor at /var/log/pods")
    fd = open_directory(TARGET)
    try:
        table = mount_table()
        anchor = table.get(mount_id(fd))
        if (anchor is None or anchor.target != TARGET or anchor.root != b"/" or anchor.filesystem != b"tmpfs"
                or anchor.source != LOG_ANCHOR_SOURCE or anchor.propagation):
            raise ValueError("the launcher must provide a private SQLite CRI tmpfs anchor at /var/log/pods")
        info = os.fstat(fd)
        if (info.st_uid != 0 or info.st_gid != 0 or info.st_mode != (stat.S_IFDIR | 0o700)
                or by_device(info.st_dev) != anchor.device
                or any(entry != anchor and (entry.target.is_relative_to(TARGET) or entry.device == anchor.device)
                       for entry in table.values()) or any(TARGET.iterdir())):
            raise ValueError("the SQLite CRI anchor must be root:root 0700, empty, unaliased and unshadowed")
        return anchor
    finally:
        os.close(fd)


def by_device(device):
    return f"{os.major(device)}:{os.minor(device)}"


def probe_block(fd, *args):
    return subprocess.check_output(
        (*args, f"/proc/self/fd/{fd}"), pass_fds=(fd,), timeout=10,
        env={"PATH": "/usr/sbin:/usr/bin", "LC_ALL": "C"},
    ).decode("ascii").splitlines()


@contextmanager
def admit(expected_uuid):
    require_log_uuid(expected_uuid)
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
    if not stat.S_ISBLK(disk.lstat().st_mode):
        raise ValueError("the CRI disk path is not a block device")
    fd = os.open(disk, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        if not stat.S_ISBLK(info.st_mode) or by_device(info.st_rdev) + "\n" != (entry / "dev").read_text():
            raise ValueError("the CRI disk differs from the kernel device with the required serial")
        # A block claim rejects devices in use across mount namespaces. Keep the
        # original descriptor after releasing the claim so no mount resolves by-id again.
        claim = os.open(f"/proc/self/fd/{fd}", os.O_RDONLY | os.O_NONBLOCK | os.O_EXCL)
        try:
            probe = probe_block(fd, "/usr/sbin/blkid", "-p", "-o", "export")
            if ("TYPE=ext4" not in probe or "USAGE=filesystem" not in probe
                    or any(line.startswith(("PTTYPE=", "PART_ENTRY_")) for line in probe)):
                raise ValueError("the CRI disk must already contain a whole-device ext4 filesystem")
            if [line for line in probe if line.startswith("UUID=")] != [f"UUID={expected_uuid}"]:
                raise ValueError("the CRI disk UUID differs from the launcher attachment pin")
            header = {name: value.strip() for name, _, value in
                      (line.partition(":") for line in probe_block(fd, "/usr/sbin/dumpe2fs", "-h"))}
            features = header.get("Filesystem features", "").split()
            if (header.get("Filesystem state") != "clean" or header.get("Mount count") != "0"
                    or header.get("Last mount time") != "n/a"
                    or not features or "needs_recovery" in features):
                raise ValueError("the CRI disk must be clean and never mounted")
        finally:
            os.close(claim)
        yield fd
    finally:
        os.close(fd)


def open_directory(path):
    return os.open(path, os.O_PATH | os.O_DIRECTORY | os.O_NOFOLLOW)


def device_source(fd):
    # Keep a process-specific source in mountinfo to distinguish a partial attach
    # by this guard from an unrelated mount of the same block device.
    return f"/proc/{os.getpid()}/fd/{fd}"


def attached_mount(target, directory, anchor, device):
    info = os.fstat(device)
    table = mount_table()
    if (table.get(anchor.id) != anchor or target.resolve(strict=True) != target
            or any(entry != anchor and entry.device == anchor.device for entry in table.values())):
        raise ValueError("the SQLite CRI private anchor or target changed")
    targets = [entry for entry in table.values() if entry != anchor and entry.target.is_relative_to(target)]
    devices = [entry for entry in table.values() if entry.device == by_device(info.st_rdev)]
    fd = open_directory(target)
    try:
        visible = mount_id(fd)
        if not targets and not devices and visible == anchor.id and os.path.samestat(os.fstat(fd), os.fstat(directory)):
            return None
        if targets == devices and len(targets) == 1:
            entry = targets[0]
            if (entry.id == visible and entry.parent == anchor.id and entry.target == target and entry.root == b"/"
                    and entry.filesystem == b"ext4" and entry.source == os.fsencode(device_source(device))
                    and not entry.propagation and os.fstat(fd).st_dev == info.st_rdev):
                return entry
        raise ValueError("cannot prove ownership of the SQLite CRI mount at its target")
    finally:
        os.close(fd)


def mount_device(fd, directory, options):
    subprocess.run(
        ("/usr/bin/mount", "--no-canonicalize", "--internal-only", "-t", "ext4",
         "-o", f"{options},{MOUNT_OPTIONS}", device_source(fd), f"/proc/self/fd/{directory}"),
        pass_fds=(fd, directory), check=True, timeout=30,
    )


def unmount(target):
    subprocess.run(("/usr/bin/umount", "--no-canonicalize", "--internal-only", "--", target), check=True, timeout=30)


def unwind(target, directory, anchor, device, expected):
    observed = attached_mount(target, directory, anchor, device)
    if expected is not None and expected != observed:
        raise ValueError("the observed SQLite CRI attachment changed before cleanup")
    if observed is not None:
        unmount(target)
        if attached_mount(target, directory, anchor, device) is not None:
            raise ValueError("the owned SQLite CRI mount did not detach")


def check_mount(target, device, *, read_only=False, anchor_id=None):
    from release_smoke_sqlite_serial_guest import validate_fresh_log_mount

    directory = os.open(target, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        validate_fresh_log_mount(directory, device, target, read_only=read_only, anchor_id=anchor_id)
    finally:
        os.close(directory)


def attach(target, device, anchor, *, read_only=False):
    directory = open_directory(target)
    try:
        if mount_id(directory) != anchor.id:
            raise ValueError("the SQLite CRI mount target is outside its private anchor")
        if attached_mount(target, directory, anchor, device) is not None:
            raise ValueError("the SQLite CRI mount target was already attached")
        observed = None
        try:
            mount_device(device, directory, "ro,noload" if read_only else "rw")
            observed = attached_mount(target, directory, anchor, device)
            if observed is None:
                raise ValueError("the SQLite CRI mount did not attach")
            check_mount(target, device, read_only=read_only, anchor_id=None if read_only else anchor.id)
        except BaseException as error:
            try:
                unwind(target, directory, anchor, device, observed)
            except BaseException as cleanup:
                error.add_note(f"SQLite CRI mount cleanup unconfirmed: {cleanup}")
            raise
        if read_only:
            unwind(target, directory, anchor, device, observed)
    finally:
        os.close(directory)


def require_service_namespace():
    if not os.path.samestat(os.stat("/proc/self/ns/mnt"), os.stat("/proc/1/ns/mnt")):
        raise ValueError("SQLite CRI mounts require the guest systemd mount namespace")


def provision(expected_uuid):
    require_service_namespace()
    anchor = require_anchor()
    with admit(expected_uuid) as device:
        temp = Path(mkdtemp(prefix="inspect-", dir=TARGET))
        try:
            attach(temp, device, anchor, read_only=True)
        except BaseException as error:
            try:
                temp.rmdir()
            except OSError as cleanup:
                error.add_note(f"SQLite CRI inspection directory retained: {cleanup}")
            raise
        temp.rmdir()

        if require_anchor() != anchor:
            raise ValueError("the SQLite CRI private anchor changed before final attachment")
        attach(TARGET, device, anchor)


def unit_files(expected_uuid):
    require_log_uuid(expected_uuid)
    # systemd observes the mount established by the guard. There is deliberately
    # no static mount fragment which could reopen a device by name.
    dependency = f"[Unit]\nBindsTo={ADMIT_UNIT} {MOUNT_UNIT}\nAfter={ADMIT_UNIT} {MOUNT_UNIT}\n"
    return {
        UNITS / ADMIT_UNIT: f"""\
[Unit]
Requires={DEVICE_UNIT}
After={DEVICE_UNIT}
RequiresMountsFor=/usr /var/log

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/python3 -BEsS {GUARD} --mount {expected_uuid}
TimeoutStartSec=180s
""",
        **{UNITS / f"k0s{role}.service.d/20-bedrock-sqlite-cri-mount.conf": dependency
           for role in ("controller", "worker")},
    }


def secure_directory(path, *, mode=None):
    for ancestor in (*reversed(path.parents), path):
        info = ancestor.lstat()
        if (not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_gid != 0
                or info.st_mode & 0o022):
            raise ValueError(f"unsafe SQLite CRI guard directory: {ancestor}")
    if mode is not None and stat.S_IMODE(info.st_mode) != mode:
        raise ValueError(f"unsafe SQLite CRI guard directory mode: {path}")


def install(expected_uuid):
    units = unit_files(expected_uuid)
    secure_directory(GUARD.parent.parent)
    if not os.path.lexists(GUARD.parent):
        GUARD.parent.mkdir(mode=0o700)
    secure_directory(GUARD.parent, mode=0o700)
    source = Path(__file__)
    files = {GUARD: source.read_text(), GUARD.with_name(VALIDATOR): source.with_name(VALIDATOR).read_text(), **units}
    for path in files:
        secure_directory(path.parent.parent)
        if not os.path.lexists(path.parent):
            path.parent.mkdir(mode=0o700)
        secure_directory(path.parent)
        if os.path.lexists(path):
            raise ValueError(f"SQLite CRI guard file already exists: {path}")
    for path, content in files.items():
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "w", encoding="ascii") as output:
            os.fchown(output.fileno(), 0, 0)
            os.fchmod(output.fileno(), 0o600)
            output.write(content)
    subprocess.run(("/usr/bin/systemctl", "daemon-reload"), check=True, timeout=30)
    fragment = subprocess.check_output(
        ("/usr/bin/systemctl", "show", "--property=FragmentPath", "--value", MOUNT_UNIT), timeout=30,
    )
    if fragment.strip():
        raise ValueError("the SQLite CRI mount must not have a static systemd fragment")
    subprocess.run(("/usr/bin/systemctl", "start", ADMIT_UNIT), check=True, timeout=250)


if __name__ == "__main__":
    if os.geteuid() != 0:
        sys.exit("SQLite CRI mount setup requires guest root")
    if len(sys.argv) == 3 and sys.argv[1] == "--mount":
        secure_directory(GUARD.parent, mode=0o700)
        provision(sys.argv[2])
    elif len(sys.argv) == 2:
        install(sys.argv[1])
    else:
        sys.exit("unsupported SQLite CRI mount operation")
