import hashlib
import json
import re
import signal
import stat
import tempfile
import unittest
import zipfile
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

import release_offline_staging as staging
import release_smoke_inputs as inputs
from release_smoke_support import checked_sums
from release_stage_assets import SIGNATURE, SUMS
from test_ci_release_promotion import image_layout
from test_ci_smoke_receipt import fixture
from test_ci_stage_provenance import NOW, SOURCE, responses


def sha256(data):
    return hashlib.sha256(data).hexdigest()


class SmokeInputsTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.scratch = root / "private"
        self.scratch.mkdir(mode=0o700)
        self.zip = root / "fixture.zip"
        self.trusted_root = root / "trusted-root.json"
        self.trusted_root.write_text("{}")
        self.binding = fixture()["binding"]
        self.binding.update(fabric_ref=inputs.FABRIC_REF, source_sha=SOURCE)
        self.pins = {
            "k0s_version": "v1.36.8+k0s.0",
            "k0s_airgap_digest": "sha256:" + "a" * 64,
            "fabric_verifier_digest": "sha256:" + "b" * 64,
        }
        self.approval = {**self.pins, "binding": self.binding}
        self.stage_evidence = b""
        self.verify_blob = self.enterContext(patch.object(staging, "verify_blob"))
        # Packed bundle verification has its own tests, including its Linux-only Fabric verifier.
        self.verify_bundle = self.enterContext(patch.object(staging, "verify_bundle"))

    def create_artifact(self):
        tag = self.binding["tag"]
        prefix = f"bedrock-{tag}"
        bedrock, _, self.raw, metadata, platforms = image_layout(
            f"ghcr.io/{staging.REPOSITORY}:{tag}", include_raw=True,
        )
        index = bedrock.split("@")[1]
        raw_name = f"bedrock-oci-{index.removeprefix('sha256:')}.tar"
        self.bundle_name = f"{prefix}-bundle-amd64.tar.zst"
        self.bundle = b"first part" + b"second part"
        self.binaries = {f"{prefix}-linux-{arch}": arch.encode() for arch in ("amd64", "arm64")}
        sums = "".join(f"{sha256(data)}  {name}\n" for name, data in (
            self.binaries | {self.bundle_name: self.bundle}
        ).items()).encode()
        files = {
            **self.binaries, SUMS: sums, SIGNATURE: b"fixture",
            f"{self.bundle_name}.part01": b"second part", f"{self.bundle_name}.part00": b"first part",
            raw_name: self.raw, staging.BUILD_METADATA: metadata,
        }
        attestation = {
            "schema": staging.SCHEMA, "repository": staging.REPOSITORY, "version": tag,
            "source_sha": self.binding["source_sha"], "run_id": self.binding["run_id"],
            "run_attempt": self.binding["run_attempt"], "artifact_name": f"offline-assets-{self.binding['run_attempt']}",
            "bedrock_image": bedrock, "fabric_ref": self.binding["fabric_ref"],
            "bundle_digest": f"sha256:{sha256(self.bundle)}",
            "oci": {"archive": raw_name, "build_metadata": staging.BUILD_METADATA, "index": index, "platforms": platforms},
            "files": [{"name": name, "size": len(data), "digest": f"sha256:{sha256(data)}"}
                      for name, data in sorted(files.items())],
        }
        with zipfile.ZipFile(self.zip, "w") as archive:
            for name, content in files.items():
                archive.writestr(name, content)
            archive.writestr(staging.ATTESTATION, json.dumps(attestation))
            archive.writestr(staging.ATTESTATION_SIGNATURE, b"fixture")
        self.zip.chmod(0o600)
        self.binding.update(
            bedrock_index=index, bundle_sha256=sha256(self.bundle),
            sha256sums_sha256=sha256(sums), artifact_digest=f"sha256:{sha256(self.zip.read_bytes())}",
        )
        evidence = responses()
        now = datetime.now(timezone.utc)
        offset = now - NOW
        for record in (evidence["artifact"], evidence["attempt"], *evidence["jobs"], *evidence["jobs"][0]["steps"]):
            for field, value in record.items():
                if field.endswith("_at"):
                    record[field] = (datetime.fromisoformat(value) + offset).isoformat()
        self.expires_at = now + timedelta(hours=1)
        evidence["artifact"].update(digest=self.binding["artifact_digest"], expires_at=self.expires_at.isoformat())
        api = inputs.API
        attempt = f"{api}/actions/runs/{self.binding['run_id']}/attempts/{self.binding['run_attempt']}"
        self.artifact_endpoint = f"{api}/actions/artifacts/{self.binding['artifact_id']}"
        self.evidence = {
            api: evidence["repository"], f"{api}/branches/main": evidence["main"],
            self.artifact_endpoint: evidence["artifact"], attempt: evidence["attempt"],
            f"{attempt}/jobs?per_page=100": [{"jobs": evidence["jobs"]}],
        }
        self.pin_evidence()

    def pin_evidence(self):
        self.stage_evidence = json.dumps(self.evidence).encode()
        self.approval["stage_evidence_digest"] = f"sha256:{sha256(self.stage_evidence)}"

    def prepare(self, **kwargs):
        kwargs.setdefault("teardown_handoff", lambda _source: True)
        return inputs.prepare_smoke_inputs(
            self.zip, out_parent=self.scratch, approval=self.approval,
            stage_evidence=self.stage_evidence, trusted_root=self.trusted_root, **kwargs,
        )

    def test_returns_exact_private_bytes_after_staging_verification(self):
        self.create_artifact()
        with self.prepare() as prepared:
            # Exercise the check against the same inodes without mounting a handoff.
            result = inputs.check_smoke_inputs(prepared, handoff_root=prepared.directory)
            self.assertEqual(list(self.scratch.iterdir()), [result["directory"]])
            self.assertEqual(result["binding"], self.binding)
            self.assertEqual(result["expires_at"], self.expires_at)
            self.assertEqual(result["raw_oci"].read_bytes(), self.raw)
            index = self.binding["bedrock_index"].removeprefix("sha256:")
            self.assertEqual(sha256((result["oci_layout"] / "blobs/sha256" / index).read_bytes()), index)
            self.assertEqual(result["bundle"].read_bytes(), self.bundle)
            sums = checked_sums(result["asset_directory"] / SUMS, self.binding["sha256sums_sha256"],
                                [self.bundle_name, *self.binaries])
            self.assertEqual(sums[self.bundle_name], sha256(self.bundle))
            self.assertEqual(set(result["linux_binaries"]), {"amd64", "arm64"})
            for binary in result["linux_binaries"].values():
                self.assertEqual(binary.read_bytes(), self.binaries[binary.name])
                self.assertEqual(stat.S_IMODE(binary.stat().st_mode), 0o500)
            for path in (result["directory"], *result["directory"].rglob("*")):
                self.assertEqual(stat.S_IMODE(path.stat().st_mode) & 0o077, 0)
        self.assertEqual(list(self.scratch.iterdir()), [])
        self.assertEqual(self.verify_blob.call_count, 2)
        self.verify_bundle.assert_called_once_with(result["asset_directory"], self.binding, inputs.FABRIC_REF, self.pins)

    def test_cleanup_never_deletes_a_replacement_source_directory(self):
        self.create_artifact()
        moved = self.scratch / "moved"

        def teardown(directory):
            directory.rename(moved)
            directory.mkdir(mode=0o700)
            (directory / "replacement").touch()
            return True

        with self.assertRaisesRegex(RuntimeError, "source directory changed"):
            with self.prepare(teardown_handoff=teardown) as prepared:
                original = prepared.directory
        self.assertTrue((original / "replacement").is_file())
        self.assertTrue(moved.is_dir())

    def test_rejects_unapproved_fabric_identity_or_missing_verifier_pins_before_reading_zip(self):
        self.create_artifact()
        older = re.sub(r":v[0-9]+\.[0-9]+\.[0-9]+@", ":v1.2.6@", inputs.FABRIC_REF)
        other_digest = inputs.FABRIC_REF[:-1] + ("e" if inputs.FABRIC_REF.endswith("f") else "f")
        for ref in (older, other_digest):
            self.binding["fabric_ref"] = ref
            with self.subTest(ref=ref), self.assertRaisesRegex(ValueError, "confirmed Fabric"), self.prepare():
                self.fail("accepted unapproved Fabric")
        self.binding["fabric_ref"] = inputs.FABRIC_REF
        del self.approval["fabric_verifier_digest"]
        with self.assertRaisesRegex(ValueError, "unexpected fields in smoke approval"), self.prepare():
            self.fail("accepted incomplete approval")
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_rejects_substituted_expiry_or_unrelated_pinned_artifact_evidence(self):
        self.create_artifact()
        artifact = self.evidence[self.artifact_endpoint]
        artifact["expires_at"] = (self.expires_at + timedelta(days=1)).isoformat()
        self.stage_evidence = json.dumps(self.evidence).encode()
        with self.assertRaisesRegex(ValueError, "does not match independently pinned bytes"), self.prepare():
            self.fail("accepted unpinned expiry")
        self.approval["expires_at"] = datetime.fromisoformat(artifact["expires_at"])
        with self.assertRaisesRegex(ValueError, "unexpected fields in smoke approval"), self.prepare():
            self.fail("accepted a raw expiry override")
        del self.approval["expires_at"]
        for field, value, error in (
            ("id", artifact["id"] + 1, r"artifact\.id mismatch"),
            ("digest", "sha256:" + "d" * 64, r"artifact\.digest mismatch"),
            ("workflow_run", artifact["workflow_run"] | {"id": 1}, r"artifact\.workflow_run\.id mismatch"),
            ("workflow_run", artifact["workflow_run"] | {"head_sha": "d" * 40}, r"artifact\.workflow_run\.head_sha mismatch"),
        ):
            with self.subTest(field=field):
                original = artifact[field]
                artifact[field] = value
                self.pin_evidence()
                with self.assertRaisesRegex(ValueError, error), self.prepare():
                    self.fail("accepted different staged artifact")
                artifact[field] = original
        self.verify_blob.assert_not_called()
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_rejects_assembled_bytes_changed_after_staging_verification(self):
        self.create_artifact()

        def verify_and_corrupt(*args, **kwargs):
            verified = staging.verify_offline_staging(*args, **kwargs)
            part = verified["asset_directory"] / f"{self.bundle_name}.part01"
            part.write_bytes(b"corruption")
            return verified

        with patch.object(inputs, "verify_offline_staging", side_effect=verify_and_corrupt):
            with self.assertRaisesRegex(ValueError, "assembled smoke bundle checksum mismatch"), self.prepare():
                self.fail("accepted changed bundle")
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_consumption_rejects_changed_oci_metadata_and_same_bytes_at_new_inode(self):
        self.create_artifact()
        for path_key, replace in (("oci_layout", False), ("bundle", True)):
            with self.subTest(path=path_key), self.prepare() as prepared:
                result = inputs.check_smoke_inputs(prepared, handoff_root=prepared.directory)
                path = result[path_key] if replace else result[path_key] / "index.json"
                if replace:
                    # Write the copy while the original still exists so the filesystem cannot
                    # reuse the original inode within one timestamp tick on fast runners.
                    replacement = path.with_name(path.name + ".new")
                    replacement.write_bytes(path.read_bytes())
                    replacement.chmod(0o400)
                    replacement.replace(path)
                else:
                    path.chmod(0o600)
                    path.write_bytes(b"invalid")
                    path.chmod(0o400)
                with self.assertRaisesRegex(ValueError, "identity or checksum changed|directory identity changed"):
                    inputs.check_smoke_inputs(prepared, handoff_root=prepared.directory)

    def test_consumption_uses_signed_hash_even_if_changed_file_identity_was_recorded(self):
        self.create_artifact()

        def verify_and_substitute(*args, **kwargs):
            verified = staging.verify_offline_staging(*args, **kwargs)
            verified["raw_oci"].write_bytes(b"changed before identity snapshot")
            return verified

        with patch.object(inputs, "verify_offline_staging", side_effect=verify_and_substitute):
            with self.prepare() as prepared:
                with self.assertRaisesRegex(ValueError, r"checksum changed: .*bedrock-oci-"):
                    inputs.check_smoke_inputs(prepared, handoff_root=prepared.directory)

    def test_expired_evidence_fails_before_verification_and_after_reads(self):
        self.create_artifact()
        expires_at = self.expires_at

        class Clock(datetime):
            current = datetime.now(timezone.utc)

            @classmethod
            def now(cls, tz):
                return cls.current.astimezone(tz)

        for function in ("_assemble_bundle", "_snapshot"):
            original = getattr(inputs, function)

            def read_and_expire(*args, **kwargs):
                result = original(*args, **kwargs)
                Clock.current = expires_at
                return result

            with self.subTest(function=function), patch.object(inputs, "datetime", Clock):
                if function == "_assemble_bundle":
                    with patch.object(inputs, function, read_and_expire):
                        with self.assertRaisesRegex(ValueError, "staging artifact is expired"), self.prepare():
                            self.fail("released expired inputs")
                else:
                    with self.prepare() as prepared, patch.object(inputs, function, read_and_expire):
                        with self.assertRaisesRegex(ValueError, "staging artifact is expired"):
                            inputs.check_smoke_inputs(prepared, handoff_root=prepared.directory)
                Clock.current = datetime.now(timezone.utc)
        self.evidence[self.artifact_endpoint]["expires_at"] = (datetime.now(timezone.utc) - timedelta(seconds=1)).isoformat()
        self.pin_evidence()
        self.verify_blob.reset_mock()
        with self.assertRaisesRegex(ValueError, "artifact is expired"), self.prepare():
            self.fail("accepted expired evidence")
        self.verify_blob.assert_not_called()
        self.assertEqual(list(self.scratch.iterdir()), [])

    def test_termination_signals_clean_partial_and_confirmed_inputs(self):
        self.create_artifact()
        for signum in inputs.STOP_SIGNALS:
            previous = signal.getsignal(signum)
            with self.subTest(signal=signum):
                with patch.object(inputs, "_assemble_bundle", side_effect=lambda *_: signal.raise_signal(signum)):
                    with self.assertRaisesRegex(InterruptedError, signum.name), self.prepare():
                        self.fail("released interrupted inputs")
                self.assertEqual(list(self.scratch.iterdir()), [])
                self.assertIs(signal.getsignal(signum), previous)
                with self.assertRaisesRegex(InterruptedError, signum.name), self.prepare():
                    signal.raise_signal(signum)
                self.assertEqual(list(self.scratch.iterdir()), [])
                self.assertIs(signal.getsignal(signum), previous)

    def test_interrupted_handoff_retains_source_without_confirmed_teardown(self):
        self.create_artifact()
        for confirmation in (False, RuntimeError("failed teardown"), True):
            with self.subTest(confirmation=confirmation):
                calls = []

                def teardown(source):
                    calls.append(source)
                    self.assertTrue(source.is_dir())
                    signal.raise_signal(signal.SIGHUP)
                    if isinstance(confirmation, Exception):
                        raise confirmation
                    return confirmation

                error = InterruptedError if confirmation is True else RuntimeError
                message = "SIGTERM" if confirmation is True else "teardown unconfirmed; retained source"
                with self.assertRaisesRegex(error, message), self.prepare(teardown_handoff=teardown) as prepared:
                    signal.raise_signal(signal.SIGTERM)
                self.assertEqual(calls, [prepared.directory])
                self.assertEqual(prepared.directory.is_dir(), confirmation is not True)

    def test_normal_exit_requires_teardown_proof_even_without_handoff(self):
        self.create_artifact()
        with self.assertRaisesRegex(ValueError, "trusted handoff teardown callback"), self.prepare(teardown_handoff=None):
            self.fail("released inputs without a teardown callback")

        def teardown(_source):
            signal.raise_signal(signal.SIGTERM)
            return False

        with self.assertRaisesRegex(RuntimeError, "teardown unconfirmed; retained source") as caught:
            with self.prepare(teardown_handoff=teardown) as prepared:
                pass
        self.assertTrue(prepared.directory.is_dir())
        self.assertIn("SIGTERM", caught.exception.__notes__[0])

    def test_first_signal_during_normal_teardown_propagates_after_cleanup(self):
        self.create_artifact()
        for first, second in ((signal.SIGHUP, signal.SIGTERM), (signal.SIGTERM, signal.SIGHUP)):
            with self.subTest(first=first):
                completed = []

                def teardown(source):
                    signal.raise_signal(first)
                    signal.raise_signal(second)
                    completed.append(source)
                    return True

                with self.assertRaisesRegex(InterruptedError, first.name):
                    with self.prepare(teardown_handoff=teardown) as prepared:
                        pass
                self.assertEqual(completed, [prepared.directory])
                self.assertFalse(prepared.directory.exists())

    def test_teardown_does_not_mask_earlier_material_error(self):
        self.create_artifact()
        for confirmed in (False, True):
            with self.subTest(confirmed=confirmed):
                material_error = ValueError("material stage error")

                def teardown(_source):
                    signal.raise_signal(signal.SIGTERM)
                    return confirmed

                with self.assertRaises(ValueError) as caught, self.prepare(teardown_handoff=teardown) as prepared:
                    raise material_error
                self.assertIs(caught.exception, material_error)
                self.assertEqual(prepared.directory.is_dir(), not confirmed)
                self.assertIn("SIGTERM", material_error.__notes__[-1])
                if not confirmed:
                    self.assertIn(str(prepared.directory), material_error.__notes__[0])

    def test_refuses_worker_and_main_with_worker_before_signal_ownership(self):
        self.create_artifact()

        def enter():
            with self.prepare():
                self.fail("accepted threaded launcher")

        with ThreadPoolExecutor(max_workers=1) as workers, patch.object(inputs.signal, "pthread_sigmask") as mask:
            with self.assertRaisesRegex(ValueError, "single-threaded main launcher"):
                workers.submit(enter).result()
            with self.assertRaisesRegex(ValueError, "single-threaded main launcher"):
                enter()
            mask.assert_not_called()
        self.verify_blob.assert_not_called()
        self.assertEqual(list(self.scratch.iterdir()), [])


class LauncherThreadTest(unittest.TestCase):
    """The kernel lists a joined thread until it has ended."""

    def check(self, *listings):
        listdir = patch.object(inputs.os, "listdir", side_effect=[*listings, *[listings[-1]] * 100_000])
        with patch.object(inputs.sys, "platform", "linux"), patch.object(inputs, "THREAD_EXIT_SECONDS", 0.05), listdir:
            inputs.require_single_threaded_launcher()

    def test_a_thread_that_is_ending_is_waited_out(self):
        self.check(["1", "2"], ["1", "2"], ["1"])

    def test_a_thread_that_stays_is_refused(self):
        with self.assertRaisesRegex(ValueError, "single-threaded main launcher"):
            self.check(["1", "2"])


class FabricPinTest(unittest.TestCase):
    def test_smoke_fabric_ref_matches_the_release_values(self):
        # A Fabric pin bump must move the smoke binding with the rendered release.
        values = (Path(__file__).resolve().parent.parent / "release" / "values" / "fabric.yaml").read_text()
        fields = {}
        for key in ("address", "repository", "tag"):
            found = re.findall(rf"^\s+{key}: (\S+)$", values, re.MULTILINE)
            self.assertEqual(len(found), 1, f"release/values/fabric.yaml has {len(found)} {key} fields")
            fields[key] = found[0]
        if fields["tag"].startswith("dev-"):
            self.skipTest("hack/use-fabric.sh paired this tree; the smoke binds releases only")
        self.assertEqual(inputs.FABRIC_REF, f"{fields['address']}/{fields['repository']}:{fields['tag']}")
