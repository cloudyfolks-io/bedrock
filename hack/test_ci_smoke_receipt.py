import hashlib
import json
import os
import subprocess
import sys
import tempfile
import unittest
from copy import deepcopy
from pathlib import Path

from release_smoke_receipt import MAX_JSON_BYTES, parse_receipt, validate_receipt


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def fixture():
    tag = "v1.0.0-rc.5"
    prefix = f"bedrock-{tag}"
    bundle = sha256(b"fixture: reassembled offline bundle")
    sums = (
        f"{sha256(b'fixture: amd64')}  {prefix}-linux-amd64\n"
        f"{sha256(b'fixture: arm64')}  {prefix}-linux-arm64\n"
        f"{bundle}  {prefix}-bundle-amd64.tar.zst\n"
    ).encode()
    return {
        "schema": 1,
        "binding": {
            "repository": "cloudyfolks-io/bedrock",
            "tag": tag,
            "source_sha": "3dc39ba6fcebb32a34116fc86a8cd0ad4cf854c3",
            "bedrock_index": "sha256:" + sha256(b"fixture: Bedrock OCI index"),
            "fabric_ref": "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + sha256(b"fixture: Fabric OCI index"),
            "bundle_sha256": bundle,
            "sha256sums_sha256": sha256(sums),
            "run_id": 30_152_953_733,
            "run_attempt": 2,
            "artifact_id": 6_793_428_410,
            "artifact_digest": "sha256:" + sha256(b"fixture: Actions artifact zip"),
        },
        "stages": {
            name: {"result": "pass", "evidence_sha256": sha256(name.encode())}
            for name in ("forward", "fresh_install_sqlite", "databases", "teardown")
        },
    }


class SmokeReceiptTest(unittest.TestCase):
    def setUp(self):
        self.receipt = fixture()
        self.expected = deepcopy(self.receipt["binding"])
        self.signer = sha256(b"fixture: authorized primary fingerprint")[:40].upper()
        self.other_signer = sha256(b"fixture: unauthorized primary fingerprint")[:40].upper()

    def verify(self, raw=None, **options):
        if raw is None:
            raw = json.dumps(self.receipt).encode()
        args = {
            "expected": self.expected,
            "verified_receipt_sha256": sha256(raw),
            "verified_signer": self.signer,
            "allowed_signers": (self.signer,),
        }
        args.update(options)
        return validate_receipt(raw, **args)

    def test_accepts_authenticated_matching_receipt(self):
        raw = json.dumps(self.receipt, indent=2).encode() + b"\n"
        self.assertEqual(parse_receipt(raw), self.receipt)
        self.assertEqual(self.verify(raw, allowed_signers=(self.other_signer, self.signer)), self.receipt)

    def test_rejects_binding_from_a_different_release_or_attempt(self):
        digest = sha256(b"fixture: different bytes")
        replacements = {
            "tag": "v1.0.0-rc.6",
            "source_sha": "b5138f23e55d1e7fcc6a1cc6dcbb1aae89b1d06d",
            "bedrock_index": "sha256:" + digest,
            "fabric_ref": "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + digest,
            "bundle_sha256": digest,
            "sha256sums_sha256": digest,
            "run_id": 30_152_953_734,
            "run_attempt": 1,
            "artifact_id": 6_793_428_411,
            "artifact_digest": "sha256:" + digest,
        }
        for field, value in replacements.items():
            with self.subTest(field=field):
                self.receipt["binding"] = dict(self.expected, **{field: value})
                with self.assertRaisesRegex(ValueError, f"binding mismatch: {field}$"):
                    self.verify()

    def test_rejects_invalid_binding_fields(self):
        valid = deepcopy(self.receipt["binding"])
        fields = {
            "repository": ["cloudyfolks-io/fabric", "attacker/bedrock", "cloudyfolks-io/bedrock\n"],
            "tag": ["refs/tags/v1.0.0", "v1..0", "v1.0.lock", "v1.", "v1/rc", "v1\n", "v1" + "a" * 127],
            "source_sha": [valid["source_sha"][:8], valid["source_sha"].upper(), "0" * 40],
            "bedrock_index": ["sha256:" + "0" * 64, valid["bedrock_index"][7:]],
            "fabric_ref": ["ghcr.io/cloudyfolks-io/fabric:v1.2.7", valid["fabric_ref"].replace("fabric:", "other:")],
            "bundle_sha256": ["sha256:" + valid["bundle_sha256"], "0" * 64],
            "sha256sums_sha256": [valid["sha256sums_sha256"].upper()],
            "artifact_digest": ["sha512:" + "a" * 64],
        }
        for field in ("run_id", "run_attempt", "artifact_id"):
            fields[field] = [0, -1, True, "2", 2.0, 2**63]
        for field, values in fields.items():
            for value in values:
                with self.subTest(field=field, value=value):
                    self.receipt["binding"] = dict(valid, **{field: value})
                    with self.assertRaises(ValueError):
                        self.verify()
        for field in valid:
            with self.subTest(missing=field):
                self.receipt["binding"] = {key: value for key, value in valid.items() if key != field}
                with self.assertRaisesRegex(ValueError, "unexpected fields in release binding"):
                    self.verify()

    def test_rejects_untrusted_expected_binding(self):
        raw = json.dumps(self.receipt).encode()
        self.expected["run_attempt"] = float(self.expected["run_attempt"])
        with self.assertRaisesRegex(ValueError, "invalid run_attempt"):
            self.verify(raw)
        self.expected["run_attempt"] = self.receipt["binding"]["run_attempt"]
        self.expected["fabric_ref"] = self.expected["fabric_ref"].replace("v1.2.7", "v1.2.8")
        with self.assertRaisesRegex(ValueError, "binding mismatch: fabric_ref"):
            self.verify(raw)

    def test_rejects_untrusted_signer_and_changed_bytes(self):
        with self.assertRaisesRegex(ValueError, "immutable bytes"):
            self.verify(bytearray(json.dumps(self.receipt).encode()))
        for options, error in (
            ({"allowed_signers": ()}, "invalid signer allowlist"),
            ({"allowed_signers": (self.signer[-16:],)}, "invalid signer allowlist"),
            ({"allowed_signers": self.signer}, "invalid signer allowlist"),
            ({"verified_signer": self.other_signer}, "signer is not allowed"),
            ({"verified_signer": self.signer.lower()}, "signer is not allowed"),
            ({"verified_receipt_sha256": sha256(json.dumps(self.receipt, indent=2).encode())}, "authenticated bytes"),
        ):
            with self.subTest(error=error):
                with self.assertRaisesRegex(ValueError, error):
                    self.verify(**options)

    def test_requires_passing_evidence_and_teardown(self):
        stages = deepcopy(self.receipt["stages"])
        for name in stages:
            with self.subTest(missing=name):
                self.receipt["stages"] = {key: value for key, value in stages.items() if key != name}
                with self.assertRaisesRegex(ValueError, "unexpected fields in stages"):
                    self.verify()
            for result in ("skipped", "fail", "pending", True, 0):
                with self.subTest(stage=name, result=result):
                    self.receipt["stages"] = deepcopy(stages)
                    self.receipt["stages"][name]["result"] = result
                    with self.assertRaisesRegex(ValueError, f"missing passing evidence for {name}"):
                        self.verify()
        self.receipt["stages"] = deepcopy(stages)
        self.receipt["stages"]["teardown"]["evidence_sha256"] = "0" * 64
        with self.assertRaisesRegex(ValueError, "missing passing evidence for teardown"):
            self.verify()

    def test_rejects_extra_fields_and_unsupported_shape(self):
        for path in ((), ("binding",), ("stages",), ("stages", "teardown")):
            with self.subTest(path=path):
                receipt = fixture()
                obj = receipt
                for name in path:
                    obj = obj[name]
                obj["extra"] = "surprise"
                with self.assertRaisesRegex(ValueError, "unexpected fields"):
                    self.verify(json.dumps(receipt).encode())
        for schema in (True, 1.0, "1", 2):
            self.receipt["schema"] = schema
            with self.subTest(schema=schema), self.assertRaisesRegex(ValueError, "unsupported receipt schema"):
                self.verify()

    def test_rejects_duplicate_keys_and_malformed_json(self):
        raw = json.dumps(self.receipt).encode()
        for malformed in (
            raw.replace(b'"schema": 1', b'"schema": 2, "schema": 1'),
            raw.replace(b'"run_attempt": 2', b'"run_attempt": 1, "run_\\u0061ttempt": 2'),
            raw.replace(b'"result": "pass"', b'"result": "fail", "result": "pass"', 1),
            raw + b" null",
            raw[:200],
            raw.decode().encode("utf-16"),
            b"\xff",
            b"[]" + b" " * MAX_JSON_BYTES,
            b"[" * 1400 + b"]" * 1400,
            b"[]",
        ):
            with self.subTest(prefix=malformed[:30]), self.assertRaises(ValueError):
                self.verify(malformed)

    def test_cli_uses_caller_inputs_and_fails_without_emitting_receipt(self):
        script = Path(__file__).with_name("release_smoke_receipt.py")
        with tempfile.TemporaryDirectory() as temp:
            receipt = Path(temp) / "receipt.json"
            raw = json.dumps(self.receipt).encode()
            receipt.write_bytes(raw)
            command = [
                sys.executable, "-I", str(script), "--receipt", str(receipt),
                "--verified-receipt-sha256", sha256(raw), "--verified-signer", self.signer,
                "--allow-signer", self.signer,
            ]
            wrong_binding = dict(self.expected, run_attempt=1)
            result = subprocess.run(
                [*command, "--expected-binding", json.dumps(wrong_binding)], capture_output=True,
            )
            self.assertEqual(result.returncode, 1)
            self.assertFalse(result.stdout)
            self.assertIn(b"binding mismatch: run_attempt", result.stderr)
            command.extend(["--expected-binding", json.dumps(self.expected)])
            result = subprocess.run(command, capture_output=True, check=True)
            self.assertEqual(json.loads(result.stdout), self.receipt)
            receipt.write_bytes(raw + b"\n")
            result = subprocess.run(command, capture_output=True)
            self.assertEqual(result.returncode, 1)
            self.assertFalse(result.stdout)
            self.assertIn(b"authenticated bytes", result.stderr)
            receipt.unlink()
            target = Path(temp) / "target.json"
            target.write_bytes(raw)
            receipt.symlink_to(target)
            result = subprocess.run(command, capture_output=True)
            self.assertEqual(result.returncode, 1)
            self.assertFalse(result.stdout)
            receipt.unlink()
            os.mkfifo(receipt)
            result = subprocess.run(command, capture_output=True, timeout=5)
            self.assertEqual(result.returncode, 1)
            self.assertIn(b"must be a regular file", result.stderr)


if __name__ == "__main__":
    unittest.main()
