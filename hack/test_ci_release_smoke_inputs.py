import hashlib
import json
import stat
import tempfile
import unittest
import zipfile
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

import release_offline_staging as staging
import release_smoke_inputs as inputs
from release_stage_assets import SIGNATURE, SUMS
from test_ci_release_promotion import image_layout
from test_ci_smoke_receipt import fixture


def sha256(data):
    return hashlib.sha256(data).hexdigest()


class SmokeInputsTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.scratch = root / "private"
        self.scratch.mkdir(mode=0o700)
        self.zip = root / "fixture.zip"
        self.trusted_root = root / "trusted-root.json"
        self.trusted_root.write_text("{}")
        self.binding = fixture()["binding"]
        self.binding["fabric_ref"] = inputs.FABRIC_REF
        self.pins = {
            "k0s_version": "v1.36.3+k0s.1",
            "k0s_airgap_digest": "sha256:" + "a" * 64,
            "fabric_verifier_digest": "sha256:" + "b" * 64,
        }
        self.approval = {
            **self.pins, "binding": self.binding, "expires_at": datetime.now(timezone.utc) + timedelta(hours=1),
        }
        self.verify_blob = self.enterContext(patch.object(staging, "verify_blob"))
        # Packed bundle verification has its own tests, including its Linux-only Fabric verifier.
        self.verify_bundle = self.enterContext(patch.object(staging, "verify_bundle"))

    def create_artifact(self):
        tag = self.binding["tag"]
        prefix = f"bedrock-{tag}"
        bedrock, _, self.raw, metadata, platforms = image_layout(
            f"ghcr.io/{staging.REPOSITORY}:{tag}", include_raw=True,
        )
        index = bedrock.split("@")[1]
        raw_name = f"bedrock-oci-{index.removeprefix('sha256:')}.tar"
        self.bundle_name = f"{prefix}-bundle-amd64.tar.zst"
        self.bundle = b"first part" + b"second part"
        self.binaries = {f"{prefix}-linux-{arch}": arch.encode() for arch in ("amd64", "arm64")}
        sums = "".join(f"{sha256(data)}  {name}\n" for name, data in (
            self.binaries | {self.bundle_name: self.bundle}
        ).items()).encode()
        files = {
            **self.binaries, SUMS: sums, SIGNATURE: b"fixture",
            f"{self.bundle_name}.part01": b"second part", f"{self.bundle_name}.part00": b"first part",
            raw_name: self.raw, staging.BUILD_METADATA: metadata,
        }
        attestation = {
            "schema": staging.SCHEMA, "repository": staging.REPOSITORY, "version": tag,
            "source_sha": self.binding["source_sha"], "run_id": self.binding["run_id"],
            "run_attempt": self.binding["run_attempt"], "artifact_name": f"offline-assets-{self.binding['run_attempt']}",
            "bedrock_image": bedrock, "fabric_ref": self.binding["fabric_ref"],
            "bundle_digest": f"sha256:{sha256(self.bundle)}",
            "oci": {"archive": raw_name, "build_metadata": staging.BUILD_METADATA, "index": index, "platforms": platforms},
            "files": [{"name": name, "size": len(data), "digest": f"sha256:{sha256(data)}"}
                      for name, data in sorted(files.items())],
        }
        with zipfile.ZipFile(self.zip, "w") as archive:
            for name, content in files.items():
                archive.writestr(name, content)
            archive.writestr(staging.ATTESTATION, json.dumps(attestation))
            archive.writestr(staging.ATTESTATION_SIGNATURE, b"fixture")
        self.zip.chmod(0o600)
        self.binding.update(
            bedrock_index=index, bundle_sha256=sha256(self.bundle),
            sha256sums_sha256=sha256(sums), artifact_digest=f"sha256:{sha256(self.zip.read_bytes())}",
        )

    def prepare(self):
        return inputs.prepare_smoke_inputs(
            self.zip, out_parent=self.scratch, approval=self.approval, trusted_root=self.trusted_root,
        )

    def test_returns_exact_private_bytes_after_staging_verification(self):
        self.create_artifact()
        result = self.prepare()
        self.assertEqual(list(self.scratch.iterdir()), [result["directory"]])
        self.assertEqual(result["binding"], self.binding)
        self.assertEqual(result["expires_at"], self.approval["expires_at"])
        self.assertEqual(result["raw_oci"].read_bytes(), self.raw)
        index = self.binding["bedrock_index"].removeprefix("sha256:")
        self.assertEqual(sha256((result["oci_layout"] / "blobs/sha256" / index).read_bytes()), index)
        self.assertEqual(result["bundle"].read_bytes(), self.bundle)
        self.assertEqual(set(result["linux_binaries"]), {"amd64", "arm64"})
        for binary in result["linux_binaries"].values():
            self.assertEqual(binary.read_bytes(), self.binaries[binary.name])
            self.assertEqual(stat.S_IMODE(binary.stat().st_mode), 0o500)
        for path in (result["directory"], *result["directory"].rglob("*")):
            self.assertEqual(stat.S_IMODE(path.stat().st_mode) & 0o077, 0)
        self.assertEqual(self.verify_blob.call_count, 2)
        self.verify_bundle.assert_called_once_with(result["asset_directory"], self.binding, inputs.FABRIC_REF, self.pins)

    def test_rejects_unapproved_fabric_identity_or_missing_verifier_pins_before_reading_zip(self):
        for ref in (inputs.FABRIC_REF.replace("v1.2.7", "v1.2.6"), inputs.FABRIC_REF[:-1] + "0"):
            self.binding["fabric_ref"] = ref
            with self.subTest(ref=ref), self.assertRaisesRegex(ValueError, "confirmed Fabric"):
                self.prepare()
        self.binding["fabric_ref"] = inputs.FABRIC_REF
        del self.approval["fabric_verifier_digest"]
        with self.assertRaisesRegex(ValueError, "unexpected fields in smoke approval"):
            self.prepare()
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_rejects_assembled_bytes_changed_after_staging_verification(self):
        self.create_artifact()

        def verify_and_corrupt(*args, **kwargs):
            verified = staging.verify_offline_staging(*args, **kwargs)
            part = verified["asset_directory"] / f"{self.bundle_name}.part01"
            part.write_bytes(b"corruption")
            return verified

        with patch.object(inputs, "verify_offline_staging", side_effect=verify_and_corrupt):
            with self.assertRaisesRegex(ValueError, "assembled smoke bundle checksum mismatch"):
                self.prepare()
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_expired_approval_fails_before_verification_and_after_assembly(self):
        self.create_artifact()
        expires_at = self.approval["expires_at"]

        class Clock(datetime):
            current = datetime.now(timezone.utc)

            @classmethod
            def now(cls, tz):
                return cls.current.astimezone(tz)

        self.approval["expires_at"] = Clock.fromtimestamp(expires_at.timestamp(), timezone.utc)
        prepare_bundle = inputs._assemble_bundle

        def assemble_and_expire(*args):
            prepare_bundle(*args)
            Clock.current = expires_at

        with patch.object(inputs, "datetime", Clock), patch.object(inputs, "_assemble_bundle", assemble_and_expire):
            with self.assertRaisesRegex(ValueError, "staging artifact is expired"):
                self.prepare()
            self.assertEqual(list(self.scratch.iterdir()), [])
            self.verify_blob.reset_mock()
            with self.assertRaisesRegex(ValueError, "staging artifact is expired"):
                self.prepare()
            self.verify_blob.assert_not_called()
