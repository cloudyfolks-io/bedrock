import base64
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from textwrap import wrap
from unittest.mock import Mock, patch

from release_smoke_receipt import MAX_TAG_BYTES, PGP_BEGIN, PGP_END, _bounded_output, validate_receipt, verify_smoke_tag
from test_ci_smoke_receipt import fixture, sha256

TAG = "v1.0.0-rc.5"
REF = f"refs/tags/{TAG}"
TAGGER = b"tagger Smoke test <smoke@example.test> 1795859000 +0000\n"


def run(command, data=None, env=None):
    result = subprocess.run(command, input=data, capture_output=True, timeout=20, env=env)
    if result.returncode:
        raise RuntimeError(result.stderr.decode(errors="replace"))
    return result.stdout


class SmokeTagTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.root = Path(temp.name)
        cls.repo = cls.root / "repo"
        cls.repo.mkdir()
        cls.git("init", "--quiet", "--object-format=sha1")
        tree = cls.git("mktree", data=b"").strip().decode()
        cls.source = cls.git(
            "-c", "user.name=Smoke test", "-c", "user.email=smoke@example.test", "commit-tree", tree,
            data=b"source\n",
        ).strip().decode()
        cls.blob = cls.git("hash-object", "-w", "--stdin", data=b"not a commit").strip().decode()
        cls.home = cls.root / "signing"
        cls.home.mkdir(mode=0o700)
        cls.addClassCleanup(run, ["gpgconf", "--homedir", str(cls.home), "--kill", "all"])
        cls.primary = cls.key("approved@example.test", usage="cert")
        cls.gpg("--quick-add-key", cls.primary, "ed25519", "sign", "0")
        cls.other = cls.key("other@example.test")
        cls.expired = cls.key("expired@example.test", clock="1700000000!", expiry="1d")
        cls.keyring = cls.root / "trusted.gpg"
        cls.keyring.write_bytes(cls.gpg("--export", cls.primary, cls.other, cls.expired))
        cls.other_keyring = cls.root / "other.gpg"
        cls.other_keyring.write_bytes(cls.gpg("--export", cls.other))

    @classmethod
    def git(cls, *args, data=None):
        env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
        env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        return run(["git", "-C", str(cls.repo), *args], data, env)

    @classmethod
    def gpg(cls, *args, data=None):
        command = ["gpg", "--no-options", "--homedir", str(cls.home), "--batch", "--yes",
                   "--pinentry-mode", "loopback", "--passphrase", "", *args]
        return run(command, data)

    @classmethod
    def key(cls, uid, *, usage="sign", clock=None, expiry="0"):
        options = ("--faked-system-time", clock) if clock else ()
        cls.gpg(*options, "--quick-generate-key", uid, "ed25519", usage, expiry)
        listing = cls.gpg("--with-colons", "--list-keys", uid).decode().splitlines()
        return next(line.split(":")[9] for line in listing if line.startswith("fpr:"))

    def setUp(self):
        self.receipt = fixture()
        self.receipt["binding"]["source_sha"] = self.source
        self.message = json.dumps(self.receipt, indent=2).encode() + b"\n\n"

    def payload(self, *, tag=TAG, target=None, kind="commit", message=None):
        target = self.source if target is None else target
        message = self.message if message is None else message
        return f"object {target}\ntype {kind}\ntag {tag}\n".encode() + TAGGER + b"\n" + message

    def sign(self, payload, *args, fingerprints=None):
        signers = (self.primary,) if fingerprints is None else fingerprints
        options = [item for fingerprint in signers for item in ("--local-user", fingerprint)]
        return self.gpg(*args, *options, "--armor", "--detach-sign", "--output", "-", data=payload)

    def object(self, raw, *, literal=False):
        command = ("hash-object", "-w", "--literally", "-t", "tag", "--stdin") if literal else ("mktag",)
        return self.git(*command, data=raw).strip().decode()

    def verify(self, oid, **options):
        args = {"ref": REF, "tag_oid": oid, "source_sha": self.source,
                "keyring": self.keyring, "allowed_signers": (self.primary,)}
        args.update(options)
        return verify_smoke_tag(self.repo, **args)

    def test_authenticates_exact_bytes_with_the_primary_fingerprint(self):
        payload = self.payload()
        oid = self.object(payload + self.sign(payload))
        with patch.dict(os.environ, {"GIT_DIR": str(self.root / "wrong-repo")}):
            data, digest, signer = self.verify(oid)
        self.assertEqual((data, digest, signer), (self.message, sha256(self.message), self.primary))
        self.assertEqual(validate_receipt(
            data, expected=self.receipt["binding"], verified_receipt_sha256=digest,
            verified_signer=signer, allowed_signers=(self.primary,),
        ), self.receipt)
        self.assertEqual(self.git("for-each-ref", "refs/tags/"), b"")

    def test_rejects_lightweight_unsigned_wrong_ref_target_and_type(self):
        payload = self.payload()
        oid = self.object(payload + self.sign(payload))
        outer = self.payload(kind="tag", target=oid)
        false_commit = self.payload(target=self.blob)
        for tag_oid, options in (
            (oid, {"ref": "refs/heads/" + TAG}),
            (oid, {"ref": TAG}),
            (oid, {"ref": "refs/tags/v1.0.0-rc.6"}),
            (oid, {"source_sha": self.blob}),
            (oid, {"source_sha": self.source[:12]}),
            (oid[:12], {}),
            (self.source, {}),
            (self.object(payload), {}),
            (self.object(outer + self.sign(outer)), {"source_sha": oid}),
            (self.object(false_commit + self.sign(false_commit), literal=True), {"source_sha": self.blob}),
        ):
            with self.subTest(tag_oid=tag_oid, options=options), self.assertRaises(ValueError):
                self.verify(tag_oid, **options)

    def test_rejects_other_git_object_formats_before_object_lookup(self):
        repo = self.root / "sha256-repo"
        self.git("init", "--quiet", "--object-format=sha256", str(repo))
        with self.assertRaisesRegex(ValueError, "expected a SHA-1 Git object store"):
            verify_smoke_tag(repo, ref=REF, tag_oid=self.source, source_sha=self.source,
                             keyring=self.keyring, allowed_signers=(self.primary,))

    def test_rejects_tampering_or_ambiguous_signature_forms(self):
        payload = self.payload()
        signature = self.sign(payload)
        double = self.sign(payload, fingerprints=(self.primary, self.other))
        self.assertEqual(double.count(PGP_BEGIN), 1)
        for raw in (
            payload.replace(b'"schema": 1', b'"schema": 2') + signature,
            payload + signature + signature,
            payload + signature + b"\n",
            payload + signature.replace(PGP_END, b"not-a-signature\n" + PGP_END),
            payload + self.sign(payload, "--textmode"),
            payload + double,
        ):
            with self.subTest(trailer=raw[-45:]), self.assertRaises(ValueError):
                self.verify(self.object(raw))
        with self.assertRaisesRegex(ValueError, "exceeded its limits"):
            self.verify(self.object(payload + b" " * MAX_TAG_BYTES))

    def test_rejects_trailing_binary_packet_ignored_by_gpg(self):
        payload = self.payload()
        packet = self.gpg("--dearmor", data=self.sign(payload))
        encoded = base64.b64encode(packet + b"\xd5\x00").decode("ascii")
        armor = PGP_BEGIN + b"\n" + "\n".join(wrap(encoded, 64)).encode("ascii") + b"\n" + PGP_END
        with self.assertRaisesRegex(ValueError, "expected one terminal GPG signature"):
            self.verify(self.object(payload + armor))

    def test_timeout_reaps_child_that_closed_stdout(self):
        popen = subprocess.Popen
        children = []

        def record_process(*args, **kwargs):
            process = popen(*args, **kwargs)
            process.wait = Mock(wraps=process.wait)
            children.append(process)
            return process

        command = [sys.executable, "-c", "import os, time; os.close(1); time.sleep(30)"]
        with patch("release_smoke_receipt.COMMAND_TIMEOUT_SECONDS", 0.5), patch(
            "release_smoke_receipt.subprocess.Popen", side_effect=record_process,
        ), self.assertRaisesRegex(ValueError, "verification timed out"):
            _bounded_output(command, limit=32, env=os.environ)
        self.assertTrue(any("timeout" in call.kwargs for call in children[0].wait.call_args_list))
        self.assertIsNotNone(children[0].poll())

    def test_rejects_untrusted_and_out_of_scope_keys(self):
        payload = self.payload()
        oid = self.object(payload + self.sign(payload, fingerprints=(self.other,)))
        with self.assertRaisesRegex(ValueError, "signer is not allowed"):
            self.verify(oid)
        oid = self.object(payload + self.sign(payload))
        with patch.dict(os.environ, {"GNUPGHOME": str(self.home)}), self.assertRaises(ValueError):
            self.verify(oid, keyring=self.other_keyring)
        for allowlist in ((), (self.primary[-16:],), self.primary):
            with self.subTest(allowlist=allowlist), self.assertRaises(ValueError):
                self.verify(oid, allowed_signers=allowlist)

    def test_rejects_revoked_and_expired_keys(self):
        revoked_home = self.root / "revoked"
        revoked_home.mkdir(mode=0o700)
        self.addCleanup(run, ["gpgconf", "--homedir", str(revoked_home), "--kill", "all"])
        payload = self.payload()
        signature = self.sign(payload)
        revocation = (self.home / "openpgp-revocs.d" / f"{self.primary}.rev").read_bytes()
        revocation = revocation.replace(b":-----BEGIN PGP PUBLIC KEY BLOCK-----", b"-----BEGIN PGP PUBLIC KEY BLOCK-----")
        gpg = ["gpg", "--no-options", "--homedir", str(revoked_home), "--batch"]
        run([*gpg, "--import"], self.keyring.read_bytes())
        run([*gpg, "--import"], revocation)
        revoked_ring = self.root / "revoked.gpg"
        revoked_ring.write_bytes(run([*gpg, "--export", self.primary]))
        with self.assertRaises(ValueError):
            self.verify(self.object(payload + signature), keyring=revoked_ring)
        old_signature = self.sign(payload, "--faked-system-time", "1700000060!", fingerprints=(self.expired,))
        with self.assertRaises(ValueError):
            self.verify(self.object(payload + old_signature), allowed_signers=(self.expired,))

    def test_rejects_signed_receipt_with_wrong_binding_or_duplicate_key(self):
        for message in (
            self.message.replace(b'"v1.0.0-rc.5"', b'"v1.0.0-rc.6"'),
            self.message.replace(self.source.encode(), b"1" * 40),
            self.message.replace(b'"schema": 1', b'"schema": 2, "schema": 1'),
        ):
            payload = self.payload(message=message)
            with self.subTest(message=message[:100]), self.assertRaises(ValueError):
                self.verify(self.object(payload + self.sign(payload)))
