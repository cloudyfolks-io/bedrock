import gzip
import hashlib
import io
import json
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from release_stage_oci import OCI_CONFIG, OCI_IMAGE, OCI_INDEX, OCI_LAYER, verify_layout
from test_ci_release_stage import run_step, stage_step, stub_tool


class OfflineStageTest(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.oci = self.root / "bedrock-oci"
        self.blobs = self.oci / "blobs/sha256"
        self.blobs.mkdir(parents=True)
        (self.oci / "oci-layout").write_text('{"imageLayoutVersion":"1.0.0"}')
        self.dist = self.root / "dist"
        self.dist.mkdir()
        self.metadata = self.dist / "bedrock-oci.build-metadata.json"
        layer = io.BytesIO()
        with tarfile.open(fileobj=layer, mode="w") as archive:
            data = b"release contents\n"
            member = tarfile.TarInfo("release/release.yaml")
            member.size = len(data)
            archive.addfile(member, io.BytesIO(data))
        self.layer_tar = layer.getvalue()
        self.layer_gzip = gzip.compress(self.layer_tar, mtime=0)
        self.diff_id = "sha256:" + hashlib.sha256(self.layer_tar).hexdigest()
        self.write_images()

    def write_images(self, *, arm64_config=None, arm64_layer=None):
        for path in self.blobs.iterdir():
            path.unlink()
        self.children = []
        self.configs = {}
        for arch in ("amd64", "arm64"):
            platform = {"os": "linux", "architecture": arch}
            if arch == "arm64":
                platform["variant"] = "v8"
            config = dict(platform, rootfs={"type": "layers", "diff_ids": [self.diff_id]})
            data = self.layer_gzip
            if arch == "arm64":
                config.update(arm64_config or {})
                if arm64_layer is not None:
                    data = arm64_layer
            self.configs[arch] = self.make_blob(OCI_CONFIG, config)
            layer = self.make_blob(OCI_LAYER, data)
            child = self.make_blob(OCI_IMAGE, {
                "schemaVersion": 2, "mediaType": OCI_IMAGE, "config": self.configs[arch], "layers": [layer],
            })
            self.children.append(dict(child, platform=platform))
        self.write_index()

    def make_blob(self, media_type, value):
        raw = value if isinstance(value, bytes) else json.dumps(value).encode()
        digest = hashlib.sha256(raw).hexdigest()
        (self.blobs / digest).write_bytes(raw)
        return {"digest": f"sha256:{digest}", "size": len(raw), "mediaType": media_type}

    def write_index(self):
        raw = json.dumps({"schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": self.children}, indent=2).encode()
        self.index = self.make_blob(OCI_INDEX, raw)
        self.digest = self.index["digest"]
        self.raw_index = raw
        alias = {"org.opencontainers.image.ref.name": "latest"}
        (self.oci / "index.json").write_text(json.dumps({
            "schemaVersion": 2, "mediaType": OCI_INDEX, "manifests": [dict(self.index, annotations=alias)],
        }))
        self.metadata.write_text(json.dumps({
            "containerimage.digest": self.digest, "containerimage.descriptor": self.index,
        }))

    def test_complete_layout_uses_exact_buildx_index_and_both_platforms(self):
        verified = verify_layout(self.oci, self.metadata)
        self.assertEqual(verified, {
            "index": self.digest,
            "platforms": dict(zip(("linux/amd64", "linux/arm64"), (child["digest"] for child in self.children))),
        })

    def test_rejects_mismatched_build_metadata(self):
        self.metadata.write_text(self.metadata.read_text().replace(self.digest, "sha256:" + "1" * 64, 1))
        with self.assertRaisesRegex(ValueError, "differs from the Buildx output"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_raw_index_reformatted_at_the_pinned_path(self):
        raw_path = self.blobs / self.digest.removeprefix("sha256:")
        raw_path.write_bytes(self.raw_index.replace(b"\n", b" "))
        with self.assertRaisesRegex(ValueError, "blob digest mismatch"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_missing_arm64_blob(self):
        (self.blobs / self.configs["arm64"]["digest"].removeprefix("sha256:")).unlink()
        with self.assertRaises(FileNotFoundError):
            verify_layout(self.oci, self.metadata)

    def test_rejects_case_alias_in_digest_bound_image_manifest(self):
        old = self.children[0]
        image = json.loads((self.blobs / old["digest"].removeprefix("sha256:")).read_bytes())
        image["Layers"] = []
        self.children[0] = self.make_blob(OCI_IMAGE, image) | {"platform": old["platform"]}
        self.write_index()
        with self.assertRaisesRegex(ValueError, "noncanonical OCI metadata field name"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_inline_descriptor_data_by_presence(self):
        wrapper = self.oci / "index.json"
        for path, descriptor in (
            (wrapper, lambda doc: doc["manifests"][0]),
            (self.metadata, lambda doc: doc["containerimage.descriptor"]),
        ):
            original = path.read_text()
            for value in ("", None, "eA=="):
                with self.subTest(path=path.name, value=value):
                    doc = json.loads(original)
                    descriptor(doc)["data"] = value
                    path.write_text(json.dumps(doc))
                    with self.assertRaisesRegex(ValueError, "inline OCI descriptor data is not supported"):
                        verify_layout(self.oci, self.metadata)
            path.write_text(original)

    def test_rejects_duplicate_platform(self):
        self.children.append(self.children[0])
        self.write_index()
        with self.assertRaisesRegex(ValueError, "duplicate OCI platform"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_extra_blob(self):
        self.make_blob(OCI_LAYER, b"unreferenced")
        with self.assertRaisesRegex(ValueError, "unreferenced OCI blobs"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_malformed_arm64_rootfs(self):
        for rootfs in (
            None,
            {"type": "wrong", "diff_ids": [self.diff_id]},
            {"type": "layers", "diff_ids": []},
            {"type": "layers", "diff_ids": ["invalid"]},
        ):
            with self.subTest(rootfs=rootfs):
                self.write_images(arm64_config={"rootfs": rootfs})
                with self.assertRaisesRegex(ValueError, "invalid OCI image root filesystem metadata for linux/arm64"):
                    verify_layout(self.oci, self.metadata)

    def test_rejects_wrong_arm64_config_architecture(self):
        self.write_images(arm64_config={"architecture": "amd64", "variant": ""})
        with self.assertRaisesRegex(ValueError, "OCI image config does not match Linux/arm64"):
            verify_layout(self.oci, self.metadata)

    def test_rejects_mislabeled_or_truncated_gzip(self):
        for raw in (self.layer_tar, self.layer_gzip[:-1]):
            with self.subTest(size=len(raw)):
                self.write_images(arm64_layer=raw)
                with self.assertRaisesRegex(ValueError, "invalid gzip data for OCI layer"):
                    verify_layout(self.oci, self.metadata)

    def test_rejects_diff_id_mismatch_on_shared_layer(self):
        rootfs = {"type": "layers", "diff_ids": ["sha256:" + "1" * 64]}
        self.write_images(arm64_config={"rootfs": rootfs})
        with self.assertRaisesRegex(ValueError, "OCI layer diff ID mismatch for linux/arm64"):
            verify_layout(self.oci, self.metadata)

    def test_uncompressed_byte_budget_counts_shared_layer_once(self):
        with patch("release_stage_oci.MAX_UNCOMPRESSED_BYTES", len(self.layer_tar)):
            verify_layout(self.oci, self.metadata)
        with patch("release_stage_oci.MAX_UNCOMPRESSED_BYTES", len(self.layer_tar) - 1):
            with self.assertRaisesRegex(ValueError, "OCI layers exceed the uncompressed byte limit"):
                verify_layout(self.oci, self.metadata)

    def test_archive_step_preserves_bytes_and_rejects_arm64_release_mismatch(self):
        workspace = Path(__file__).resolve().parents[1]
        (self.root / "hack").symlink_to(workspace / "hack", target_is_directory=True)
        release = self.dist / "release"
        release.mkdir()
        (release / "release.yaml").write_text("release contents\n")
        binary = self.root / "bin"
        binary.mkdir()
        stub_tool(binary, "bedrock", '[[ $1 == release && $2 == verify-fabric && -f $4/release.yaml ]]')
        tools = self.root / "tools"
        tools.mkdir()
        (tools / "python3").symlink_to(sys.executable)
        diff = subprocess.run(("/usr/bin/diff", "--help"), capture_output=True)
        if b"--no-dereference" not in diff.stdout:
            stub_tool(tools, "diff", '[[ $3 == --no-dereference ]]; exec /usr/bin/diff "$1" "$2" "${@:4}"')
        stub_tool(tools, "docker", '''
            [[ $* == *"type=local,platform-split=true,dest=$RUNNER_TEMP/bedrock-image-release"* ]]
            [[ $* == *"staged=oci-layout://$RUNNER_TEMP/bedrock-oci@$EXPECTED_DIGEST"* ]]
            [[ $(cat) == *"COPY --from=source /release/ /release/"* ]]
            output="$RUNNER_TEMP/bedrock-image-release"
            for arch in amd64 arm64; do
              mkdir -p "$output/linux_$arch"
              cp -R dist/release "$output/linux_$arch/"
            done
            if [[ $DIFFERENT == yes ]]; then
              printf 'different' > "$output/linux_arm64/release/release.yaml"
            fi
        ''')
        env = {
            "PATH": f"{tools}:{Path(shutil.which('jq')).parent}:{os.defpath}",
            "PYTHONDONTWRITEBYTECODE": "1", "RUNNER_TEMP": str(self.root), "EXPECTED_DIGEST": self.digest,
        }
        step = stage_step("Verify and archive the exact Bedrock image")
        result, output = run_step(step, "GITHUB_OUTPUT", dict(env, DIFFERENT="yes"), cwd=self.root)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("linux_arm64/release/release.yaml", result.stdout)
        self.assertEqual(output, "")
        archive = f"bedrock-oci-{self.digest.removeprefix('sha256:')}.tar"
        self.assertFalse((self.dist / archive).exists())
        result, output = run_step(step, "GITHUB_OUTPUT", dict(env, DIFFERENT="no"), cwd=self.root)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(output, f"digest={self.digest}\narchive={archive}\n")
        with tarfile.open(self.dist / archive) as artifact:
            target = f"blobs/sha256/{self.digest.removeprefix('sha256:')}"
            self.assertEqual(
                {member.name for member in artifact.getmembers() if member.isfile()},
                {"oci-layout", "index.json", *(f"blobs/sha256/{path.name}" for path in self.blobs.iterdir())},
            )
            self.assertEqual(artifact.extractfile(target).read(), self.raw_index)

    def test_signed_attestation_binds_attempt_and_exact_payload_bytes(self):
        prefix = "bedrock-v1.0.0"
        bundle = f"{prefix}-bundle-amd64.tar.zst"
        archive = f"bedrock-oci-{self.digest.removeprefix('sha256:')}.tar"
        release = self.dist / "release"
        release.mkdir()
        fabric = "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + "f" * 64
        (release / "images.txt").write_text(f"{fabric}\n")
        payload = {
            f"{prefix}-linux-amd64": b"amd64",
            f"{prefix}-linux-arm64": b"arm64",
            f"{bundle}.part00": b"split0",
            f"{bundle}.part01": b"split1",
            "SHA256SUMS": f"{'a' * 64}  {bundle}\n".encode(),
            "SHA256SUMS.sigstore.json": b"checksum signature",
            archive: b"OCI archive",
            self.metadata.name: self.metadata.read_bytes(),
        }
        for name, content in payload.items():
            (self.dist / name).write_bytes(content)
        (self.root / "bedrock-oci-verified.json").write_text(json.dumps(verify_layout(self.oci, self.metadata)))
        tools = self.root / "tools"
        tools.mkdir()
        (tools / "python3").symlink_to(sys.executable)
        if not shutil.which("sha256sum", path=os.defpath):
            stub_tool(tools, "sha256sum", 'exec /usr/bin/shasum -a 256 "$@"')
        if subprocess.run(("/usr/bin/stat", "-c", "%s", self.metadata), capture_output=True).returncode != 0:
            stub_tool(tools, "stat", '[[ $* == "-c %s -- "* ]]; exec /usr/bin/stat -f %z "$4"')
        stub_tool(tools, "cosign", '''
            [[ $* == "sign-blob --yes --bundle staging-attestation.sigstore.json staging-attestation.json" ]]
            cp "$5" "$4"
        ''')
        env = {
            "PATH": f"{tools}:{Path(shutil.which('jq')).parent}:{os.defpath}", "RUNNER_TEMP": str(self.root),
            "GITHUB_REPOSITORY": "cloudyfolks-io/bedrock", "GITHUB_SHA": "b" * 40,
            "GITHUB_RUN_ID": "30152953733", "GITHUB_RUN_ATTEMPT": "2",
            "ARTIFACT_NAME": "offline-assets-2", "OCI_ARCHIVE": archive,
            "BEDROCK_IMAGE_REPOSITORY": "ghcr.io/cloudyfolks-io/bedrock",
            "RELEASE_VERSION": "v1.0.0", "RELEASE_DIGEST": self.digest,
        }
        result, _ = run_step(stage_step("Sign the offline staging attestation"), "GITHUB_OUTPUT", env, cwd=self.dist)
        self.assertEqual(result.returncode, 0, result.stderr)
        signed = (self.dist / "staging-attestation.sigstore.json").read_bytes()
        self.assertEqual(signed, (self.dist / "staging-attestation.json").read_bytes())
        attestation = json.loads(signed)
        self.assertEqual(attestation["schema"], "bedrock-offline-staging/v1")
        self.assertEqual(attestation["run_id"], 30152953733)
        self.assertEqual(attestation["run_attempt"], 2)
        self.assertEqual(attestation["artifact_name"], "offline-assets-2")
        self.assertEqual(attestation["bedrock_image"], f"ghcr.io/cloudyfolks-io/bedrock:v1.0.0@{self.digest}")
        self.assertEqual(attestation["fabric_ref"], fabric)
        self.assertEqual(attestation["oci"]["index"], self.digest)
        self.assertEqual(attestation["oci"]["archive"], archive)
        self.assertEqual(attestation["files"], [
            {"name": name, "size": len(data), "digest": f"sha256:{hashlib.sha256(data).hexdigest()}"}
            for name, data in sorted(payload.items())
        ])
        (self.dist / archive).unlink()
        (self.dist / "staging-attestation.sigstore.json").unlink()
        result, _ = run_step(stage_step("Sign the offline staging attestation"), "GITHUB_OUTPUT", env, cwd=self.dist)
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.dist / "staging-attestation.sigstore.json").exists())
