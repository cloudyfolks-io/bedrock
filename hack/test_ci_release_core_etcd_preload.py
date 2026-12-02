import hashlib
import json
import shutil
import subprocess
import sys
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory

import release_core_etcd_preload as preload


TAG = "quay.io/k0sproject/etcd:v3.7.1"
MANIFEST = "sha256:" + "a" * 64
WRONG = "sha256:" + "b" * 64
SOURCE = f"quay.io/k0sproject/etcd@{MANIFEST}"
UID = "12345678-0000-0000-0000-000000000001"

HARNESS = r'''
source "$0"
guest_runtime() { [[ $runtime == approved ]]; }
cluster_uid() { printf '%s\n' "$observed_uid"; }
findmnt() {
    case "$3" in
      FSTYPE,SOURCE) printf '%s\n' '9p brinputs' ;;
      OPTIONS) printf '%s\n' "$mount_options" ;;
      TARGET) printf '%s\n' "$mount_target" ;;
      *) return 1 ;;
    esac
}
load_image() {
    [[ $# == 6 && $1 == "$loader_path" && $2 == "$archive_path" && $3 == "$archive_sha" &&
       $4 == "$manifest_digest" && $5 == "$config_digest" && $6 == "$observed_uid" ]] || return 2
    printf '%s\n' load >>"$mutations"
    [[ $load_failure == no ]] || return 1
    printf '%s\n' "$load_output"
}
preload "$@"
'''


@unittest.skipUnless(sys.platform == "linux" and shutil.which("sha256sum"), "requires Linux guest tools")
class EtcdPreloadGuestTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.archive = root / preload.ARCHIVE
        self.archive.write_bytes(b"fixture tar already verified by host")
        self.archive_hash = hashlib.sha256(self.archive.read_bytes()).hexdigest()
        binary = root / preload.BINARY
        binary.write_bytes(b"fixture loader")
        binary.chmod(0o500)
        self.binary_hash = hashlib.sha256(binary.read_bytes()).hexdigest()
        script = preload.preload_script().decode()
        self.script = root / preload.SCRIPT
        self.script.write_text(script.removesuffix('preload "$@"\n'))
        self.mutations = root / "mutations"
        self.env = {
            "PATH": "/usr/bin:/bin", "runtime": "approved", "observed_uid": UID, "mount_options": "ro,nodev",
            "mount_target": str(root), "mutations": str(self.mutations), "loader_path": str(binary),
            "archive_path": str(self.archive), "archive_sha": self.archive_hash, "manifest_digest": MANIFEST,
            "config_digest": WRONG, "load_output": f"{MANIFEST} {MANIFEST}", "load_failure": "no",
        }

    def run_preload(self, *, archive_hash=None, binary_hash=None, **env):
        self.mutations.write_text("")
        result = subprocess.run(
            ("/bin/bash", "-c", HARNESS, str(self.script), "br-1234567890abcdef", "1" * 32, "2" * 64, UID,
             archive_hash or self.archive_hash, MANIFEST, WRONG, binary_hash or self.binary_hash),
            env=self.env | env, capture_output=True, check=False,
        )
        return result, self.mutations.read_text().splitlines()

    def test_invokes_pinned_loader_with_exact_manifest_and_records_readback(self):
        result, writes = self.run_preload()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, ["load"])
        self.assertEqual(json.loads(result.stdout), {
            "schema": preload.SCHEMA, "guest": "br-1234567890abcdef", "nonce": "1" * 32,
            "binding_sha256": "2" * 64, "guest_uid": UID, "archive_sha256": self.archive_hash,
            "binary_sha256": self.binary_hash,
            "source": SOURCE, "source_digest": MANIFEST, "tag": TAG, "tag_digest": MANIFEST,
        })

    def test_refuses_old_guest_wrong_archive_loader_or_mount_without_invoking_loader(self):
        for kwargs in (
            {"runtime": "old"}, {"observed_uid": "12345678-0000-0000-0000-000000000002"},
            {"archive_hash": "3" * 64}, {"binary_hash": "4" * 64},
            {"mount_options": "rw,nodev"}, {"mount_target": "/wrong-mount"},
        ):
            with self.subTest(kwargs=kwargs):
                result, writes = self.run_preload(**kwargs)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)
                self.assertEqual(writes, [])

    def test_refuses_failed_loader_or_wrong_readback(self):
        for kwargs in ({"load_output": f"{MANIFEST} {WRONG}"}, {"load_failure": "yes"}):
            with self.subTest(kwargs=kwargs):
                result, writes = self.run_preload(**kwargs)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)
                self.assertEqual(writes, ["load"])
