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
EXPIRED = {"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "Expired",
           "code": 410, "message": "too old resource version: 15 (22)"}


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
            "assert url.path == '/apis/bedrock.cloudyfolks.io/v1alpha1/clusters'\n"
            "assert query['fieldSelector'] == ['metadata.name=cluster']\n"
            "if 'watch' not in query:\n"
            "    assert sys.argv[1:4] == ['--request-timeout=10s', 'get', '--raw']\n"
            "    assert 'resourceVersion' not in query\n"
            "    with open('cursors', 'a') as log:\n"
            "        print('consistent LIST', file=log)\n"
            "    failures = Path('list-failures')\n"
            "    if failures.exists() and (remaining := int(failures.read_text())):\n"
            "        failures.write_text(str(remaining - 1))\n"
            "        sys.exit('server not ready')\n"
            "    sys.stdout.buffer.write(Path('current').read_bytes())\n"
            "    sys.exit(0)\n"
            "assert sys.argv[1:4] == ['--request-timeout=40s', 'get', '--raw']\n"
            "assert query['watch'] == ['true']\n"
            "cursor, = query['resourceVersion']\n"
            "with open('cursors', 'a') as log:\n"
            "    print(cursor, file=log)\n"
            "path = Path('watch-' + cursor)\n"
            "if path.exists():\n"
            "    sys.stdout.buffer.write(path.read_bytes())\n"
            "error = path.with_suffix('.err')\n"
            "if error.exists():\n"
            "    sys.exit(error.read_text())\n"
        )
        kubectl.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}")

    def window(self, cursor, events, trailing=""):
        data = "".join(json.dumps({"type": "MODIFIED", "object": obj}) + "\n" for obj in events)
        (self.root / f"watch-{cursor}").write_text(data + trailing)

    def snapshot(self, item, cursor=24):
        data = {"apiVersion": "bedrock.cloudyfolks.io/v1alpha1", "kind": "ClusterList",
                "metadata": {"resourceVersion": str(cursor)}, "items": [item]}
        (self.root / "current").write_text(json.dumps(data))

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

    def test_in_stream_410_resumes_without_inventing_a_transition(self):
        error = json.dumps({"type": "ERROR", "object": EXPIRED}) + "\n"
        self.window(10, self.events[:5], error)
        self.snapshot(cluster(15, "ControlPlane"))
        self.window(24, [cluster(25, "Components"), cluster(26, "Workers"), cluster(27, "Verify"), cluster(28)])
        result = self.watch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), cluster(28))
        self.assertEqual((self.root / "cursors").read_text().splitlines(), ["10", "consistent LIST", "24"])
        self.assertIn("resumed after 410 with unchanged Cluster revision 15", result.stderr)

    def test_http_410_resumes_at_the_list_revision_with_an_unchanged_cluster(self):
        bookmark = json.dumps({"type": "BOOKMARK", "object": {"metadata": {"resourceVersion": "21"}}}) + "\n"
        self.window(10, self.events[:5], bookmark)
        (self.root / "watch-21.err").write_text("Error from server (Expired): too old resource version: 21 (22)\n")
        (self.root / "list-failures").write_text("1")
        self.snapshot(cluster(15, "ControlPlane"))
        self.window(24, [cluster(25, "Components"), cluster(26, "Workers"), cluster(27, "Verify"), cluster(28)])
        result = self.watch()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.root / "cursors").read_text().splitlines(),
                         ["10", "21", "consistent LIST", "consistent LIST", "24"])
        self.assertIn("resumed after 410 with unchanged Cluster revision 15", result.stderr)

    def test_410_rejects_any_unseen_cluster_revision_and_a_different_attempt(self):
        error = json.dumps({"type": "ERROR", "object": EXPIRED}) + "\n"
        self.window(10, self.events[:5], error)
        same_target_new_attempt = cluster(15, "ControlPlane")
        same_target_new_attempt["status"]["upgrade"]["startedAt"] = "2026-12-01T20:51:55Z"
        self.window(24, [cluster(25, "Workers"), cluster(26, "Verify"), cluster(27)])
        for item, diagnostic in (
            (cluster(22, "ControlPlane"), "missed Cluster history"),
            (cluster(22, "Components"), "missed Cluster history"),
            (cluster(22, "Workers"), "missed Cluster history"),
            (cluster(22), "missed Cluster history"),
            (same_target_new_attempt, "different or failed upgrade attempt"),
        ):
            with self.subTest(diagnostic=diagnostic):
                (self.root / "cursors").write_text("")
                self.snapshot(item)
                result = self.watch()
                self.assertEqual(result.returncode, 1)
                self.assertIn(diagnostic, result.stderr)
                self.assertEqual(result.stdout, "")
                self.assertEqual((self.root / "cursors").read_text().splitlines(), ["10", "consistent LIST"])

    def test_410_lists_at_most_three_times(self):
        error = json.dumps({"type": "ERROR", "object": EXPIRED}) + "\n"
        self.window(10, self.events[:5], error)
        (self.root / "list-failures").write_text("4")
        result = self.watch()
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertEqual((self.root / "cursors").read_text().splitlines(), ["10"] + ["consistent LIST"] * 3)
        self.assertEqual(result.stdout, "")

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


class UpgradeWatchConfigTest(unittest.TestCase):
    def test_only_the_rendered_api_extra_args_can_be_edited(self):
        config = """apiVersion: k0s.k0sproject.io/v1beta1
kind: ClusterConfig
spec:
  api:
    extraArgs:
      audit-policy-file: /etc/bedrock/audit/policy.yaml
    externalAddress: 10.1.1.1
  controllerManager:
    extraArgs:
      node-monitor-period: 5s
"""
        lib = HELPER.with_name("lib.sh")
        with tempfile.TemporaryDirectory() as workdir:
            path = Path(workdir) / "k0s.yaml"

            def render(text):
                path.write_text(text)
                return subprocess.run(
                    ["bash", "-ec", 'source "$1"; render_upgrade_watch_config "$2"', "fixture", lib, path],
                    capture_output=True, text=True, timeout=5,
                )

            result = render(config)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout, config.replace(
                "      audit-policy-file:", '      watch-cache: "false"\n      audit-policy-file:', 1))
            self.assertNotEqual(render(result.stdout).returncode, 0)
            self.assertNotEqual(render(config.replace("  api:", "  other:")).returncode, 0)


if __name__ == "__main__":
    unittest.main()
