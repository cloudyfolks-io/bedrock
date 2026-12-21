import io
import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import release_smoke_support as support
from release_smoke_testlib import BEDROCK, FABRIC, FABRIC_INDEX, TARGET_VERSION, binding_for, image_layout, make_bundle, put, sha


class SupportContractTest(unittest.TestCase):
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

    def test_metadata_rejects_tag_only_target_and_wrong_k0s(self):
        name, binary, digest, _, products = make_bundle(self.target, TARGET_VERSION, support.TARGET_K0S, target=True)
        # JSON is a subset of YAML; keep the identity cases independent of yq.
        with patch.object(support, "yaml_mapping", support.json_mapping):
            (bundle, release), _ = support.bundle_metadata(self.target / name, digest)
        binding = binding_for(products, digest, "8" * 64)
        for document, changes in (
            (bundle, {"k0sVersion": "v1.36.3+k0s.0"}),
            (release, {"image": f"{BEDROCK}:{TARGET_VERSION}"}), (bundle, {"imageDigest": FABRIC_INDEX}),
        ):
            modified = {**document, **changes}
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                support.release_identity(
                    (modified if document is bundle else bundle, modified if document is release else release),
                    TARGET_VERSION, support.TARGET_K0S, binary, target=binding,
                )

    def test_packed_platform_identity_rejects_substituted_config_architecture(self):
        product, raw = image_layout(f"{BEDROCK}:{TARGET_VERSION}", architecture="arm64")
        with self.assertRaisesRegex(ValueError, "invalid Linux/amd64 config"):
            support.platform_identity(io.BytesIO(raw), product)

    def test_input_files_reject_nonprivate_symlink_and_hardlink(self):
        link = self.root / "link"
        link.symlink_to(self.base)
        with self.assertRaises(ValueError):
            support.private_path(link)
        link.unlink()
        os.link(self.base, link)
        with self.assertRaises(ValueError):
            support.private_path(self.base)
        link.unlink()
        self.base.chmod(0o644)
        with self.assertRaises(ValueError):
            support.private_path(self.base)

    def test_sums_parse_the_authenticated_bytes_after_path_replacement(self):
        original_read = support.private_bytes
        for directory in (self.source, self.target):
            path = directory / support.SUMS
            digest = put(path, f"{'1' * 64}  archive\n".encode())

            def replace_after_read(*args, **kwargs):
                authenticated = original_read(*args, **kwargs)
                put(path, f"{'2' * 64}  archive\n".encode())
                return authenticated

            with self.subTest(directory=directory), patch.object(support, "private_bytes", replace_after_read):
                self.assertEqual(support.checked_sums(path, digest, ["archive"]), {"archive": "1" * 64})

    def test_sums_reject_replacement_during_safe_open_and_read(self):
        path = self.source / support.SUMS
        raw = f"{'1' * 64}  archive\n".encode()
        digest = put(path, raw)
        other = self.source / "other"
        put(other, raw)
        real_open = os.open

        def install_symlink(name, flags):
            path.unlink()
            path.symlink_to(other)
            return real_open(name, flags)

        with patch.object(support.os, "open", install_symlink):
            with self.assertRaises(OSError):
                support.checked_sums(path, digest, ["archive"])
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
                support.checked_sums(path, digest, ["archive"])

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

    def test_native_teardown_bytes_bind_all_typed_coordinator_checks(self):
        identity = {"nonce": "a" * 32, "binding_sha256": "b" * 64, "guest": "bedrock-fixture",
                    "lima_home": "/var/tmp/brup.fixture"}
        native = {
            **identity, "schema": "bedrock-forward-native-teardown/v1", "delete_exit": 0, "list_exit": 0,
            "guest_absent": True, "lima_home_absent": True, "owned_disks": [], "owned_mounts": [], "owned_processes": [],
        }
        raw = json.dumps(native).encode()
        self.assertEqual(support.FORWARD_NATIVE_TEARDOWN, "forward-native-teardown.json")
        checks = support.native_teardown_proof(raw, **identity)
        self.assertEqual(set(checks), {"guest_absent", "disks_absent", "private_home_absent", "processes_absent"})
        self.assertTrue(all(item["native_teardown_sha256"] == sha(raw) for item in checks.values()))
        self.assertNotEqual(checks, support.native_teardown_proof(raw + b"\n", **identity))
        for name, invalid in (("stale", {"nonce": "c" * 32}), ("disk", {"owned_disks": ["leftover"]}),
                              ("wrong bool type", {"guest_absent": 1}), ("wrong exit type", {"list_exit": False})):
            with self.subTest(name=name), self.assertRaises(ValueError):
                support.native_teardown_proof(json.dumps({**native, **invalid}).encode(), **identity)


if __name__ == "__main__":
    unittest.main()
