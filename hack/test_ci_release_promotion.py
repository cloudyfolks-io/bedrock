import hashlib
import io
import json
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest.mock import Mock, patch

import release_promotion as promotion
from release_stage_assets import SIGNATURE, SUMS
from test_ci_smoke_receipt import fixture
from test_ci_stage_provenance import NOW, SOURCE, responses


class PromotionTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.scratch = self.root / "private"
        self.scratch.mkdir(mode=0o700)
        self.zip = self.root / "fixture.zip"
        self.evidence = responses()
        self.receipt = fixture()
        self.binding = self.receipt["binding"]
        self.binding["source_sha"] = SOURCE
        self.endpoint = f"{promotion.API}/actions/artifacts/{self.binding['artifact_id']}"
        self.attempt = f"{promotion.API}/actions/runs/{self.binding['run_id']}/attempts/{self.binding['run_attempt']}"
        self.cosign = Mock()

    def create_artifact(self, *, version=None):
        tag = self.binding["tag"]
        prefix = f"bedrock-{tag}"
        index = self.binding["bedrock_index"]
        fabric = self.binding["fabric_ref"]
        bedrock = f"ghcr.io/{promotion.REPOSITORY}:{tag}@{index}"
        binary = {"amd64": b"amd64 fixture", "arm64": b"arm64 fixture"}
        bin_sums = {arch: hashlib.sha256(data).hexdigest() for arch, data in binary.items()}
        metadata = {
            "bundle.yaml": json.dumps({
                "version": version or tag, "arch": "amd64", "image": bedrock, "imageDigest": index,
                "images": [{"ref": ref, "digest": ref.split("@")[1]} for ref in (bedrock, fabric)],
            }).encode(),
            "release/release.yaml": json.dumps({
                "version": tag, "image": bedrock, "images": [bedrock, fabric],
                "components": [{"name": "fabric", "version": "1.2.7"}], "bedrockChecksums": bin_sums,
            }).encode(),
            "release/images.txt": (bedrock + "\n" + fabric + "\n").encode(),
        }
        stream = io.BytesIO()
        with tarfile.open(fileobj=stream, mode="w") as archive:
            directory = tarfile.TarInfo("release/")
            directory.type = tarfile.DIRTYPE
            archive.addfile(directory)
            for name, data in metadata.items():
                member = tarfile.TarInfo(name)
                member.size = len(data)
                archive.addfile(member, io.BytesIO(data))
        # Use the real decoder's format in the fixture.
        bundle = subprocess.check_output(("zstd", "-qc"), input=stream.getvalue())
        bundle_name = f"{prefix}-bundle-amd64.tar.zst"
        files = {f"{prefix}-linux-{arch}": data for arch, data in binary.items()}
        sums = "".join(f"{hashlib.sha256(data).hexdigest()}  {name}\n"
                       for name, data in (files | {bundle_name: bundle}).items()).encode()
        files.update({
            SUMS: sums, SIGNATURE: b"staging signature",
            f"{bundle_name}.part00": bundle[:32], f"{bundle_name}.part01": bundle[32:],
        })
        with zipfile.ZipFile(self.zip, "w") as archive:
            for name, data in files.items():
                archive.writestr(name, data)
        self.binding.update(
            artifact_digest=f"sha256:{hashlib.sha256(self.zip.read_bytes()).hexdigest()}",
            bundle_sha256=hashlib.sha256(bundle).hexdigest(), sha256sums_sha256=hashlib.sha256(sums).hexdigest(),
        )
        self.evidence["artifact"].update(
            digest=self.binding["artifact_digest"], size_in_bytes=self.zip.stat().st_size,
        )
        return files

    def gate(self):
        data = json.dumps(self.receipt).encode()
        digest = hashlib.sha256(data).hexdigest()
        signer = "B" * 40
        evidence = {
            self.endpoint: self.evidence["artifact"],
            f"{self.attempt}/jobs?per_page=100": [{"jobs": self.evidence["jobs"]}],
            promotion.API: self.evidence["repository"],
            self.attempt: self.evidence["attempt"],
        }
        provider = (
            sys.executable, "-c",
            "import pathlib,sys; assert sys.argv[1] == sys.argv[3];"
            "sys.stdout.buffer.write(pathlib.Path(sys.argv[2]).read_bytes())",
            f"{self.endpoint}/zip", str(self.zip),
        )
        verify = promotion.verify_stage_provenance
        with (
            patch.object(promotion, "admission", return_value=(self.evidence["main"], data, digest, signer, [signer])),
            patch.object(promotion, "approved_fabric", return_value=self.binding["fabric_ref"]),
            patch.object(promotion, "github", side_effect=lambda endpoint, *args: evidence[endpoint]),
            patch.object(promotion, "verify_stage_provenance", side_effect=lambda *a, **kw: verify(*a, **kw, now=NOW)),
            patch.object(promotion, "GH", provider),
            patch("release_stage_assets.subprocess.run", self.cosign),
        ):
            return promotion.verify_promotion({}, self.scratch)

    def test_one_pinned_zip_yields_exact_payload_and_is_removed(self):
        files = self.create_artifact()
        with patch.object(promotion, "download_artifact", wraps=promotion.download_artifact) as download:
            directory, digest = self.gate()
        download.assert_called_once_with(f"{self.endpoint}/zip", self.scratch / "actions.zip", self.zip.stat().st_size)
        self.assertFalse((self.scratch / "actions.zip").exists())
        self.assertEqual(digest, self.binding["bedrock_index"])
        self.assertEqual({path.name: path.read_bytes() for path in directory.iterdir()}, files)
        self.assertEqual(self.cosign.call_count, 2)

    def test_missing_stage_and_bad_bundle_cannot_pass(self):
        self.create_artifact(version="v9.9.9")
        self.evidence["artifact"]["expired"] = True
        with patch.object(promotion, "download_artifact") as download:
            with self.assertRaisesRegex(ValueError, "staging input rejected"):
                self.gate()
        download.assert_not_called()
        self.evidence["artifact"]["expired"] = False
        with self.assertRaisesRegex(ValueError, "bundle metadata.version mismatch"):
            self.gate()

    def test_missing_reviewed_keys_gate_before_github_lookup(self):
        tag = self.binding["tag"]
        env = {
            "GITHUB_REF": f"refs/tags/{tag}", "GITHUB_REF_NAME": tag,
            "GITHUB_WORKFLOW_SHA": SOURCE, "GITHUB_EVENT_NAME": "push", "GITHUB_REPOSITORY": promotion.REPOSITORY,
            "GITHUB_REF_PROTECTED": "true", "GITHUB_WORKFLOW_REF": f"{promotion.REPOSITORY}/{promotion.RELEASE_WORKFLOW}@refs/tags/{tag}",
        }
        with (
            patch.object(promotion, "git", side_effect=[(SOURCE + "\n").encode(), ValueError("missing")]),
            patch.object(promotion, "github") as github,
        ):
            with self.assertRaisesRegex(ValueError, "reviewed promotion keyring and fingerprint files are required"):
                promotion.admission(env, self.scratch)
        github.assert_not_called()

    def test_stale_gate_cannot_authorize_a_tag(self):
        tag = self.binding["tag"]
        workflow = promotion.RELEASE_WORKFLOW
        env = {
            "GITHUB_REF": f"refs/tags/{tag}", "GITHUB_REF_NAME": tag,
            "GITHUB_WORKFLOW_SHA": SOURCE, "GITHUB_EVENT_NAME": "push", "GITHUB_REPOSITORY": promotion.REPOSITORY,
            "GITHUB_REF_PROTECTED": "true", "GITHUB_WORKFLOW_REF": f"{promotion.REPOSITORY}/{workflow}@refs/tags/{tag}",
        }
        main = self.evidence["main"]
        tip = main["commit"]["sha"]
        remote = {
            f"{promotion.API}/branches/main": main,
            f"{promotion.API}/compare/{SOURCE}...{tip}?per_page=1": {
                "status": "ahead", "base_commit": {"sha": SOURCE}, "merge_base_commit": {"sha": SOURCE},
            },
            f"{promotion.API}/contents/{workflow}?ref={tip}": {"type": "file", "path": workflow, "sha": "C" * 40},
        }
        with (
            patch.object(promotion, "git", side_effect=[SOURCE.encode(), b"keyring", b"B" * 40, b"D" * 40]),
            patch.object(promotion, "github", side_effect=remote.__getitem__),
            patch.object(promotion, "verify_smoke_tag") as verify_tag,
        ):
            with self.assertRaisesRegex(ValueError, "current main .*sha mismatch"):
                promotion.admission(env, self.scratch)
        verify_tag.assert_not_called()
