"""Verify and run the SQLite runtime sampler inside the owned guest."""

import fcntl
import hashlib
import os
import stat
import subprocess
import sys
import tempfile
from pathlib import Path


SAMPLER = "e2e-upgrade-exact-guest.sh"
MOUNTINFO = Path("/proc/self/mountinfo")
OPEN_FILE = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK


def input_mount(inputs, mountinfo):
    rows = [line.split() for line in mountinfo.splitlines()]
    matches = [row for row in rows if row[4] == inputs]
    if len(matches) != 1:
        raise ValueError("SQLite input mount is absent or overmounted")
    (mount,) = matches
    kind, source = mount[mount.index("-", 6) + 1:][:2]
    aliases = [row for row in rows
               if row[2] == mount[2] or row[row.index("-", 6) + 1:][:2] == ["9p", "brinputs"]]
    if (mount[3] != "/" or kind != "9p" or source != "brinputs" or "ro" not in mount[5].split(",")
            or any(row[4].startswith(inputs + "/") for row in rows)
            or aliases != [mount]):
        raise ValueError("SQLite inputs require one read-only 9p mount without aliases or nested mounts")
    return mount[0]


def require_mount(fd, mount_id):
    info = Path(f"/proc/self/fdinfo/{fd}").read_text().splitlines()
    if [line.split()[1] for line in info if line.startswith("mnt_id:")] != [mount_id]:
        raise ValueError("SQLite input descriptor differs from the checked mount")


def pinned_member(directory, mount_id, name, pin, maximum):
    with os.fdopen(os.open(name, OPEN_FILE, dir_fd=directory), "rb") as stream:
        require_mount(stream.fileno(), mount_id)
        info = os.fstat(stream.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or not 0 < info.st_size <= maximum:
            raise ValueError("SQLite runtime input is not a bounded regular file")
        raw = stream.read(maximum + 1)
        if len(raw) != info.st_size or hashlib.sha256(raw).hexdigest() != pin:
            raise ValueError("SQLite runtime input differs from its approval pin")
        return raw


def run(inputs, phase, frame_pin, sampler_pin):
    if phase not in ("deployed", "restored") or str(Path(inputs).resolve(strict=True)) != inputs:
        raise ValueError("SQLite phase or input path is invalid")
    mount_id = input_mount(inputs, MOUNTINFO.read_text())
    frame_name = f"core-runtime-inputs-{phase}.json"
    directory = os.open(inputs, OPEN_FILE | os.O_DIRECTORY)
    try:
        require_mount(directory, mount_id)
        sampler = pinned_member(directory, mount_id, SAMPLER, sampler_pin, 64 * 1024)
        frame = pinned_member(directory, mount_id, frame_name, frame_pin, 4096)
        if input_mount(inputs, MOUNTINFO.read_text()) != mount_id:
            raise ValueError("SQLite input mount changed during verification")
    finally:
        os.close(directory)

    # Bash reads only the sealed copy. Path changes cannot replace it after the check.
    fd = os.memfd_create("sqlite-runtime", os.MFD_CLOEXEC | os.MFD_ALLOW_SEALING)
    try:
        if os.write(fd, sampler) != len(sampler):
            raise OSError("short SQLite sampler write")
        fcntl.fcntl(fd, fcntl.F_ADD_SEALS,
                    fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL)
        os.lseek(fd, 0, os.SEEK_SET)
        with tempfile.TemporaryDirectory(prefix="bedrock-sqlite-runtime.", dir="/run") as tmp:
            path = Path(tmp) / frame_name
            with path.open("xb") as output:
                output.write(frame)
            path.chmod(0o400)
            return subprocess.run(
                ("/bin/bash", f"/proc/self/fd/{fd}", "--fresh-runtime", tmp, phase, frame_pin),
                stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, pass_fds=(fd,),
            ).returncode
    finally:
        os.close(fd)


if __name__ == "__main__":
    os.umask(0o077)
    try:
        raise SystemExit(run(*sys.argv[1:]))
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        raise SystemExit(f"SQLite runtime verification failed: {error}") from None
