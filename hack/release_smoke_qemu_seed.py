"""Build the private NoCloud seed for one direct-QEMU smoke guest.

The protected caller pins OpenSSH ssh-keygen and xorriso, owns the control
directory, and attaches the ISO read-only. It provides a single virtio NIC
with MAC 52:54:00:12:34:56 on an explicit restricted QEMU user network with
IPv4 DHCP and loopback-only SSH forwarding. It exports just the inputs
directory, read-only, with virtio-9p tag brinputs.

Use a pristine Ubuntu cloud image with NoCloud, netplan, virtio-9p support,
util-linux mount/findmnt, sudo, and OpenSSH's ssh.service with its standard
sshd_config.d include. The image must have no existing credentials or
competing SSH configuration. SSH uses user and host alias bedrock-smoke.
The caller must verify the current mount before running guest work.
"""

import json
import os
import re
import stat
import subprocess
import tempfile
from pathlib import Path

MAC = "52:54:00:12:34:56"
LOGIN = "bedrock-smoke"
KEY_DIRECTORY = "/run/bedrock-smoke"
TOOL_TIMEOUT = 30

SSHD_CONFIG = f"""\
AllowUsers {LOGIN}
AuthenticationMethods publickey
PubkeyAuthentication yes
AuthorizedKeysFile {KEY_DIRECTORY}/authorized_keys
AuthorizedKeysCommand none
TrustedUserCAKeys none
HostKey /etc/ssh/ssh_host_ed25519_key
PermitRootLogin no
PasswordAuthentication no
KbdInteractiveAuthentication no
DisableForwarding yes
"""

ENABLE_LOGIN = f"""\
mkdir -p -- "$1"
mount -t 9p -o trans=virtio,version=9p2000.L,ro,nodev,nosuid brinputs "$1"
options=$(findmnt -knr -M "$1" -S brinputs -t 9p -o VFS-OPTIONS)
for option in ro nodev nosuid; do
    case ",$options," in
        *,"$option",*) ;;
        *) exit 1 ;;
    esac
done
systemctl restart ssh.service
mv -- {KEY_DIRECTORY}/client.pub {KEY_DIRECTORY}/authorized_keys
"""


def _run(tool, *args, scratch, purpose):
    try:
        subprocess.run(
            [tool, *args], check=True, timeout=TOOL_TIMEOUT, cwd=scratch,
            env={"HOME": str(scratch), "TMPDIR": str(scratch), "LC_ALL": "C", "PATH": "/usr/bin:/bin"},
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, close_fds=True,
        )
    except (OSError, subprocess.SubprocessError):
        raise RuntimeError(f"QEMU seed {purpose} failed") from None


def _private_text(path, text):
    with path.open("x", encoding="ascii") as stream:
        os.fchmod(stream.fileno(), 0o600)
        stream.write(text)


def _cloud_config(inputs, client_pub, host_private, host_pub):
    return {
        "users": [{
            "name": LOGIN, "shell": "/bin/sh", "lock_passwd": True,
            "sudo": ["ALL=(ALL) NOPASSWD:ALL"],
        }],
        "disable_root": True,
        "ssh_pwauth": False,
        "allow_public_ssh_keys": False,
        "ssh_deletekeys": True,
        "ssh_keys": {"ed25519_private": host_private, "ed25519_public": host_pub},
        "ssh_publish_hostkeys": {"enabled": False},
        "no_ssh_fingerprints": True,
        "ssh": {"emit_keys_to_console": False},
        "mounts": [["ephemeral0"], ["swap"]],
        "write_files": [
            {"path": "/etc/ssh/sshd_config.d/00-bedrock-smoke.conf", "content": SSHD_CONFIG, "permissions": "0644"},
            {"path": f"{KEY_DIRECTORY}/client.pub", "content": f"restrict {client_pub}", "permissions": "0644"},
        ],
        # The only authorized key becomes usable after the exact 9p mount is present.
        "runcmd": [["/bin/sh", "-ec", ENABLE_LOGIN, "bedrock-smoke-mount", str(inputs)]],
    }


def make_seed(control: Path, inputs: Path, guest: str, *, ssh_keygen: Path, iso_tool: Path) -> None:
    """Publish client, known-hosts and seed.iso under the caller's private control."""
    for path in (control, inputs):
        if (not re.fullmatch(r"/[A-Za-z0-9_./-]+", str(path))
                or path.resolve(strict=True) != path or not path.is_dir()):
            raise ValueError("QEMU seed requires canonical absolute directories")
    info = control.stat()
    if info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) != 0o700:
        raise ValueError("QEMU seed control directory must be owner-only")
    if control == inputs or inputs in control.parents:
        raise ValueError("QEMU seed control directory must be outside the inputs export")
    if not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", guest):
        raise ValueError("QEMU seed requires a valid guest name")
    if not ssh_keygen.is_absolute() or not iso_tool.is_absolute():
        raise ValueError("QEMU seed tool paths must be absolute")
    outputs = ("client", "known-hosts", "seed.iso")
    if any(os.path.lexists(control / name) for name in outputs):
        raise FileExistsError("QEMU seed output already exists")

    with tempfile.TemporaryDirectory(prefix=".seed.", dir=control) as temporary:
        scratch = Path(temporary)
        for name in ("client", "host"):
            _run(ssh_keygen, "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", scratch / name,
                 scratch=scratch, purpose="key generation")
            (scratch / name).chmod(0o600)

        host_pub = (scratch / "host.pub").read_text(encoding="ascii").strip() + "\n"
        client_pub = (scratch / "client.pub").read_text(encoding="ascii").strip() + "\n"
        host_private = (scratch / "host").read_text(encoding="ascii")
        _private_text(scratch / "known-hosts", f"{LOGIN} {host_pub}")

        seed = scratch / "cidata"
        seed.mkdir(mode=0o700)
        _private_text(seed / "user-data", "#cloud-config\n" + json.dumps(
            _cloud_config(inputs, client_pub, host_private, host_pub), indent=2,
        ) + "\n")
        _private_text(seed / "meta-data", json.dumps({"instance-id": guest, "local-hostname": guest}) + "\n")
        _private_text(seed / "network-config", json.dumps({
            "version": 2,
            "ethernets": {"control": {
                "match": {"macaddress": MAC}, "dhcp4": True, "dhcp6": False,
                "accept-ra": False, "link-local": [], "dhcp4-overrides": {"use-dns": False, "use-ntp": False},
            }},
        }) + "\n")
        iso = scratch / "seed.iso"
        _run(iso_tool, "-no_rc", "-as", "mkisofs", "-quiet", "-R", "-V", "CIDATA", "-o", iso, seed,
             scratch=scratch, purpose="ISO creation")
        iso.chmod(0o600)

        published = []
        try:
            for name in outputs:
                os.link(scratch / name, control / name)
                published.append(name)
        except BaseException:
            for name in published:
                (control / name).unlink()
            raise
