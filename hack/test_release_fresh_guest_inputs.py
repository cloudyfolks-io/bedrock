"""Desktop tests using the real signed harness objects in a full Git store."""

import json
import stat
import subprocess
import unittest
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from types import MappingProxyType
from unittest.mock import patch

import release_fresh_guest_inputs as assembly
from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity
from release_core_fresh_install import CRICTL, GUEST_FILES, HARNESS, HARNESS_ROOT, SCRIPT, STAGE
from release_core_runtime import prepare_core_release_identity
from release_grouped_smoke import StageGuest, StageRun
from release_smoke_guest import SQLITE_CRI_UUID_FILE, input_tree, sqlite_cri_uuid_bytes
from release_smoke_inputs import PreparedSmokeInputs, _snapshot, check_smoke_inputs
from test_release_smoke_forward import TARGET_VERSION, binding_for, forward, make_bundle, put, sha


SOURCE = "c6685466a1159650162ec2982460c26d9852e1c1"
# The harness pins of SOURCE. HARNESS moved on for later sources; this test
# keeps proving the layout with the real signed objects of SOURCE.
SOURCE_HARNESS = MappingProxyType({
    **HARNESS,
    "hack/e2e-init.sh": ("100755", "509e3ca321bbb1d35effb3405ee5e71c6bb31de8141b2e5ad19806c381f4047c"),
    "hack/e2e/cluster.yaml.tmpl": ("100644", "2a0f89807c94f9346f1cdaf2566af875de2701e2c7d21854999e7020410a1664"),
    "hack/e2e/lib.sh": ("100644", "1f3ef09530b50a995c5a9eb28104dd16f462121ab7d9c9e26bb6ec1a3ee708b9"),
})




def _has_source():
    # SOURCE sits on no branch of the published repository, so a CI checkout
    # lacks its signed objects; the tests that read them run where it exists.
    return subprocess.run(
        ["git", "-C", str(Path(__file__).resolve().parent), "cat-file", "-e", SOURCE + "^{commit}"],
        capture_output=True,
    ).returncode == 0


class FreshGuestInputTest(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.object(assembly.install, "HARNESS", SOURCE_HARNESS))
        self.repo = Path(__file__).resolve().parents[1]
        self.root = Path(self.enterContext(TemporaryDirectory())).resolve()
        artifact = self.root / "artifact"
        assets = artifact / "bedrock-assets.fixture"
        assets.mkdir(parents=True)
        name, binary_sha, bundle_sha, sums_sha, images = make_bundle(
            assets, TARGET_VERSION, forward.TARGET_K0S, target=True, upgrade_sources=(),
        )
        self.binding = binding_for(images, bundle_sha, sums_sha) | {"source_sha": SOURCE}
        self.expiry = datetime.now(timezone.utc) + timedelta(minutes=5)
        _, binaries = forward.names(TARGET_VERSION)
        relative = assets.relative_to(artifact)
        digests = {relative / name: bundle_sha, relative / binaries[0]: binary_sha, relative / forward.SUMS: sums_sha}
        paths = {
            "asset_directory": relative, "bundle": relative / name,
            "amd64": relative / binaries[0], "arm64": relative / binaries[1],
        }
        state = _snapshot(artifact, digests, executables={paths["amd64"]})
        prepared = PreparedSmokeInputs(artifact, self.binding, self.expiry, paths, digests, state)
        self.inputs = check_smoke_inputs(prepared, handoff_root=artifact)
        self.asset_files = frozenset(digests)
        self.crictl = self.root / "tool"
        self.crictl_sha = put(self.crictl, b"\x7fELF\x02\x01\x01" + bytes(9) + b"\x02\x00\x3e\x00fixture")
        self.fixtures = {}
        for i, member in enumerate(sorted(assembly.FIXTURE_LIMITS)):
            path = self.root / f"fixture-{i}"
            self.fixtures[member] = path, put(path, str(member).encode())
        guest = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
        nonce = "1" * 32
        self.run_state = StageRun(nonce, _attempt_identity(self.binding, nonce)["binding_sha256"], STAGE,
                                  self.root / "evidence", (0, 0), CORE_STAGE_CHECKS[STAGE], (), self.expiry, guest, None)
        with patch.object(forward, "yaml_mapping", forward.json_mapping):
            prepare_frames, _ = prepare_core_release_identity(
                self.inputs["bundle"], expected_binding=self.binding, expected_k0s=forward.TARGET_K0S,
            )
        self.frames = prepare_frames(self.run_state)

    def assemble(self, source, **changes):
        config = dict(run=self.run_state, inputs=self.inputs, frames=self.frames, repo=self.repo,
                      crictl=self.crictl, crictl_sha256=self.crictl_sha, fixtures=self.fixtures)
        return assembly.assemble_fresh_guest_inputs(source, **(config | changes))

    @unittest.skipUnless(_has_source(), "needs the signed objects of SOURCE")
    def test_exact_signed_source_byte_layout_and_recheck(self):
        seen = []
        with assembly.own_fresh_guest_source(self.root, lambda source: seen.append(source) is None) as source:
            tree = self.assemble(source)
            self.assertEqual(tree.source, source)
            harness = {HARNESS_ROOT / name: digest for name, (_, digest) in SOURCE_HARNESS.items()}
            wanted = self.asset_files | self.fixtures.keys() | harness.keys() | GUEST_FILES.keys() | {CRICTL}
            wanted |= {Path(name) for name in self.frames}
            self.assertEqual(tree.input_files, tuple(sorted(wanted)))
            input_tree(source, wanted)
            tree.verify(source)
            for name, (_, digest) in self.fixtures.items():
                self.assertEqual(sha((source / name).read_bytes()), digest)
                self.assertEqual(stat.S_IMODE((source / name).stat().st_mode),
                                 0o500 if name in assembly.FIXTURE_EXECUTABLES else 0o400)
            for name, digest in (harness | GUEST_FILES | {CRICTL: self.crictl_sha}).items():
                self.assertEqual(sha((source / name).read_bytes()), digest)
                self.assertEqual(stat.S_IMODE((source / name).stat().st_mode),
                                 0o500 if name.name == "e2e-init.sh" or name in (SCRIPT, CRICTL) else 0o400)
            for name, (raw, _) in self.frames.items():
                self.assertEqual((source / name).read_bytes(), raw)
            for name in self.asset_files:
                self.assertEqual((source / name).read_bytes(), (self.inputs["directory"] / name).read_bytes())
            altered = source / CRICTL
            altered.chmod(0o600)
            altered.write_bytes(b"not approved")
            with self.assertRaisesRegex(ValueError, "smoke input identity or checksum changed: crictl"):
                tree.verify(source)
        self.assertEqual(seen, [source])
        self.assertFalse(source.exists())

    def test_rejects_rebinding_and_inexact_frames(self):
        deployed, restored = self.frames
        wrong_attempt = json.loads(self.frames[restored][0]) | {"nonce": "2" * 32}
        raw = json.dumps(wrong_attempt).encode()
        for frames, error in (
            ({deployed: self.frames[deployed]}, "prepared fresh runtime frames"),
            (dict(self.frames) | {restored: (raw, sha(raw))}, "approved attempt or pin"),
            (dict(self.frames) | {restored: (self.frames[restored][0], "2" * 64)}, "approved attempt or pin"),
        ):
            with self.subTest(error=error), assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
                with self.assertRaisesRegex(ValueError, error):
                    self.assemble(source, frames=MappingProxyType(frames))
                self.assertEqual(list(source.iterdir()), [])
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "checked handoff paths"):
                self.assemble(source, inputs=self.inputs | {"bundle": self.inputs["asset_directory"] / "alien"})
            expired = replace(self.run_state, not_after=self.expiry - timedelta(minutes=10))
            with self.assertRaisesRegex(ValueError, "assembly expired"):
                self.assemble(source, run=expired)

    @unittest.skipUnless(_has_source(), "needs the signed objects of SOURCE")
    def test_exact_coordinator_disk_uuid_is_sealed_read_only(self):
        raw = sqlite_cri_uuid_bytes(self.run_state.guest.name, "4ced942c-b266-44cf-86a6-6d241fc091ad")
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            frames = dict(self.frames) | {SQLITE_CRI_UUID_FILE: (raw, "2" * 64)}
            with self.assertRaisesRegex(ValueError, "UUID launch data differs from its pin"):
                self.assemble(source, frames=frames)
            self.assertEqual(list(source.iterdir()), [])
            frames[SQLITE_CRI_UUID_FILE] = (raw, sha(raw))
            tree = self.assemble(source, frames=frames)
            path = source / SQLITE_CRI_UUID_FILE
            self.assertIn(path.relative_to(source), tree.input_files)
            self.assertEqual(path.read_bytes(), raw)
            self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o400)
            tree.verify(source)

    @unittest.skipUnless(_has_source(), "needs the signed objects of SOURCE")
    def test_explicit_supplement_uses_fixed_read_only_path_and_checks_its_pin(self):
        archive = self.root / "private-etcd.tar"
        digest = put(archive, b"approved supplemental fixture")
        preload = assembly.etcd_preload
        loader = self.root / "private-loader"
        loader_digest = put(loader, b"approved preload executable fixture")
        loader_pin = (loader, loader_digest)
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            tree = self.assemble(source, supplemental_etcd=(archive, digest), etcd_preload_binary=loader_pin)
            self.assertTrue(preload.INPUTS <= set(tree.input_files))
            tree.verify(source)
            self.assertEqual((source / preload.ARCHIVE).read_bytes(), archive.read_bytes())
            self.assertEqual(stat.S_IMODE((source / preload.ARCHIVE).stat().st_mode), 0o400)
            self.assertEqual(sha((source / preload.SCRIPT).read_bytes()), preload.SCRIPT_SHA256)
            self.assertEqual(stat.S_IMODE((source / preload.BINARY).stat().st_mode), 0o500)
            self.assertEqual(sha((source / preload.BINARY).read_bytes()), loader_digest)
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "input digest or size mismatch: supplemental-etcd.tar"):
                self.assemble(source, supplemental_etcd=(archive, "2" * 64), etcd_preload_binary=loader_pin)
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "requires both approved etcd tar and loader"):
                self.assemble(source, supplemental_etcd=(archive, digest))

    @unittest.skipUnless(_has_source(), "needs the signed objects of SOURCE")
    def test_changed_binary_does_not_yield_and_failed_teardown_retains_source(self):
        binary = self.inputs["linux_binaries"]["amd64"]
        binary.unlink()
        put(binary, b"wrong bytes")
        seen = []

        def unconfirmed(source):
            seen.append(source)
            return False

        with self.assertRaisesRegex(RuntimeError, "teardown unconfirmed"):
            with assembly.own_fresh_guest_source(self.root, unconfirmed) as source:
                with self.assertRaisesRegex(ValueError, "input digest or size mismatch"):
                    self.assemble(source)
        self.assertEqual(seen, [source])
        self.assertTrue(source.is_dir())

    @unittest.skipUnless(_has_source(), "needs the signed objects of SOURCE")
    def test_wrong_crictl_arch_and_fixture_digest_fail_closed(self):
        raw = self.crictl.read_bytes()
        self.crictl.unlink()
        wrong_arch = put(self.crictl, raw[:18] + b"\xb7\x00" + raw[20:])
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "Linux amd64 executable"):
                self.assemble(source, crictl_sha256=wrong_arch)
        name = min(self.fixtures)
        path, _ = self.fixtures[name]
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "input digest or size mismatch"):
                self.assemble(source, fixtures=self.fixtures | {name: (path, "2" * 64)})

    def test_signed_harness_rejects_another_signed_source_with_different_bytes(self):
        other_source = "4d349149b6b1e25238f2ac8851ec4b4cf40cdb5a"
        binding = self.binding | {"source_sha": other_source}
        identity = _attempt_identity(binding, self.run_state.nonce)
        run = replace(self.run_state, binding_sha256=identity["binding_sha256"])
        frames = {}
        for name, (raw, _) in self.frames.items():
            changed = json.dumps(json.loads(raw) | identity).encode()
            frames[name] = (changed, sha(changed))
        with assembly.own_fresh_guest_source(self.root, lambda _: True) as source:
            with self.assertRaisesRegex(ValueError, "forward harness digest mismatch"):
                self.assemble(source, run=run, inputs=self.inputs | {"binding": binding}, frames=frames)
