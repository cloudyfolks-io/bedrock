import base64
import fcntl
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
import zipfile
from pathlib import Path
from unittest.mock import Mock, patch

import release_promotion as promotion
from release_bundle_contents import IMAGE_NAME, IMAGE_REF, image_file, verify_airgap_graph
from release_stage_assets import SIGNATURE, SUMS
from test_ci_smoke_receipt import fixture
from test_ci_stage_provenance import NOW, SOURCE, responses


def tar_bytes(files):
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w") as archive:
        for name, data in files.items():
            member = tarfile.TarInfo(name)
            member.size = len(data)
            archive.addfile(member, io.BytesIO(data))
    return stream.getvalue()


def image_layout(tagged, *, corrupt=None):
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
    child = blob(manifest_type, json.dumps({"schemaVersion": 2, "config": config, "layers": [layer]}).encode())
    child["platform"] = {"os": "linux", "architecture": "amd64"}
    arm64 = dict(child, platform={"os": "linux", "architecture": "arm64"})
    root = blob(index_type, json.dumps({"schemaVersion": 2, "mediaType": index_type, "manifests": [child, arm64]}).encode())
    ref = f"{tagged}@{root['digest']}"
    names = (tagged, f"{tagged.split(':', 1)[0]}@{root['digest']}")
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
    return ref, tar_bytes(files)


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
        tool = os.environ.get("PROMOTION_TEST_FABRIC_VERIFIER")
        self.verifier = Path(tool).resolve() if tool else self.root / "unprovisioned"
        self.approved = {
            "k0s_version": "v1.36.3+k0s.1",
            "fabric_verifier_digest": (
                f"sha256:{hashlib.sha256(self.verifier.read_bytes()).hexdigest()}" if tool else "sha256:" + "7" * 64
            ),
        }

    def create_artifact(self, *, version=None, corrupt=None):
        tag = self.binding["tag"]
        prefix = f"bedrock-{tag}"
        bedrock, bedrock_tar = image_layout(f"ghcr.io/{promotion.REPOSITORY}:{tag}")
        fabric, fabric_tar = image_layout("ghcr.io/cloudyfolks-io/fabric:v1.2.7", corrupt=corrupt if corrupt != "binary" else None)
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
            patch.object(promotion, "admission", return_value=(
                self.oid, self.evidence["main"], data, digest, signer, [signer], self.approved,
            )),
            patch.object(promotion, "approved_fabric", return_value=self.binding["fabric_ref"]),
            patch.object(promotion, "github", side_effect=lambda endpoint, *args: evidence[endpoint]),
            patch.object(promotion, "verify_stage_provenance", side_effect=lambda *a, **kw: verify(*a, **kw, now=NOW)),
            patch.object(promotion, "GH", provider),
            patch("release_stage_assets.subprocess", Mock(run=self.cosign, DEVNULL=subprocess.DEVNULL)),
            patch("release_bundle_contents.FABRIC_VERIFIER", self.verifier),
        ):
            return promotion.verify_promotion({}, self.scratch)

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
            oid, directory, digest = self.gate()
        download.assert_called_once_with(f"{self.endpoint}/zip", self.scratch / "actions.zip", self.zip.stat().st_size)
        self.assertFalse((self.scratch / "actions.zip").exists())
        self.assertEqual(oid, self.oid)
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

    def test_checks_actual_embedded_files_even_with_matching_outer_checksums(self):
        for corrupt, error in (
            ("layer", "OCI blob hash mismatch"), ("child", "OCI blob hash mismatch"),
            ("index", "OCI blob hash mismatch"), ("missing-child", "missing or invalid OCI descriptor"),
            ("platform", "config does not match Linux/amd64"), ("binary", "embedded binary bytes differ"),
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
            verify_ci.assert_called_once_with(approved, pr)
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
        head = "a" * 40
        ci_base = "e" * 40
        checkout = "f" * 40
        tree = "c" * 40
        ci = b"trusted CI"
        ci_digest = f"sha256:{hashlib.sha256(ci).hexdigest()}"
        receipt = json.dumps({
            "schema": 1, "repository": promotion.REPOSITORY, "ref": "refs/pull/42/merge", "run_id": 55, "attempt": 2,
            "checkout_sha": checkout, "tree_sha": tree, "base_sha": ci_base, "head_sha": head, "workflow_digest": ci_digest,
        }).encode()
        approved = {"source_sha": SOURCE, "pr_head_sha": head, "pull_request": 42, "ci_run_id": 55, "ci_attempt": 2,
                    "ci_workflow_id": 77, "ci_check_run_id": 81, "ci_source_job_id": 83, "ci_base_sha": ci_base,
                    "ci_checkout_sha": checkout, "ci_tree_sha": tree, "ci_workflow_digest": ci_digest,
                    "ci_receipt_digest": f"sha256:{hashlib.sha256(receipt).hexdigest()}"}
        pr = {"base": {"repo": {"id": 19}}, "merged_at": "2026-11-28T08:01:00Z"}
        repo = {"id": 19, "full_name": promotion.REPOSITORY}
        success = {"status": "completed", "conclusion": "success"}
        base = {"ref": "main", "sha": ci_base, "repo": {"id": 19}}
        workflow = {"id": 77, "path": promotion.CI_WORKFLOW}
        blob = {"path": promotion.CI_WORKFLOW, "type": "file", "sha": "b" * 40}
        check = {**success, "id": 81, "name": "test", "head_sha": head, "app": {"id": 15368},
                 "check_suite": {"id": 7}, "completed_at": "2026-11-28T07:50:00Z"}
        run = {**success, "id": 55, "run_attempt": 2, "event": "pull_request", "path": promotion.CI_WORKFLOW,
               "workflow_id": 77, "head_sha": head, "repository": repo, "check_suite_id": 7,
               "pull_requests": [{"number": 42, "base": base, "head": {"sha": head}}],
               "run_started_at": "2026-11-28T07:00:00Z"}
        job = {**success, "name": "test", "run_id": 55, "run_attempt": 2, "head_sha": head,
               "check_run_url": f"https://api.github.com/{promotion.API}/check-runs/81",
               "started_at": "2026-11-28T07:45:00Z", "completed_at": check["completed_at"]}
        evidence = {
            **job, "id": 83, "name": "source-tree", "started_at": "2026-11-28T07:04:00Z",
            "completed_at": "2026-11-28T07:11:00Z",
            "steps": [{
                **success, "name": "Record the qualified merge tree", "started_at": "2026-11-28T07:06:00Z",
                "completed_at": "2026-11-28T07:10:00Z",
            }],
        }
        merge = {"sha": checkout, "tree": {"sha": tree}, "parents": [{"sha": ci_base}, {"sha": head}]}
        attempt = f"{promotion.API}/actions/runs/55/attempts/2"
        remote = {f"{promotion.API}/actions/workflows/77": workflow, attempt: run,
                  f"{promotion.API}/contents/{promotion.CI_WORKFLOW}?ref={head}": blob,
                  f"{promotion.API}/contents/{promotion.CI_WORKFLOW}?ref={checkout}": blob,
                  f"{promotion.API}/git/commits/{checkout}": merge,
                  f"{promotion.API}/check-runs/81": check, f"{attempt}/jobs?per_page=100": [{"jobs": [job, evidence]}]}
        log_line = b"2026-11-28T07:07:00.1234567Z BEDROCK_CI_SOURCE_TREE_V1 " + receipt + b"\r\n"
        with (
            patch.object(promotion, "github", side_effect=lambda endpoint, *args: remote[endpoint]),
            patch.object(promotion, "git", side_effect=lambda cmd, *args: ("b" * 40).encode() if cmd == "rev-parse" else ci),
            patch.object(promotion, "_bounded_output", return_value=log_line) as logs,
        ):
            promotion.verify_pr_ci(approved, pr)
            self.assertEqual(logs.call_args.args[0][-1], f"{promotion.API}/actions/jobs/83/logs")
            for obj, field, value in (
                (workflow, "path", promotion.RELEASE_WORKFLOW), (run, "event", "workflow_dispatch"),
                (blob, "sha", "c" * 40),
                (run, "head_sha", SOURCE), (run, "run_attempt", 1),
                (check, "app", {"id": 123}), (check, "head_sha", SOURCE), (check, "check_suite", {"id": 8}),
                (job, "name", "qualification / test"), (job, "run_attempt", 1),
                (check, "completed_at", "2026-11-28T09:00:00Z"),
                (merge, "parents", [{"sha": head}, {"sha": ci_base}]), (merge, "tree", {"sha": "0" * 40}),
                (base, "sha", SOURCE), (evidence, "run_attempt", 1), (evidence, "steps", []),
            ):
                with self.subTest(field=field, value=value), patch.dict(obj, {field: value}):
                    with self.assertRaises(ValueError):
                        promotion.verify_pr_ci(approved, pr)
            for wrong_log in (
                log_line * 2, log_line.replace(tree.encode(), b"1" * 40),
                log_line.replace(b"T07:07:", b"T07:03:"), b"missing",
            ):
                with self.subTest(wrong_log=wrong_log):
                    logs.return_value = wrong_log
                    with self.assertRaisesRegex(ValueError, "CI merge checkout receipt"):
                        promotion.verify_pr_ci(approved, pr)
            logs.return_value = log_line
            with (
                patch.dict(approved, ci_receipt_digest=f"sha256:{hashlib.sha256(receipt + b' ').hexdigest()}"),
                self.assertRaisesRegex(ValueError, "receipt digest"),
            ):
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
