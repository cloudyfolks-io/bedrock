import base64
import fcntl
import gzip
import hashlib
import io
import json
import os
import runpy
import shutil
import subprocess
import sys
import tarfile
import tempfile
import unittest
import zipfile
from contextlib import chdir, contextmanager
from dataclasses import replace
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import Mock, patch

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec

import release_offline_staging as staging
import release_pre_tag as pre_tag
import release_promotion as promotion
from release_bundle_contents import (
    IMAGE_NAME, IMAGE_REF, METADATA_LIMIT, BundleTarMember, image_file, tar_entries, verify_airgap_graph,
)
from release_stage_assets import SIGNATURE, SUMS
from test_ci_smoke_receipt import fixture
from test_ci_smoke_tag import run
from test_ci_stage_provenance import NOW, SOURCE, responses


def tar_bytes(files):
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w") as archive:
        for name, data in files.items():
            member = tarfile.TarInfo(name)
            if data is None:
                member.type = tarfile.DIRTYPE
                archive.addfile(member)
                continue
            member.size = len(data)
            archive.addfile(member, io.BytesIO(data))
    return stream.getvalue()


def image_layout(tagged, *, corrupt=None, include_raw=False):
    manifest_type = "application/vnd.oci.image.manifest.v1+json"
    index_type = "application/vnd.oci.image.index.v1+json"
    files = {"oci-layout": b'{"imageLayoutVersion":"1.0.0"}'}

    def blob(media, raw):
        digest = hashlib.sha256(raw).hexdigest()
        files[f"blobs/sha256/{digest}"] = raw
        return {"mediaType": media, "digest": f"sha256:{digest}", "size": len(raw)}

    architecture = "arm64" if corrupt == "platform" else "amd64"
    layer_tar = tar_bytes({"test": b"test layer"})
    config = blob("application/vnd.oci.image.config.v1+json", json.dumps({
        "os": "linux", "architecture": architecture,
        "rootfs": {"type": "layers", "diff_ids": [f"sha256:{hashlib.sha256(layer_tar).hexdigest()}"]},
    }).encode())
    layer = blob("application/vnd.oci.image.layer.v1.tar+gzip", gzip.compress(layer_tar, mtime=0))
    child = blob(manifest_type, json.dumps({
        "schemaVersion": 2, "mediaType": manifest_type, "config": config, "layers": [layer],
    }).encode())
    child["platform"] = {"os": "linux", "architecture": "amd64"}
    arm64 = dict(child, platform={"os": "linux", "architecture": "arm64"})
    if include_raw:
        arm_config = blob("application/vnd.oci.image.config.v1+json", json.dumps({
            "os": "linux", "architecture": "arm64",
            "rootfs": {"type": "layers", "diff_ids": [f"sha256:{hashlib.sha256(layer_tar).hexdigest()}"]},
        }).encode())
        arm64 = blob(manifest_type, json.dumps({
            "schemaVersion": 2, "mediaType": manifest_type, "config": arm_config, "layers": [layer],
        }).encode()) | {"platform": {"os": "linux", "architecture": "arm64"}}
    root = blob(index_type, json.dumps({"schemaVersion": 2, "mediaType": index_type, "manifests": [child, arm64]}).encode())
    ref = f"{tagged}@{root['digest']}"
    names = (tagged, f"{tagged.split(':', 1)[0]}@{root['digest']}")
    if include_raw:
        raw = tar_bytes({
            "blobs": None, "blobs/sha256": None, **files,
            "index.json": json.dumps({"schemaVersion": 2, "mediaType": index_type, "manifests": [root]}).encode(),
        })
        build = json.dumps({"containerimage.digest": root["digest"], "containerimage.descriptor": root}).encode()
        platforms = {f"linux/{item['platform']['architecture']}": item["digest"] for item in (child, arm64)}
        for descriptor in (arm64, arm_config):
            del files[f"blobs/sha256/{descriptor['digest'].removeprefix('sha256:')}"]
    files["index.json"] = json.dumps({
        "schemaVersion": 2,
        "manifests": [dict(root, annotations={IMAGE_REF: name, IMAGE_NAME: name}) for name in names],
    }).encode()
    if corrupt == "missing-child":
        del files[f"blobs/sha256/{child['digest'].removeprefix('sha256:')}"]
    if corrupt == "missing-layer":
        del files[f"blobs/sha256/{layer['digest'].removeprefix('sha256:')}"]
    if corrupt in ("layer", "child", "index"):
        target = {"layer": layer, "child": child, "index": root}[corrupt]["digest"].removeprefix("sha256:")
        files[f"blobs/sha256/{target}"] += b"corrupt"
    if include_raw:
        return ref, tar_bytes(files), raw, build, platforms
    return ref, tar_bytes(files)


def staging_signature(binding, **override):
    # Cosign is stubbed for the ZIP fixture. Keep actual X.509 extension decoding.
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(x509.NameOID.COMMON_NAME, "fixture")])
    cert = (x509.CertificateBuilder().subject_name(name).issuer_name(name).public_key(key.public_key())
            .serial_number(1).not_valid_before(datetime(2026, 11, 28, tzinfo=timezone.utc))
            .not_valid_after(datetime(2026, 11, 29, tzinfo=timezone.utc)))
    repo = "https://github.com/cloudyfolks-io/bedrock"
    identity = f"{repo}/.github/workflows/release.yml@refs/heads/main"
    values = {
        "9": identity, "10": binding["source_sha"], "12": repo, "13": binding["source_sha"], "14": "refs/heads/main",
        "18": identity, "19": binding["source_sha"], "20": "workflow_dispatch",
        "21": f"{repo}/actions/runs/{binding['run_id']}/attempts/{binding['run_attempt']}",
    } | override
    for oid, value in values.items():
        if value is None:
            continue
        oid = x509.ObjectIdentifier(f"1.3.6.1.4.1.57264.1.{oid}")
        raw = value.encode() if isinstance(value, str) else value
        cert = cert.add_extension(x509.UnrecognizedExtension(oid, bytes((0x0C, len(raw))) + raw), critical=False)
    raw = cert.sign(key, hashes.SHA256()).public_bytes(serialization.Encoding.DER)
    return json.dumps({
        "mediaType": "application/vnd.dev.sigstore.bundle.v0.3+json",
        "verificationMaterial": {"certificate": {"rawBytes": base64.b64encode(raw).decode()}},
        "messageSignature": {},
    }).encode()


class BundleTarTest(unittest.TestCase):
    @staticmethod
    def pax_header(fields):
        member = tarfile.TarInfo("fixture")
        member.pax_headers = fields
        return member.tobuf(format=tarfile.PAX_FORMAT)[:-tarfile.BLOCKSIZE]

    def read_tar(self, stream):
        with tarfile.open(fileobj=stream, mode="r|", tarinfo=BundleTarMember, bufsize=tarfile.BLOCKSIZE) as archive:
            return [(member.name, archive.extractfile(member).read() if member.isfile() else None)
                    for member in tar_entries(archive)]

    def test_reject_global_oversized_and_old_sparse_headers_before_reading_body(self):
        for kind, size, error in (
            (tarfile.XGLTYPE, 16, "global PAX"),
            (tarfile.XHDTYPE, METADATA_LIMIT + 1, "metadata header size"),
            (tarfile.GNUTYPE_LONGNAME, METADATA_LIMIT + 1, "metadata header size"),
            (tarfile.GNUTYPE_SPARSE, 0, "archive entry type"),
        ):
            member = tarfile.TarInfo("fixture")
            member.type, member.size = kind, size
            stream = Mock(wraps=io.BytesIO(member.tobuf(format=tarfile.GNU_FORMAT)))
            with self.subTest(kind=kind), self.assertRaisesRegex(ValueError, error):
                self.read_tar(stream)
            stream.read.assert_called_once_with(tarfile.BLOCKSIZE)

    def test_reject_sparse_pax_before_reading_following_header_or_map(self):
        for fields in (
            {"GNU.sparse.size": "1", "GNU.sparse.offset": "0", "GNU.sparse.numbytes": "1"},
            {"GNU.sparse.map": "0,1"},
            {"GNU.sparse.major": "1", "GNU.sparse.minor": "0"},
        ):
            header = self.pax_header(fields)
            stream = Mock(wraps=io.BytesIO(header + tar_bytes({"fixture": b"1\n0\n1\n"})))
            with self.subTest(fields=fields), self.assertRaisesRegex(ValueError, "GNU sparse PAX"):
                self.read_tar(stream)
            self.assertEqual(stream.read.call_count * tarfile.BLOCKSIZE, len(header))

    def test_reject_bad_pax_framing_size_nesting_and_budget(self):
        def pax(payload):
            member = tarfile.TarInfo("PaxHeader")
            member.type, member.size = tarfile.XHDTYPE, len(payload)
            return member.tobuf() + payload.ljust(tarfile.BLOCKSIZE, b"\0")

        entry = tar_bytes({"fixture": b"release contents"})
        valid = pax(b"12 mtime=42\n")
        for payload, error in (
            (pax(b"999 path=a\n") + entry, "PAX record framing"),
            (pax(b"10 size=x\n") + entry, "PAX number"),
            (pax(b"11 size=-1\n") + entry, "PAX size"),
            (pax(b"12 path=a\0b\n") + entry, "PAX record"),
            (valid + valid + entry, "archive entry type"),
            (valid + bytes(2 * tarfile.BLOCKSIZE), "entry after tar metadata"),
        ):
            with self.subTest(error=error), self.assertRaisesRegex(ValueError, error):
                self.read_tar(io.BytesIO(payload))

        # Two individually valid headers must still fit the aggregate budget.
        with patch("release_bundle_contents.TAR_METADATA_BUDGET", tarfile.BLOCKSIZE):
            stream = io.BytesIO(valid + entry[:2 * tarfile.BLOCKSIZE] + valid + entry)
            with self.assertRaisesRegex(ValueError, "archive budget"):
                self.read_tar(stream)
            self.assertEqual(stream.tell(), 5 * tarfile.BLOCKSIZE)

    def test_support_plain_ustar_local_pax_and_gnu_longname(self):
        for format, name in (
            (tarfile.USTAR_FORMAT, "a" * 80 + "/" + "b" * 70),
            (tarfile.PAX_FORMAT, "a" * 120 + "/é"),
            (tarfile.GNU_FORMAT, "a" * 120 + "/fixture"),
        ):
            stream = io.BytesIO()
            with tarfile.open(fileobj=stream, mode="w", format=format) as archive:
                directory = tarfile.TarInfo("directory")
                directory.type = tarfile.DIRTYPE
                archive.addfile(directory)
                member = tarfile.TarInfo(name)
                member.size = 5
                if format == tarfile.PAX_FORMAT:
                    member.pax_headers = {"mtime": "-0.123456789", "SCHILY.xattr.user.fixture": "value"}
                archive.addfile(member, io.BytesIO(b"bytes"))
            stream.seek(0)
            with self.subTest(format=format):
                self.assertEqual(self.read_tar(stream), [("directory", None), (name, b"bytes")])

        # The local size determines the data offset; an empty path keeps the base name.
        header = self.pax_header({"path": "", "size": "5"})
        member = tarfile.TarInfo("fixture")
        body = b"bytes".ljust(3 * tarfile.BLOCKSIZE, b"\0")
        self.assertEqual(self.read_tar(io.BytesIO(header + member.tobuf() + body)), [("fixture", b"bytes")])


class PromotionTest(unittest.TestCase):
    oid = "a" * 40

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
        self.trusted_root = self.root / "trusted-root.json"
        self.trusted_root.write_text("{}")
        tool = os.environ.get("PROMOTION_TEST_FABRIC_VERIFIER")
        self.verifier = Path(tool).resolve() if tool else self.root / "unprovisioned"
        self.approved = {
            "k0s_version": "v1.36.3+k0s.1",
            "fabric_verifier_digest": (
                f"sha256:{hashlib.sha256(self.verifier.read_bytes()).hexdigest()}" if tool else "sha256:" + "7" * 64
            ),
        }

    def create_artifact(self, *, version=None, corrupt=None, offline_edit=None, archive_edit=None):
        tag = self.binding["tag"]
        prefix = f"bedrock-{tag}"
        bedrock, bedrock_tar, raw, build, platforms = image_layout(
            f"ghcr.io/{promotion.REPOSITORY}:{tag}", include_raw=True,
        )
        fabric, fabric_tar = image_layout("ghcr.io/cloudyfolks-io/fabric:v1.2.7", corrupt=corrupt if corrupt != "binary" else None)
        if corrupt == "packed-index":
            _, bedrock_tar = image_layout(f"ghcr.io/{promotion.REPOSITORY}:{tag}")
        index = bedrock.split("@")[1]
        self.binding.update(bedrock_index=index, fabric_ref=fabric)
        binary = {"amd64": b"amd64 fixture", "arm64": b"arm64 fixture"}
        bin_sums = {arch: f"sha256:{hashlib.sha256(data).hexdigest()}" for arch, data in binary.items()}
        k0s = b"k0s fixture"
        airgap_corruption = {
            "airgap-blob": "layer", "airgap-child": "missing-child",
            "airgap-layer": "missing-layer", "airgap-platform": "platform",
        }.get(corrupt)
        _, airgap = image_layout("registry.k8s.io/pause:3.10", corrupt=airgap_corruption)
        if corrupt == "airgap-format":
            airgap = tar_bytes({"unexpected": b"data"})
        self.approved["k0s_airgap_digest"] = f"sha256:{hashlib.sha256(airgap).hexdigest()}"
        if corrupt == "airgap-hash":
            self.approved["k0s_airgap_digest"] = "sha256:" + "8" * 64
        crd = {
            "apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
            "metadata": {"name": "security-groups.fabric.cloudyfolks.io"},
            "spec": {"versions": [{
                "name": "v1", "served": True, "storage": True, "subresources": {"status": {}},
                "schema": {"openAPIV3Schema": {"properties": {"status": {"properties": {
                    "observedGeneration": {"type": "string" if corrupt == "crd" else "integer"},
                    "ingressLastSyncSuccess": {"type": "boolean"}, "egressLastSyncSuccess": {"type": "boolean"},
                }}}}},
            }]},
        }
        deployment = {
            "apiVersion": "apps/v1", "kind": "Deployment",
            "metadata": {"namespace": "kube-system", "name": "fabric-controller"},
            "spec": {"template": {"spec": {"containers": [{
                "name": "fabric-controller", "image": fabric if corrupt != "deployment" else fabric.split("@")[0],
            }]}}},
        }
        bundle_files = {
            "bundle.yaml": json.dumps({
                "version": version or tag, "arch": "amd64", "image": bedrock, "imageDigest": index,
                "k0sVersion": "v1.36.3+k0s.1",
                "images": [{"ref": ref, "digest": ref.split("@")[1], "file": image_file(ref)}
                           for ref in (bedrock, fabric)],
            }).encode(),
            "release/release.yaml": json.dumps({
                "version": tag, "image": bedrock, "images": [bedrock, fabric],
                "components": [{"name": "fabric", "version": "1.2.7"}], "bedrockChecksums": bin_sums,
                "k0sVersion": "v1.36.3+k0s.1", "k0sChecksums": {"amd64": f"sha256:{hashlib.sha256(k0s).hexdigest()}"},
            }).encode(),
            "release/images.txt": (bedrock + "\n" + fabric + "\n").encode(),
            "release/manifests/00-crds/fabric.yaml": json.dumps(crd).encode(),
            f"release/manifests/{'00' if corrupt == 'crd-order' else '20'}-fabric/controller.yaml": json.dumps(deployment).encode(),
            "bedrock/bedrock": binary["amd64"] if corrupt != "binary" else b"wrong binary",
            "k0s/k0s": k0s,
            "images/k0s-airgap.tar": airgap,
            f"images/{image_file(bedrock)}": bedrock_tar,
            f"images/{image_file(fabric)}": fabric_tar,
        }
        # Use the real decoder's format in the fixture.
        bundle = subprocess.check_output(("zstd", "-qc"), input=tar_bytes(bundle_files))
        bundle_name = f"{prefix}-bundle-amd64.tar.zst"
        files = {f"{prefix}-linux-{arch}": data for arch, data in binary.items()}
        sums = "".join(f"{hashlib.sha256(data).hexdigest()}  {name}\n"
                       for name, data in (files | {bundle_name: bundle}).items()).encode()
        files.update({
            SUMS: sums, SIGNATURE: staging_signature(self.binding),
            f"{bundle_name}.part00": bundle,
        })
        archive_name = f"bedrock-oci-{index.removeprefix('sha256:')}.tar"
        evidence = {archive_name: raw, staging.BUILD_METADATA: build}
        if offline_edit:
            offline_edit(evidence)
        payload = files | evidence
        attestation = {
            "schema": staging.SCHEMA, "repository": promotion.REPOSITORY, "version": tag,
            "source_sha": self.binding["source_sha"], "run_id": self.binding["run_id"], "run_attempt": self.binding["run_attempt"],
            "artifact_name": "offline-assets-2", "bedrock_image": bedrock, "fabric_ref": fabric,
            "bundle_digest": f"sha256:{hashlib.sha256(bundle).hexdigest()}",
            "oci": {"archive": archive_name, "build_metadata": staging.BUILD_METADATA, "index": index,
                    "platforms": platforms},
            "files": [{"name": name, "size": len(data), "digest": f"sha256:{hashlib.sha256(data).hexdigest()}"}
                      for name, data in sorted(payload.items())],
        }
        entries = payload | {
            staging.ATTESTATION: json.dumps(attestation).encode(),
            staging.ATTESTATION_SIGNATURE: staging_signature(self.binding),
        }
        if archive_edit:
            archive_edit(entries, attestation)
        with zipfile.ZipFile(self.zip, "w") as archive:
            for name, data in entries.items():
                archive.writestr(name, data)
        self.zip.chmod(0o600)
        self.binding.update(
            artifact_digest=f"sha256:{hashlib.sha256(self.zip.read_bytes()).hexdigest()}",
            bundle_sha256=hashlib.sha256(bundle).hexdigest(), sha256sums_sha256=hashlib.sha256(sums).hexdigest(),
        )
        self.evidence["artifact"].update(
            digest=self.binding["artifact_digest"], size_in_bytes=self.zip.stat().st_size,
        )
        return files

    def gate(self, *, allowed_signers=None):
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
        output = self.root / "github-output"
        output.unlink(missing_ok=True)
        with (
            patch.object(promotion, "admission", return_value=(
                self.oid, self.evidence["main"], data, digest, signer,
                [signer] if allowed_signers is None else allowed_signers, self.approved,
            )),
            patch.object(promotion, "approved_fabric", return_value=self.binding["fabric_ref"]),
            patch.object(promotion, "github", side_effect=lambda endpoint, *args: evidence[endpoint]),
            patch.object(promotion, "verify_stage_provenance", side_effect=lambda *a, **kw: verify(*a, **kw, now=NOW)),
            patch.object(promotion, "GH", provider),
            patch.object(promotion, "TRUSTED_ROOT", self.trusted_root),
            patch("release_offline_staging.subprocess", Mock(run=self.cosign, DEVNULL=subprocess.DEVNULL)),
            patch("release_bundle_contents.FABRIC_VERIFIER", self.verifier),
        ):
            promotion.write_promotion_outputs({"GITHUB_OUTPUT": output}, self.scratch)
        return dict(line.split("=", 1) for line in output.read_text().splitlines())

    def test_one_pinned_zip_yields_exact_payload_and_is_removed(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        files = self.create_artifact()
        original = self.root / "mutable-original"
        shutil.copyfile(self.verifier, original)
        original.chmod(0o755)
        self.verifier = original
        real_run = subprocess.run

        def run_sealed(cmd, **kwargs):
            fd, = kwargs["pass_fds"]
            required = fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL
            self.assertEqual(fcntl.fcntl(fd, fcntl.F_GET_SEALS) & required, required)
            original.write_bytes(b"changed after the verified copy")
            return real_run(cmd, **kwargs)

        with (
            patch.object(promotion, "download_artifact", wraps=promotion.download_artifact) as download,
            patch("release_bundle_contents.subprocess.run", side_effect=run_sealed),
        ):
            outputs = self.gate()
        directory, layout = Path(outputs["asset-dir"]), Path(outputs["oci-layout"])
        download.assert_called_once_with(f"{self.endpoint}/zip", self.scratch / "actions.zip", self.zip.stat().st_size)
        self.assertFalse((self.scratch / "actions.zip").exists())
        self.assertEqual(outputs["tag-oid"], self.oid)
        self.assertEqual(outputs["digest"], self.binding["bedrock_index"])
        self.assertEqual({path.name: path.read_bytes() for path in directory.iterdir()}, files)
        self.assertEqual(set(self.scratch.iterdir()), {directory, layout})
        self.assertEqual(layout.stat().st_mode & 0o777, 0o700)
        self.assertEqual([call.args[0] for call in self.cosign.call_args_list], [
            ("cosign", "verify-blob", "--trusted-root", str(self.trusted_root),
             "--certificate-identity",
             "https://github.com/cloudyfolks-io/bedrock/.github/workflows/release.yml@refs/heads/main",
             "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--bundle", signature, name)
            for name, signature in ((staging.ATTESTATION, staging.ATTESTATION_SIGNATURE), (SUMS, SIGNATURE))
        ])

    def test_verified_promotion_layout_reaches_offline_importer(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        self.create_artifact()
        outputs = self.gate()
        digest, layout = outputs["digest"], Path(outputs["oci-layout"])
        self.assertEqual(digest, self.binding["bedrock_index"])
        self.assertEqual(layout.parent, self.scratch)
        result = subprocess.run(
            ("go", "test", "-count=1", "-run", "^TestImportPromotionHandoff$", "./internal/release"),
            cwd=Path(__file__).resolve().parents[1],
            env={**os.environ, "PROMOTION_TEST_OCI_LAYOUT": str(layout), "PROMOTION_TEST_OCI_DIGEST": digest},
            capture_output=True, text=True, timeout=120,
        )
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_promotion_rejects_raw_oci_subject_before_handoff(self):
        def add_subject(evidence):
            name = next(name for name in evidence if name.endswith(".tar"))
            with tarfile.open(fileobj=io.BytesIO(evidence[name])) as archive:
                files = {entry.name: archive.extractfile(entry).read() if entry.isfile() else None for entry in archive}
            wrapper = json.loads(files["index.json"])
            wrapper["subject"] = wrapper["manifests"][0]
            files["index.json"] = json.dumps(wrapper).encode()
            evidence[name] = tar_bytes(files)

        self.create_artifact(offline_edit=add_subject)
        with self.assertRaisesRegex(ValueError, "OCI subjects are not supported for promotion import"):
            self.gate()
        self.assertEqual(list(self.scratch.iterdir()), [])
        self.assertFalse((self.root / "github-output").exists())

    def test_final_receipt_rejection_cleans_only_returned_payload_dirs(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        self.create_artifact()
        existing = self.scratch / "unrelated"
        existing.mkdir()
        (existing / "sentinel").write_text("keep")
        with self.assertRaisesRegex(ValueError, "receipt signer is not allowed"):
            self.gate(allowed_signers=["A" * 40])
        self.assertEqual(list(self.scratch.iterdir()), [existing])
        self.assertEqual((existing / "sentinel").read_text(), "keep")
        self.assertFalse((self.root / "github-output").exists())

    def test_retain_oci_only_after_packed_assets_verify(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        self.create_artifact(corrupt="packed-index")
        arguments = {
            "out_parent": self.scratch, "binding": self.binding, "approved": self.approved,
            "trusted_root": self.trusted_root, "retain_oci": True,
        }
        with (
            patch("release_offline_staging.subprocess", Mock(run=self.cosign, DEVNULL=subprocess.DEVNULL)),
            patch("release_bundle_contents.FABRIC_VERIFIER", self.verifier),
        ):
            with self.assertRaisesRegex(ValueError, "invalid pinned index alias"):
                staging.verify_offline_staging(self.zip, **arguments)
            self.assertEqual(list(self.scratch.iterdir()), [])
            self.create_artifact()
            result = staging.verify_offline_staging(self.zip, **arguments)
        layout = result["oci_layout"]
        self.assertEqual(layout.stat().st_mode & 0o777, 0o700)
        self.assertEqual(set(self.scratch.iterdir()), {layout, result["asset_directory"]})
        index = self.binding["bedrock_index"].removeprefix("sha256:")
        raw_index = (layout / "blobs/sha256" / index).read_bytes()
        self.assertEqual(hashlib.sha256(raw_index).hexdigest(), index)
        self.assertNotEqual(raw_index, (layout / "index.json").read_bytes())

    def test_offline_attestation_rejects_other_certificate_claims(self):
        run = "https://github.com/cloudyfolks-io/bedrock/actions/runs"
        for oid, value, claim in (
            ("10", "b" * 40, "build signer digest mismatch"),
            ("13", "b" * 40, "source digest mismatch"),
            ("20", "push", "build trigger mismatch"),
            ("21", f"{run}/30152953734/attempts/2", "run invocation URI mismatch"),
            ("21", f"{run}/30152953733/attempts/3", "run invocation URI mismatch"),
            ("21", None, "missing Fulcio run invocation URI"),
        ):
            def wrong_certificate(entries, _):
                entries[staging.ATTESTATION_SIGNATURE] = staging_signature(self.binding, **{oid: value})

            with self.subTest(oid=oid, value=value), self.assertRaisesRegex(ValueError, claim):
                self.create_artifact(archive_edit=wrong_certificate)
                self.gate()
            self.assertEqual(list(self.scratch.iterdir()), [])

    def test_invalid_cosign_signature_cleans_up(self):
        self.create_artifact()
        for effects in ([subprocess.CalledProcessError(1, "cosign")], [None, subprocess.CalledProcessError(1, "cosign")]):
            self.cosign.side_effect = effects
            with self.assertRaises(subprocess.CalledProcessError):
                self.gate()
            self.assertEqual(list(self.scratch.iterdir()), [])

    def test_attestation_rejects_wrong_binding_or_member_inventory(self):
        for edit, error in (
            (lambda doc: doc.update(run_attempt=3), "staging attestation.run_attempt mismatch"),
            (lambda doc: doc.update(run_id=True), "staging attestation.run_id mismatch"),
            (lambda doc: doc.update(schema="bedrock-offline-staging/v2"), "staging attestation.schema mismatch"),
            (lambda doc: doc["files"].reverse(), "attested member.name mismatch"),
            (lambda doc: doc["files"][0].update(size=1), "attested member.size mismatch"),
            (lambda doc: doc["oci"]["platforms"].update({"linux/arm64": "sha256:" + "a" * 64}),
             "raw OCI graph differs"),
        ):
            def wrong_attestation(entries, doc):
                edit(doc)
                entries[staging.ATTESTATION] = json.dumps(doc).encode()

            with self.subTest(error=error), self.assertRaisesRegex(ValueError, error):
                self.create_artifact(archive_edit=wrong_attestation)
                self.gate()
            self.assertEqual(list(self.scratch.iterdir()), [])

    def test_offline_zip_member_name_compression_size_and_hash(self):
        def tamper(entries, _):
            original = entries[staging.BUILD_METADATA]
            entries[staging.BUILD_METADATA] = b"!" + original[1:]

        for edit, error in (
            (lambda entries, _: entries.update({"../extra": b"bad"}), "archive entries"),
            (lambda entries, _: entries.pop(staging.BUILD_METADATA), "archive entries|part count"),
            (lambda entries, _: entries.update({staging.ATTESTATION: bytes(65537)}), "entry type or size"),
            (tamper, "offline attestation digest mismatch"),
        ):
            with self.subTest(error=error), self.assertRaisesRegex(ValueError, error):
                self.create_artifact(archive_edit=edit)
                self.gate()
            self.assertEqual(list(self.scratch.iterdir()), [])

        def compressed(entries, _):
            name = zipfile.ZipInfo(staging.BUILD_METADATA)
            name.compress_type = zipfile.ZIP_DEFLATED
            entries[name] = entries.pop(staging.BUILD_METADATA)

        self.create_artifact(archive_edit=compressed)
        with self.assertRaisesRegex(ValueError, "must store uncompressed"):
            self.gate()

    def test_raw_oci_must_match_buildx_and_have_plain_bounded_members(self):
        def invalid_build(evidence):
            build = json.loads(evidence[staging.BUILD_METADATA])
            build["containerimage.descriptor"]["size"] += 1
            evidence[staging.BUILD_METADATA] = json.dumps(build).encode()

        for payload, error in (
            (tar_bytes({"../escape": b"bad"}), "archive entry path"),
            (tar_bytes({"a" * 120: b"bad"}), "invalid raw OCI archive entry type"),
            (tar_bytes({"blobs": None, "blobs/sha256": None, "blob": b"bad"}), "invalid raw OCI archive entry"),
            (tar_bytes({"blobs": None, "blobs/sha256": None})[:1024], "missing its end markers"),
        ):
            def wrong_tar(evidence):
                archive_name = next(name for name in evidence if name.endswith(".tar"))
                evidence[archive_name] = payload

            with self.subTest(error=error), self.assertRaisesRegex(ValueError, error):
                self.create_artifact(offline_edit=wrong_tar)
                self.gate()
        self.create_artifact(offline_edit=invalid_build)
        with self.assertRaisesRegex(ValueError, "differs from the Buildx output"):
            self.gate()
        self.create_artifact()
        with patch("release_offline_staging.MAX_OCI_MEMBERS", 2), self.assertRaisesRegex(ValueError, "too many entries"):
            self.gate()
        with patch("release_bundle_contents.BUNDLE_TAR_LIMIT", 512), self.assertRaisesRegex(ValueError, "archive byte limit"):
            self.gate()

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

    def test_checks_actual_embedded_files_even_with_matching_outer_checksums(self):
        for corrupt, error in (
            ("layer", "OCI blob hash mismatch"), ("child", "OCI blob hash mismatch"),
            ("index", "OCI blob hash mismatch"), ("missing-child", "missing or invalid OCI descriptor"),
            ("platform", "config does not match Linux/amd64"), ("binary", "embedded binary bytes differ"),
            ("packed-index", "invalid pinned index alias"),
            ("airgap-hash", "independently approved hash"), ("airgap-format", "invalid OCI layout"),
            ("airgap-blob", "OCI blob hash mismatch"), ("airgap-child", "missing or invalid OCI descriptor"),
            ("airgap-layer", "missing or invalid OCI descriptor"), ("airgap-platform", "config does not match Linux/amd64"),
        ):
            with self.subTest(corrupt=corrupt):
                self.create_artifact(corrupt=corrupt)
                with self.assertRaisesRegex(ValueError, error):
                    self.gate()

    def test_airgap_graph_refuses_a_cycle_and_size_or_type_mismatch(self):
        digest = "sha256:" + "a" * 64
        index = "application/vnd.oci.image.index.v1+json"
        # Synthetic graph map tests cycle handling independently of SHA-256 preimage resistance.
        descriptor = {"mediaType": index, "digest": digest, "size": 1}
        graph = {digest: json.dumps({"schemaVersion": 2, "manifests": [descriptor]}).encode()}
        with self.assertRaisesRegex(ValueError, "cyclic"):
            verify_airgap_graph([descriptor], {digest: 1}, graph)
        with self.assertRaisesRegex(ValueError, "size mismatch"):
            verify_airgap_graph([descriptor], {digest: 2}, graph)
        with self.assertRaisesRegex(ValueError, "invalid OCI descriptor"):
            verify_airgap_graph([dict(descriptor, mediaType="text/plain")], {digest: 1}, graph)

    def test_no_provisioned_verifier_means_no_verified_bundle(self):
        self.create_artifact()
        self.verifier = self.root / "not-approved"
        with self.assertRaisesRegex(ValueError, "provisioned Fabric verifier is required"):
            self.gate()

    def test_actual_fabric_verifier_rejects_packed_controller_and_crd(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        for corrupt in ("deployment", "crd", "crd-order"):
            with self.subTest(corrupt=corrupt):
                self.create_artifact(corrupt=corrupt)
                with self.assertRaises(subprocess.CalledProcessError):
                    self.gate()
        self.create_artifact()
        self.approved["fabric_verifier_digest"] = "sha256:" + "9" * 64
        with self.assertRaisesRegex(ValueError, "verifier digest mismatch"):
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
            with self.assertRaisesRegex(ValueError, "reviewed keyring and fingerprints are required"):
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
            f"{promotion.API}/contents/{workflow}?ref={tip}": {"type": "file", "path": workflow, "sha": "D" * 40},
            f"{promotion.API}/contents/{promotion.CI_WORKFLOW}?ref={tip}": {
                "type": "file", "path": promotion.CI_WORKFLOW, "sha": "C" * 40,
            },
        }
        with (
            patch.object(promotion, "git", side_effect=[
                SOURCE.encode(), b"keyring", b"B" * 40, b"approval keyring", b"C" * 40, b"D" * 40, b"D" * 40,
            ]),
            patch.object(promotion, "github", side_effect=remote.__getitem__),
            patch.object(promotion, "verify_smoke_tag") as verify_tag,
        ):
            with self.assertRaisesRegex(ValueError, r"current main \.github/workflows/ci\.yml\.sha mismatch"):
                promotion.admission(env, self.scratch)
        verify_tag.assert_not_called()

    def test_source_approval_binds_source_pr_and_review(self):
        head = "a" * 40
        approved = {
            "schema": 3, "repository": promotion.REPOSITORY, "source_sha": SOURCE,
            "pr_head_sha": head, "pull_request": 42, "review_id": 35, "reviewer_id": 78,
            "ci_run_id": 55, "ci_attempt": 2, "ci_workflow_id": 77, "ci_check_run_id": 81,
            "ci_source_job_id": 84, "ci_base_sha": "b" * 40, "ci_checkout_sha": "c" * 40, "ci_tree_sha": "d" * 40,
            "ci_workflow_digest": "sha256:" + "c" * 64, "ci_receipt_digest": "sha256:" + "d" * 64,
            "k0s_version": "v1.36.3+k0s.1", "fabric_verifier_digest": "sha256:" + "a" * 64,
            "k0s_airgap_digest": "sha256:" + "b" * 64,
        }
        endpoint = f"{promotion.API}/pulls/42"
        pr = {
            "number": 42, "state": "closed", "merged": True, "merge_commit_sha": SOURCE,
            "base": {"ref": "main", "repo": {"full_name": promotion.REPOSITORY, "id": 19}}, "head": {"sha": head},
            "user": {"id": 79}, "merged_at": "2026-11-28T08:01:00Z",
        }
        review = {"id": 35, "state": "APPROVED", "commit_id": head, "user": {"id": 78},
                  "submitted_at": "2026-11-28T08:00:00Z"}
        remote = {
            endpoint: pr, f"{endpoint}/reviews/35": review,
            f"{promotion.API}/git/commits/{SOURCE}": {
                "sha": SOURCE, "tree": {"sha": approved["ci_tree_sha"]},
                "verification": {"verified": True, "reason": "valid"},
            },
        }
        data = json.dumps(approved).encode()
        envelope = json.dumps({
            "document": base64.b64encode(data).decode(), "signature": base64.b64encode(b"fixture-derived").decode(),
        })
        keys = {"source": SOURCE, "keyring": self.root / "ring", "fingerprints": ["C" * 40]}
        with (
            patch.object(promotion, "github", side_effect=remote.__getitem__),
            patch.object(promotion, "git", return_value=b"k0sVersion: v1.36.3+k0s.1\n"),
            patch.object(promotion, "verify_pr_ci") as verify_ci,
            patch.object(promotion, "verify_detached_signature") as signature,
        ):
            self.assertEqual(promotion.verify_source_approval(envelope, **keys), approved)
            verify_ci.assert_called_once()
            self.assertEqual(verify_ci.call_args.args, (approved, pr))
            self.assertIsInstance(verify_ci.call_args.kwargs["reads"], promotion.SourceReads)
            signature.assert_called_once_with(data, b"fixture-derived", keyring=keys["keyring"], allowed_signers=keys["fingerprints"])
            with self.assertRaisesRegex(ValueError, "independently signed"):
                promotion.verify_source_approval("", **keys)
            with self.assertRaisesRegex(ValueError, "signed approval.source_sha"):
                promotion.verify_source_approval(envelope, **dict(keys, source=head))
            pr["merge_commit_sha"] = head
            with self.assertRaisesRegex(ValueError, "merged PR.merge_commit_sha"):
                promotion.verify_source_approval(envelope, **keys)
            pr["merge_commit_sha"] = SOURCE
            commit = remote[f"{promotion.API}/git/commits/{SOURCE}"]
            with patch.dict(commit, tree={"sha": "e" * 40}), self.assertRaisesRegex(ValueError, "signed source tree"):
                promotion.verify_source_approval(envelope, **keys)
            review["commit_id"] = SOURCE
            with self.assertRaisesRegex(ValueError, "PR review.commit_id"):
                promotion.verify_source_approval(envelope, **keys)

    def test_pr_required_test_binds_app_path_and_exact_head_attempt(self):
        # PR #5's observed post-merge API identifiers; the new job and receipt are synthetic.
        source = "5cc316b33be6267313b1d161edf1392ed32bedfa"
        head = "e6dd59f8f813a8496e5a21b8516b548f270602ec"
        ci_base = "3dc39ba6fcebb32a34116fc86a8cd0ad4cf854c3"
        checkout = "68677b499065fda0b611027ff1fb9eda08dc313b"
        tree = "4f78c9176d41dce32bdbd3cf0659886bdd52ccb2"
        run_id = 46137911817
        check_id = 140966194323
        suite_id = 124813334291
        source_job_id = 140966194324
        ci = b"trusted CI"
        ci_digest = f"sha256:{hashlib.sha256(ci).hexdigest()}"
        receipt = json.dumps({
            "schema": 1, "repository": promotion.REPOSITORY, "ref": "refs/pull/5/merge", "run_id": run_id, "attempt": 1,
            "checkout_sha": checkout, "tree_sha": tree, "base_sha": ci_base, "head_sha": head, "workflow_digest": ci_digest,
        }).encode()
        approved = {"source_sha": source, "pr_head_sha": head, "pull_request": 5, "ci_run_id": run_id, "ci_attempt": 1,
                    "ci_workflow_id": 77, "ci_check_run_id": check_id, "ci_source_job_id": source_job_id, "ci_base_sha": ci_base,
                    "ci_checkout_sha": checkout, "ci_tree_sha": tree, "ci_workflow_digest": ci_digest,
                    "ci_receipt_digest": f"sha256:{hashlib.sha256(receipt).hexdigest()}"}
        pr = {"base": {"repo": {"id": 19}}, "merged_at": "2026-11-28T08:01:00Z"}
        repo = {"id": 19, "full_name": promotion.REPOSITORY}
        success = {"status": "completed", "conclusion": "success"}
        base = {"ref": "main", "sha": ci_base, "repo": {"id": 19}}
        association = {"number": 5, "base": base, "head": {"sha": head}}
        workflow = {"id": 77, "path": promotion.CI_WORKFLOW}
        blob = {"path": promotion.CI_WORKFLOW, "type": "file", "sha": "b" * 40}
        check = {**success, "id": check_id, "name": "test", "head_sha": head, "app": {"id": 15368},
                 "check_suite": {"id": suite_id}, "completed_at": "2026-11-28T07:50:00Z"}
        run = {**success, "id": run_id, "run_attempt": 1, "event": "pull_request", "path": promotion.CI_WORKFLOW,
               "workflow_id": 77, "head_sha": head, "repository": repo, "check_suite_id": suite_id,
               "pull_requests": [], "run_started_at": "2026-11-28T07:00:00Z"}
        job = {**success, "name": "test", "run_id": run_id, "run_attempt": 1, "head_sha": head,
               "check_run_url": f"https://api.github.com/{promotion.API}/check-runs/{check_id}",
               "started_at": "2026-11-28T07:45:00Z", "completed_at": check["completed_at"]}
        evidence = {
            **job, "id": source_job_id, "name": "source-tree", "started_at": "2026-11-28T07:04:00Z",
            "completed_at": "2026-11-28T07:11:00Z",
            "steps": [{
                **success, "name": "Record the qualified merge tree", "started_at": "2026-11-28T07:06:00Z",
                "completed_at": "2026-11-28T07:10:00Z",
            }],
        }
        merge = {"sha": checkout, "tree": {"sha": tree}, "parents": [{"sha": ci_base}, {"sha": head}]}
        attempt = f"{promotion.API}/actions/runs/{run_id}/attempts/1"
        jobs_page = {"jobs": [job, evidence]}
        remote = {f"{promotion.API}/actions/workflows/77": workflow, attempt: run,
                  f"{promotion.API}/contents/{promotion.CI_WORKFLOW}?ref={head}": blob,
                  f"{promotion.API}/contents/{promotion.CI_WORKFLOW}?ref={checkout}": blob,
                  f"{promotion.API}/git/commits/{checkout}": merge,
                  f"{promotion.API}/check-runs/{check_id}": check, f"{attempt}/jobs?per_page=100": [jobs_page]}
        log_line = b"2026-11-28T07:07:00.1234567Z BEDROCK_CI_SOURCE_TREE_V1 " + receipt + b"\r\n"
        checkout_log = b"2026-11-28T07:05:00.1234567Z \x1b[36;1mGetting Git version info\x1b[0m\r\n" * 250
        log_path = self.root / "job.log"
        log_path.write_bytes(checkout_log + log_line)
        logs_endpoint = f"{promotion.API}/actions/jobs/{source_job_id}/logs"
        log_provider = (
            sys.executable, "-c",
            "import pathlib, sys; assert sys.argv[3:] == ['--allow-escape-sequences', sys.argv[2]];"
            "sys.stdout.buffer.write(pathlib.Path(sys.argv[1]).read_bytes())",
            str(log_path), logs_endpoint,
        )
        with (
            patch.object(promotion, "github", side_effect=lambda endpoint, *args: remote[endpoint]),
            patch.object(promotion, "git", side_effect=lambda cmd, *args: ("b" * 40).encode() if cmd == "rev-parse" else ci),
            patch.object(promotion, "GH", log_provider),
        ):
            with patch.object(promotion, "_bounded_output", wraps=promotion._bounded_output) as logs:
                promotion.verify_pr_ci(approved, pr)
                logs.assert_called_once_with((*log_provider, "--allow-escape-sequences", logs_endpoint),
                                             limit=512 * 1024, env=os.environ)
            with patch.dict(run, pull_requests=[association]):
                promotion.verify_pr_ci(approved, pr)
            for invalid in (
                None, {}, "", [{}], [dict(association, number=6)], [dict(association, head={"sha": source})],
                [dict(association, base=dict(base, sha=source))], [dict(association, base=dict(base, ref="dev"))],
                [dict(association, base=dict(base, repo={"id": 20}))],
                [association, association], [association, dict(association, number=6)],
            ):
                with self.subTest(association=invalid), patch.dict(run, pull_requests=invalid):
                    with self.assertRaises(ValueError):
                        promotion.verify_pr_ci(approved, pr)
            with patch.dict(run):
                del run["pull_requests"]
                with self.assertRaisesRegex(ValueError, "invalid PR association"):
                    promotion.verify_pr_ci(approved, pr)

            # The historical job list cannot qualify even with the real head, check and suite.
            with patch.dict(jobs_page, jobs=[job]):
                with self.assertRaisesRegex(ValueError, "one test and one source-tree job"):
                    promotion.verify_pr_ci(approved, pr)
            for obj, field, value in (
                (workflow, "path", promotion.RELEASE_WORKFLOW), (run, "event", "workflow_dispatch"),
                (blob, "sha", "c" * 40),
                (run, "head_sha", source), (run, "run_attempt", 2),
                (check, "app", {"id": 123}), (check, "head_sha", source), (check, "check_suite", {"id": suite_id + 1}),
                (job, "name", "qualification / test"), (job, "run_attempt", 2),
                (check, "completed_at", "2026-11-28T09:00:00Z"),
                (merge, "parents", [{"sha": head}, {"sha": ci_base}]), (merge, "tree", {"sha": "0" * 40}),
                (evidence, "run_attempt", 2), (evidence, "steps", []),
            ):
                with self.subTest(field=field, value=value), patch.dict(obj, {field: value}):
                    with self.assertRaises(ValueError):
                        promotion.verify_pr_ci(approved, pr)
            for wrong_log in (
                log_line * 2, log_line.replace(tree.encode(), b"1" * 40),
                log_line.replace(b"T07:07:", b"T07:03:"), checkout_log,
            ):
                log_path.write_bytes(wrong_log)
                with self.assertRaisesRegex(ValueError, "CI merge checkout receipt"):
                    promotion.verify_pr_ci(approved, pr)
            wrong_ref = receipt.replace(b"refs/pull/5/merge", b"refs/pull/6/merge")
            log_path.write_bytes(log_line.replace(receipt, wrong_ref))
            with (
                patch.dict(approved, ci_receipt_digest=f"sha256:{hashlib.sha256(wrong_ref).hexdigest()}"),
                self.assertRaisesRegex(ValueError, "CI merge checkout receipt.ref mismatch"),
            ):
                promotion.verify_pr_ci(approved, pr)
            log_path.write_bytes(log_line)
            with (
                patch.dict(approved, ci_receipt_digest=f"sha256:{hashlib.sha256(receipt + b' ').hexdigest()}"),
                self.assertRaisesRegex(ValueError, "receipt digest"),
            ):
                promotion.verify_pr_ci(approved, pr)
            with (
                patch.object(promotion, "GH", (sys.executable, "-c", "raise SystemExit(1)")),
                self.assertRaisesRegex(ValueError, "requires gh api --allow-escape-sequences"),
            ):
                promotion.verify_pr_ci(approved, pr)
            log_path.write_bytes(log_line + b"\x1b[0m" * (512 * 1024 // 4))
            with self.assertRaisesRegex(ValueError, "bounded log"):
                promotion.verify_pr_ci(approved, pr)

    def test_tag_recheck_rejects_a_different_object(self):
        admission = self.oid, self.evidence["main"], json.dumps(self.receipt).encode()
        with (
            patch.object(promotion, "admission", return_value=admission),
            patch.object(promotion, "staged_attempt", return_value=(self.endpoint, self.evidence["artifact"], {})) as stage,
        ):
            promotion.recheck_tag({}, self.scratch, self.oid)
            stage.assert_called_once_with(self.binding, self.evidence["main"])
            with self.assertRaisesRegex(ValueError, "originally verified tag"):
                promotion.recheck_tag({}, self.scratch, "c" * 40)
            stage.side_effect = ValueError("GitHub artifact is expired")
            with self.assertRaisesRegex(ValueError, "expired"):
                promotion.recheck_tag({}, self.scratch, self.oid)

    def test_pre_tag_rejects_unpinned_evidence_before_any_repository_read(self):
        trust = pre_tag.PreTagTrust(
            source_sha=SOURCE, policy_objects=self.root, git_executable=Path("/usr/bin/git"), source_approval="",
            evidence_digest="sha256:" + "a" * 64,
            evidence_expires_at=NOW, smoke_keyring_digest="", smoke_signers=(),
            source_keyring_digest="", source_signers=(), sigstore_root_digest="",
        )
        with (
            patch.object(pre_tag, "policy_reader") as read,
            self.assertRaisesRegex(ValueError, "GitHub evidence does not match independently pinned bytes"),
        ):
            pre_tag.verify_pre_tag(
                ref="refs/tags/v1.0.0", tag_oid=self.oid, tag_bytes=b"fixture", archive=self.zip,
                scratch_parent=self.scratch, evidence=b"{}", sigstore_root=b"{}", trust=trust,
            )
        read.assert_not_called()
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_pre_tag_policy_store_rejects_alternates(self):
        objects = (self.root / "policy-objects").resolve()
        (objects / "info").mkdir(parents=True)
        objects.chmod(0o755)
        (objects / "info/alternates").write_text(str(self.root / "candidate-objects") + "\n")
        with self.assertRaisesRegex(ValueError, "policy object store must not use alternates"):
            pre_tag.policy_reader(objects, self.scratch, git_executable=Path("/usr/bin/git").resolve())
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_pre_tag_rejects_unpinned_or_writable_git_executable(self):
        tool = (self.root / "owner-git").resolve()
        tool.write_bytes(b"must not run")
        tool.chmod(0o775)
        with patch.object(pre_tag, "_bounded_output") as command:
            for path, message in ((Path("git"), "canonical absolute"), (tool, "protected executable")):
                with self.subTest(path=path), self.assertRaisesRegex(ValueError, message):
                    pre_tag.policy_reader(self.root, self.scratch, git_executable=path)
        command.assert_not_called()

    def test_pre_tag_returns_the_exact_local_tag_after_full_offline_checks(self):
        if not self.verifier.exists():
            self.skipTest("requires the offline Go Fabric verifier")
        self.create_artifact()
        repo = self.root / "policy-repo"
        repo.mkdir()
        candidate = self.root / "candidate"
        candidate.mkdir()
        home = self.root / "test-signers"
        home.mkdir(mode=0o700)
        self.addCleanup(run, ["gpgconf", "--homedir", str(home), "--kill", "all"])

        def git(*args, data=None, worktree=repo):
            return run([
                "git", "-C", str(worktree), "-c", "user.name=Release fixture", "-c",
                "user.email=fixture@example.test", "-c", "commit.gpgsign=false", *args,
            ], data, {key: value for key, value in os.environ.items() if not key.startswith("GIT_")})

        def gpg(*args, data=None):
            return run(["gpg", "--no-options", "--homedir", str(home), "--batch", "--yes",
                        "--pinentry-mode", "loopback", "--passphrase", "", *args], data)

        def key(uid):
            gpg("--quick-generate-key", uid, "ed25519", "sign", "0")
            return next(line.split(":")[9] for line in gpg("--with-colons", "--list-keys", uid).decode().splitlines()
                        if line.startswith("fpr:"))

        def sign(data, fingerprint):
            return gpg("--local-user", fingerprint, "--armor", "--detach-sign", "--output", "-", data=data)

        def digest(data):
            return f"sha256:{hashlib.sha256(data).hexdigest()}"

        smoke = key("smoke@example.test")
        approver = key("source@example.test")
        smoke_ring = gpg("--export", smoke)
        source_ring = gpg("--export", approver)
        fabric = self.binding["fabric_ref"]
        git("init", "--quiet", "--object-format=sha1")
        tracked = {path: f"fixture {path}\n".encode() for path in promotion.REVIEWED_GATE}
        tracked.update({
            promotion.KEYRING: smoke_ring, promotion.FINGERPRINTS: f"{smoke}\n".encode(),
            promotion.SOURCE_KEYRING: source_ring, promotion.SOURCE_FINGERPRINTS: f"{approver}\n".encode(),
            "release/components.yaml": b"k0sVersion: v1.36.3+k0s.1\n",
            "release/values/fabric.yaml": json.dumps({
                "global": {"registry": {"address": "ghcr.io/cloudyfolks-io"},
                           "images": {"fabric": {"repository": "fabric", "tag": fabric.split(":", 1)[1]}}},
            }).encode(),
        })
        for name, raw in tracked.items():
            path = repo / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(raw)
        git("add", ".")
        tree = git("write-tree").strip().decode()
        source = git("commit-tree", tree, data=b"fixture approved source\n").strip().decode()
        self.binding["source_sha"] = source
        for record in (self.evidence["attempt"], *self.evidence["jobs"], self.evidence["artifact"]["workflow_run"]):
            record["head_sha"] = source
        self.create_artifact()
        self.assertEqual(self.binding["fabric_ref"], fabric)
        tag_name = self.binding["tag"]
        ref = f"refs/tags/{tag_name}"
        raw_tag = f"object {source}\ntype commit\ntag {tag_name}\ntagger Test <smoke@example.test> 1795859000 +0000\n\n".encode()
        raw_tag += json.dumps(self.receipt).encode() + b"\n"
        raw_tag += sign(raw_tag, smoke)
        git("init", "--quiet", "--object-format=sha1", worktree=candidate)
        oid = git("hash-object", "--literally", "-w", "-t", "tag", "--stdin",
                  worktree=candidate, data=raw_tag).strip().decode()
        candidate_tag = git("cat-file", "tag", oid, worktree=candidate)
        policy_objects = (repo / ".git/objects").resolve()
        policy_objects.chmod(0o755)
        git_executable = (self.root / "owner-git").resolve()
        shutil.copyfile("/usr/bin/git", git_executable)
        git_executable.chmod(0o755)

        head, base, checkout = "a" * 40, "b" * 40, "c" * 40
        ci = promotion.CI_WORKFLOW
        ci_digest = digest(tracked[ci])
        receipt = json.dumps({
            "schema": 1, "repository": promotion.REPOSITORY, "ref": "refs/pull/42/merge", "run_id": 55, "attempt": 1,
            "checkout_sha": checkout, "tree_sha": tree, "base_sha": base, "head_sha": head, "workflow_digest": ci_digest,
        }).encode()
        approved = {
            **self.approved, "schema": 3, "repository": promotion.REPOSITORY, "source_sha": source,
            "pr_head_sha": head, "ci_base_sha": base, "ci_checkout_sha": checkout, "ci_tree_sha": tree,
            "pull_request": 42, "review_id": 35, "reviewer_id": 78, "ci_run_id": 55, "ci_attempt": 1,
            "ci_workflow_id": 77, "ci_check_run_id": 81, "ci_source_job_id": 83,
            "ci_workflow_digest": ci_digest, "ci_receipt_digest": digest(receipt),
        }
        document = json.dumps(approved).encode()
        approval = json.dumps({
            "document": base64.b64encode(document).decode(), "signature": base64.b64encode(sign(document, approver)).decode(),
        })
        api = promotion.API
        project = self.evidence["repository"]
        props = {"status": "completed", "conclusion": "success"}
        ci_attempt = f"{api}/actions/runs/55/attempts/1"
        ci_job = {**props, "run_id": 55, "run_attempt": 1, "head_sha": head}
        ci_blob = git("rev-parse", f"{source}:{ci}").strip().decode()
        endpoints = {
            api: project,
            f"{api}/branches/main": {"name": "main", "protected": True, "commit": {"sha": source}},
            f"{api}/compare/{source}...{source}?per_page=1": {
                "status": "identical", "base_commit": {"sha": source}, "merge_base_commit": {"sha": source},
            },
            f"{api}/git/commits/{source}": {
                "sha": source, "tree": {"sha": tree}, "verification": {"verified": True, "reason": "valid"},
            },
            f"{api}/git/commits/{checkout}": {"sha": checkout, "tree": {"sha": tree}, "parents": [{"sha": base}, {"sha": head}]},
            f"{api}/pulls/42": {
                "number": 42, "state": "closed", "merged": True, "merge_commit_sha": source,
                "base": {"ref": "main", "repo": project}, "head": {"sha": head}, "user": {"id": 79},
                "merged_at": "2026-11-28T08:01:00Z",
            },
            f"{api}/pulls/42/reviews/35": {
                "id": 35, "state": "APPROVED", "commit_id": head, "user": {"id": 78}, "submitted_at": "2026-11-28T08:00:00Z",
            },
            f"{api}/actions/workflows/77": {"id": 77, "path": ci},
            ci_attempt: {
                **props, "id": 55, "run_attempt": 1, "event": "pull_request", "path": ci, "workflow_id": 77,
                "head_sha": head, "repository": project, "check_suite_id": 7, "pull_requests": [],
                "run_started_at": "2026-11-28T07:00:00Z",
            },
            f"{api}/check-runs/81": {
                **props, "id": 81, "name": "test", "head_sha": head, "app": {"id": 15368}, "check_suite": {"id": 7},
                "completed_at": "2026-11-28T07:50:00Z",
            },
            f"{ci_attempt}/jobs?per_page=100": [{"total_count": 2, "jobs": [{
                **ci_job, "id": 81, "name": "test", "check_run_url": f"https://api.github.com/{api}/check-runs/81",
                "started_at": "2026-11-28T07:45:00Z", "completed_at": "2026-11-28T07:50:00Z",
            }]}, {"total_count": 2, "jobs": [{
                **ci_job, "id": 83, "name": "source-tree", "started_at": "2026-11-28T07:04:00Z",
                "completed_at": "2026-11-28T07:11:00Z", "steps": [{
                    **props, "name": "Record the qualified merge tree", "started_at": "2026-11-28T07:06:00Z",
                    "completed_at": "2026-11-28T07:10:00Z",
                }],
            }]}],
            self.endpoint: self.evidence["artifact"],
            f"{self.attempt}/jobs?per_page=100": [{"total_count": len(self.evidence["jobs"]), "jobs": self.evidence["jobs"]}],
            self.attempt: self.evidence["attempt"],
        }
        for path in promotion.REVIEWED_GATE:
            endpoints[f"{api}/contents/{path}?ref={source}"] = {
                "path": path, "type": "file", "sha": git("rev-parse", f"{source}:{path}").strip().decode(),
            }
        for sha in (head, checkout):
            endpoints[f"{api}/contents/{ci}?ref={sha}"] = {"path": ci, "type": "file", "sha": ci_blob}
        job_log = b"2026-11-28T07:07:00.1234567Z BEDROCK_CI_SOURCE_TREE_V1 " + receipt + b"\r\n"
        expected_evidence = {
            "schema": 1, "observed_at": NOW.isoformat(), "api": endpoints,
            "ci_job": {"id": 83, "log": base64.b64encode(job_log).decode()},
        }
        root = self.trusted_root.read_bytes()
        trust = pre_tag.PreTagTrust(
            source, policy_objects, git_executable, approval, "",
            NOW + timedelta(minutes=10, microseconds=999999),
            digest(smoke_ring), (smoke,), digest(source_ring), (approver,), digest(root),
        )

        def get_json(endpoint, *, paginate, limit, deadline):
            self.assertEqual(paginate, endpoint.endswith("/jobs?per_page=100"))
            self.assertGreater(deadline, NOW)
            raw = json.dumps(endpoints[endpoint], separators=(",", ":")).encode()
            self.assertGreaterEqual(limit, len(raw))
            return raw

        read_api = Mock(side_effect=get_json)
        read_log = Mock(return_value=job_log)
        capture = {"ref": ref, "tag_oid": oid, "tag_bytes": candidate_tag, "scratch_parent": self.scratch,
                   "trust": trust, "get_json": read_api, "get_ci_log": read_log}
        empty_tree = git("mktree", data=b"").strip().decode()
        replacement = git("commit-tree", empty_tree, data=b"untrusted replacement\n").strip().decode()
        git("update-ref", f"refs/replace/{source}", replacement)
        bad_config = candidate / "gitconfig"
        bad_config.write_text("[invalid\n")
        stage = promotion.verify_stage_provenance
        with (
            patch.object(pre_tag, "datetime") as clock,
            patch.object(promotion, "verify_stage_provenance", side_effect=lambda *a, **kw: stage(*a, **kw, now=NOW)),
            patch.object(promotion, "github", side_effect=AssertionError("no live API")),
            patch.object(promotion, "read_ci_log", side_effect=AssertionError("no live log read")),
            patch.object(promotion, "download_artifact", side_effect=AssertionError("no artifact download")),
            patch("release_offline_staging.subprocess", Mock(run=self.cosign, DEVNULL=subprocess.DEVNULL)),
            patch("release_bundle_contents.FABRIC_VERIFIER", self.verifier),
        ):
            clock.now.return_value = NOW
            with (
                chdir(candidate),
                patch.dict(os.environ, {
                    "GIT_DIR": str(candidate / ".git"),
                    "GIT_OBJECT_DIRECTORY": str(candidate / ".git/objects"),
                    "GIT_ALTERNATE_OBJECT_DIRECTORIES": str(policy_objects),
                    "GIT_CONFIG_GLOBAL": str(bad_config),
                    "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "core.repositoryformatversion",
                    "GIT_CONFIG_VALUE_0": "99",
                }),
                patch.object(pre_tag, "_bounded_output", wraps=pre_tag._bounded_output) as policy_command,
            ):
                evidence = pre_tag.capture_pre_tag_evidence(**capture)
                self.assertEqual(json.loads(evidence), expected_evidence)
                self.assertCountEqual([call.args[0] for call in read_api.call_args_list], endpoints.keys())
                self.assertTrue(all(call.kwargs["deadline"] == trust.evidence_expires_at for call in read_api.call_args_list))
                read_log.assert_called_once_with(83, limit=promotion.CI_LOG_LIMIT, deadline=trust.evidence_expires_at)
                trust = replace(trust, evidence_digest=digest(evidence))
                params = {key: capture[key] for key in ("ref", "tag_oid", "tag_bytes", "scratch_parent")}
                params.update(archive=self.zip, evidence=evidence, sigstore_root=root, trust=trust)
                frame = pre_tag.verify_pre_tag(**params)
            self.assertTrue(policy_command.call_args_list)
            for call in policy_command.call_args_list:
                self.assertEqual(call.args[0][0], str(git_executable))
                self.assertNotIn("PATH", call.kwargs["env"])
            evidence_epoch = int(trust.evidence_expires_at.timestamp())
            self.assertEqual(frame, f"bedrock-tag-approval/v2\n{ref}\n{source}\n{oid}\n{evidence_epoch}\n".encode() + raw_tag)
            broker = runpy.run_path(str(Path(__file__).with_name("release-tag-broker") / "tag_broker.py"))
            self.assertEqual(broker["_parse_approval"](frame), (ref.encode(), oid.encode(), raw_tag, evidence_epoch))
            self.assertEqual(git("for-each-ref", "refs/tags"), b"")
            self.assertEqual(git("for-each-ref", worktree=candidate), b"")
            check = endpoints[f"{api}/check-runs/81"]
            with patch.dict(check, app={"id": 999}), self.assertRaisesRegex(ValueError, "check App.id mismatch"):
                pre_tag.capture_pre_tag_evidence(**capture)
            jobs = f"{ci_attempt}/jobs?per_page=100"
            with (
                patch.dict(endpoints, {jobs: endpoints[jobs][:1]}),
                self.assertRaisesRegex(ValueError, "incomplete GitHub evidence job pages"),
            ):
                pre_tag.capture_pre_tag_evidence(**capture)
            stage_jobs = f"{self.attempt}/jobs?per_page=100"
            stage_page, = endpoints[stage_jobs]
            for label, path, pages, error in (
                ("duplicate across PR pages", jobs, [
                    {"total_count": 4, "jobs": [*page["jobs"], {"id": 99, "name": "other"}]}
                    for page in endpoints[jobs]
                ], "duplicate GitHub evidence job ID"),
                ("duplicate across attempts", stage_jobs, [
                    {"total_count": 3, "jobs": [*stage_page["jobs"], {"id": 81, "name": "other"}]},
                ], "duplicate GitHub evidence job ID"),
                ("nonpositive staging ID", stage_jobs, [
                    {"total_count": 3, "jobs": [*stage_page["jobs"], {"id": 0, "name": "other"}]},
                ], "invalid GitHub evidence job ID"),
                ("boolean staging ID", stage_jobs, [
                    {"total_count": 3, "jobs": [*stage_page["jobs"], {"id": True, "name": "other"}]},
                ], "invalid GitHub evidence job ID"),
            ):
                with self.subTest(jobs=label):
                    with patch.dict(endpoints, {path: pages}), self.assertRaisesRegex(ValueError, error):
                        pre_tag.capture_pre_tag_evidence(**capture)
                    recorded = json.loads(evidence)
                    recorded["api"][path] = pages
                    malformed = json.dumps(recorded).encode()
                    with self.assertRaisesRegex(ValueError, error):
                        pre_tag.verify_pre_tag(
                            **dict(params, evidence=malformed, trust=replace(trust, evidence_digest=digest(malformed))),
                        )
            with self.assertRaisesRegex(ValueError, "invalid GitHub evidence response size"):
                pre_tag.capture_pre_tag_evidence(**dict(capture, get_ci_log=lambda *a, **kw: b"x" * (kw["limit"] + 1)))
            with (
                patch.object(pre_tag, "EVIDENCE_LIMIT", len(evidence) - 1),
                self.assertRaisesRegex(ValueError, "GitHub evidence exceeds the capture budget"),
            ):
                pre_tag.capture_pre_tag_evidence(**capture)
            read_api.reset_mock()
            main_path = f"{api}/branches/main"
            with (
                patch.dict(endpoints[main_path], commit={"sha": "https://example.test/untrusted"}),
                self.assertRaisesRegex(ValueError, "expected a full Git object ID"),
            ):
                pre_tag.capture_pre_tag_evidence(**capture)
            self.assertEqual([call.args[0] for call in read_api.call_args_list], [main_path])
            with self.assertRaisesRegex(ValueError, "evidence capture deadline is invalid or expired"):
                pre_tag.capture_pre_tag_evidence(**dict(capture, trust=replace(trust, evidence_expires_at=NOW)))
            with self.assertRaisesRegex(ValueError, "Git tag object does not match the requested object ID"):
                tampered = candidate_tag.replace(b"tagger Test ", b"tagger Fake ")
                pre_tag.verify_pre_tag(**dict(params, tag_bytes=tampered))
            unrelated_objects = (candidate / ".git/objects").resolve()
            unrelated_objects.chmod(0o755)
            with (
                patch.dict(os.environ, {"GIT_OBJECT_DIRECTORY": str(policy_objects)}),
                self.assertRaisesRegex(ValueError, "git verification failed"),
            ):
                pre_tag.verify_pre_tag(**dict(params, trust=replace(trust, policy_objects=unrelated_objects)))
            with (
                patch.object(pre_tag, "verify_source_approval", return_value=dict(approved, ci_tree_sha=empty_tree)),
                self.assertRaisesRegex(ValueError, "policy tree does not match the admitted source tree"),
            ):
                pre_tag.verify_pre_tag(**params)
            with self.assertRaisesRegex(ValueError, "tag headers"):
                pre_tag.verify_pre_tag(**dict(params, ref="refs/tags/v9.9.9"))
            with self.assertRaisesRegex(ValueError, "does not match independently pinned bytes"):
                pin = replace(trust, source_keyring_digest="sha256:" + "1" * 64)
                pre_tag.verify_pre_tag(**dict(params, trust=pin))
            expired_stage = json.loads(evidence)
            expired_stage["api"][self.endpoint]["expired"] = True
            expired_bytes = json.dumps(expired_stage).encode()
            with self.assertRaisesRegex(ValueError, "staging input rejected: GitHub artifact.expired mismatch"):
                pre_tag.verify_pre_tag(
                    **dict(params, evidence=expired_bytes, trust=replace(trust, evidence_digest=digest(expired_bytes))),
                )
            payload = self.zip.read_bytes()
            self.zip.write_bytes(payload[:-1] + bytes((payload[-1] ^ 1,)))
            with self.assertRaisesRegex(ValueError, "staged ZIP differs from verified Actions artifact digest"):
                pre_tag.verify_pre_tag(**params)
            self.zip.write_bytes(payload)
            artifact_expiry = datetime.fromisoformat(self.evidence["artifact"]["expires_at"])
            timely_trust = replace(trust, evidence_expires_at=artifact_expiry + timedelta(minutes=1))
            artifact_frame = pre_tag.verify_pre_tag(**dict(params, trust=timely_trust))
            self.assertEqual(broker["_parse_approval"](artifact_frame)[-1], int(artifact_expiry.timestamp()))
            @contextmanager
            def cleanup_delayed(*args, **kwargs):
                with tempfile.TemporaryDirectory(*args, **kwargs) as temp:
                    yield temp
                self.assertFalse(Path(temp).exists())
                clock.now.return_value = finished_at

            for label, current_trust, finished_at in (
                ("rounded evidence", trust, trust.evidence_expires_at.replace(microsecond=0)),
                ("artifact", timely_trust, artifact_expiry),
            ):
                with self.subTest(expiring=label):
                    clock.now.return_value = NOW

                    with (
                        patch.object(pre_tag, "tempfile", Mock(TemporaryDirectory=cleanup_delayed)),
                        self.assertRaisesRegex(ValueError, "expired before approval return"),
                    ):
                        pre_tag.verify_pre_tag(**dict(params, trust=current_trust))
                    clock.now.return_value = NOW
                    with (
                        patch.object(pre_tag, "tempfile", Mock(TemporaryDirectory=cleanup_delayed)),
                        self.assertRaisesRegex(ValueError, "expired before capture return"),
                    ):
                        pre_tag.capture_pre_tag_evidence(**dict(capture, trust=current_trust))
            clock.now.return_value = NOW
            finished_at = NOW - timedelta(seconds=1)
            with (
                patch.object(pre_tag, "tempfile", Mock(TemporaryDirectory=cleanup_delayed)),
                self.assertRaisesRegex(ValueError, "capture clock moved backward"),
            ):
                pre_tag.capture_pre_tag_evidence(**capture)
        self.assertEqual(list(self.scratch.iterdir()), [])
