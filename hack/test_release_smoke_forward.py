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

    def test_sums_parse_the_authenticated_bytes_after_path_replacement(self):
        original_read = forward.private_bytes
        for directory in (self.source, self.target):
            path = directory / forward.SUMS
            digest = put(path, f"{'1' * 64}  archive\n".encode())

            def replace_after_read(*args, **kwargs):
                authenticated = original_read(*args, **kwargs)
                put(path, f"{'2' * 64}  archive\n".encode())
                return authenticated

            with self.subTest(directory=directory), patch.object(forward, "private_bytes", replace_after_read):
                self.assertEqual(forward.checked_sums(path, digest, ["archive"]), {"archive": "1" * 64})

    def test_sums_reject_replacement_during_safe_open_and_read(self):
        path = self.source / forward.SUMS
        raw = f"{'1' * 64}  archive\n".encode()
        digest = put(path, raw)
        other = self.source / "other"
        put(other, raw)
        real_open = os.open

        def install_symlink(name, flags):
            path.unlink()
            path.symlink_to(other)
            return real_open(name, flags)

        with patch.object(forward.os, "open", install_symlink):
            with self.assertRaises(OSError):
                forward.checked_sums(path, digest, ["archive"])
        path.unlink()
        put(path, raw)
        original_lstat = Path.lstat
        checks = 0

        def replace_at_final_stat(name):
            nonlocal checks
            if name == path:
                checks += 1
                if checks == 2:
                    other.replace(path)
            return original_lstat(name)

        with patch.object(Path, "lstat", replace_at_final_stat):
            with self.assertRaisesRegex(ValueError, "file changed during verification"):
                forward.checked_sums(path, digest, ["archive"])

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
        tasks = []
        statuses = {}
        for role, repository, deployment, container in (
            ("bedrock", BEDROCK, "bedrock-operator", "operator"),
            ("fabric", FABRIC, "fabric-controller", "fabric-controller"),
        ):
            tagged = f"{repository}:v1.0.0"
            ref = f"{tagged}@{index}"
            roles[role] = {"ref": ref, "digest": index}
            container_id = str(4 + len(tasks)) * 64
            tasks.append(f"{container_id} 1234 RUNNING")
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
                     "containerID": f"containerd://{container_id}"},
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
            statuses[role] = {"id": container_id, "imageId": config, "imageRef": f"{repository}@{index}",
                              "state": "CONTAINER_RUNNING", "metadata": {"name": container},
                              "labels": {"io.kubernetes.pod.uid": f"{role}-pod"}}
            put(self.root / container_id, json.dumps({"status": statuses[role]}).encode())
        put(self.root / "frame.json", json.dumps({"target": roles}).encode())
        put(self.root / "aliases", "\n".join(aliases).encode())
        put(self.root / "tasks", "\n".join(tasks).encode())
        crictl = self.root / "crictl"
        put(crictl, b"""#!/bin/sh
set -eu
test "$#" -eq 8
endpoint=unix:///run/k0s/containerd.sock
test "$1 $2 $3 $4 $5 $6 $7" = "--runtime-endpoint $endpoint --image-endpoint $endpoint inspect --output json"
cat "$EXACT_WORK/$8"
""")
        crictl.chmod(0o700)
        script = r"""
source "$1"
export EXACT_WORK=$2 EXACT_FRAME=$2/frame.json PATH="$2:$PATH"
ctr() {
    case "$*" in
        "images ls") cat "$EXACT_WORK/aliases" ;;
        "content get "*) cat "$EXACT_WORK/$3" ;;
        "tasks ls") cat "$EXACT_WORK/tasks" ;;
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
        self.assertTrue(all(item["task"]["container_id"] == item["pod"]["container_id"]
                            and item["task"]["pid"] == 1234 and item["task"]["image_config_digest"] == config
                            and item["task"]["cri_digest_field"] == "imageId" for item in observations))

        fabric = self.root / "fabric.json"
        original_pod = fabric.read_bytes()
        objects["items"][-1]["status"]["containerStatuses"][0]["imageID"] = FABRIC_INDEX
        put(fabric, json.dumps(objects).encode())
        self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
        put(fabric, original_pod)

        status = statuses["fabric"]
        inspect = self.root / status["id"]
        legacy = {key: value for key, value in status.items() if key != "imageId"}
        put(inspect, json.dumps({"status": {**legacy, "imageRef": config}}).encode())
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout.splitlines()[-1])["task"]["cri_digest_field"], "imageRef")
        for name, changed in (
            ("wrong digest despite admitted index", {**status, "imageId": FABRIC_INDEX}),
            ("wrong imageId cannot fall back", {**status, "imageId": FABRIC_INDEX, "imageRef": config}),
            ("mutable tag", {**legacy, "imageRef": f"{FABRIC}:v1.0.0"}),
            ("only current repository digest", legacy),
            ("missing digest semantics", {key: value for key, value in legacy.items() if key != "imageRef"}),
            ("wrong ID", {**status, "id": "6" * 64}), ("wrong owner", {**status, "labels": {}}),
            ("CRI container stopped", {**status, "state": "CONTAINER_EXITED"}),
        ):
            with self.subTest(name=name):
                put(inspect, json.dumps({"status": changed}).encode())
                self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
        put(inspect, json.dumps({"status": status}).encode())
        for name, rows in (("missing", tasks[:1]), ("stopped", [tasks[0], tasks[1].replace("RUNNING", "STOPPED")])):
            with self.subTest(task=name):
                put(self.root / "tasks", "\n".join(rows).encode())
                self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)
        put(self.root / "tasks", "\n".join(tasks).encode())
        with crictl.open("ab") as mock:
            mock.write(b"exit 98\n")
        self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)

    def test_journal_requires_same_boot_and_all_three_controller_invocations(self):
        boot, source, upgraded, restored = "a" * 32, "b" * 32, "c" * 32, "d" * 32
        for phase, invocation, active in (("source", source, 10), ("upgraded", upgraded, 20), ("restore", restored, 30)):
            receipt = {
                "boot_id": boot, "invocation_id": invocation, "active_at": "timestamp", "active_monotonic_us": active,
            }
            if phase == "upgraded":
                receipt["restore_boundary_monotonic_us"] = 25
            put(self.root / f"{phase}-controller.json", json.dumps(receipt).encode())
        start, end = 5, 40

        def entry(invocation, monotonic, **extra):
            return {
                "_BOOT_ID": boot, "_SYSTEMD_UNIT": "k0scontroller.service", "_SYSTEMD_INVOCATION_ID": invocation,
                "__MONOTONIC_TIMESTAMP": str(monotonic),
                "MESSAGE": "kubelet started", **extra,
            }

        script = r"""
source "$1"
EXACT_WORK=$2 EXACT_BOOT_ID=$3
journalctl() {
    [[ " $* " == *" --boot=$EXACT_BOOT_ID "* &&
       " $* " == *" --unit=k0scontroller.service "* ]] || return 9
    cat "$EXACT_WORK/journal"
}
journal_receipt "$4" "$5"
"""
        command = ("bash", "-c", script, "fixture", str(Path(__file__).with_name("e2e-upgrade-exact-guest.sh")),
                   str(self.root), boot, str(start), str(end))
        journal = self.root / "journal"
        encode = lambda *entries: ("\n".join(json.dumps(item) for item in entries) + "\n").encode()
        a, b, c = entry(source, 11), entry(upgraded, 21), entry(restored, 31)
        put(journal, encode(a, b, c))
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        receipt = json.loads(result.stdout)
        self.assertEqual((receipt["boot_id"], receipt["source_entries"], receipt["upgraded_entries"],
                          receipt["restore_entries"]), (boot, 1, 1, 1))
        self.assertEqual(receipt["upgraded_controller"]["restore_boundary_monotonic_us"], 25)
        self.assertEqual(receipt["restored_controller"]["invocation_id"], restored)
        for name, raw in (
            ("empty", b""), ("sentinel", b"-- No entries --\n"), ("missing restore", encode(a, b)),
            ("missing upgraded", encode(a, c)), ("missing source", encode(b, c)),
            ("wrong boot", encode(a, b, {**c, "_BOOT_ID": "e" * 32})),
            ("stale restore", encode(a, b, entry(restored, 29))),
            ("upgraded entries past restore boundary", encode(a, entry(upgraded, 26), c)),
            ("unrelated invocation", encode(a, entry("e" * 32, 21), c)),
            ("outside this replay", encode(a, b, entry(restored, end + 1))),
            ("pull failure during upgrade", encode(a, b, entry(upgraded, 22, MESSAGE="failed to pull and unpack image"), c)),
        ):
            with self.subTest(name=name):
                put(journal, raw)
                self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)

    def test_signed_restore_boundary_captures_upgraded_before_start_and_restored_after(self):
        base = {"boot_id": "a" * 32, "invocation_id": "b" * 32, "active_at": "upgraded", "active_monotonic_us": 20}
        restored = {**base, "invocation_id": "c" * 32, "active_at": "restored", "active_monotonic_us": 30}
        put(self.root / "controller.json", json.dumps(base).encode())
        put(self.root / "restored.json", json.dumps(restored).encode())
        put(self.root / "restore-etcd-snapshot.sh", b"""set -eu
test -s "$EXACT_WORK/upgraded-controller.json"
cp "$EXACT_WORK/restored.json" "$EXACT_WORK/controller.json"
""")
        harness = self.root / "hack"
        harness.mkdir()
        pinned = subprocess.run(
            ("git", "cat-file", "blob", f"{forward.HARNESS}:hack/e2e-upgrade.sh"),
            cwd=Path(__file__).resolve().parents[1], capture_output=True, text=True, check=True,
        ).stdout.splitlines()
        boundary = pinned.index('bash -x "$restore_script"')
        excerpt = "\n".join(pinned[boundary:boundary + 2])
        put(harness / "e2e-upgrade.sh", (
            'restore_script="$EXACT_WORK/restore-etcd-snapshot.sh"\n' + excerpt + '\nprintf "%s\\n" "$k0s_started"\n'
        ).encode())
        fallback = self.root / "systemctl"
        put(fallback, b"#!/bin/sh\nexit 99\n")
        fallback.chmod(0o700)
        script = """
source "$1"
export EXACT_WORK=$2
export PATH="$EXACT_WORK:$PATH"
controller_identity() { cat "$EXACT_WORK/controller.json"; }
monotonic_us() { printf '25\\n'; }
date() { test "$*" = '-u -d restored +%s' && printf '1234\\n'; }
export -f bash controller_identity monotonic_us systemctl date
cd "$EXACT_WORK"
/bin/bash -e hack/e2e-upgrade.sh
! /bin/bash -e hack/e2e-upgrade.sh
"""
        result = subprocess.run(
            ("bash", "-c", script, "fixture", str(Path(__file__).with_name("e2e-upgrade-exact-guest.sh")), str(self.root)),
            capture_output=True, text=True,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "1234\n")
        self.assertEqual(json.loads((self.root / "upgraded-controller.json").read_bytes()),
                         {**base, "restore_boundary_monotonic_us": 25})
        self.assertEqual(json.loads((self.root / "restore-controller.json").read_bytes()), restored)

    def test_native_teardown_bytes_bind_all_typed_coordinator_checks(self):
        identity = {"nonce": "a" * 32, "binding_sha256": "b" * 64, "guest": "bedrock-fixture",
                    "lima_home": "/var/tmp/brup.fixture"}
        native = {
            **identity, "schema": "bedrock-forward-native-teardown/v1", "delete_exit": 0, "list_exit": 0,
            "guest_absent": True, "lima_home_absent": True, "owned_disks": [], "owned_mounts": [], "owned_processes": [],
        }
        raw = json.dumps(native).encode()
        self.assertEqual(forward.FORWARD_NATIVE_TEARDOWN, "forward-native-teardown.json")
        checks = forward.native_teardown_proof(raw, **identity)
        self.assertEqual(set(checks), {"guest_absent", "disks_absent", "private_home_absent", "processes_absent"})
        self.assertTrue(all(item["native_teardown_sha256"] == sha(raw) for item in checks.values()))
        self.assertNotEqual(checks, forward.native_teardown_proof(raw + b"\n", **identity))
        for name, invalid in (("stale", {"nonce": "c" * 32}), ("disk", {"owned_disks": ["leftover"]}),
                              ("wrong bool type", {"guest_absent": 1}), ("wrong exit type", {"list_exit": False})):
            with self.subTest(name=name), self.assertRaises(ValueError):
                forward.native_teardown_proof(json.dumps({**native, **invalid}).encode(), **identity)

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
