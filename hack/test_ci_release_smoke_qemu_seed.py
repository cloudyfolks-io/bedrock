"""Offline tests. Set BEDROCK_REQUIRE_REAL_ISO=1 for qualification with xorriso."""

import fcntl
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import release_smoke_qemu_seed as seed


SSH_KEYGEN = shutil.which("ssh-keygen")
XORRISO = shutil.which("xorriso")
CLOUD_INIT = shutil.which("cloud-init")
REQUIRE_REAL_ISO = os.environ.get("BEDROCK_REQUIRE_REAL_ISO") == "1"
ISO_STUB = """
import json
import os
import stat
import sys
from pathlib import Path

assert sys.argv[1:-2] == ["-no_rc", "-as", "mkisofs", "-quiet", "-R", "-V", "CIDATA", "-o"]
assert set(os.environ) - {"__CF_USER_TEXT_ENCODING"} == {"HOME", "TMPDIR", "LC_ALL", "PATH"}
assert Path(os.environ["HOME"]) == Path(os.environ["TMPDIR"]) == Path.cwd()
try:
    os.fstat(FD)
except OSError:
    pass
else:
    raise AssertionError("inherited descriptor")

files = {}
for path in Path(sys.argv[-1]).iterdir():
    assert stat.S_IMODE(path.stat().st_mode) == 0o600
    files[path.name] = path.read_text()
Path(sys.argv[-2]).write_text(json.dumps(files))
"""


class QemuSeedTest(unittest.TestCase):
    def setUp(self):
        if not SSH_KEYGEN:
            if REQUIRE_REAL_ISO:
                self.fail("qualification requires OpenSSH ssh-keygen")
            self.skipTest("requires OpenSSH ssh-keygen")
        temporary = tempfile.TemporaryDirectory(prefix="bedrock-qemu-seed.")
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.control = self.root / "control"
        self.control.mkdir(mode=0o700)
        self.inputs = self.root / "inputs"
        self.inputs.mkdir()
        self.iso_tool = self.root / "iso-tool"
        with (self.root / "inherited").open("wb") as stream:
            self.fd = fcntl.fcntl(stream.fileno(), fcntl.F_DUPFD, 100)
        self.addCleanup(os.close, self.fd)
        os.set_inheritable(self.fd, True)
        self.iso_tool.write_text(f"#!{sys.executable}\nFD = {self.fd}\n{ISO_STUB}")
        self.iso_tool.chmod(0o700)

    def build(self, *, control=None, iso_tool=None, guest="br-0123456789abcdef"):
        with patch.dict(os.environ, {"SSH_AUTH_SOCK": "/should-not-be-inherited"}):
            seed.make_seed(control or self.control, self.inputs, guest, ssh_keygen=Path(SSH_KEYGEN),
                           iso_tool=iso_tool or self.iso_tool)

    def test_private_outputs_and_exact_nocloud_payload(self):
        self.build()
        self.assertEqual({path.name for path in self.control.iterdir()}, {"client", "known-hosts", "seed.iso"})
        for path in self.control.iterdir():
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
            self.assertEqual(path.stat().st_nlink, 1)

        files = json.loads((self.control / "seed.iso").read_text())
        self.assertEqual(set(files), {"user-data", "meta-data", "network-config"})
        self.assertEqual(json.loads(files["meta-data"]), {
            "instance-id": "br-0123456789abcdef", "local-hostname": "br-0123456789abcdef",
        })
        nic, = json.loads(files["network-config"])["ethernets"].values()
        self.assertEqual(nic["match"], {"macaddress": "52:54:00:12:34:56"})
        self.assertTrue(nic["dhcp4"])
        self.assertFalse(nic["dhcp6"])

        header, payload = files["user-data"].split("\n", 1)
        self.assertEqual(header, "#cloud-config")
        config = json.loads(payload)
        self.assertEqual(len(config["users"]), 1)
        self.assertEqual(config["users"][0]["name"], "bedrock-smoke")
        self.assertTrue(config["users"][0]["lock_passwd"])
        self.assertEqual(config["users"][0]["sudo"], ["ALL=(ALL) NOPASSWD:ALL"])
        self.assertFalse(config["allow_public_ssh_keys"])
        sshd, staged_key = config["write_files"]
        self.assertIn("DisableForwarding yes\n", sshd["content"])
        self.assertIn("AuthenticationMethods publickey\n", sshd["content"])
        self.assertEqual(config["runcmd"][0][-1], str(self.inputs))

        host_private = self.root / "host"
        host_private.write_text(config["ssh_keys"]["ed25519_private"])
        host_private.chmod(0o600)
        host_pub = subprocess.check_output([SSH_KEYGEN, "-y", "-f", host_private], text=True).strip()
        client_pub = subprocess.check_output([SSH_KEYGEN, "-y", "-f", self.control / "client"], text=True).strip()
        self.assertEqual((self.control / "known-hosts").read_text(), f"bedrock-smoke {host_pub}\n")
        self.assertEqual(staged_key["content"], f"restrict {client_pub}\n")
        self.assertNotEqual(host_pub, client_pub)
        self.assertFalse((self.control / "client").read_text() in files["user-data"])

        second = self.root / "second"
        second.mkdir(mode=0o700)
        self.build(control=second)
        self.assertFalse((second / "client").read_bytes() == (self.control / "client").read_bytes())
        self.assertNotEqual((second / "known-hosts").read_bytes(), (self.control / "known-hosts").read_bytes())

    def test_missing_or_incorrect_mount_leaves_ssh_key_inactive(self):
        self.build()
        files = json.loads((self.control / "seed.iso").read_text())
        command, = json.loads(files["user-data"].split("\n", 1)[1])["runcmd"]
        key_dir = self.root / "guest-keys"
        key_dir.mkdir()
        (key_dir / "client.pub").touch()
        fdinfo = self.root / "fdinfo"
        mountinfo = self.root / "mountinfo"
        command[2] = (command[2].replace(seed.KEY_DIRECTORY, str(key_dir))
                      .replace("/proc/self/fdinfo/3", str(fdinfo))
                      .replace("/proc/self/mountinfo", str(mountinfo)))

        expected_args = {
            "realpath": f"-m -- {self.inputs}",
            "mount": f"-t 9p -o trans=virtio,version=9p2000.L,ro,nodev,nosuid brinputs {self.inputs}",
            "systemctl": "restart ssh.service",
        }
        for tool, args in expected_args.items():
            stub = self.root / tool
            stub.write_text(f"""#!/bin/sh
test "$*" = '{args}' || exit 99
test "$FAIL_TOOL" != {tool} || exit 1
if [ {tool} = realpath ]; then printf '%s\\n' "$GUEST_PATH"; fi
""")
            stub.chmod(0o700)

        def row(mount_id=20, *, target=self.inputs, source="brinputs", kind="9p", options="ro,nosuid,nodev"):
            return f"{mount_id} 10 0:7 / {target} {options} shared:3 - {kind} {source} ro\n"

        cases = {
            "absent": ("", 20, "", self.inputs, False),
            "mount failed": ("mount", 20, row(), self.inputs, False),
            "sshd failed": ("systemctl", 20, row(), self.inputs, False),
            "guest alias": ("", 20, row(), "/run/bedrock-smoke", False),
            "wrong target": ("", 20, row(target=self.root), self.inputs, False),
            "wrong source": ("", 20, row(source="other"), self.inputs, False),
            "wrong type": ("", 20, row(kind="tmpfs"), self.inputs, False),
            "writable": ("", 20, row(options="rw,nosuid,nodev"), self.inputs, False),
            "missing nodev": ("", 20, row(options="ro,nosuid"), self.inputs, False),
            "missing nosuid": ("", 20, row(options="ro,nodev"), self.inputs, False),
            "multiple records": ("", 20, row() + row(), self.inputs, False),
            "hidden 9p mount": ("", 21, row() + row(21, source="other"), self.inputs, False),
            "visible 9p mount": ("", 21, row(source="other") + row(21), self.inputs, True),
        }
        for label, (failure, visible_id, records, guest_path, ready) in cases.items():
            with self.subTest(label=label):
                fdinfo.write_text(f"pos:\t0\nmnt_id:\t{visible_id}\n")
                mountinfo.write_text(records)
                result = subprocess.run(command, env={
                    "PATH": f"{self.root}:/usr/bin:/bin", "FAIL_TOOL": failure, "GUEST_PATH": guest_path,
                }, timeout=5)
                self.assertEqual(result.returncode, 0 if ready else 1)
                self.assertEqual((key_dir / "authorized_keys").exists(), ready)

    def test_refuses_conflicting_outputs_and_cleans_failed_build(self):
        with patch.object(seed, "_run") as run:
            with self.assertRaisesRegex(ValueError, "absolute executable path for xorriso"):
                self.build(iso_tool=self.root / "missing-tool")
            run.assert_not_called()
        failed_iso = self.root / "failed-iso"
        failed_iso.write_text("#!/bin/sh\nexit 1\n")
        failed_iso.chmod(0o700)
        with self.assertRaisesRegex(RuntimeError, "^QEMU seed ISO creation failed$"):
            self.build(iso_tool=failed_iso)
        self.assertEqual(list(self.control.iterdir()), [])
        (self.control / "seed.iso").symlink_to(self.root / "absent")
        with self.assertRaises(FileExistsError):
            self.build()
        self.assertTrue((self.control / "seed.iso").is_symlink())
        with self.assertRaisesRegex(ValueError, "outside the inputs export"):
            nested = self.inputs / "control"
            nested.mkdir(mode=0o700)
            self.build(control=nested)

    def test_rejects_guest_control_tree_and_its_ancestors(self):
        for path in ("/run", "/run/bedrock-smoke", "/run/bedrock-smoke/nested", "/var/run/bedrock-smoke",
                     "/etc/ssh", "/home", "/home/bedrock-smoke", "/var/lib/cloud", "/var/lib", "/proc"):
            with self.subTest(path=path):
                with self.assertRaisesRegex(ValueError, "overlap a guest system or control directory"):
                    seed.make_seed(self.control, Path(path), "br-0123456789abcdef",
                                   ssh_keygen=Path(SSH_KEYGEN), iso_tool=self.iso_tool)

    @unittest.skipUnless(CLOUD_INIT, "requires cloud-init for schema validation")
    def test_cloud_init_schema(self):
        self.build()
        files = json.loads((self.control / "seed.iso").read_text())
        for name, schema in (("user-data", "cloud-config"), ("network-config", "network-config")):
            config = self.root / name
            config.write_text(files[name])
            result = subprocess.run(
                [CLOUD_INIT, "schema", "-c", config, "-t", schema],
                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30,
            )
            self.assertEqual(result.returncode, 0, f"{schema} schema validation failed")

    def test_real_iso(self):
        if not XORRISO:
            if REQUIRE_REAL_ISO:
                self.fail("qualification requires xorriso for a real CIDATA build")
            self.skipTest("requires xorriso for a real CIDATA build")
        self.build(iso_tool=Path(XORRISO))
        iso = self.control / "seed.iso"
        pvd = subprocess.check_output([XORRISO, "-no_rc", "-indev", iso, "-pvd_info"],
                                      text=True, stderr=subprocess.DEVNULL, timeout=30)
        self.assertRegex(pvd, r"Volume Id\s*:\s*CIDATA\b")
        extracted = self.root / "extracted"
        subprocess.run([XORRISO, "-no_rc", "-osirrox", "on", "-indev", iso, "-extract", "/", extracted],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
        self.assertEqual({path.name for path in extracted.iterdir()}, {"user-data", "meta-data", "network-config"})


if __name__ == "__main__":
    unittest.main()
