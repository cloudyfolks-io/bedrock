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
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch

import release_smoke_forward as forward
import release_smoke_forward_stage as forward_stage
from release_grouped_smoke import CHECKS
from release_smoke_host import write_observations


def sha(data):
    return hashlib.sha256(data).hexdigest()


def put(path, data):
    path.write_bytes(data)
    path.chmod(0o600)
    return sha(data)


BEDROCK = "ghcr.io/cloudyfolks-io/bedrock"
FABRIC = "ghcr.io/cloudyfolks-io/fabric"
FABRIC_INDEX = f"sha256:{'2' * 64}"
TARGET_VERSION = "v1.0.0"


def tar_bytes(files):
    raw = io.BytesIO()
    with tarfile.open(fileobj=raw, mode="w") as tar:
        for entry, body in files.items():
            member = tarfile.TarInfo(entry)
            member.size = len(body)
            tar.addfile(member, io.BytesIO(body))
    return raw.getvalue()


def image_layout(tagged, *, indexed=True, pinned=True, architecture="amd64"):
    files = {"oci-layout": b'{"imageLayoutVersion":"1.0.0"}'}

    def blob(media_type, value):
        raw = json.dumps(value).encode()
        digest = sha(raw)
        files[f"blobs/sha256/{digest}"] = raw
        return {"mediaType": media_type, "digest": f"sha256:{digest}", "size": len(raw)}

    platform = {"os": "linux", "architecture": "amd64"}
    config = blob("application/vnd.oci.image.config.v1+json", {**platform, "architecture": architecture, "tag": tagged})
    manifest = blob("application/vnd.oci.image.manifest.v1+json", {"schemaVersion": 2, "config": config})
    root = manifest
    if indexed:
        root = blob("application/vnd.oci.image.index.v1+json", {
            "schemaVersion": 2, "manifests": [{**manifest, "platform": platform}],
        })
    names = [tagged]
    if pinned:
        names.append(f"{tagged.rsplit(':', 1)[0]}@{root['digest']}")
    aliases = [{**root, "annotations": {forward.IMAGE_REF: name, forward.IMAGE_NAME: name}} for name in names]
    files["index.json"] = json.dumps({"schemaVersion": 2, "manifests": aliases}).encode()
    ref = f"{tagged}@{root['digest']}" if pinned else tagged
    return {"ref": ref, "digest": root["digest"], "manifest": manifest["digest"], "config": config["digest"]}, tar_bytes(files)


def make_bundle(directory, version, k0s, *, target, upgrade_sources=(forward.SOURCE_VERSION,)):
    archive, binaries = forward.names(version)
    binary_sha = put(directory / binaries[0], version.encode())
    bedrock, bedrock_tar = image_layout(f"{BEDROCK}:{version}", indexed=target, pinned=target)
    fabric, fabric_tar = image_layout(f"{FABRIC}:v1.2.7")
    image = bedrock["ref"]
    files = {forward.image_file(product["ref"]): data for product, data in ((bedrock, bedrock_tar), (fabric, fabric_tar))}
    bundle = dict(version=version, k0sVersion=k0s, image=image, arch="amd64", imageDigest=bedrock["digest"],
                  images=[dict(ref=p["ref"], digest=p["digest"], file=forward.image_file(p["ref"]))
                          for p in (bedrock, fabric)])
    release = dict(version=version, k0sVersion=k0s, image=image, images=[fabric["ref"]],
                   upgradeFrom=list(upgrade_sources), bedrockChecksums={"amd64": f"sha256:{binary_sha}"})
    raw = tar_bytes({
        "bundle.yaml": json.dumps(bundle).encode(),
        **{f"images/{name}": data for name, data in files.items()},
        "release/release.yaml": json.dumps(release).encode(),
    })
    result = subprocess.run(("zstd", "-zc"), input=raw, check=True, capture_output=True)
    archive_sha = put(directory / archive, result.stdout)
    sums = (f"{archive_sha}  {archive}\n{binary_sha}  {binaries[0]}\n{'7' * 64}  {binaries[1]}\n").encode()
    return archive, binary_sha, archive_sha, put(directory / forward.SUMS, sums), {"bedrock": bedrock, "fabric": fabric}


def binding_for(products, bundle_hash, sums_hash):
    return dict(
        repository=forward.REPOSITORY, tag=TARGET_VERSION, source_sha="8" * 40,
        bedrock_index=products["bedrock"]["digest"], fabric_ref=products["fabric"]["ref"], bundle_sha256=bundle_hash,
        sha256sums_sha256=sums_hash, artifact_digest=f"sha256:{'9' * 64}", run_id=1, run_attempt=1, artifact_id=2,
    )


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
        repo = Path(__file__).resolve().parents[1]
        forward.verify_git(repo)
        forward_stage.harness_files(repo, forward.SOURCE_COMMIT, "source-harness",
                                    forward_stage.SOURCE_HARNESS, ("hack/e2e-init.sh", "hack/e2e/"))
        forward_stage.harness_files(repo, forward.HARNESS, "target-harness",
                                    forward_stage.TARGET_HARNESS, forward_stage.TARGET_HARNESS)

    def test_checked_pair_uses_exact_bytes(self):
        source, source_binary, source_hash, source_sums, source_products = make_bundle(
            self.source, forward.SOURCE_VERSION, forward.SOURCE_K0S, target=False,
        )
        signature = put(self.source / forward.SIGNATURE, b"signature fixture")
        target, _, target_hash, target_sums, target_products = make_bundle(
            self.target, TARGET_VERSION, forward.TARGET_K0S, target=True,
        )
        binding = binding_for(target_products, target_hash, target_sums)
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
            for phase, products in (("source", source_products), ("target", target_products)):
                self.assertEqual({role: receipt[phase][role] for role in products}, products)
            self.assertEqual(receipt["binding"], binding)

            put(self.target / target, b"candidate fallback bytes")
            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                check()
            put(self.base, b"substitute guest image")
            with self.assertRaisesRegex(ValueError, "digest mismatch.*base.img"):
                check()

    def test_metadata_rejects_tag_only_target_wrong_k0s_and_unlisted_source(self):
        name, binary, digest, _, products = make_bundle(self.target, TARGET_VERSION, forward.TARGET_K0S, target=True)
        # JSON is a subset of YAML; keep the identity cases independent of yq.
        with patch.object(forward, "yaml_mapping", forward.json_mapping):
            (bundle, release), _ = forward.bundle_metadata(self.target / name, digest)
        binding = binding_for(products, digest, "8" * 64)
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

    def test_packed_platform_identity_rejects_substituted_config_architecture(self):
        product, raw = image_layout(f"{BEDROCK}:{TARGET_VERSION}", architecture="arm64")
        with self.assertRaisesRegex(ValueError, "invalid Linux/amd64 config"):
            forward.platform_identity(io.BytesIO(raw), product)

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

    def test_guest_runtime_checks_kubernetes_136_containerd_233_image_ref_and_config(self):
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
            # Pod status reports CRI ImageRef, while CRI ImageId is the local config.
            image_ref = f"{repository}@{index if role == 'bedrock' else manifest}"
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
                    {"name": container, "ready": True, "state": {"running": {}}, "imageID": image_ref,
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
            statuses[role] = {"id": container_id, "imageId": config, "imageRef": image_ref,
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
cat "$FIXTURE/$8"
""")
        crictl.chmod(0o700)
        script = r"""
export EXACT_WORK=$2 EXACT_FRAME=$2/frame.json PATH="$2:$PATH" FIXTURE=$2
timeout() {
    if [[ $3 != /usr/local/bin/k0s ]]; then
        command timeout "$@"
        return
    fi
    [[ $4 == ctr && $5 == --namespace && $6 == k8s.io ]] || return 99
    shift 6
    case "$*" in
        "images ls") cat "$FIXTURE/aliases" ;;
        "content get "*) cat "$FIXTURE/$3" ;;
        "tasks ls") cat "$FIXTURE/tasks" ;;
        *) return 99 ;;
    esac
}
kubectl() {
    case " $* " in
        *" get namespace "*) printf 'same-cluster' ;;
        *" rollout status "*) printf 'rollout diagnostic\n' ;;
        *" -n bedrock-system "*) cat "$FIXTURE/bedrock.json" ;;
        *" -n kube-system "*) cat "$FIXTURE/fabric.json" ;;
        *) return 99 ;;
    esac
}
if [[ $# == 5 ]]; then
    export -f timeout kubectl
    exec /bin/bash "$1" --fresh-runtime "$3" "$4" "$5"
fi
source "$1"
exact_runtime target
"""
        command = ("bash", "-c", script, "fixture",
                   str(Path(__file__).with_name("e2e-upgrade-exact-guest.sh")), str(self.root))
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        observations = [json.loads(line) for line in result.stdout.splitlines()]
        self.assertEqual([item["role"] for item in observations], ["bedrock", "fabric"])
        self.assertEqual({item["cluster_uid"] for item in observations}, {"same-cluster"})
        self.assertEqual([item["pod"]["image_id"] for item in observations], [f"{BEDROCK}@{index}", f"{FABRIC}@{manifest}"])
        self.assertTrue(all(item["task"]["container_id"] == item["pod"]["container_id"]
                            and item["task"]["pid"] == 1234 and item["task"]["image_config_digest"] == config
                            and item["task"]["cri_digest_field"] == "imageId" for item in observations))

        identity = {
            "nonce": "1" * 32, "binding_sha256": "2" * 64, "guest": "br-1234567890abcdef",
            "lima_home": "/var/tmp/brup.1234567890abcdef",
        }
        frame = {"schema": "bedrock-core-release-runtime-inputs/v1", **identity, "target": {
            role: graph | {"manifest": manifest, "config": config} for role, graph in roles.items()
        }}
        sqlite, tenant = self.root / "sqlite", self.root / "tenant"
        for directory, stage, phases in (
            (sqlite, "fresh_install_sqlite", ("deployed", "restored")),
            (tenant, "tenant_workloads", ("completed",)),
        ):
            directory.mkdir()
            captures = {}
            for phase in phases:
                path = directory / f"core-runtime-inputs-{phase}.json"
                raw = json.dumps(frame | {"stage": stage, "phase": phase}).encode()
                captures[phase] = put(path, raw)
                path.chmod(0o400)
            directory.chmod(0o500)
            for phase, digest in captures.items():
                with self.subTest(stage=stage, phase=phase):
                    result = subprocess.run((*command, str(directory), phase, digest), capture_output=True, text=True)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(len(result.stdout.splitlines()), 1)
                    self.assertEqual(json.loads(result.stdout), {
                        "schema": "bedrock-core-release-runtime/v1", **identity, "stage": stage, "phase": phase,
                        "observations": [item | {"phase": phase} for item in observations],
                    })
                    self.assertEqual(result.stderr, "rollout diagnostic\n" * 2)
            self.assertEqual({
                path.name: sha(path.read_bytes()) for path in directory.iterdir()
            }, {f"core-runtime-inputs-{phase}.json": digest for phase, digest in captures.items()})

        invalid = self.root / "invalid"
        invalid.mkdir()
        deployed = sqlite / "core-runtime-inputs-deployed.json"
        restored = sqlite / "core-runtime-inputs-restored.json"
        for name, phase, raw, pin in (
            ("unapproved bytes", "deployed", deployed.read_bytes(), "3" * 64),
            ("swapped frame with its own digest", "deployed", restored.read_bytes(), None),
            ("unapproved phase argument", "../deployed", b"", "3" * 64),
            ("phase disallowed for stage", "restored", json.dumps(frame | {
                "stage": "tenant_workloads", "phase": "restored",
            }).encode(), None),
            ("wrong graph", "completed", json.dumps(frame | {
                "stage": "tenant_workloads", "phase": "completed",
                "target": frame["target"] | {"fabric": frame["target"]["fabric"] | {"config": FABRIC_INDEX}},
            }).encode(), None),
        ):
            with self.subTest(fresh_failure=name):
                if raw:
                    pin = pin or sha(raw)
                    put(invalid / f"core-runtime-inputs-{phase}.json", raw)
                result = subprocess.run((*command, str(invalid), phase, pin), capture_output=True, text=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")
                self.assertEqual("rollout diagnostic" in result.stderr, name == "wrong graph")

        fabric = self.root / "fabric.json"
        original_pod = fabric.read_bytes()
        pod_status = objects["items"][-1]["status"]["containerStatuses"][0]
        for image_ref in (f"{BEDROCK}@{manifest}", f"{FABRIC}@{FABRIC_INDEX}", manifest, f"{FABRIC}:v1.0.0@{manifest}"):
            with self.subTest(pod_image_id=image_ref):
                pod_status["imageID"] = image_ref
                put(fabric, json.dumps(objects).encode())
                self.assertNotEqual(subprocess.run(command, capture_output=True).returncode, 0)

        status = statuses["fabric"]
        inspect = self.root / status["id"]
        legacy = {key: value for key, value in status.items() if key != "imageId"}
        pod_status["imageID"] = f"containerd://{config}"
        put(fabric, json.dumps(objects).encode())
        put(inspect, json.dumps({"status": {**legacy, "imageRef": config}}).encode())
        result = subprocess.run(command, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout.splitlines()[-1])["task"]["cri_digest_field"], "imageRef")
        put(fabric, original_pod)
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


class ForwardRuntimeTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        source = {
            "bedrock": image_layout(f"{BEDROCK}:{forward.SOURCE_VERSION}", pinned=False)[0],
            "fabric": image_layout(f"{FABRIC}:v1.2.6")[0],
        }
        target = {"bedrock": image_layout(f"{BEDROCK}:{TARGET_VERSION}")[0], "fabric": image_layout(f"{FABRIC}:v1.2.7")[0]}
        binding = binding_for(target, "7" * 64, "8" * 64)
        self.frame = {
            "schema": "bedrock-forward-inputs/v1", "harness": forward.HARNESS, "source_tag": forward.SOURCE_TAG,
            "source_commit": forward.SOURCE_COMMIT, "binding": binding, "base_sha256": "6" * 64,
            "source": {**source, "version": forward.SOURCE_VERSION, "k0s": forward.SOURCE_K0S,
                       "archive_sha256": "4" * 64, "binary_sha256": forward.SOURCE_BINARY},
            "target": {**target, "version": TARGET_VERSION, "k0s": forward.TARGET_K0S,
                       "archive_sha256": "7" * 64, "binary_sha256": "5" * 64},
        }
        binding_hash = sha(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode())
        info = self.root.stat()
        self.run = SimpleNamespace(
            nonce="a" * 32, binding_sha256=binding_hash, stage="forward", directory=self.root,
            directory_identity=(info.st_dev, info.st_ino), checks=CHECKS["forward"],
        )
        self.guest_exit = {"exit": 0, "process_group": 1234, "interrupted": False, "group_empty": True}
        boot = "b" * 32
        journal = {
            "boot_id": boot, "entries": 7, "source_entries": 1, "upgraded_entries": 2, "restore_entries": 3,
            "replay_started_monotonic_us": 5, "observed_until_monotonic_us": 40,
        }
        for epoch, invocation, active in (
            ("source", "c", 10), ("upgraded", "d", 20), ("restored", "e", 30),
        ):
            journal[f"{epoch}_controller"] = {
                "boot_id": boot, "invocation_id": invocation * 32, "active_monotonic_us": active,
                "active_at": f"Tue 2026-11-24 19:{active}:00 UTC",
            }
        journal["upgraded_controller"]["restore_boundary_monotonic_us"] = 25
        self.runtime = {"schema": forward.RUNTIME_SCHEMA, "observations": [], "journal": journal}
        for phase in ("source", "target"):
            for role in ("bedrock", "fabric"):
                item = self.frame[phase][role]
                number = len(self.runtime["observations"]) + 1
                container_id = f"containerd://{str(number) * 64}"
                image_digest = item["manifest"] if phase == "target" and role == "fabric" else item["digest"]
                pod = {
                    "deployment_uid": f"11111111-1111-1111-1111-11111111111{number}",
                    "pod_uid": f"22222222-2222-2222-2222-22222222222{number}",
                    "node": "forward-fixture", "container_id": container_id,
                    "image_id": f"{forward.PRODUCTS[role]}@{image_digest}",
                }
                task = None if phase == "source" else {
                    "container_id": container_id, "state": "RUNNING", "pid": 100 + number,
                    "image_config_digest": item["config"], "cri_digest_field": "imageId",
                }
                self.runtime["observations"].append({
                    "phase": phase, "role": role, "cluster_uid": "33333333-3333-3333-3333-333333333333",
                    "ref": item["ref"], "index": item["digest"], "manifest": item["manifest"], "config": item["config"],
                    "pod": pod, "task": task,
                })

    def raw(self, runtime=None):
        return b"e2e-upgrade passed\ndeployment ready\n" + json.dumps(runtime or self.runtime).encode() + b"\n"

    def proof(self, raw=None, **changes):
        args = {"run": self.run, "frame": self.frame, "exit_code": 0} | changes
        return forward.verify_forward_log(raw=self.raw() if raw is None else raw, **args)

    def test_durable_log_produces_all_typed_host_observations(self):
        raw = self.raw()
        exit_raw = json.dumps(self.guest_exit).encode() + b"\n"
        put(self.root / forward.FORWARD_LOG, raw)
        put(self.root / forward.FORWARD_EXIT, exit_raw)
        result = forward.forward_stage_observations(self.run, self.frame)
        records = {forward.FORWARD_LOG: raw, forward.FORWARD_EXIT: exit_raw}
        self.assertEqual(result, forward.replay_forward_evidence(self.run, self.frame, records))
        self.assertEqual(result["forward_upgrade"]["guest_exit_sha256"], sha(exit_raw))
        self.assertEqual(tuple(result), self.run.checks)
        frame_raw = json.dumps(self.frame, sort_keys=True).encode() + b"\n"
        for observed in result.values():
            self.assertEqual(observed["upgrade_log_sha256"], sha(raw))
            self.assertEqual(observed["input_frame_sha256"], sha(frame_raw))
            self.assertEqual(observed["runtime_sha256"], sha(raw.splitlines(keepends=True)[-1]))
            self.assertEqual(observed["harness"], forward.HARNESS)
        self.assertEqual(result["release_identity"]["input_frame"], self.frame)
        self.assertEqual(result["release_identity"]["observations"], self.runtime["observations"])
        self.assertEqual(result["forward_upgrade"]["journal"], self.runtime["journal"])
        self.assertIs(result["authn"]["assert_authn"], True)
        self.assertIs(result["dns"]["cluster_dns"], True)
        self.assertIs(result["encrypted_etcd_restore"]["sealed_snapshot_restore"], True)
        write_observations(self.run, "stage", self.run.checks, result, forward_digests=(sha(raw), sha(exit_raw)))
        for check in self.run.checks:
            record = json.loads((self.root / f"stage-{check}.json").read_bytes())
            self.assertEqual(record["observed"], result[check])

    def test_rejects_wrong_run_changed_frame_and_unsafe_log(self):
        path = self.root / forward.FORWARD_LOG
        put(path, self.raw())
        moved = SimpleNamespace(**(vars(self.run) | {"directory_identity": (0, 0)}))
        with self.assertRaisesRegex(ValueError, "directory changed"):
            forward.forward_stage_observations(moved, self.frame)
        stale = SimpleNamespace(**(vars(self.run) | {"binding_sha256": "1" * 64}))
        with self.assertRaisesRegex(ValueError, "does not match this run"):
            self.proof(run=stale)
        with patch.object(forward, "FORWARD_LOG_LIMIT", 32), self.assertRaisesRegex(ValueError, "unsafe smoke evidence"):
            forward.forward_stage_observations(self.run, self.frame)
        backup = path.rename(self.root / "old.log")
        path.symlink_to(backup)
        with self.assertRaises(OSError):
            forward.forward_stage_observations(self.run, self.frame)
        frame = deepcopy(self.frame)
        frame["target"]["bedrock"]["config"] = FABRIC_INDEX
        with self.assertRaisesRegex(ValueError, "does not match the checked OCI graph"):
            self.proof(frame=frame)

    def test_rejects_failed_exit_duplicate_nonterminal_and_truncated_log(self):
        raw = self.raw()
        record = raw.splitlines(keepends=True)[-1]
        for code in (1, 124, -15, 0.0, False):
            with self.subTest(code=code), self.assertRaisesRegex(ValueError, "did not exit successfully"):
                self.proof(exit_code=code)
        for name, log in (
            ("partial marker", b"prefix " + raw), ("duplicate marker", b"e2e-upgrade passed\n" + raw),
            ("duplicate runtime", record + raw), ("nonterminal runtime", raw + b"trailing line\n"),
            ("escaped duplicate runtime", br'  {"\u0073chema":"bedrock\u002dforward-runtime\/v1"}' + b"\n" + raw),
            ("unterminated runtime", raw[:-1]), ("duplicate JSON field", raw.replace(b'"schema":', b'"schema": null, "schema":')),
        ):
            with self.subTest(name=name), self.assertRaises(ValueError):
                self.proof(log)

    def test_schema_in_diagnostics_is_not_a_runtime_record(self):
        diagnostics = (
            b"diagnostic: expected bedrock-forward-runtime/v1\n"
            b"{unparsed diagnostic: bedrock-forward-runtime/v1}\n"
            b'{"schema":"different","message":"saw bedrock-forward-runtime/v1"}\n'
        )
        raw = diagnostics + self.raw()
        self.assertEqual(self.proof(raw)["forward_upgrade"]["upgrade_log_sha256"], sha(raw))

    def test_replay_rejects_unclean_or_malformed_native_exit(self):
        records = {forward.FORWARD_LOG: self.raw()}
        with self.assertRaisesRegex(ValueError, "unexpected fields in forward runner evidence"):
            forward.replay_forward_evidence(self.run, self.frame, records)
        for changes in (
            {"exit": False}, {"exit": 1}, {"exit": 0.0}, {"interrupted": True}, {"interrupted": 0},
            {"group_empty": False}, {"group_empty": 1}, {"process_group": 0}, {"process_group": True},
            {"output_truncated": True}, {"output_truncated": False},
        ):
            records[forward.FORWARD_EXIT] = json.dumps(self.guest_exit | changes).encode()
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                forward.replay_forward_evidence(self.run, self.frame, records)
        for exit_raw in (b"", b"{", b'{"exit":1,"exit":0}', b" " * (forward.FORWARD_EXIT_LIMIT + 1)):
            records[forward.FORWARD_EXIT] = exit_raw
            with self.subTest(size=len(exit_raw)), self.assertRaises(ValueError):
                forward.replay_forward_evidence(self.run, self.frame, records)

    def test_rejects_mismatched_both_phase_indexes_pod_and_live_task_identities(self):
        for index, key, value in (
            (0, "ref", f"{BEDROCK}:latest"), (0, "index", FABRIC_INDEX), (1, "manifest", FABRIC_INDEX),
            (2, "index", FABRIC_INDEX), (2, "config", FABRIC_INDEX), (3, "role", "bedrock"),
            (3, "cluster_uid", "44444444-4444-4444-4444-444444444444"), (0, "task", {}),
        ):
            modified = deepcopy(self.runtime)
            modified["observations"][index][key] = value
            with self.subTest(index=index, key=key), self.assertRaises(ValueError):
                self.proof(self.raw(modified))
        fabric_manifest = self.frame["target"]["fabric"]["manifest"]
        for part, key, value in (
            ("pod", "pod_uid", ""), ("pod", "image_id", FABRIC_INDEX), ("pod", "image_id", fabric_manifest),
            ("pod", "image_id", f"{BEDROCK}@{fabric_manifest}"), ("pod", "image_id", f"{FABRIC}:latest@{fabric_manifest}"),
            ("task", "container_id", "containerd://" + "e" * 64),
            ("task", "image_config_digest", FABRIC_INDEX), ("task", "cri_digest_field", "image"),
            ("task", "state", "EXITED"), ("task", "pid", 0), ("task", "pid", True),
        ):
            modified = deepcopy(self.runtime)
            modified["observations"][-1][part][key] = value
            with self.subTest(part=part, key=key, value=value), self.assertRaises(ValueError):
                self.proof(self.raw(modified))
        modified = deepcopy(self.runtime)
        task = modified["observations"][-1]
        task["config"] = task["task"]["image_config_digest"] = task["pod"]["image_id"] = FABRIC_INDEX
        with self.assertRaisesRegex(ValueError, "does not match the checked OCI graph"):
            self.proof(self.raw(modified))

    def test_replays_legacy_config_pod_image_ids_with_exact_task(self):
        runtime = deepcopy(self.runtime)
        bedrock, fabric = runtime["observations"][-2:]
        bedrock["pod"]["image_id"] = bedrock["config"]
        fabric["pod"]["image_id"] = f"containerd://{fabric['config']}"
        fabric["task"]["cri_digest_field"] = "imageRef"
        self.proof(self.raw(runtime))

    def test_rejects_journal_from_wrong_boot_repeated_or_out_of_window_epochs(self):
        for field, value in (("entries", 4), ("source_entries", False), ("upgraded_entries", 0),
                             ("restore_entries", 0), ("replay_started_monotonic_us", 11), ("observed_until_monotonic_us", 29)):
            modified = deepcopy(self.runtime)
            modified["journal"][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                self.proof(self.raw(modified))
        for epoch, field, value in (
            ("source", "boot_id", "1" * 32), ("restored", "invocation_id", "c" * 32),
            ("upgraded", "active_monotonic_us", 10), ("upgraded", "restore_boundary_monotonic_us", 31),
        ):
            modified = deepcopy(self.runtime)
            modified["journal"][f"{epoch}_controller"][field] = value
            with self.subTest(epoch=epoch, field=field), self.assertRaises(ValueError):
                self.proof(self.raw(modified))


if __name__ == "__main__":
    unittest.main()
