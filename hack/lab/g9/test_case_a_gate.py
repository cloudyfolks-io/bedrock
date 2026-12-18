import os
from pathlib import Path
import subprocess
import tempfile
import unittest


RUNBOOK = Path(__file__).resolve().parents[3] / "docs/runbooks/adopt-ceph.md"
EMPTY_LIST = '{"kind":"List","items":[]}'


class CaseAResourcePrecheck(unittest.TestCase):
    def test_checks_successful_empty_api_lists(self):
        rollback = RUNBOOK.read_text().split("## Rollback\n", 1)[1]
        precheck = rollback.split("```sh\n", 1)[1].split("\n```", 1)[0]
        with tempfile.TemporaryDirectory() as path:
            kubectl = Path(path) / "kubectl"
            kubectl.write_text("""#!/bin/sh
case "$*" in
  '--request-timeout=15s -n rook-ceph get cephcluster -o json')
    printf '%s\\n' "$CLUSTERS"
    exit "$CLUSTER_EXIT" ;;
  '--request-timeout=15s -n rook-ceph get deployment -l app=rook-ceph-mon -o json')
    printf '%s\\n' "$MONITORS"
    exit "$MONITOR_EXIT" ;;
  *) exit 99 ;;
esac
""")
            kubectl.chmod(0o700)
            populated = '{"kind":"List","items":[{"metadata":{"name":"target"}}]}'
            cases = (
                ("empty", EMPTY_LIST, EMPTY_LIST, 0, 0, True),
                ("cluster exists", populated, EMPTY_LIST, 0, 0, False),
                ("monitor exists", EMPTY_LIST, populated, 0, 0, False),
                ("missing list", EMPTY_LIST, "{}", 0, 0, False),
                ("malformed JSON", EMPTY_LIST, "{", 0, 0, False),
                ("multiple responses", EMPTY_LIST, EMPTY_LIST + "\n" + EMPTY_LIST, 0, 0, False),
                ("cluster query fails", EMPTY_LIST, EMPTY_LIST, 1, 0, False),
                ("monitor query fails", EMPTY_LIST, EMPTY_LIST, 0, 1, False),
            )
            for name, clusters, monitors, cluster_exit, monitor_exit, passed in cases:
                with self.subTest(name=name):
                    result = subprocess.run(
                        ["sh", "-c", precheck],
                        env={
                            **os.environ, "PATH": f"{path}:{os.environ['PATH']}",
                            "CLUSTERS": clusters, "MONITORS": monitors,
                            "CLUSTER_EXIT": str(cluster_exit), "MONITOR_EXIT": str(monitor_exit),
                        },
                        text=True, capture_output=True, timeout=10,
                    )
                    self.assertEqual(result.returncode == 0, passed, result.stderr)
                    if passed:
                        self.assertIn("Verify rollout history before selecting Case A.", result.stdout)
                    else:
                        self.assertEqual(result.stdout, "")
                        self.assertIn("Use Case B.", result.stderr)
