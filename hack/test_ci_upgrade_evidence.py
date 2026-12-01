import copy
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


HELPER = Path(__file__).resolve().parent / "e2e/upgrade-evidence.py"
SOURCE, TARGET = "v0.0.0-e2e.1", "v0.0.0-e2e.2"


def condition(kind, status, reason, generation=2):
    return {"type": kind, "status": status, "reason": reason, "observedGeneration": generation}


def cluster(revision, phase="Idle", generation=2):
    complete = phase == "Idle" and generation == 2
    status = {
        "version": TARGET if complete else SOURCE,
        "observedGeneration": generation,
        "phase": phase,
        "conditions": (
            [condition("Available", "True", "Upgraded"),
             condition("Progressing", "False", "Upgraded"),
             condition("UpgradeBlocked", "False", "Passed")] if complete else
            [condition("Progressing", "True", "Upgrading", generation)]
        ),
    }
    if phase != "Idle":
        status["upgrade"] = {"from": SOURCE, "to": TARGET, "attempt": 1, "startedAt": "2026-12-01T20:51:50Z"}
    return {
        "apiVersion": "bedrock.cloudyfolks.io/v1alpha1",
        "kind": "Cluster",
        "metadata": {"name": "cluster", "uid": "synthetic-cluster", "generation": generation,
                     "resourceVersion": str(revision)},
        "spec": {"desiredVersion": SOURCE if generation == 1 else TARGET},
        "status": status,
    }


class UpgradeEvidenceTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.before = self.root / "before.json"
        self.before.write_text(json.dumps(cluster(10, generation=1)))
        self.complete = cluster(19)
        phases = ("Preflight", "Backup", "Preload", "ControlPlane", "Components", "Workers", "Verify")
        requested = cluster(11)
        requested["status"] = cluster(10, generation=1)["status"]
        self.events = [requested, *(cluster(i, phase) for i, phase in enumerate(phases, 12)), self.complete]
        kubectl = self.root / "kubectl"
        kubectl.write_text(
            "#!/usr/bin/env python3\n"
            "from urllib.parse import parse_qs, urlsplit\n"
            "from pathlib import Path\n"
            "import sys\n"
            "url = urlsplit(sys.argv[4])\n"
            "query = parse_qs(url.query)\n"
            "assert sys.argv[1:4] == ['--request-timeout=40s', 'get', '--raw']\n"
            "assert url.path == '/apis/bedrock.cloudyfolks.io/v1alpha1/clusters'\n"
            "assert query['fieldSelector'] == ['metadata.name=cluster'] and query['watch'] == ['true']\n"
            "cursor, = query['resourceVersion']\n"
            "with open('cursors', 'a') as log:\n"
            "    print(cursor, file=log)\n"
            "path = Path('watch-' + cursor)\n"
            "if path.exists():\n"
            "    sys.stdout.buffer.write(path.read_bytes())\n"
        )
        kubectl.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}")

    def window(self, cursor, events, trailing=""):
        data = "".join(json.dumps({"type": "MODIFIED", "object": obj}) + "\n" for obj in events)
        (self.root / f"watch-{cursor}").write_text(data + trailing)

    def watch(self, bound="5s"):
        return subprocess.run(
            ["timeout", "--kill-after=1s", bound, sys.executable, HELPER, "watch", self.before, SOURCE, TARGET],
            cwd=self.root, env=self.env, capture_output=True, text=True, timeout=8,
        )

    def test_fast_workers_and_reconnect_from_last_complete_event(self):
        self.window(10, self.events[:5], '{"type":"MOD')
        self.window(15, self.events[5:])
        result = self.watch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), self.complete)
        self.assertEqual((self.root / "cursors").read_text().splitlines(), ["10", "15"])
        self.assertIn("Cluster watch: Workers\n", result.stderr)
        self.assertIn("Cluster watch: Verify (HealthCheck)\n", result.stderr)
        self.assertIn("Cluster watch: Idle/Upgraded (UpgradeComplete)\n", result.stderr)

    def test_missing_phase_and_mixed_attempts_are_rejected(self):
        for missing in ("ControlPlane", "Components", "Workers", "Verify"):
            with self.subTest(missing=missing):
                self.window(10, [event for event in self.events if event["status"]["phase"] != missing])
                self.assertEqual(self.watch().returncode, 1)
        for key, value in (("from", TARGET), ("to", SOURCE), ("attempt", 2), ("startedAt", "other")):
            with self.subTest(mixed=key):
                events = copy.deepcopy(self.events)
                events[6]["status"]["upgrade"][key] = value
                self.window(10, events)
                result = self.watch()
                self.assertEqual(result.returncode, 1)
                self.assertIn("different or failed upgrade attempt", result.stderr)

    def test_stale_replaced_and_retargeted_events_are_rejected(self):
        for key, value in (("uid", "replacement"), ("generation", 3), ("resourceVersion", "15")):
            with self.subTest(key=key):
                events = copy.deepcopy(self.events)
                events[6]["metadata"][key] = value
                self.window(10, events)
                self.assertEqual(self.watch().returncode, 1)
        self.window(10, self.events[:1], '{"type":"ERROR","object":{"reason":"Expired"}}\n')
        result = self.watch()
        self.assertEqual(result.returncode, 1)
        self.assertIn("Expired", result.stderr)

    def test_missing_completion_times_out(self):
        self.window(10, self.events[:-1])
        result = self.watch("2s")
        self.assertEqual(result.returncode, 124, result.stderr)
        self.assertIn("Cluster watch: Verify (HealthCheck)", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_final_get_must_have_one_current_success_snapshot(self):
        witness = self.root / "complete.json"
        witness.write_text(json.dumps(self.complete))

        def verify(current):
            return subprocess.run(
                [sys.executable, HELPER, "final", witness, TARGET],
                input=json.dumps(current), capture_output=True, text=True, timeout=5,
            )

        self.assertEqual(verify(cluster(20)).returncode, 0)
        self.assertEqual(verify(cluster(18)).returncode, 1)
        for index in range(3):
            with self.subTest(stale=index):
                current = cluster(20)
                current["status"]["conditions"][index]["observedGeneration"] = 1
                self.assertEqual(verify(current).returncode, 1)
        current = cluster(20)
        current["status"]["conditions"].append(condition("Available", "True", "Installed", 1))
        self.assertEqual(verify(current).returncode, 1)


if __name__ == "__main__":
    unittest.main()
