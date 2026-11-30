import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
HEADING = "--- E2E scheduling diagnostics"


class SchedulingDiagnosticsTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.temp = Path(temp.name)
        self.env = dict(os.environ, PATH=f"{self.temp}:{os.environ['PATH']}", FIXTURE=str(self.temp),
                        VERSION_A="vA", VERSION_B="vB", K0S_A="k0sA", K0S_B="k0sB",
                        E2E_OSD_DEVICE="", E2E_PROVIDER_NETWORK="", ASSERT_AUTHN="")
        self.env.pop("E2E_SCHEDULING_DIAGNOSTICS_MARKER", None)
        self.env["BASH_ENV"] = str(self.temp / "bash-env")
        (self.temp / "bash-env").write_text("""
id() { echo 1000; }
curl() { printf 'curl %s\\n' "${*: -1}"; }
if [ "${FAIL_MKTEMP:-}" = 1 ]; then
  mktemp() { return 47; }
fi
""")
        self.stub("kubectl", """
if [ "${FAIL_KUBECTL:-}" = 1 ]; then exit 1; fi
case "$*" in
  '--request-timeout=5s get pods -A --field-selector=status.phase=Pending -o json')
    if [ "${FAIL_PODS:-}" = 1 ]; then exit 1; fi
    cat "$FIXTURE/pods" ;;
  '--request-timeout=5s get events -A --field-selector=reason=FailedScheduling,involvedObject.kind=Pod -o json')
    cat "$FIXTURE/events" ;;
  '--request-timeout=5s get nodes -o json')
    cat "$FIXTURE/nodes" ;;
  *) exit 1 ;;
esac
""")
        self.stub("journalctl", r"""
case "$*" in
  *'--grep=component=kube-scheduler\b -n 60 '*) echo fixture-scheduler-entry ;;
  *'--grep=component=kubelet\b -n 60 '*) echo fixture-kubelet-entry ;;
esac
""")
        self.stub("df", """
case "$*" in
  *' / /var/lib/k0s /var/lib/k0s/containerd /var/lib/k0s/images /var/lib/kubelet /var/lib/containerd /var/lib/bedrock '*) ;;
  *) exit 1 ;;
esac
case "$*" in
  '-B1 --output=file,source,target,size,used,avail,pcent '*) echo fixture-bytes ;;
  '--output=file,source,target,itotal,iused,iavail,ipcent '*) echo fixture-inodes ;;
esac
""")
        pods = [
            {"metadata": {"namespace": "example", "name": f"assigned-{i}"},
             "spec": {"nodeName": "runner", "containers": [{"env": [{"value": "not-for-diagnostics"}]}]},
             "status": {"conditions": [{"type": "PodScheduled", "status": "True"}]}}
            for i in range(42)
        ]
        pods.extend([
            {"metadata": {"namespace": "example", "name": "blocked"},
             "status": {"conditions": [{"type": "PodScheduled", "status": "False",
                                      "reason": "Unschedulable", "message": "Insufficient memory"}]}},
            {"metadata": {"namespace": "example", "name": "no-condition"}},
        ])
        events = [
            {"metadata": {"namespace": "example"}, "involvedObject": {"name": f"blocked-{i:02}"},
             "reason": "FailedScheduling", "message": "Insufficient memory",
             "eventTime": f"2026-11-29T01:04:{i:02}Z"}
            for i in range(45)
        ]
        nodes = [
            {"metadata": {"name": "runner", "annotations": {"fixture": "not-for-diagnostics"}},
             "spec": {"unschedulable": True, "taints": [
                 {"key": "node.kubernetes.io/disk-pressure", "effect": "NoSchedule"},
                 *({"key": f"{'long-taint-key' * 4}-{i}.example.test/fixture",
                    "value": "x" * 60, "effect": "NoSchedule"} for i in range(21)),
             ]},
             "status": {"conditions": [{"type": "DiskPressure", "status": "True", "reason": "KubeletHasDiskPressure"}],
                        "capacity": {"memory": "4Gi"}, "allocatable": {"memory": "3Gi"}}}
        ]
        for name, items in (("pods", pods), ("events", events), ("nodes", nodes)):
            (self.temp / name).write_text(json.dumps({"items": items}))

    def stub(self, name, body):
        path = self.temp / name
        path.write_text(f"#!/usr/bin/env bash\n{body}")
        path.chmod(0o755)
        return path

    def run_bash(self, *args, **env):
        return subprocess.run(["bash", *args], cwd=ROOT, env=dict(self.env, **env),
                              text=True, capture_output=True, timeout=30)

    def collect(self, **env):
        result = self.run_bash("-c", "set -euo pipefail; source hack/e2e/lib.sh; dump_scheduling_failure", **env)
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def test_projects_and_caps_scheduling_output(self):
        output = self.collect()
        rows = [json.loads(line) for line in output.splitlines() if line.startswith("{")]
        pods = [row for row in rows if "PodScheduled" in row]
        self.assertEqual(len(pods), 40)
        self.assertEqual(pods[0]["PodScheduled"], {
            "status": "False", "reason": "Unschedulable", "message": "Insufficient memory"})
        self.assertIsNone(pods[1]["PodScheduled"])
        events = [row for row in rows if row.get("reason") == "FailedScheduling"]
        self.assertEqual(len(events), 40)
        self.assertEqual(events[0]["pod"], "example/blocked-44")
        self.assertEqual(events[-1]["pod"], "example/blocked-05")
        node = rows[-1]
        self.assertEqual(node["DiskPressure"], {"status": "True", "reason": "KubeletHasDiskPressure"})
        self.assertEqual(node["taints"][0]["effect"], "NoSchedule")
        self.assertEqual(node["taintCount"], 22)
        self.assertEqual(len(node["taints"]), 20)
        self.assertTrue(node["unschedulable"])
        self.assertEqual(node["capacity"]["memory"], "4Gi")
        self.assertEqual(node["allocatable"]["memory"], "3Gi")
        self.assertNotIn("not-for-diagnostics", output)

    def test_failed_pod_query_or_formatter_does_not_skip_events_and_nodes(self):
        (self.temp / "pods").write_text("malformed, not-for-diagnostics")
        for fail_pods in ("0", "1"):
            with self.subTest(fail_pods=fail_pods):
                output = self.collect(FAIL_PODS=fail_pods)
                self.assertIn("Pending Pod diagnostics unavailable", output)
                self.assertIn('"pod":"example/blocked-44"', output)
                self.assertIn('"node":"runner","unschedulable":true', output)
                self.assertNotIn("not-for-diagnostics", output)

    def test_empty_api_responses_identify_each_component(self):
        for name in ("pods", "events", "nodes"):
            (self.temp / name).write_text('{"items":[]}')
        output = self.collect()
        for empty in ("No Pending Pods", "No FailedScheduling events", "No Nodes returned"):
            self.assertIn(empty, output)
        self.assertNotIn("unavailable", output)

    def test_host_evidence_when_api_is_unavailable(self):
        output = self.collect(FAIL_KUBECTL="1")
        for unavailable in ("Pending Pod diagnostics unavailable", "FailedScheduling events unavailable",
                            "Node scheduling state unavailable"):
            self.assertIn(unavailable, output)
        for evidence in ("fixture-bytes", "fixture-inodes", "fixture-scheduler-entry", "fixture-kubelet-entry"):
            self.assertIn(evidence, output)

    def test_init_keeps_early_failure_status_and_continues_past_unset_vip(self):
        result = self.run_bash("hack/e2e-init.sh", FAIL_MKTEMP="1", FAIL_PODS="1")
        self.assertEqual(result.returncode, 47, result.stdout + result.stderr)
        self.assertLess(result.stdout.index(HEADING), result.stdout.index("--- k0s status"))
        self.assertIn("curl https://10.96.0.1/healthz", result.stdout)
        self.assertIn("--- kernel oom", result.stdout)
        self.assertNotIn("unbound variable", result.stderr)

    def test_upgrade_uses_current_init_evidence_and_falls_back_for_legacy_init(self):
        old_init = self.stub("legacy-init", "exit 47\n")
        for abort in ("", "ControlPlane"):
            for init, status in (("hack/e2e-init.sh", 1), (str(old_init), 47)):
                with self.subTest(init=init, abort=abort):
                    result = self.run_bash("hack/e2e-upgrade.sh", INIT_A=init, ABORT_IN=abort, FAIL_PODS="1")
                    self.assertEqual(result.returncode, status, result.stderr)
                    self.assertEqual(result.stdout.count(HEADING), 1, result.stdout)
                    self.assertLess(result.stdout.index(HEADING), result.stdout.index("--- upgrade log"))


if __name__ == "__main__":
    unittest.main()
