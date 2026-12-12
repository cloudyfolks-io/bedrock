"""Pinned, single-guest QEMU backend for the offline desktop launcher."""

import hashlib
import json
import os
import re
import shlex
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
import zipfile
from pathlib import Path

from release_smoke_qemu_image import check_image
from release_smoke_qemu_seed import make_seed
from release_smoke_sqlite_runtime_guest import CUSTODY_RECEIPTS, CUSTODY_SECONDS, REQUEST_LIMIT, encoded_bytes


SCHEMA = "bedrock-offline-single-qemu-guest/v3"
IMAGE_POLICY = "pinned-format-no-backing-or-external-data"
PROGRAMS = ("qemu", "qemu-img", "ssh", "ssh-keygen", "nc", "xorriso")
TOOLS = (*PROGRAMS, "loader", "firmware-code", "firmware-vars", "libslirp")
EXT4_TOOL = "mkfs.ext4"
EXT4_CONFIG = Path("/etc/mke2fs.conf")
SQLITE_CRI_SERIAL = "bedrock-sqlite-cri"
SQLITE_CRI_GIB = 8
SQLITE_CRI_UUID_FILE = "sqlite-cri-disk.json"
SQLITE_CRI_UUID = r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}"
MACHINE = "pc-q35-10.2"
MAC = "52:54:00:12:34:56"
PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
LIMIT = 65536
SQLITE_RUNTIME_GUEST = "release_smoke_sqlite_runtime_guest.py"
GIB = 1024**3
RUNTIME_DIRS = tuple(Path(path) for path in ("/usr", "/etc", "/lib", "/lib64", "/bin", "/sbin"))


def sqlite_cri_manifest(guest, uuid):
    return {"guest": guest, "disk": f"sqlite-cri-{guest[3:]}", "serial": SQLITE_CRI_SERIAL, "filesystem_uuid": uuid}


def unique(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("duplicate fixture JSON field")
    return result


def json_object(raw, fields):
    if not 0 < len(raw) <= LIMIT:
        raise ValueError("fixture record size is invalid")
    value = json.loads(raw, object_pairs_hook=unique)
    if type(value) is not dict or value.keys() != set(fields):
        raise ValueError("fixture record fields differ from the contract")
    return value


def canonical(path):
    if not re.fullmatch(r"/[a-zA-Z0-9_./-]+", str(path)) or path.resolve() != path:
        raise ValueError("fixture requires an absolute canonical path without QEMU delimiters")
    return path


def private_dir(path):
    info = canonical(path).lstat()
    if not stat.S_ISDIR(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o700 or info.st_uid != os.getuid():
        raise ValueError("fixture directory must be private and owned")
    return path


def owned_disk_file(path):
    info = path.lstat()
    if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid()
            or stat.S_IMODE(info.st_mode) != 0o600):
        raise ValueError("fixture disk image must be an owned private regular file")
    return info


def check_fresh_ext4(path, info, uuid):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        if not os.path.samestat(info, os.fstat(stream.fileno())):
            raise ValueError("fixture SQLite disk changed before verification")
        stream.seek(1024)
        superblock = stream.read(1024)
    if (superblock[0x38:0x3c] != b"\x53\xef\x01\x00"  # ext magic, clean filesystem
            or superblock[0x2c:0x30] != bytes(4) or superblock[0x34:0x36] != bytes(2)  # mount time/count
            or not int.from_bytes(superblock[0x5c:0x60], "little") & 0x4  # journal
            or not int.from_bytes(superblock[0x60:0x64], "little") & 0x40  # extents
            or superblock[0x68:0x78] != bytes.fromhex(uuid.replace("-", ""))):
        raise ValueError("fixture SQLite disk is not fresh ext4 with the approved filesystem UUID")


def private_record(path, fields):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        info = os.fstat(stream.fileno())
        if (not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid()
                or info.st_mode & 0o077):
            raise ValueError("fixture record must be an owned private file")
        return json_object(stream.read(LIMIT + 1), fields)


def protected_unit(profile):
    unit = profile["launcher_unit"]
    own = Path("/proc/self/cgroup").read_text().strip()
    if not re.fullmatch(r"[a-zA-Z0-9_.-]+[.]service", unit) or not own.startswith("0::/"):
        raise ValueError("fixture requires its approved systemd cgroup on cgroup v2")
    scope = canonical(Path("/sys/fs/cgroup") / own[4:])
    if scope != Path("/sys/fs/cgroup/system.slice") / unit or not scope.is_dir():
        raise ValueError("fixture process is outside its approved launcher cgroup")
    mounts = [line.split() for line in Path("/proc/self/mountinfo").read_text().splitlines()]
    kinds = [parts[parts.index("-", 6) + 1] for parts in mounts if parts[4] == "/sys/fs/cgroup"]
    if kinds != ["cgroup2"]:
        raise ValueError("fixture requires the unified kernel cgroup filesystem")
    return scope


def require_private_network(profile):
    approved_host = profile["host_netns_inode"]
    if (type(approved_host) is not int or approved_host <= 0
            or Path("/proc/self/ns/net").stat().st_ino == approved_host
            or [name for _, name in socket.if_nameindex()] != ["lo"]):
        raise ValueError("fixture requires an isolated loopback-only host network namespace")
    status = dict(line.split(":\t", 1) for line in Path("/proc/self/status").read_text().splitlines() if ":\t" in line)
    if status["NoNewPrivs"] != "1" or any(int(status[key], 16) for key in ("CapEff", "CapAmb")):
        raise ValueError("fixture requires no-new-privileges and no host capabilities")


def pinned_file(pin, *, executable):
    if type(pin) is not dict or pin.keys() != {"path", "sha256"}:
        raise ValueError("invalid fixture tool pin")
    path = canonical(Path(pin["path"]))
    if not os.statvfs(path).f_flag & os.ST_RDONLY:
        raise ValueError("fixture tools and libraries require the protected immutable runtime")
    if not any(path.is_relative_to(root) for root in RUNTIME_DIRS):
        raise ValueError("fixture tool is outside the immutable runtime directories")
    for parent in path.parents:
        info = parent.stat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022:
            raise ValueError("fixture tool and runtime paths must have root-controlled parents")
    expected = path.lstat()
    if (not stat.S_ISREG(expected.st_mode) or expected.st_uid != 0 or expected.st_mode & 0o022
            or (executable and not expected.st_mode & 0o111)):
        raise ValueError("fixture tool or firmware must be root-controlled")
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        if not os.path.samestat(expected, os.fstat(stream.fileno())):
            raise ValueError("fixture tool or runtime changed before verification")
        if hashlib.file_digest(stream, "sha256").hexdigest() != pin["sha256"]:
            raise ValueError(f"fixture tool or runtime digest mismatch: {path}")
    return path


def pinned_tool(pins, name):
    return pinned_file(pins[name], executable=name not in ("firmware-code", "firmware-vars", "libslirp"))


def resolved_libraries(loader, program):
    output = subprocess.check_output([str(loader), "--list", str(program)], stdin=subprocess.DEVNULL,
                                     env={"PATH": "/usr/bin:/bin", "LC_ALL": "C"}, timeout=8)
    if not 0 < len(output) <= LIMIT:
        raise ValueError("fixture loader returned a missing or oversized dependency list")
    dependencies = set()
    for line in output.decode("ascii").splitlines():
        line = line.strip()
        if re.fullmatch(r"linux-vdso[.]so[.]1 \(0x[0-9a-f]+\)", line):
            continue
        match = re.fullmatch(r"(?:\S+ => )?(/\S+) \(0x[0-9a-f]+\)", line)
        if match is None:
            raise ValueError("fixture loader reported a missing or unsupported dependency")
        dependencies.add(Path(match[1]).resolve(strict=True))
    return dependencies


def check_runtime_mounts(mountinfo):
    for line in mountinfo.splitlines():
        fields = line.split()
        if (any(Path(fields[4]).is_relative_to(root) for root in RUNTIME_DIRS)
                and "ro" not in fields[5].split(",")):
            raise ValueError("fixture runtime has a writable library or configuration submount")


def required_runtime_files():
    if not all(os.statvfs(path).f_flag & os.ST_RDONLY for path in ("/", "/etc")):
        raise ValueError("fixture requires the same immutable runtime root for tools and loader configuration")
    check_runtime_mounts(Path("/proc/self/mountinfo").read_text())
    if os.path.lexists("/etc/ld.so.preload"):
        raise ValueError("fixture does not allow system loader preloads")
    interpreters = {"python": Path(sys.executable).resolve(strict=True), "shell": Path("/bin/sh").resolve(strict=True)}
    required = set(interpreters.values())
    cache = Path("/etc/ld.so.cache")
    if os.path.lexists(cache):
        required.add(cache.resolve(strict=True))
    return interpreters, required


def check_runtime(profile):
    interpreters, required = required_runtime_files()
    if not isinstance(profile["runtime"], list) or not profile["runtime"]:
        raise ValueError("independently pinned fixture runtime dependencies are required")
    programs = PROGRAMS
    names = TOOLS
    if EXT4_TOOL in profile["tools"]:
        programs = (*programs, EXT4_TOOL)
        names = (*names, EXT4_TOOL)
        required.add(EXT4_CONFIG)
    tools = {name: pinned_tool(profile["tools"], name) for name in names}
    approved = {pinned_file(pin, executable=False) for pin in profile["runtime"]} | set(tools.values())
    if not required <= approved:
        raise ValueError("fixture interpreter, shell or loader cache is outside the approved runtime closure")
    executables = {name: tools[name] for name in programs} | interpreters
    for name, program in executables.items():
        resolved = resolved_libraries(tools["loader"], program)
        if not resolved <= approved or tools["loader"] not in resolved:
            raise ValueError(f"fixture executable resolved outside the approved runtime closure: {name}")
        if name == "qemu" and tools["libslirp"] not in resolved:
            raise ValueError("QEMU did not resolve the approved libslirp")
    return tools


def preflight(profile):
    scope = protected_unit(profile)
    require_private_network(profile)
    if not os.access(scope, os.W_OK | os.X_OK) or not os.access(scope / "cgroup.procs", os.W_OK):
        raise ValueError("fixture launcher needs an approved delegated cgroup")
    check_runtime(profile)
    return {"profile": SCHEMA, "network": "private-loopback-restricted-user"}


def qemu_args(qemu, home, guest, inputs, firmware, osd, sqlite_cri=None):
    instance = home / guest
    control = home / ".runner"
    argv = [
        str(qemu), "-nodefaults", "-no-user-config", "-display", "none", "-serial", "none",
        "-monitor", "none", "-parallel", "none", "-machine", f"{MACHINE},accel=kvm", "-cpu", "host",
        "-smp", "24", "-m", "32G", "-name", guest, "-daemonize", "-pidfile", str(instance / "qemu.pid"),
        "-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
        "-drive", f"if=pflash,unit=0,format=raw,readonly=on,file={firmware}",
        "-drive", f"if=pflash,unit=1,format=raw,file={instance / 'vars.fd'}",
        "-drive", f"if=none,id=root,format=qcow2,file={instance / 'root.qcow2'}",
        "-device", "virtio-blk-pci,drive=root,bootindex=1,romfile=",
        "-netdev", f"user,id=control,restrict=on,ipv6=off,hostfwd=unix:{control / 'ssh.sock'}-10.0.2.15:22",
        "-device", f"virtio-net-pci,netdev=control,mac={MAC},romfile=",
        "-virtfs", f"local,path={inputs},mount_tag=brinputs,security_model=mapped-xattr,readonly=on",
        "-drive", f"if=none,id=seed,format=raw,readonly=on,file={control / 'seed.iso'}",
        "-device", "ide-cd,drive=seed,bus=ide.0",
        "-no-shutdown",
    ]
    if osd is not None:
        argv.extend(("-drive", f"if=none,id=osd,format=raw,file={home / '_disks' / osd / 'data.raw'}",
                     "-device", "virtio-blk-pci,drive=osd,romfile="))
    if sqlite_cri is not None:
        disk = home / "_disks" / sqlite_cri / "data.raw"
        argv.extend(("-drive", f"if=none,id=sqlite-cri,format=raw,file={disk}",
                     "-device", f"virtio-blk-pci,drive=sqlite-cri,serial={SQLITE_CRI_SERIAL},romfile="))
    return argv


def ssh_args(ssh, nc, control, endpoint, argv):
    return [
        str(ssh), "-F", "/dev/null", "-T", "-n", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3",
        "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "ClearAllForwardings=yes",
        "-o", "ForwardAgent=no", "-o", "StrictHostKeyChecking=yes", "-o", "HostKeyAlias=bedrock-smoke",
        "-o", f"UserKnownHostsFile={control / 'known-hosts'}", "-o", "GlobalKnownHostsFile=/dev/null",
        "-o", "UpdateHostKeys=no", "-i", str(control / "client"),
        "-o", "ProxyCommand=" + shlex.join((str(nc), "-U", str(endpoint))),
        "bedrock-smoke@bedrock-smoke", "cd / && exec " + shlex.join(argv),
    ]


class Fixture:
    def __init__(self, home, profile):
        self.home = private_dir(home)
        tag = re.fullmatch(r"brup\.([0-9a-f]{16})", home.name)
        if home.parent != Path("/var/tmp") or tag is None or os.getuid() == 0 or os.getuid() != os.geteuid():
            raise ValueError("fixture requires a generated unprivileged private home")
        self.guest = f"br-{tag[1]}"
        self.osd = f"osd-{tag[1]}"
        self.sqlite_cri = f"sqlite-cri-{tag[1]}"
        self.control = private_dir(home / ".runner")
        self.instance = home / self.guest
        self.disk_root = home / "_disks"
        self.pidfile = self.instance / "qemu.pid"
        self.endpoint = self.control / "ssh.sock"
        self.profile = profile
        self.tools = profile["tools"]
        self.scope = protected_unit(profile) / self.guest

    def request(self, path):
        if path != self.control / "guest.json":
            raise ValueError("fixture request is outside its admitted control directory")
        req = private_record(path, (
            "schema", "guest", "vmType", "arch", "images", "cpus", "memory", "disk", "mounts", "containerd",
            "additionalDisks", "isolation", "image_policy", "fixture_log_limit_bytes", "fixture_contract_sha256",
        ))
        images, mounts, disks = (req[key] for key in ("images", "mounts", "additionalDisks"))
        osd = {"name": self.osd, "format": False}
        sqlite_uuid = None
        if type(disks) is list and len(disks) == 2 and type(disks[1]) is dict:
            sqlite_uuid = disks[1].get("filesystem_uuid")
        sqlite_cri = {"name": self.sqlite_cri, "format": False, "serial": SQLITE_CRI_SERIAL,
                      "filesystem_uuid": sqlite_uuid}
        if (not isinstance(images, list) or len(images) != 1 or not isinstance(mounts, list) or len(mounts) != 1
                or disks not in ([], [osd], [osd, sqlite_cri])
                or (len(disks) == 2 and (EXT4_TOOL not in self.tools or type(sqlite_uuid) is not str
                                        or not re.fullmatch(SQLITE_CRI_UUID, sqlite_uuid)))):
            raise ValueError("fixture requires one base, one input mount, and an approved owned disk layout")
        image, mount = images[0], mounts[0]
        if (type(image) is not dict or image.keys() != {"location", "arch", "digest", "format"}
                or type(mount) is not dict or mount.keys() != {"location", "mountPoint", "writable"}):
            raise ValueError("fixture base image or mount fields differ from the contract")
        expected = {
            "schema": SCHEMA, "guest": self.guest, "vmType": "qemu", "arch": "x86_64", "cpus": 24,
            "memory": "32GiB", "disk": "175GiB" if disks else "160GiB",
            "containerd": {"system": False, "user": False}, "isolation": "isolated-control-only",
            "image_policy": IMAGE_POLICY, "fixture_log_limit_bytes": 64 * 1024**2,
        }
        if (any(type(req[key]) is not type(value) or req[key] != value for key, value in expected.items())
                or any(value is not False for value in req["containerd"].values())
                or any(disk["format"] is not False for disk in disks)
                or not re.fullmatch(r"[0-9a-f]{64}", req["fixture_contract_sha256"])
                or image["arch"] != "x86_64" or image["format"] not in ("raw", "qcow2")
                or not re.fullmatch(r"sha256:[0-9a-f]{64}", image["digest"])
                or mount["writable"] is not False or mount["location"] != mount["mountPoint"]):
            raise ValueError("fixture request differs from the approved single-guest profile")
        inputs = private_dir(Path(mount["location"]))
        base = canonical(Path(image["location"]))
        if (inputs.is_relative_to(self.home) or self.home.is_relative_to(inputs)
                or base.is_relative_to(self.home) or base.is_relative_to(inputs)):
            raise ValueError("fixture inputs and base must be separate from owned runtime state")
        manifest_path = inputs / SQLITE_CRI_UUID_FILE
        if sqlite_uuid is not None:
            expected_manifest = sqlite_cri_manifest(self.guest, sqlite_uuid)
            if (not os.statvfs(inputs).f_flag & os.ST_RDONLY
                    or private_record(manifest_path, expected_manifest) != expected_manifest):
                raise ValueError("fixture SQLite disk differs from its sealed launch data")
        elif os.path.lexists(manifest_path):
            raise ValueError("unallocated SQLite CRI disk manifest")
        return base, image["format"], image["digest"][7:], inputs, self.osd if disks else None, sqlite_uuid

    def owned_pids(self):
        if not os.path.lexists(self.scope):
            return []
        self.check_scope()
        return [int(line) for line in (self.scope / "cgroup.procs").read_text().splitlines()]

    def check_scope(self):
        info = self.scope.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
            raise ValueError("fixture cgroup is not independently owned")
        identity = private_record(self.control / "cgroup.json", ("device", "inode"))
        if identity != {"device": info.st_dev, "inode": info.st_ino}:
            raise ValueError("fixture cgroup differs from its owned identity")

    def create_scope(self):
        pin = self.control / "cgroup.json"
        if os.path.lexists(pin):
            raise ValueError("fixture cgroup ownership has already been recorded")
        self.scope.mkdir()
        info = self.scope.lstat()
        with tempfile.NamedTemporaryFile(dir=self.control, delete=False) as output:
            temp = Path(output.name)
            try:
                output.write(json.dumps({"device": info.st_dev, "inode": info.st_ino}).encode())
                output.flush()
                os.fsync(output.fileno())
                os.replace(temp, pin)
            finally:
                temp.unlink(missing_ok=True)
        self.check_scope()

    def scope_populated(self):
        if not os.path.lexists(self.scope):
            return False
        self.check_scope()
        events = dict(line.split() for line in (self.scope / "cgroup.events").read_text().splitlines())
        if events["populated"] not in ("0", "1"):
            raise ValueError("fixture cgroup population is unconfirmed")
        return events["populated"] == "1"

    def enter_scope(self):
        # The fixture is single-threaded. Enter before exec, including before QEMU forks.
        (self.scope / "cgroup.procs").write_text(str(os.getpid()))

    def disk_create(self, name):
        if os.path.lexists(self.instance) or os.path.lexists(self.scope):
            raise ValueError("disk creation requires an unused guest scope")
        sqlite_cri = name == self.sqlite_cri
        if sqlite_cri:
            sqlite_uuid = self.request(self.control / "guest.json")[-1]
            if sqlite_uuid is None:
                raise ValueError("fixture SQLite disk requires an exact approved request")
            formatter = check_runtime(self.profile)[EXT4_TOOL]
        self.disk_root.mkdir(mode=0o700, exist_ok=True)
        private_dir(self.disk_root)
        disk = self.disk_root / name
        disk.mkdir(mode=0o700)
        pending = disk / "data.pending"
        fd = os.open(pending, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        try:
            os.ftruncate(fd, (SQLITE_CRI_GIB if sqlite_cri else 60) * GIB)
            if sqlite_cri:
                # Only format the just-created inode. Never open a host device by name.
                subprocess.run(
                    (str(formatter), "-q", "-t", "ext4", "-F", "-O", "has_journal,extent", "-U", sqlite_uuid,
                     "-E", "nodiscard,root_owner=0:0,root_perms=0755", f"/proc/self/fd/{fd}"),
                    env={"PATH": "/usr/bin:/bin", "LC_ALL": "C", "MKE2FS_CONFIG": str(EXT4_CONFIG)},
                    pass_fds=(fd,), stdin=subprocess.DEVNULL, check=True, timeout=60,
                )
                os.fsync(fd)
        finally:
            os.close(fd)
        # A failed or interrupted preparation must never be attached.
        pending.rename(disk / "data.raw")

    def disk_list(self):
        if not os.path.lexists(self.disk_root):
            return []
        entries = sorted(private_dir(self.disk_root).iterdir())
        if any(path.name not in (self.osd, self.sqlite_cri) for path in entries):
            raise ValueError("unexpected fixture disk inventory")
        return [private_dir(path).name for path in entries]

    def disk_delete(self, name):
        if os.path.lexists(self.instance) or os.path.lexists(self.scope):
            raise ValueError("guest absence is required before deleting its disks")
        if name in self.disk_list():
            disk = self.disk_root / name
            entries = tuple(disk.iterdir())
            if len(entries) > 1 or any(path.name not in ("data.pending", "data.raw") for path in entries):
                raise ValueError("unexpected files in the owned fixture disk")
            for path in entries:
                owned_disk_file(path)
                path.unlink()
            disk.rmdir()

    def start(self, path):
        require_private_network(self.profile)
        base, fmt, digest, inputs, osd, sqlite_uuid = self.request(path)
        if not all(os.statvfs(item).f_flag & os.ST_RDONLY for item in (inputs, base)):
            raise ValueError("QEMU base and input export require read-only host views")
        check_image(base, fmt, digest)
        tools = check_runtime(self.profile)
        sqlite_cri = self.sqlite_cri if sqlite_uuid is not None else None
        disks = {name: size for name, size in ((osd, 60), (sqlite_cri, SQLITE_CRI_GIB)) if name is not None}
        if self.disk_list() != sorted(disks):
            raise ValueError("fixture disk inventory differs from the approved request")
        for name, size in disks.items():
            raw = self.disk_root / name / "data.raw"
            info = owned_disk_file(raw)
            if set(raw.parent.iterdir()) != {raw} or info.st_size != size * GIB:
                raise ValueError(f"fixture disk is unprepared or differs from its owned image: {name}")
            if name == sqlite_cri:
                check_fresh_ext4(raw, info, sqlite_uuid)
        self.create_scope()
        self.instance.mkdir(mode=0o700)
        shutil.copyfile(tools["firmware-vars"], self.instance / "vars.fd")
        subprocess.run([
            str(tools["qemu-img"]), "create", "-f", "qcow2", "-F", fmt, "-b", str(base),
            str(self.instance / "root.qcow2"), "175G" if osd else "160G",
        ], check=True, stdin=subprocess.DEVNULL, timeout=60)
        make_seed(self.control, inputs, self.guest, ssh_keygen=tools["ssh-keygen"], iso_tool=tools["xorriso"])
        qemu = tools["qemu"]
        require_private_network(self.profile)
        subprocess.run(qemu_args(qemu, self.home, self.guest, inputs, tools["firmware-code"], osd, sqlite_cri),
                       stdin=subprocess.DEVNULL, check=True, timeout=60, preexec_fn=self.enter_scope)
        self.wait_ready(qemu, tools["ssh"], tools["nc"], inputs)

    def require_owned_qemu(self, qemu):
        pids = self.owned_pids()
        if len(pids) != 1 or not os.path.samestat(Path(f"/proc/{pids[0]}/exe").stat(), qemu.stat()):
            raise ValueError("fixture requires its exact live owned QEMU process")

    def check_endpoint(self):
        info = self.endpoint.lstat()
        if not stat.S_ISSOCK(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise ValueError("fixture SSH endpoint must be a private owned Unix socket")

    def wait_ready(self, qemu, ssh, nc, inputs):
        deadline = time.monotonic() + 540
        self.check_endpoint()
        probe = (
            "sudo", "-n", "/bin/sh", "-ec",
            "cloud-init status --wait >/dev/null; test -c /dev/kvm; "
            'set -- $(findmnt -nr -o FSTYPE,SOURCE,OPTIONS --mountpoint "$1"); '
            'test "$#" -eq 3 && test "$1" = 9p && test "$2" = brinputs && '
            'case ",$3," in *,ro,*) exit 0;; esac; exit 1',
            "sh", str(inputs),
        )
        while time.monotonic() < deadline:
            self.require_owned_qemu(qemu)
            try:
                result = subprocess.run(ssh_args(ssh, nc, self.control, self.endpoint, probe), timeout=10,
                                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                if result.returncode == 0:
                    return
            except subprocess.TimeoutExpired:
                pass
            time.sleep(2)
        raise ValueError("owned QEMU did not prove private SSH and read-only guest inputs")

    def shell(self, argv):
        _, _, _, inputs, _, _ = self.request(self.control / "guest.json")
        if (argv[:5] != ["sudo", "/usr/bin/env", "-i", f"PATH={PATH}", "/bin/bash"]
                or len(argv) < 6 or not canonical(Path(argv[5])).is_relative_to(inputs)):
            raise ValueError("fixture shell requires an approved mounted script")
        return self.exec_guest(argv)

    def sqlite_custody(self, argv):
        if len(argv) != 5:
            raise ValueError("invalid SQLite custody capture arguments")
        phase, payload, manifest, migrate_pin, seconds = argv
        if (phase not in CUSTODY_RECEIPTS or not re.fullmatch(r"[0-9a-f]{64}", migrate_pin)
                or not re.fullmatch(r"[1-9][0-9]{0,3}", seconds) or int(seconds) > CUSTODY_SECONDS - 20):
            raise ValueError("invalid SQLite custody capture arguments")
        for frame in (payload, manifest):
            encoded_bytes(frame, REQUEST_LIMIT)
        return self.exec_sqlite(seconds, (phase, self.guest, str(self.home), payload, manifest, migrate_pin))

    def sqlite_runtime(self, argv):
        if len(argv) != 4:
            raise ValueError("invalid SQLite runtime capture arguments")
        phase, frame_pin, sampler_pin, seconds = argv
        if (phase not in ("deployed", "restored") or not re.fullmatch(r"[0-9a-f]{64}", frame_pin)
                or not re.fullmatch(r"[0-9a-f]{64}", sampler_pin)
                or not re.fullmatch(r"[1-9][0-9]{0,2}", seconds) or int(seconds) > 580):
            raise ValueError("invalid SQLite runtime capture arguments")
        return self.exec_sqlite(seconds, (phase, frame_pin, sampler_pin))

    def exec_sqlite(self, seconds, args):
        _, _, _, inputs, _, _ = self.request(self.control / "guest.json")
        # Bootstrap over the owned SSH channel, outside the mount it verifies.
        with zipfile.ZipFile(sys.argv[0]) as archive:
            program = archive.read(SQLITE_RUNTIME_GUEST).decode("utf-8")
        return self.exec_guest((
            "sudo", "/usr/bin/systemd-run", "--quiet", "--wait", "--pipe", "--collect",
            "--property=Type=exec",
            "--property=ExitType=cgroup", "--property=KillMode=control-group",
            f"--property=RuntimeMaxSec={seconds}s", "--property=TimeoutStartSec=5s", "--property=TimeoutStopSec=5s",
            "/usr/bin/env", "-i", f"PATH={PATH}", "LC_ALL=C", "/usr/bin/python3", "-IB",
            "-c", program, str(inputs), *args,
        ))

    def exec_guest(self, argv):
        require_private_network(self.profile)
        tools = check_runtime(self.profile)
        self.require_owned_qemu(tools["qemu"])
        self.check_endpoint()
        ssh, nc = tools["ssh"], tools["nc"]
        os.execve(ssh, ssh_args(ssh, nc, self.control, self.endpoint, argv), dict(os.environ, SHELL="/bin/sh"))

    def delete(self):
        if os.path.lexists(self.scope):
            if self.scope_populated():
                (self.scope / "cgroup.kill").write_text("1")
            deadline = time.monotonic() + 15
            while self.scope_populated():
                if time.monotonic() >= deadline:
                    raise ValueError("owned QEMU cgroup did not drain")
                time.sleep(0.1)
            self.scope.rmdir()
        if os.path.lexists(self.instance):
            private_dir(self.instance)
            for name in ("root.qcow2", "vars.fd", "qemu.pid"):
                (self.instance / name).unlink(missing_ok=True)
            self.instance.rmdir()
        self.endpoint.unlink(missing_ok=True)

    def dispatch(self, argv):
        if argv == ["list"]:
            return [self.guest] if self.scope_populated() else []
        if argv == ["disk-list"]:
            return self.disk_list()
        if argv == ["disk-create", self.osd, "60GiB"]:
            return self.disk_create(self.osd)
        if argv == ["disk-create", self.sqlite_cri, f"{SQLITE_CRI_GIB}GiB"]:
            return self.disk_create(self.sqlite_cri)
        if len(argv) == 2 and argv[0] == "disk-delete" and argv[1] in (self.osd, self.sqlite_cri):
            return self.disk_delete(argv[1])
        if argv == ["delete", self.guest]:
            return self.delete()
        if argv[:3] == ["shell", self.guest, "--"]:
            return self.shell(argv[3:])
        if argv[:3] == ["sqlite-runtime", self.guest, "--"]:
            return self.sqlite_runtime(argv[3:])
        if argv[:3] == ["sqlite-custody", self.guest, "--"]:
            return self.sqlite_custody(argv[3:])
        if len(argv) == 2 and argv[0] in ("check-image", "start"):
            path = Path(argv[1])
            if argv[0] == "start":
                return self.start(path)
            base, fmt, digest, _, _, _ = self.request(path)
            return check_image(base, fmt, digest)
        raise ValueError("unsupported fixture operation")


def main():
    os.umask(0o077)
    try:
        with zipfile.ZipFile(sys.argv[0]) as archive:
            profile = json_object(archive.read("tool-pins.json"), ("tools", "runtime", "launcher_unit", "host_netns_inode"))
        if type(profile["tools"]) is not dict or profile["tools"].keys() not in (set(TOOLS), {*TOOLS, EXT4_TOOL}):
            raise ValueError("fixture tool pins differ from the approved profile")
        argv = sys.argv[1:]
        if argv == ["preflight"]:
            result = preflight(profile)
        else:
            result = Fixture(Path(os.environ["LIMA_HOME"]), profile).dispatch(argv)
        if result is not None:
            print(json.dumps(result, separators=(",", ":")))
    except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError) as exc:
        sys.exit(f"QEMU fixture refused: {exc}")


if __name__ == "__main__":
    main()
