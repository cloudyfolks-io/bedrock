import fcntl
import hashlib
import io
import json
import os
import subprocess
import sys
import tarfile
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import release_smoke_forward as forward


def sha(data):
    return hashlib.sha256(data).hexdigest()


def put(path, data):
    path.write_bytes(data)
    path.chmod(0o600)
    return sha(data)


BEDROCK = "ghcr.io/cloudyfolks-io/bedrock"
FABRIC = "ghcr.io/cloudyfolks-io/fabric"
INDEX = f"sha256:{'1' * 64}"
FABRIC_INDEX = f"sha256:{'2' * 64}"
TARGET_VERSION = "v1.0.0"


def make_bundle(directory, version, k0s, *, target):
    archive, binaries = forward.names(version)
    binary_sha = put(directory / binaries[0], version.encode())
    image = f"{BEDROCK}:{version}"
    fabric = f"{FABRIC}:v1.2.7@{FABRIC_INDEX}"
    if target:
        image += f"@{INDEX}"
    bundle = dict(version=version, k0sVersion=k0s, image=image, arch="amd64", imageDigest=INDEX, images=[
        {"ref": image, "digest": INDEX}, {"ref": fabric, "digest": FABRIC_INDEX},
    ])
    release = dict(version=version, k0sVersion=k0s, image=image, images=[fabric],
                   upgradeFrom=[forward.SOURCE_VERSION], bedrockChecksums={"amd64": f"sha256:{binary_sha}"})
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w") as tar:
        for entry, value in (("bundle.yaml", bundle), ("release/release.yaml", release)):
            body = json.dumps(value).encode()
            member = tarfile.TarInfo(entry)
            member.size = len(body)
            tar.addfile(member, io.BytesIO(body))
    result = subprocess.run(("zstd", "-zc"), input=raw.getvalue(), check=True, capture_output=True)
    archive_sha = put(directory / archive, result.stdout)
    sums = (f"{archive_sha}  {archive}\n{binary_sha}  {binaries[0]}\n{'7' * 64}  {binaries[1]}\n").encode()
    return archive, binary_sha, archive_sha, put(directory / forward.SUMS, sums)


class ForwardContractTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.source = self.root / "source"
        self.source.mkdir(mode=0o700)
        self.target = self.root / "target"
        self.target.mkdir(mode=0o700)
        self.base = self.root / "base.img"
        self.base_sha = put(self.base, b"fixture base image")

    def test_actual_signed_harness_and_published_tag(self):
        forward.verify_git(Path(__file__).resolve().parents[1])

    def test_checked_pair_uses_exact_bytes(self):
        source, source_binary, source_hash, source_sums = make_bundle(
            self.source, forward.SOURCE_VERSION, forward.SOURCE_K0S, target=False,
        )
        signature = put(self.source / forward.SIGNATURE, b"signature fixture")
        target, _, target_hash, target_sums = make_bundle(
            self.target, TARGET_VERSION, forward.TARGET_K0S, target=True,
        )
        binding = dict(
            repository=forward.REPOSITORY, tag=TARGET_VERSION, source_sha="8" * 40,
            bedrock_index=INDEX, fabric_ref=f"{FABRIC}:v1.2.7@{FABRIC_INDEX}", bundle_sha256=target_hash,
            sha256sums_sha256=target_sums, artifact_digest=f"sha256:{'9' * 64}", run_id=1, run_attempt=1, artifact_id=2,
        )
        with patch.multiple(
            forward, SOURCE_ARCHIVE_SIZE=(self.source / source).stat().st_size,
            SOURCE_BINARY=source_binary, SOURCE_BINARY_SIZE=len(forward.SOURCE_VERSION),
            SOURCE_SUMS=source_sums, SOURCE_SIGNATURE=signature, SOURCE_SIGNATURE_SIZE=len(b"signature fixture"),
        ):
            def check():
                return forward.check_inputs(Path(__file__).resolve().parents[1], self.source,
                                            self.target, self.base, self.base_sha, binding)

            receipt = check()
            self.assertEqual(receipt["source"]["archive_sha256"], source_hash)
            self.assertEqual(receipt["target"]["archive_sha256"], target_hash)
            self.assertEqual(receipt["target"]["bedrock"], {"ref": f"{BEDROCK}:{TARGET_VERSION}@{INDEX}", "digest": INDEX})
            self.assertEqual(receipt["binding"], binding)

            put(self.target / target, b"candidate fallback bytes")
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                check()
            put(self.base, b"substitute guest image")
            with self.assertRaisesRegex(ValueError, "digest mismatch.*base.img"):
                check()

    def test_metadata_rejects_tag_only_target_wrong_k0s_and_unlisted_source(self):
        name, binary, _, _ = make_bundle(self.target, TARGET_VERSION, forward.TARGET_K0S, target=True)
        # JSON is a subset of YAML; keep the identity cases independent of yq.
        with patch.object(forward, "yaml_mapping", forward.json_mapping):
            bundle, release = forward.bundle_metadata(self.target / name)
        binding = {"bedrock_index": INDEX, "fabric_ref": f"{FABRIC}:v1.2.7@{FABRIC_INDEX}"}
        for document, changes in (
            (release, {"upgradeFrom": []}), (bundle, {"k0sVersion": forward.SOURCE_K0S}),
            (release, {"image": f"{BEDROCK}:{TARGET_VERSION}"}), (bundle, {"imageDigest": FABRIC_INDEX}),
        ):
            modified = {**document, **changes}
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                forward.release_identity(
                    (modified if document is bundle else bundle, modified if document is release else release),
                    TARGET_VERSION, forward.TARGET_K0S, binary, target=binding,
                )

    def test_input_files_reject_nonprivate_symlink_and_hardlink(self):
        link = self.root / "link"
        link.symlink_to(self.base)
        with self.assertRaises(ValueError):
            forward.private_path(link)
        link.unlink()
        os.link(self.base, link)
        with self.assertRaises(ValueError):
            forward.private_path(self.base)
        link.unlink()
        self.base.chmod(0o644)
        with self.assertRaises(ValueError):
            forward.private_path(self.base)

    def test_guest_runtime_checks_owned_ready_pod_and_containerd_target(self):
        def content(value):
            raw = json.dumps(value).encode()
            digest = f"sha256:{sha(raw)}"
            put(self.root / digest, raw)
            return digest

        config = content({"os": "linux", "architecture": "amd64"})
        manifest = content({"config": {"digest": config}})
        index = content({"manifests": [{"digest": manifest, "platform": {"os": "linux", "architecture": "amd64"}}]})
        roles = {}
        aliases = []
        for role, repository, deployment, container in (
            ("bedrock", BEDROCK, "bedrock-operator", "operator"),
            ("fabric", FABRIC, "fabric-controller", "fabric-controller"),
        ):
            tagged = f"{repository}:v1.0.0"
            ref = f"{tagged}@{index}"
            roles[role] = {"ref": ref, "digest": index}
            for name in (tagged, f"{repository}@{index}"):
                aliases.append(f"{name} type {index} 123 B")
            workload = {"containers": [{"name": container, "image": ref}]}
            pod = {
                "kind": "Pod", "metadata": {"uid": f"{role}-pod", "ownerReferences": [
                    {"controller": True, "kind": "ReplicaSet", "uid": "rs"},
                ]},
                "spec": {**workload, "nodeName": "node"},
                "status": {"phase": "Running", "containerStatuses": [
                    {"name": container, "ready": True, "state": {"running": {}}, "imageID": config,
                     "containerID": f"containerd://{'4' * 64}"},
                ]},
            }
            objects = {"items": [
                {"kind": "Deployment", "metadata": {"name": deployment, "uid": "deploy"},
                 "spec": {"template": {"spec": workload}}},
                {"kind": "ReplicaSet", "metadata": {"uid": "rs", "ownerReferences": [
                    {"controller": True, "kind": "Deployment", "uid": "deploy"},
                ]}},
                pod,
            ]}
            put(self.root / f"{role}.json", json.dumps(objects).encode())
        put(self.root / "frame.json", json.dumps({"target": roles}).encode())
        put(self.root / "aliases", "\n".join(aliases).encode())
        script = r"""
source "$1"
EXACT_WORK=$2 EXACT_FRAME=$2/frame.json
ctr() {
    case "$*" in
        "images ls") cat "$EXACT_WORK/aliases" ;;
        "content get "*) cat "$EXACT_WORK/$3" ;;
        *) return 99 ;;
    esac
}
kubectl() {
    case " $* " in
        *" get namespace "*) printf 'same-cluster' ;;
        *" rollout status "*) return 0 ;;
        *" -n bedrock-system "*) cat "$EXACT_WORK/bedrock.json" ;;
        *" -n kube-system "*) cat "$EXACT_WORK/fabric.json" ;;
        *) return 99 ;;
    esac
}
exact_runtime target
"""
        command = ("bash", "-c", script, "fixture",
                   str(Path(__file__).with_name("e2e-upgrade-exact-guest.sh")), str(self.root))
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        observations = [json.loads(line) for line in result.stdout.splitlines()]
        self.assertEqual([item["role"] for item in observations], ["bedrock", "fabric"])
        self.assertEqual({item["cluster_uid"] for item in observations}, {"same-cluster"})
        self.assertEqual({item["pod"]["image_id"] for item in observations}, {config})

        objects["items"][-1]["status"]["containerStatuses"][0]["imageID"] = FABRIC_INDEX
        put(self.root / "fabric.json", json.dumps(objects).encode())
        self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)

    @unittest.skipUnless(sys.platform == "linux", "Linux /proc fdinfo")
    def test_inherited_flock_is_observed_without_reacquiring_or_unlocking(self):
        lock = self.root / ".bedrock-exact-upgrade.lock"
        lock.touch(mode=0o600)
        with lock.open("rb+") as held, lock.open("rb+") as separate:
            fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
            child = subprocess.run(
                (sys.executable, "-B", "-c", "import sys; from pathlib import Path; from release_smoke_forward "
                 "import require_forward_lock; require_forward_lock(Path(sys.argv[1]), int(sys.argv[2]))",
                 str(lock), str(held.fileno())),
                cwd=Path(__file__).resolve().parent, pass_fds=(held.fileno(),),
            )
            self.assertEqual(child.returncode, 0)
            with self.assertRaisesRegex(ValueError, "not held exclusively"):
                forward.require_forward_lock(lock, separate.fileno())
            with self.assertRaises(BlockingIOError):
                fcntl.flock(separate, fcntl.LOCK_EX | fcntl.LOCK_NB)
            replacement = self.root / "replacement"
            replacement.touch(mode=0o600)
            replacement.replace(lock)
            with self.assertRaisesRegex(ValueError, "descriptor and path differ"):
                forward.require_forward_lock(lock, held.fileno())


if __name__ == "__main__":
    unittest.main()
