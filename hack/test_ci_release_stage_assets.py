import hashlib
import os
import shutil
import stat
import subprocess
import tempfile
import unittest
import warnings
import zipfile
from pathlib import Path
from unittest.mock import patch

from release_stage_assets import SIGNATURE, SUMS, verify_assets


def digest(data):
    return hashlib.sha256(data).hexdigest()


class StageAssetsTests(unittest.TestCase):
    version = "v1.2.3"
    source = "a" * 40
    index = "sha256:" + "b" * 64
    amd64 = f"bedrock-{version}-linux-amd64"
    arm64 = f"bedrock-{version}-linux-arm64"
    bundle = f"bedrock-{version}-bundle-amd64.tar.zst"

    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.path = self.root / "assets.zip"
        payloads = {self.amd64: b"amd64", self.arm64: b"arm64", self.bundle: b"one-two"}
        self.sums = "".join(f"{digest(data)}  {name}\n" for name, data in payloads.items()).encode()
        self.files = {
            self.amd64: b"amd64", self.arm64: b"arm64", f"{self.bundle}.part00": b"one-",
            f"{self.bundle}.part01": b"two", SUMS: self.sums, SIGNATURE: b"fixture signature",
        }
        self.cosign = self.enterContext(patch("release_stage_assets.subprocess.run"))

    def write_zip(self, entries):
        with zipfile.ZipFile(self.path, "w") as archive:
            for name, payload in entries:
                archive.writestr(name, payload)
        self.path.chmod(0o600)

    def verify(self, **overrides):
        arguments = {
            "out_parent": self.root, "version": self.version, "source_sha": self.source,
            "artifact_digest": f"sha256:{digest(self.path.read_bytes())}", "bedrock_index": self.index,
        } | overrides
        return verify_assets(self.path, **arguments)

    def assert_no_assets(self):
        self.assertEqual(list(self.root.iterdir()), [self.path])

    def test_exact_payload_and_cosign_identity(self):
        self.write_zip(reversed(list(self.files.items())))
        observed = self.verify()
        directory = Path(observed["asset_directory"])
        self.assertEqual({path.name: path.read_bytes() for path in directory.iterdir()}, self.files)
        self.assertEqual(observed["binding"], {
            "bedrock_index": self.index, "bundle_sha256": digest(b"one-two"),
            "sha256sums_sha256": digest(self.sums),
        })
        calls = [call.args[0] for call in self.cosign.call_args_list]
        identity = [
            "--certificate-identity",
            "https://github.com/cloudyfolks-io/bedrock/.github/workflows/release.yml@refs/heads/main",
            "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com",
            "--certificate-github-workflow-sha", self.source,
        ]
        self.assertEqual(calls, [
            ["cosign", "verify-blob", *identity, "--bundle", SIGNATURE, SUMS],
            ["cosign", "verify", *identity, f"ghcr.io/cloudyfolks-io/bedrock@{self.index}"],
        ])
        self.assertTrue(all(call.kwargs["check"] for call in self.cosign.call_args_list))

    def test_zip_digest_mismatch_never_extracts(self):
        self.write_zip(self.files.items())
        with self.assertRaisesRegex(ValueError, "ZIP differs"):
            self.verify(artifact_digest="sha256:" + "1" * 64)
        self.cosign.assert_not_called()
        self.assert_no_assets()

    def test_zip_changed_in_place_before_extraction_finishes(self):
        self.write_zip(self.files.items())
        copy = shutil.copyfileobj

        def change_and_copy(*args):
            os.utime(self.path, ns=(0, 0))
            return copy(*args)

        with patch("release_stage_assets.shutil.copyfileobj", side_effect=change_and_copy):
            with self.assertRaisesRegex(ValueError, "ZIP changed"):
                self.verify()
        self.cosign.assert_not_called()
        self.assert_no_assets()

    def test_zip_symlink_is_refused(self):
        self.write_zip(self.files.items())
        real_path = self.path.rename(self.root / "real.zip")
        self.path.symlink_to(real_path)
        with self.assertRaises(OSError):
            self.verify()
        self.cosign.assert_not_called()

    def test_zip_rejects_duplicate_traversal_and_nonconsecutive_parts(self):
        files = list(self.files.items())
        for entries in (
            [*files, files[0]],
            [*files, ("../outside", b"outside")],
            [(name.replace(".part01", ".part02"), data) for name, data in files],
        ):
            with self.subTest(entries=entries), warnings.catch_warnings():
                warnings.simplefilter("ignore", UserWarning)
                self.write_zip(entries)
                with self.assertRaisesRegex(ValueError, "archive entries"):
                    self.verify()
                self.assert_no_assets()
        self.cosign.assert_not_called()

    def test_zip_rejects_link(self):
        entry = zipfile.ZipInfo(self.amd64)
        entry.create_system = 3
        entry.external_attr = (stat.S_IFLNK | 0o777) << 16
        files = dict(self.files)
        self.write_zip([(entry, files.pop(self.amd64)), *files.items()])
        with self.assertRaisesRegex(ValueError, "entry type"):
            self.verify()
        self.cosign.assert_not_called()
        self.assert_no_assets()

    def test_rejects_inconsistent_payload_and_ambiguous_sums(self):
        for name, payload, error in (
            (self.amd64, b"modified", "checksum mismatch"),
            (self.bundle + ".part01", b"modified", "reassembled bundle"),
            (SUMS, self.sums * 2, "duplicate SHA256SUMS"),
        ):
            with self.subTest(name=name):
                self.write_zip((self.files | {name: payload}).items())
                with self.assertRaisesRegex(ValueError, error):
                    self.verify()
                self.assert_no_assets()

    def test_no_assets_on_failed_blob_or_image_signature(self):
        self.write_zip(self.files.items())
        failure = subprocess.CalledProcessError(1, ["cosign"])
        for calls in ([failure], [None, failure]):
            with self.subTest(calls=calls):
                self.cosign.side_effect = calls
                with self.assertRaises(subprocess.CalledProcessError):
                    self.verify()
                self.assert_no_assets()


if __name__ == "__main__":
    unittest.main()
