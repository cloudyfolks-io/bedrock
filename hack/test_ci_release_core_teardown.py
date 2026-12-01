import json
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

from release_core_teardown import core_guest_teardown_observations, replay_core_guest_teardown
from release_grouped_smoke import StageGuest
from test_ci_release_core_evidence import encoded
from test_ci_smoke_receipt import fixture, sha256
from test_ci_smoke_tag import run


class CoreGuestTeardownTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        root = TemporaryDirectory()
        cls.addClassCleanup(root.cleanup)
        cls.home = Path(root.name)
        cls.addClassCleanup(run, ["gpgconf", "--homedir", str(cls.home), "--kill", "all"])
        cls.gpg("--quick-generate-key", "Protected teardown test <teardown@example.test>", "ed25519", "sign", "0")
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
        self.attempt = {"nonce": self.nonce, "binding_sha256": sha256(encoded(self.binding))}
        self.guests, self.native, self.leaves = {}, {}, {}
        self.stages = ("forward", "fresh_install_sqlite", "tenant_workloads")
        for i, stage in enumerate(self.stages, 1):
            token = f"{i:016x}"
            guest = StageGuest(f"br-{token}", Path(f"/var/tmp/brup.{token}"))
            self.guests[stage] = guest
            self.native[stage] = self.records(stage, guest)
            observations = core_guest_teardown_observations(stage, guest, self.native[stage], **self.attempt)
            self.leaves[stage] = {
                check: encoded({**self.attempt, "stage": stage, "check": check, "result": "pass", "observed": value})
                for check, value in observations.items()
            }

    def records(self, stage, guest):
        inventory = {"owned_processes": [], "owned_mounts": []}
        cleanup = {
            "guest": guest.name, "lima_home": str(guest.lima_home), "delete_exit": 0, "list_exit": 0,
            "guest_absent": True, "lima_home_absent": True, "owned_disks": [], **inventory,
        }
        if stage == "forward":
            return {"forward-native-teardown.json": encoded({
                "schema": "bedrock-forward-native-teardown/v1", **self.attempt, **cleanup,
            })}
        return {
            "guest-cleanup.json": encoded({"schema": "bedrock-guest-cleanup/v1", **cleanup, "disk_delete_exit": 0}),
            "host-after-delete.json": encoded({
                "delete_exit": 0, "disk_delete_exit": 0, "guest_absent": True, "disks_absent": True,
                "host": inventory, "errors": [], "reap_unconfirmed": False, "unexpected_home_entries": [],
            }),
            "host-after-removal.json": encoded(inventory),
        }

    def replay(self, *, signed=True, **inputs):
        summaries = {
            stage: encoded({**self.attempt, "stage": stage, "result": "pass",
                            "checks": {check: sha256(raw) for check, raw in leaves.items()}})
            for stage, leaves in self.leaves.items()
        }
        aggregate = encoded({**self.attempt, "locks_released": True,
                             "stages": {stage: sha256(raw) for stage, raw in summaries.items()}})
        signature = self.gpg("--local-user", self.signer, "--armor", "--detach-sign", "--output", "-",
                             data=aggregate) if signed else b""
        args = {
            "expected_binding": self.binding, "expected_nonce": self.nonce, "expected_teardown_sha256": sha256(aggregate),
            "keyring": self.keyring, "allowed_signers": (self.signer,),
            "guests": self.guests, "summaries": summaries, "leaves": self.leaves, "native": self.native,
        }
        args.update(inputs)
        return replay_core_guest_teardown(aggregate, signature, **args)

    def test_requires_exact_aggregate_and_authorized_signature(self):
        self.assertIsNone(self.replay())
        with self.assertRaisesRegex(ValueError, "expected one detached GPG signature"):
            self.replay(signed=False)
        with self.assertRaisesRegex(ValueError, "signer is not allowed"):
            self.replay(allowed_signers=("A" * 40,))
        with self.assertRaisesRegex(ValueError, "core teardown bytes differ from index"):
            self.replay(expected_teardown_sha256="b" * 64)

    def test_requires_all_stages_and_original_attempt(self):
        with self.assertRaisesRegex(ValueError, "unexpected fields in core native teardown records"):
            self.replay(native={"forward": self.native["forward"]})
        with self.assertRaisesRegex(ValueError, "stage summary does not match the passing attempt"):
            self.replay(expected_nonce="a" * 32)
        records = self.native["forward"]
        name = "forward-native-teardown.json"
        old = json.loads(records[name])
        records[name] = encoded({**old, "nonce": "a" * 32})
        with self.assertRaisesRegex(ValueError, "forward native teardown is incomplete"):
            self.replay()

    def test_rejects_missing_inventory_residue_and_other_guests(self):
        name = "host-after-removal.json"
        records = self.native["tenant_workloads"]
        removed = records.pop(name)
        with self.assertRaisesRegex(ValueError, "native disk guest teardown files"):
            self.replay()
        records[name] = encoded({"owned_mounts": [], "owned_processes": [{"pid": 41}]})
        with self.assertRaisesRegex(ValueError, "native guest teardown incomplete or mismatched"):
            self.replay()
        records[name] = removed
        self.native["tenant_workloads"] = self.native["fresh_install_sqlite"]
        with self.assertRaisesRegex(ValueError, "mismatched: guest-cleanup.json"):
            self.replay()

    def test_rejects_resigned_leaf_claims_and_reformatted_native_bytes(self):
        records = self.native["fresh_install_sqlite"]
        name = "host-after-delete.json"
        records[name] += b"\n"
        with self.assertRaisesRegex(ValueError, "differs from native guest teardown"):
            self.replay()
        records[name] = records[name][:-1]
        leaf = json.loads(self.leaves["fresh_install_sqlite"]["disks_absent"])
        leaf["observed"]["disk_delete_exit"] = False
        self.leaves["fresh_install_sqlite"]["disks_absent"] = encoded(leaf)
        with self.assertRaisesRegex(ValueError, "disks_absent differs from native guest teardown"):
            self.replay()
