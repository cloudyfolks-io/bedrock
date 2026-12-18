import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
# A fake kubectl keeps the two Settings in files and logs every call.
SCRIPT = r"""
source hack/e2e/tenant/backup.sh
kubectl() {
  printf '%s\n' "$*" >>"$CALLS"
  case "$*" in
    'get setting '*' -o jsonpath={.spec.value}') cat "$STATE/$3" ;;
    'patch setting '*) jq -r .spec.value <<<"$7" >"$STATE/$3" ;;
    '-n bedrock-system get secret backup-e2e') [ -n "${SECRET_EXISTS:-}" ] ;;
    *) return 0 ;;
  esac
}
backup_target_save
printf '%s\n' 's3://seaweedfs.backup-e2e.svc:8333/bedrock-backups?insecure=true' >"$STATE/backup.target"
printf '%s\n' backup-e2e >"$STATE/backup.credentials-secret"
backup_target_save
backup_target_restore
test ! -e "$workdir/backup-settings"
"""


class TenantBackupTargetTest(unittest.TestCase):
    def run_script(self, target, secret, secret_exists=""):
        with tempfile.TemporaryDirectory() as directory:
            state, workdir = Path(directory, "state"), Path(directory, "work")
            state.mkdir()
            workdir.mkdir()
            (state / "backup.target").write_text(target + "\n")
            (state / "backup.credentials-secret").write_text(secret + "\n")
            calls = Path(directory, "calls")
            subprocess.run(
                ["bash", "-euo", "pipefail", "-c", SCRIPT], cwd=ROOT, text=True, check=True,
                env=dict(os.environ, STATE=str(state), CALLS=str(calls), workdir=str(workdir),
                         S3_NS="backup-e2e", SECRET_EXISTS=secret_exists),
                capture_output=True, timeout=10,
            )
            return ((state / "backup.target").read_text().strip(),
                    (state / "backup.credentials-secret").read_text().strip(),
                    calls.read_text().splitlines())

    # On the 3-node lab the suite left velero/default on the bucket of its
    # deleted SeaweedFS fixture.
    def test_restores_the_target_of_the_cluster_and_removes_the_fixture(self):
        target, secret, calls = self.run_script("s3://backup.example:9000/real?region=eu", "real-backup")
        self.assertEqual((target, secret), ("s3://backup.example:9000/real?region=eu", "real-backup"))
        self.assertIn("-n bedrock-system delete secret backup-e2e --ignore-not-found", calls)
        self.assertIn("delete namespace backup-e2e --ignore-not-found --wait=false", calls)

    def test_restores_an_empty_target(self):
        target, secret, _ = self.run_script("", "")
        self.assertEqual((target, secret), ("", ""))

    def test_keeps_a_secret_that_was_there_before(self):
        _, _, calls = self.run_script("", "", secret_exists="1")
        self.assertNotIn("-n bedrock-system delete secret backup-e2e --ignore-not-found", calls)

    def test_the_exit_trap_restores_on_success_and_failure(self):
        harness = (ROOT / "hack/e2e-tenant.sh").read_text()
        dump = harness[harness.index("dump() {"):harness.index("trap dump EXIT")]
        self.assertEqual(dump.count("backup_target_restore"), 3)
        self.assertLess(dump.index("backup_target_restore"), dump.index('rm -rf "$workdir" || true'))


if __name__ == "__main__":
    unittest.main()
