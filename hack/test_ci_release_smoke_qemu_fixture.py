import hashlib
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import release_smoke_qemu_build as build
import release_smoke_qemu_fixture as fixture


FS_UUID = "4ced942c-b266-44cf-86a6-6d241fc091ad"



def mkfs_supports_root_perms():
    # The fixture formats with -E root_perms, which e2fsprogs added in 1.47.1.
    # Ubuntu 24.04 and its hosted runners ship 1.47.0, which rejects it.
    tool = Path("/usr/sbin/mkfs.ext4")
    if not tool.is_file():
        return False
    try:
        result = subprocess.run((str(tool), "-V"), capture_output=True, text=True, timeout=10)
    except (OSError, subprocess.TimeoutExpired):
        return False
    found = re.search(r"mke2fs (\d+)\.(\d+)(?:\.(\d+))?", result.stderr + result.stdout)
    return bool(found) and tuple(int(part or 0) for part in found.groups()) >= (1, 47, 1)

class IsolationProfile(unittest.TestCase):
    def test_one_explicit_restricted_network_and_one_readonly_guest_export(self):
        home = Path("/var/tmp/brup.0123456789abcdef")
        argv = fixture.qemu_args(
            Path("/usr/bin/qemu-system-x86_64"), home, "br-0123456789abcdef",
            Path("/private/stage/inputs"), Path("/usr/share/OVMF/OVMF_CODE_4M.fd"), "osd-0123456789abcdef",
        )

        def values(flag):
            return [argv[index + 1] for index, value in enumerate(argv) if value == flag]

        self.assertIn("-nodefaults", argv)
        self.assertIn("-no-user-config", argv)
        self.assertEqual(values("-machine"), ["pc-q35-10.2,accel=kvm"])
        self.assertEqual(values("-netdev"), [
            "user,id=control,restrict=on,ipv6=off,"
            "hostfwd=unix:/var/tmp/brup.0123456789abcdef/.runner/ssh.sock-10.0.2.15:22",
        ])
        self.assertEqual(values("-virtfs"), [
            "local,path=/private/stage/inputs,mount_tag=brinputs,security_model=mapped-xattr,readonly=on",
        ])
        self.assertEqual(values("-display") + values("-monitor") + values("-serial"), ["none"] * 3)
        self.assertNotIn("-nic", argv)
        self.assertNotIn("-incoming", argv)

    def test_sqlite_disk_only_adds_a_separate_serial_device(self):
        home = Path("/var/tmp/brup.0123456789abcdef")
        args = (Path("/usr/bin/qemu"), home, "br-0123456789abcdef", Path("/private/inputs"),
                Path("/usr/share/OVMF/code.fd"), "osd-0123456789abcdef")
        legacy = fixture.qemu_args(*args)
        name = "sqlite-cri-0123456789abcdef"
        self.assertEqual(fixture.qemu_args(*args, name), legacy + [
            "-drive", f"if=none,id=sqlite-cri,format=raw,file={home}/_disks/{name}/data.raw",
            "-device", "virtio-blk-pci,drive=sqlite-cri,serial=bedrock-sqlite-cri,romfile=",
        ])

    @unittest.skipUnless(sys.platform == "linux", "requires Linux namespace identities")
    def test_preflight_refuses_a_network_interface_before_tools(self):
        with (patch.object(fixture, "protected_unit"),
              patch.object(fixture.socket, "if_nameindex", return_value=[(1, "lo"), (2, "ens3")]),
              patch.object(fixture, "pinned_tool") as tool):
            with self.assertRaisesRegex(ValueError, "loopback-only"):
                fixture.preflight({"host_netns_inode": Path("/proc/self/ns/net").stat().st_ino + 1})
        tool.assert_not_called()

    @unittest.skipUnless(sys.platform == "linux", "requires Linux namespace identities")
    def test_loopback_alone_does_not_pass_in_pinned_host_namespace(self):
        with patch.object(fixture.socket, "if_nameindex", return_value=[(1, "lo")]):
            with self.assertRaisesRegex(ValueError, "loopback-only"):
                fixture.require_private_network({"host_netns_inode": Path("/proc/self/ns/net").stat().st_ino})

    def test_preflight_checks_every_approved_tool_pin(self):
        with (patch.object(fixture, "require_private_network"),
              patch.object(fixture, "protected_unit", return_value=Path("/sys/fs/cgroup/test.service")),
              patch.object(fixture.os, "access", return_value=True),
              patch.object(fixture, "check_runtime") as runtime):
            self.assertEqual(fixture.preflight({"tools": {}}), {
                "profile": fixture.SCHEMA, "network": "private-loopback-restricted-user",
            })
        runtime.assert_called_once_with({"tools": {}})

    def test_unchanged_pins_do_not_admit_an_unpinned_resolved_library(self):
        tool_paths = {name: Path(f"/approved/{name}") for name in fixture.TOOLS}
        lib = Path("/approved/closure.so")
        exact = {tool_paths["loader"], tool_paths["libslirp"], lib}
        substituted = exact | {Path("/unapproved/libz.so")}
        with (patch.object(fixture, "required_runtime_files", return_value=({"python": lib, "shell": lib}, {lib})),
              patch.object(fixture, "pinned_tool", side_effect=lambda _pins, name: tool_paths[name]) as tool,
              patch.object(fixture, "pinned_file", return_value=lib),
              patch.object(fixture, "resolved_libraries", return_value=exact) as resolver):
            profile = {"tools": {}, "runtime": [{}]}
            self.assertEqual(fixture.check_runtime(profile), tool_paths)
            self.assertEqual([call.args[1] for call in tool.call_args_list], list(fixture.TOOLS))
            self.assertEqual([call.args[1] for call in resolver.call_args_list][-2:], [lib, lib])
            resolver.return_value = substituted
            with self.assertRaisesRegex(ValueError, "outside the approved runtime closure"):
                fixture.check_runtime(profile)

    def test_writable_runtime_root_prevents_verifying_tools(self):
        with (patch.object(fixture.os, "statvfs", return_value=SimpleNamespace(f_flag=0)),
              patch.object(fixture, "pinned_tool") as tool):
            with self.assertRaisesRegex(ValueError, "immutable runtime root"):
                fixture.check_runtime({})
        tool.assert_not_called()

    def test_ext4_tool_uses_immutable_config_and_dependency_closure(self):
        tool_paths = {name: Path(f"/approved/{name}") for name in (*fixture.TOOLS, fixture.EXT4_TOOL)}
        profile = {"tools": tool_paths, "runtime": []}
        deps = {tool_paths["loader"], tool_paths["libslirp"]}
        with (patch.object(fixture, "required_runtime_files", side_effect=lambda: ({}, set())),
              patch.object(fixture, "pinned_tool", side_effect=lambda _pins, name: tool_paths[name]),
              patch.object(fixture, "pinned_file", side_effect=lambda pin, **_: pin),
              patch.object(fixture, "resolved_libraries", return_value=deps) as resolve):
            profile["runtime"] = [Path("/etc/other.conf")]
            with self.assertRaisesRegex(ValueError, "approved runtime closure"):
                fixture.check_runtime(profile)
            profile["runtime"].append(fixture.EXT4_CONFIG)
            self.assertEqual(fixture.check_runtime(profile), tool_paths)
            resolve.assert_any_call(tool_paths["loader"], tool_paths[fixture.EXT4_TOOL])

    def test_writable_submount_under_library_path_is_rejected(self):
        mountinfo = (
            "21 19 0:34 / / ro - squashfs /dev/loop1 ro\n"
            "22 21 0:35 / /usr/lib/x86_64-linux-gnu/extra rw - tmpfs tmpfs rw\n"
        )
        with self.assertRaisesRegex(ValueError, "writable library or configuration submount"):
            fixture.check_runtime_mounts(mountinfo)
        fixture.check_runtime_mounts(mountinfo.replace("extra rw", "extra ro"))

    def test_pinned_runtime_rejects_a_writable_filesystem_view(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        library = root / "library.so"
        library.write_bytes(b"fixture")
        pin = {"path": str(library), "sha256": hashlib.sha256(b"fixture").hexdigest()}
        with self.assertRaisesRegex(ValueError, "immutable runtime"):
            fixture.pinned_file(pin, executable=False)

    def test_ssh_ignores_host_config_and_quotes_guest_script_arguments(self):
        argv = fixture.ssh_args(Path("/usr/bin/ssh"), Path("/usr/bin/nc.openbsd"), Path("/private/control"),
                                Path("/private/runtime/ssh.sock"),
                                ["sudo", "/bin/bash", "/inputs/check", "a; b"])
        self.assertEqual(argv[:4], ["/usr/bin/ssh", "-F", "/dev/null", "-T"])
        self.assertIn("IdentityAgent=none", argv)
        self.assertIn("StrictHostKeyChecking=yes", argv)
        self.assertIn("GlobalKnownHostsFile=/dev/null", argv)
        self.assertIn("ProxyCommand=/usr/bin/nc.openbsd -U /private/runtime/ssh.sock", argv)
        self.assertEqual(argv[-2:], ["bedrock-smoke@bedrock-smoke", "cd / && exec sudo /bin/bash /inputs/check 'a; b'"])

    def test_fixture_packaging_is_byte_reproducible_and_binds_tools(self):
        pins = {
            "tools": {tool: {"path": f"/provisioned/{tool}", "sha256": "8" * 64} for tool in fixture.TOOLS},
            "runtime": [{"path": "/provisioned/closure.so", "sha256": "7" * 64}],
            "launcher_unit": "bedrock-smoke.service", "host_netns_inode": 42,
        }
        fixture_bytes, contract = build.package(build.json_bytes(pins), "qcow2")
        self.assertEqual(build.package(build.json_bytes(pins), "qcow2"), (fixture_bytes, contract))
        self.assertEqual(json.loads(contract)["executable_sha256"], hashlib.sha256(fixture_bytes).hexdigest())
        with zipfile.ZipFile(io.BytesIO(fixture_bytes)) as archive:
            self.assertEqual(set(archive.namelist()), {*build.SOURCES, "tool-pins.json"})
            self.assertEqual(json.loads(archive.read("tool-pins.json")), pins)
        self.assertNotIn("sqlite_cri_disk", json.loads(contract))
        pins["tools"][fixture.EXT4_TOOL] = {"path": "/usr/sbin/mke2fs", "sha256": "6" * 64}
        with self.assertRaisesRegex(ValueError, "approved ext4 configuration"):
            build.package(build.json_bytes(pins), "qcow2")
        pins["runtime"].append({"path": str(fixture.EXT4_CONFIG), "sha256": "5" * 64})
        _, contract = build.package(build.json_bytes(pins), "qcow2")
        self.assertEqual(json.loads(contract)["sqlite_cri_disk"], fixture.SQLITE_CRI_SERIAL)
        pins["tools"]["ssh"]["sha256"] = ""
        with self.assertRaisesRegex(ValueError, "independent SHA-256"):
            build.package(build.json_bytes(pins), "qcow2")

    @unittest.skipUnless(sys.platform == "linux", "requires Linux cgroup identity")
    def test_packaged_fixture_refuses_unapproved_cgroup_without_importing_checkout(self):
        pins = {
            "tools": {tool: {"path": f"/provisioned/{tool}", "sha256": "8" * 64} for tool in fixture.TOOLS},
            "runtime": [{"path": "/provisioned/closure.so", "sha256": "7" * 64}],
            "launcher_unit": "bedrock-offline-test-missing.service", "host_netns_inode": 42,
        }
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        package = root / "fixture"
        package.write_bytes(build.package(build.json_bytes(pins), "qcow2")[0])
        result = subprocess.run(
            [sys.executable, "-IB", str(package), "preflight"], cwd=root, capture_output=True, timeout=8,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(b"approved launcher cgroup", result.stderr)
        self.assertEqual(result.stdout, b"")


class OwnedResources(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.backend = object.__new__(fixture.Fixture)
        self.backend.home = root
        self.backend.control = root / ".runner"
        self.backend.control.mkdir(mode=0o700)
        self.backend.guest = "br-0123456789abcdef"
        self.backend.osd = "osd-0123456789abcdef"
        self.backend.sqlite_cri = "sqlite-cri-0123456789abcdef"
        self.backend.instance = root / self.backend.guest
        self.backend.pidfile = self.backend.instance / "qemu.pid"
        self.backend.endpoint = self.backend.control / "ssh.sock"
        self.backend.disk_root = root / "_disks"
        self.osd = self.backend.disk_root / self.backend.osd
        self.cri = self.backend.disk_root / self.backend.sqlite_cri
        self.backend.scope = root / "cgroup"
        self.backend.tools = {}
        self.backend.profile = {"tools": self.backend.tools}

    def test_dispatch_never_accepts_another_name_or_arbitrary_disk_size(self):
        for argv in (["delete", "other"], ["disk-create", self.backend.osd, "300GiB"],
                     ["sqlite-custody", "other", "--", "frozen", "e30=", "e30=", "1" * 64, "60"],
                     ["sqlite-runtime", "other", "--", "deployed", "1" * 64, "2" * 64, "60"],
                     ["shell", "other", "--", "id"]):
            with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, "unsupported"):
                self.backend.dispatch(argv)

    def test_sqlite_runtime_bootstraps_from_the_pinned_fixture(self):
        with (patch.object(self.backend, "request", return_value=(None, None, None, self.backend.home, None, None)),
              patch.object(fixture.zipfile, "ZipFile") as zipapp,
              patch.object(self.backend, "exec_guest") as remote):
            zipapp.return_value.__enter__.return_value.read.return_value = b"print('bundled bootstrap')"
            args = ["sqlite-runtime", self.backend.guest, "--", "deployed", "1" * 64, "2" * 64]
            with self.assertRaisesRegex(ValueError, "invalid SQLite"):
                self.backend.dispatch([*args, "581"])
            remote.assert_not_called()
            self.backend.dispatch([*args, "60"])
            zipapp.return_value.__enter__.return_value.read.assert_called_once_with(fixture.SQLITE_RUNTIME_GUEST)
            (command,), _ = remote.call_args
            self.assertIn("--property=ExitType=cgroup", command)
            self.assertEqual(command[-6:],
                             ("-c", "print('bundled bootstrap')", str(self.backend.home), "deployed", "1" * 64, "2" * 64))

    def test_sqlite_custody_binds_bounded_request_to_fixture_guest(self):
        prefix = ["sqlite-custody", self.backend.guest, "--"]
        with patch.object(self.backend, "exec_sqlite") as remote:
            for phase, payload in (("enrolled", "e30="), ("copied", "e30=" * 2000), ("copied", "invalid")):
                with self.assertRaises(ValueError):
                    self.backend.dispatch([*prefix, phase, payload, "e30=", "1" * 64, "60"])
            remote.assert_not_called()
            self.backend.dispatch([*prefix, "copied", "e30=", "e30=", "1" * 64, "60"])
            remote.assert_called_once_with("60", ("copied", self.backend.guest, str(self.backend.home),
                                                   "e30=", "e30=", "1" * 64))

    def test_sparse_osd_deletion_requires_guest_scope_absence(self):
        with patch.object(fixture, "GIB", 1):
            self.backend.disk_create(self.backend.osd)
        self.assertEqual(self.backend.disk_list(), [self.backend.osd])
        self.assertEqual((self.osd / "data.raw").stat().st_size, 60)
        self.backend.instance.mkdir(mode=0o700)
        with self.assertRaisesRegex(ValueError, "guest absence"):
            self.backend.disk_delete(self.backend.osd)
        self.backend.delete()
        self.backend.disk_delete(self.backend.osd)
        self.assertEqual(self.backend.disk_list(), [])

    def test_scope_fences_osd_even_without_guest_directory(self):
        with patch.object(fixture, "GIB", 1):
            self.backend.disk_create(self.backend.osd)
        self.backend.create_scope()
        with self.assertRaisesRegex(ValueError, "guest absence"):
            self.backend.disk_delete(self.backend.osd)
        with patch.object(self.backend, "scope_populated", return_value=False):
            self.backend.delete()
        self.backend.disk_delete(self.backend.osd)

    def test_failed_ext4_preparation_is_reapable_and_never_promoted(self):
        with (patch.object(self.backend, "request", return_value=(None,) * 5 + (FS_UUID,)),
              patch.object(fixture, "check_runtime", return_value={fixture.EXT4_TOOL: Path("/pinned/mke2fs")}),
              patch.object(fixture, "GIB", 1),
              patch.object(fixture.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "mkfs")) as run):
            with self.assertRaises(subprocess.CalledProcessError):
                self.backend.dispatch(["disk-create", self.backend.sqlite_cri, f"{fixture.SQLITE_CRI_GIB}GiB"])
        self.assertEqual(run.call_args.args[0][-5:-3], ("-U", FS_UUID))
        self.assertTrue((self.cri / "data.pending").is_file())
        self.assertFalse((self.cri / "data.raw").exists())
        self.assertEqual(self.backend.disk_list(), [self.backend.sqlite_cri])
        self.backend.disk_delete(self.backend.sqlite_cri)
        self.assertEqual(self.backend.disk_list(), [])

    @unittest.skipUnless(sys.platform == "linux" and mkfs_supports_root_perms(),
                         "requires the desktop ext4 formatter, e2fsprogs 1.47.1 or later")
    def test_real_formatter_creates_fresh_ext4_on_only_the_owned_image(self):
        with (patch.object(self.backend, "request", return_value=(None,) * 5 + (FS_UUID,)),
              patch.object(fixture, "check_runtime", return_value={fixture.EXT4_TOOL: Path("/usr/sbin/mkfs.ext4")}),
              patch.object(fixture, "GIB", 8 * 1024**2)):
            self.backend.disk_create(self.backend.osd)
            self.backend.disk_create(self.backend.sqlite_cri)
        image = self.cri / "data.raw"
        fixture.check_fresh_ext4(image, fixture.owned_disk_file(image), FS_UUID)
        with self.assertRaisesRegex(ValueError, "approved filesystem UUID"):
            fixture.check_fresh_ext4(image, image.stat(), FS_UUID.replace("4ced", "0ced"))
        with image.open("r+b") as output:
            output.seek(1024 + 0x34)
            output.write(b"\x01")
        with self.assertRaisesRegex(ValueError, "not fresh"):
            fixture.check_fresh_ext4(image, image.stat(), FS_UUID)
        with (self.osd / "data.raw").open("rb") as source:
            self.assertEqual(source.read(2048), bytes(2048))
        self.assertEqual(self.backend.disk_list(), [self.backend.osd, self.backend.sqlite_cri])
        self.backend.disk_delete(self.backend.sqlite_cri)
        self.backend.disk_delete(self.backend.osd)

    def test_request_binds_uuid_serial_and_layout_to_readonly_handoff(self):
        inputs = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        record = inputs / fixture.SQLITE_CRI_UUID_FILE
        manifest = fixture.sqlite_cri_manifest(self.backend.guest, FS_UUID)
        record.write_text(json.dumps(manifest))
        record.chmod(0o400)
        osd = {"name": self.backend.osd, "format": False}
        cri = {"name": self.backend.sqlite_cri, "format": False, "serial": fixture.SQLITE_CRI_SERIAL,
               "filesystem_uuid": FS_UUID}
        config = {
            "schema": fixture.SCHEMA, "guest": self.backend.guest, "vmType": "qemu", "arch": "x86_64",
            "cpus": 24, "memory": "32GiB", "disk": "175GiB", "additionalDisks": [osd, cri],
            "mounts": [{"location": str(inputs), "mountPoint": str(inputs), "writable": False}],
            "images": [{"location": "/var/tmp/base.img", "arch": "x86_64",
                        "digest": "sha256:" + "a" * 64, "format": "qcow2"}],
            "containerd": {"system": False, "user": False}, "isolation": "isolated-control-only",
            "image_policy": fixture.IMAGE_POLICY, "fixture_log_limit_bytes": 64 * 1024**2,
            "fixture_contract_sha256": "1" * 64,
        }
        request = self.backend.control / "guest.json"
        request.touch(mode=0o600)
        with patch.object(fixture.os, "statvfs", return_value=SimpleNamespace(f_flag=os.ST_RDONLY)):
            request.write_text(json.dumps(config))
            with self.assertRaisesRegex(ValueError, "approved owned disk layout"):
                self.backend.request(request)
            self.backend.tools[fixture.EXT4_TOOL] = {}
            self.assertEqual(self.backend.request(request)[-2:], (self.backend.osd, FS_UUID))
            for field in ("guest", "disk", "serial"):
                record.unlink()
                record.write_text(json.dumps(manifest | {field: "foreign"}))
                record.chmod(0o400)
                with self.assertRaisesRegex(ValueError, "sealed launch data"):
                    self.backend.request(request)
            record.unlink()
            record.write_text(json.dumps(manifest))
            record.chmod(0o400)
            for field, value in (("filesystem_uuid", FS_UUID.replace("4ced", "0ced")), ("serial", "other")):
                request.write_text(json.dumps(config | {"additionalDisks": [osd, cri | {field: value}]}))
                with self.assertRaises(ValueError):
                    self.backend.request(request)
            request.write_text(json.dumps(config | {"additionalDisks": [cri]}))
            with self.assertRaisesRegex(ValueError, "approved owned disk layout"):
                self.backend.request(request)

    def test_cleanup_retains_an_unpinned_scope_even_if_empty(self):
        self.backend.scope.mkdir()
        with self.assertRaises(FileNotFoundError):
            self.backend.delete()
        self.assertTrue(self.backend.scope.is_dir())

    def test_disk_inventory_and_delete_refuse_foreign_files(self):
        with patch.object(fixture, "GIB", 1):
            self.backend.disk_create(self.backend.osd)
        raw = self.osd / "data.raw"
        alias = self.backend.home / "alias"
        os.link(raw, alias)
        with self.assertRaisesRegex(ValueError, "owned private regular file"):
            self.backend.disk_delete(self.backend.osd)
        self.assertTrue(raw.is_file())
        alias.unlink()
        self.cri.symlink_to(self.osd)
        with self.assertRaises(ValueError):
            self.backend.disk_list()

    def test_scope_inode_replacement_is_never_killed(self):
        self.backend.create_scope()
        self.backend.scope.rename(self.backend.scope.with_name("retained"))
        self.backend.scope.mkdir()
        with self.assertRaisesRegex(ValueError, "differs from its owned identity"):
            self.backend.delete()
        self.assertFalse((self.backend.scope / "cgroup.kill").exists())


if __name__ == "__main__":
    unittest.main()
