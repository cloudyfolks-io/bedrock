import unittest
from copy import deepcopy
from pathlib import Path
from tempfile import TemporaryDirectory

from release_core_tenant_storage import storage_operation_digest
from release_core_tenant_workloads import replay_tenant_workloads
from test_ci_release_core_evidence import encoded
from test_ci_release_core_tenant_storage import StorageFixture, uid
from test_ci_smoke_receipt import fixture, sha256
from test_ci_smoke_tag import run


class TenantWorkloadReplayTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = TemporaryDirectory()
        cls.addClassCleanup(root.cleanup)
        cls.home = Path(root.name)
        cls.addClassCleanup(run, ["gpgconf", "--homedir", str(cls.home), "--kill", "all"])
        cls.gpg("--quick-generate-key", "Protected test collector <collector@example.test>", "ed25519", "sign", "0")
        listing = cls.gpg("--with-colons", "--list-keys").decode().splitlines()
        cls.signer = next(line.split(":")[9] for line in listing if line.startswith("fpr:"))
        cls.keyring = cls.home / "trusted.gpg"
        cls.keyring.write_bytes(cls.gpg("--export", cls.signer))

    @classmethod
    def gpg(cls, *args, data=None):
        return run(["gpg", "--no-options", "--homedir", str(cls.home), "--batch", "--yes", "--pinentry-mode",
                    "loopback", "--passphrase", "", *args], data)

    def setUp(self):
        self.binding = fixture()["binding"]
        self.nonce = "1234567890abcdef" * 2
        self.identity = {"nonce": self.nonce, "binding_sha256": sha256(encoded(self.binding))}
        self.namespace = "acme-web"
        self.namespace_uid, self.guest_uid = uid(1), uid(2)
        self.schema = "bedrock-core-tenant-runtime/v3"
        self.pins = {
            "tenant_vm": {"name": "tenant-vm", "uid": uid(10), "claim": "disk-vm", "target": "tenant-disk",
                          "firmware": uid(11), "image": {"ref": "example.test/virt:v1", "config": "sha256:" + "a" * 64}},
            "tenant_container": {"name": "tenant-app", "uid": uid(20), "claim": "disk-container", "target": "/data",
                                 "image": {"ref": "example.test/app:v1", "config": "sha256:" + "b" * 64}},
        }
        self.challenges = {
            "tenant_vm": {"write": "1" * 32, "read": "2" * 32},
            "tenant_container": {"write": "3" * 32, "read": "4" * 32},
        }
        self.storage = StorageFixture()
        self.storage.prepare_storage()
        self.leaves = {check: self.leaf(check) for check in self.pins}

    def obj(self, name, ident):
        return {"name": name, "uid": ident, "namespace": self.namespace, "deletionTimestamp": None}

    def owned(self, name, ident, owner, api, kind, **fields):
        return {
            **self.obj(name, ident), **fields,
            "owner": {"apiVersion": api, "kind": kind, "name": owner["name"], "uid": owner["uid"], "controller": True},
        }

    def leaf(self, check):
        pin = self.pins[check]
        workload = {**self.obj(pin["name"], pin["uid"]), "phase": "Running"}
        observed = {
            "schema": self.schema, "namespace": self.namespace, "namespace_uid": self.namespace_uid,
            "guest_uid": self.guest_uid, "workload": workload,
        }
        lifecycle = observed["lifecycle"] = {}
        for phase, offset in (("write", 100), ("read", 200)):
            is_vm = check == "tenant_vm"
            name = "compute" if is_vm else "app"
            image = pin["image"]
            execution = "containerd://" + sha256(f"{check} {phase}".encode())
            running = {
                "phase": "Running", "node": "lab-node", "container": {
                    "name": name, "image": image["ref"], "ready": True, "id": execution,
                },
            }
            if is_vm:
                vm = self.owned(pin["name"], uid(12), workload, "bedrock.cloudyfolks.io/v1alpha1", "VirtualMachine")
                vmi = self.owned(pin["name"], uid(offset + 1), vm, "kubevirt.io/v1", "VirtualMachine",
                                 phase="Running", node="lab-node", firmware=pin["firmware"],
                                 disk={"claim": pin["claim"], "serial": pin["target"], "readOnly": False})
                pod = self.owned(f"virt-launcher-{offset}", uid(offset + 2), vmi, "kubevirt.io/v1",
                                 "VirtualMachineInstance", **running)
                boot = uid(offset + 3)
                sample = {"vm": vm, "vmi": vmi, "boot_id": boot,
                          "domain": {"type": "kvm", "vmi_uid": vmi["uid"], "state": "running"}}
                reply = (pin["firmware"], boot)
            else:
                deployment = self.owned(pin["name"], uid(22), workload, "bedrock.cloudyfolks.io/v1alpha1", "Container")
                rs = self.owned("tenant-app-replicas", uid(23), deployment, "apps/v1", "Deployment")
                pod = self.owned(f"tenant-app-{offset}", uid(offset + 4), rs, "apps/v1", "ReplicaSet",
                                 mount={"claim": pin["claim"], "path": pin["target"], "readOnly": False}, **running)
                sample = {"deployment": deployment, "replicaSet": rs}
                reply = ("app",)
            stdout = "\n".join((self.schema, self.nonce, self.identity["binding_sha256"], check, phase,
                                self.challenges[check][phase], *reply, ""))
            observed[phase] = {
                **sample, "pod": pod, "exitCode": 0, "stdout": stdout, "started_ns": offset + 10,
                "finished_ns": offset + 20, "task": {
                    "id": execution, "pid": offset, "pod_uid": pod["uid"], "name": name,
                    "state": "CONTAINER_RUNNING", "config": image["config"],
                },
            }
            runtime_uid = vmi["uid"] if is_vm else pod["uid"]
            storage = "vm_storage" if is_vm else "container_storage"
            runtime = {
                "workload_uid": workload["uid"], "runtime_uid": runtime_uid, "execution_id": boot if is_vm else execution,
                "claim": pin["claim"], "target": pin["target"],
            }
            observed[phase]["storage_operation_sha256"] = self.storage.attach_probe(
                storage, phase, runtime, pod_uid=pod["uid"], task_id=execution,
                started_ns=offset + 10, finished_ns=offset + 20, challenge=self.challenges[check][phase],
            )
            snapshot = {
                "runtime_uids": [runtime_uid], "pod_uids": [pod["uid"]],
                "attached": {
                    "runtime_uid": runtime_uid, "pod_uid": pod["uid"], "execution_id": boot if is_vm else execution,
                    "node": pod["node"], "task": deepcopy(observed[phase]["task"]),
                },
            }
            if is_vm:
                snapshot["attached"]["domain"] = deepcopy(sample["domain"])
            lifecycle[f"{phase}_before"] = {**deepcopy(snapshot), "at_ns": offset}
            lifecycle[f"{phase}_after"] = {**deepcopy(snapshot), "at_ns": offset + 30}
            if phase == "write":
                controller = vm["uid"] if is_vm else deployment["uid"]
                lifecycle["old_stopped"] = {
                    "at_ns": 140, "controller_uid": controller, "controller_state": "Halted" if is_vm else "ScaledToZero",
                    "runtime_uids": [], "pod_uids": [], "previous_runtime_uid": runtime_uid,
                    "previous_pod_uid": pod["uid"], "previous_task_id": execution, "previous_task_state": "ABSENT",
                }
                if is_vm:
                    lifecycle["old_stopped"]["previous_domain_state"] = "ABSENT"
                lifecycle["resume_requested"] = {"at_ns": 150, "controller_uid": controller}
            else:
                lifecycle["replacement_ready"] = {**deepcopy(snapshot), "at_ns": 190}
        return {**self.identity, "stage": "tenant_workloads", "check": check, "result": "pass", "observed": observed}

    def replay(self, *, signed=True, mutate_summary=False, **inputs):
        records = {**self.storage.records(), **{check: encoded(leaf) for check, leaf in self.leaves.items()}}
        checks = {"release_identity": sha256(b"release_identity")}
        checks.update({check: sha256(raw) for check, raw in records.items()})
        summary = encoded({**self.identity, "stage": "tenant_workloads", "result": "pass", "checks": checks})
        signature = self.gpg("--local-user", self.signer, "--armor", "--detach-sign", "--output", "-",
                             data=summary) if signed else b""
        if mutate_summary:
            summary += b"\n"
        args = {
            "expected_binding": self.binding, "expected_nonce": self.nonce, "expected_summary_sha256": sha256(summary),
            "keyring": self.keyring, "allowed_signers": (self.signer,), "namespace": self.namespace,
            "namespace_uid": self.namespace_uid, "guest_uid": self.guest_uid, "pins": self.pins,
            "challenges": self.challenges, "ceph_uid": uid(1), "ceph_fsid": uid(2), "pvc_uids": self.storage.pvc_uids,
            "payload_sha256": self.storage.payload_sha256,
        }
        args.update(inputs)
        return replay_tenant_workloads(summary, signature, records, **args)

    def test_signed_native_replay_requires_workload_and_storage_together(self):
        self.assertIsNone(self.replay())
        del self.storage.leaves["vm_storage"]
        with self.assertRaisesRegex(ValueError, "core tenant_workloads checks"):
            self.replay()

    def test_rejects_unsigned_altered_and_untrusted_summaries(self):
        with self.assertRaisesRegex(ValueError, "expected one detached GPG signature"):
            self.replay(signed=False)
        with self.assertRaises(ValueError):
            self.replay(mutate_summary=True)
        with self.assertRaisesRegex(ValueError, "signer is not allowed"):
            self.replay(allowed_signers=("A" * 40,))
        with self.assertRaisesRegex(ValueError, "summary differs from the checked core index"):
            self.replay(expected_summary_sha256="b" * 64)

    def test_rejects_signed_but_stale_or_unrelated_native_observations(self):
        original = deepcopy(self.leaves)
        for check, path, value, reason in (
            ("tenant_vm", ("vmi", "owner", "uid"), uid(99), "exact controller owner"),
            ("tenant_vm", ("domain", "type"), "qemu", "pinned KVM domain"),
            ("tenant_vm", ("boot_id",), uid(103), "reused a runtime identity"),
            ("tenant_container", ("task", "pod_uid"), uid(104), "live pinned CRI task"),
            ("tenant_container", ("task", "config"), "sha256:" + "a" * 64, "live pinned CRI task"),
            ("tenant_container", ("pod", "mount", "claim"), "other-pvc", "approved tenant claim"),
            ("tenant_container", ("stdout",), original["tenant_container"]["observed"]["write"]["stdout"],
             "fresh successful workload response"),
            ("tenant_container", ("stdout",), "x" * (16 * 1024), "JSON size out of range"),
        ):
            with self.subTest(check=check, path=path):
                self.leaves = deepcopy(original)
                obj = self.leaves[check]["observed"]["read"]
                for key in path[:-1]:
                    obj = obj[key]
                obj[path[-1]] = value
                with self.assertRaisesRegex(ValueError, reason):
                    self.replay()

    def test_rejects_two_already_running_identities_even_with_distinct_valid_probes(self):
        lifecycle = self.leaves["tenant_container"]["observed"]["lifecycle"]
        replacement = lifecycle["replacement_ready"]["attached"]
        for checkpoint in ("write_before", "write_after"):
            lifecycle[checkpoint]["runtime_uids"].append(replacement["runtime_uid"])
            lifecycle[checkpoint]["pod_uids"].append(replacement["pod_uid"])
        with self.assertRaisesRegex(ValueError, "tenant_container write_before requires exactly one attached runtime"):
            self.replay()

    def test_rejects_signed_legacy_evidence(self):
        self.leaves["tenant_vm"]["observed"]["schema"] = "bedrock-core-tenant-runtime/v2"
        with self.assertRaisesRegex(ValueError, "differs from the approved guest or namespace"):
            self.replay()

    def test_signed_vm_leaf_cannot_claim_boot_root_from_data_disk_or_vmi_spec(self):
        observed = self.leaves["tenant_vm"]["observed"]
        for label, projection in (
            ("disposable data disk", observed["write"]["vmi"]["disk"]),
            ("static VMI spec", {
                "domain": {"devices": {"disks": [{"name": "rootdisk", "bootOrder": 1}]}},
                "volumes": [{"name": "rootdisk", "dataVolume": {"name": "tenant-vm-root"}}],
            }),
        ):
            with self.subTest(projection=label), self.assertRaisesRegex(ValueError, "unexpected fields in tenant_vm"):
                observed["boot_root"] = projection
                self.replay()

    def test_requires_bracketed_probes_and_ordered_replacement(self):
        original = deepcopy(self.leaves)
        for path, invalid, reason in (
            (("lifecycle", "write_after", "attached", "task", "id"), "containerd://" + "a" * 64,
             "write_after requires exactly one attached runtime"),
            (("lifecycle", "read_before", "attached", "pod_uid"), uid(104),
             "read_before requires exactly one attached runtime"),
            (("lifecycle", "old_stopped", "previous_task_state"), "RUNNING", "old runtime was not confirmed stopped"),
            (("lifecycle", "old_stopped", "runtime_uids"), [uid(204)], "old runtime was not confirmed stopped"),
            (("lifecycle", "old_stopped", "at_ns"), 120, "replacement readiness and read in order"),
            (("lifecycle", "resume_requested", "at_ns"), 135, "replacement readiness and read in order"),
            (("lifecycle", "replacement_ready", "at_ns"), 220, "replacement readiness and read in order"),
            (("read", "finished_ns"), 231, "replacement readiness and read in order"),
        ):
            with self.subTest(path=path):
                self.leaves = deepcopy(original)
                obj = self.leaves["tenant_container"]["observed"]
                for key in path[:-1]:
                    obj = obj[key]
                obj[path[-1]] = invalid
                with self.assertRaisesRegex(ValueError, reason):
                    self.replay()

    def test_rejects_resigned_storage_results_outside_the_exact_probe(self):
        original = deepcopy(self.storage.leaves)
        for field, value in (("finished_ns", 221), ("challenge", "f" * 32),
                             ("kind", "write_fsync_readback"), ("fsync_exit", 0)):
            with self.subTest(field=field):
                self.storage.leaves = deepcopy(original)
                operation = self.storage.leaves["container_storage"]["observed"]["read"]["operation"]
                operation[field] = value
                self.leaves["tenant_container"]["observed"]["read"]["storage_operation_sha256"] = (
                    storage_operation_digest(operation)
                )
                # All workload IDs and the readback are genuine to the fixture; both leaves are signed.
                with self.assertRaisesRegex(ValueError, "container_storage read command does not match the authorized"):
                    self.replay()

    def test_rejects_wrong_command_commitment_and_failed_fsync(self):
        write = self.leaves["tenant_vm"]["observed"]["write"]
        correct_digest = write["storage_operation_sha256"]
        write["storage_operation_sha256"] = "c" * 64
        with self.assertRaisesRegex(ValueError, "vm_storage write command digest differs"):
            self.replay()
        write["storage_operation_sha256"] = correct_digest
        operation = self.storage.leaves["vm_storage"]["observed"]["write"]["operation"]
        operation["fsync_exit"] = 1
        write["storage_operation_sha256"] = storage_operation_digest(operation)
        with self.assertRaisesRegex(ValueError, "vm_storage write command does not match the authorized"):
            self.replay()
