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
ctr() {
    case "$*" in
      'images ls') cat "$state" ;;
      "images check -q name==$source_alias")
        if [[ $unpacked == yes ]]; then printf '%s\n' "$source_alias"; fi ;;
      "images import --local --platform linux/amd64 --base-name quay.io/k0sproject/etcd $archive_path")
        printf '%s\n' import >>"$mutations"
        printf '%s image-media %s\n' "$source_alias" "$imported_digest" >>"$state" ;;
      "images tag --local $source_alias $target_alias")
        printf '%s\n' tag >>"$mutations"
        if [[ $race == yes ]]; then
            printf '%s image-media %s\n' "$target_alias" "$wrong_digest" >>"$state"
            return 1
        fi
        printf '%s image-media %s\n' "$target_alias" "$manifest_digest" >>"$state" ;;
      *) printf 'unexpected ctr command: %s\n' "$*" >&2; return 2 ;;
    esac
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
        script = preload.preload_script().decode()
        self.script = root / preload.SCRIPT
        self.script.write_text(script.removesuffix('preload "$@"\n'))
        self.state = root / "images"
        self.mutations = root / "mutations"
        self.env = {
            "PATH": "/usr/bin:/bin", "runtime": "approved", "observed_uid": UID, "mount_options": "ro,nodev",
            "mount_target": str(root), "state": str(self.state), "mutations": str(self.mutations),
            "source_alias": SOURCE, "target_alias": TAG, "archive_path": str(self.archive), "unpacked": "yes",
            "imported_digest": MANIFEST, "manifest_digest": MANIFEST, "wrong_digest": WRONG, "race": "no",
        }

    def run_preload(self, *, rows=(), archive_hash=None, **env):
        self.state.write_text("".join(f"{ref} image-media {digest}\n" for ref, digest in rows))
        self.mutations.write_text("")
        result = subprocess.run(
            ("/bin/bash", "-c", HARNESS, str(self.script), "br-1234567890abcdef", "1" * 32, "2" * 64, UID,
             archive_hash or self.archive_hash, MANIFEST),
            env=self.env | env, capture_output=True, check=False,
        )
        return result, self.mutations.read_text().splitlines()

    def test_imports_only_the_expected_manifest_then_tags_without_force(self):
        result, writes = self.run_preload()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, ["import", "tag"])
        self.assertEqual(json.loads(result.stdout), {
            "schema": preload.SCHEMA, "guest": "br-1234567890abcdef", "nonce": "1" * 32,
            "binding_sha256": "2" * 64, "guest_uid": UID, "archive_sha256": self.archive_hash,
            "source": SOURCE, "source_digest": MANIFEST, "tag": TAG, "tag_digest": MANIFEST,
        })

    def test_refuses_old_guest_wrong_archive_mount_or_conflicts_without_mutation(self):
        for kwargs in (
            {"runtime": "old"}, {"observed_uid": "12345678-0000-0000-0000-000000000002"},
            {"archive_hash": "3" * 64}, {"mount_options": "rw,nodev"}, {"mount_target": "/wrong-mount"},
            {"rows": [(TAG, WRONG)]}, {"rows": [(SOURCE, WRONG)]},
            {"rows": [(SOURCE, MANIFEST), (SOURCE, MANIFEST)]},
        ):
            with self.subTest(kwargs=kwargs):
                result, writes = self.run_preload(**kwargs)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)
                self.assertEqual(writes, [])

    def test_checks_local_readiness_and_fails_closed_after_import(self):
        for kwargs in ({"imported_digest": WRONG}, {"unpacked": "no"}):
            with self.subTest(kwargs=kwargs):
                result, writes = self.run_preload(**kwargs)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(result.stdout)
                self.assertEqual(writes, ["import"])

    def test_uses_existing_exact_aliases_and_refuses_a_late_tag_conflict(self):
        result, writes = self.run_preload(rows=[(SOURCE, MANIFEST), (TAG, MANIFEST)])
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(writes, [])
        result, writes = self.run_preload(rows=[(SOURCE, MANIFEST)], race="yes")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(result.stdout)
        self.assertEqual(writes, ["tag"])
        self.assertIn(f"{TAG} image-media {WRONG}\n", self.state.read_text())
