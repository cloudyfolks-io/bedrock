import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class HostedCPUTest(unittest.TestCase):
    def run_bash(self, script, hosted="", **env):
        return subprocess.run(
            ["bash", "-eu", "-o", "pipefail", "-c", "source hack/e2e/lib.sh\n" + script],
            cwd=ROOT, env={**os.environ, "E2E_HOSTED_CPU": hosted, "E2E_HOSTED_TENANT": "", **env},
            capture_output=True, text=True, timeout=10,
        )

    def test_init_applies_reservations_only_with_hosted_cpu_profile(self):
        with tempfile.TemporaryDirectory() as path:
            script = """
bedrock() { printf '%s\\n' "$@"; }
run_init bedrock init -f "$workdir/cluster.yaml" --bundle fixture.tar.zst --timeout 45m
"""
            for hosted, tenant in (("", ""), ("1", ""), ("1", "1")):
                with self.subTest(hosted=hosted, tenant=tenant):
                    result = self.run_bash(script, hosted=hosted, workdir=path, E2E_HOSTED_TENANT=tenant)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    args = ["init", "-f", f"{path}/cluster.yaml", "--bundle", "fixture.tar.zst", "--timeout", "45m"]
                    if hosted:
                        args += [
                            "--kubelet-setting=kubelet.system-reserved-cpu=100m",
                            "--kubelet-setting=kubelet.kube-reserved-cpu=100m",
                        ]
                    if tenant:
                        args += [
                            "--kubelet-setting=kubelet.eviction-memory-available=256Mi",
                            "--kubelet-setting=kubelet.system-reserved-memory=512Mi",
                            "--kubelet-setting=kubelet.kube-reserved-memory=1Gi",
                        ]
                    self.assertEqual(result.stdout.splitlines(), args)

    def test_checks_persisted_settings_and_node_allocatable(self):
        script = """
kubectl() {
  case "$*" in
    'get setting kubelet.system-reserved-cpu -o jsonpath={.spec.value}') echo "$SYSTEM_CPU" ;;
    'get setting kubelet.kube-reserved-cpu -o jsonpath={.spec.value}') echo "$KUBE_CPU" ;;
    'get nodes -o jsonpath={.items[0].status.capacity.cpu} {.items[0].status.allocatable.cpu}{"\\n"}')
      echo "4 $ALLOCATABLE" ;;
    *) return 1 ;;
  esac
}
assert_hosted_cpu
"""
        for system, kube, allocatable, error in (
            ("100m", "100m", "3800m", ""),
            ("500m", "100m", "3800m", "kubelet.system-reserved-cpu"),
            ("100m", "1", "3800m", "kubelet.kube-reserved-cpu"),
            ("100m", "100m", "2500m", "hosted allocatable CPU"),
        ):
            with self.subTest(system=system, kube=kube, allocatable=allocatable):
                result = self.run_bash(script, hosted="1", SYSTEM_CPU=system, KUBE_CPU=kube, ALLOCATABLE=allocatable)
                if error:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(error, result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertIn("3800m allocatable from 4 cores", result.stdout)
        self.assertEqual(self.run_bash("kubectl() { exit 1; }; assert_hosted_cpu").returncode, 0)

    def test_workflow_enables_hosted_cpu_only_for_single_node_boots(self):
        workflow = (ROOT / ".github/workflows/ci.yml").read_text()
        for job, entrypoint in (("authn", "init"), ("tenant", "init"), ("upgrade", "upgrade")):
            with self.subTest(job=job):
                section = re.split(r"\n  [a-z-]+:\n", workflow.split(f"\n  e2e-{job}:\n", 1)[1], maxsplit=1)[0]
                script = next(line for line in section.splitlines() if f"hack/e2e-{entrypoint}.sh" in line)
                self.assertIn("sudo -E env", script)
                self.assertIn(f"E2E_HOSTED_CPU=1 hack/e2e-{entrypoint}.sh", script)
                if job == "tenant":
                    self.assertIn("E2E_HOSTED_TENANT=1 hack/e2e-release-config.sh", section)
                    self.assertIn("E2E_HOSTED_TENANT=1", script)
        self.assertEqual(workflow.count("E2E_HOSTED_CPU=1"), 3)
        self.assertEqual(workflow.count("E2E_HOSTED_TENANT=1"), 2)

    def test_only_hosted_tenant_release_includes_request_overrides(self):
        with tempfile.TemporaryDirectory() as path:
            target = Path(path) / "components.yaml"
            for hosted in ("", "1"):
                with self.subTest(hosted=hosted):
                    result = self.run_bash(
                        'hack/e2e-release-config.sh release/components.yaml "$TARGET"',
                        E2E_HOSTED_TENANT=hosted, TARGET=str(target),
                    )
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual("dirs: [hack/e2e/hosted-tenant]" in target.read_text(), bool(hosted))

    def test_database_retirement_requires_successful_empty_queries(self):
        script = """
source hack/e2e/tenant/database.sh
timeout() {
  shift 3
  "$@"
  local status=$?
  [[ "$STATE" != deadline ]] || SECONDS=$((SECONDS + 16))
  return "$status"
}
kubectl() {
  case "$4:$STATE" in
    services:unavailable) return 1 ;;
    pods:present) echo pod/engine ;;
  esac
  return 0
}
database_engine_gone fixture
"""
        for state in ("absent", "unavailable", "present", "deadline"):
            with self.subTest(state=state):
                result = self.run_bash(script, STATE=state)
                self.assertEqual(result.returncode == 0, state == "absent", result.stderr)

    def test_database_extras_cleanup_retires_leftovers_before_deleting_classes(self):
        script = """
source hack/e2e/tenant/database.sh
kubectl() {
  case "$*" in
    '-n web get database '*) [ "$STATE" != live ] || echo "$5-uid" ;;
    '-n web get securitygroups.bedrock.cloudyfolks.io -o name')
      [ "$STATE" != unavailable ] || return 1
      [ "$STATE" != leaked ] || echo securitygroup.bedrock.cloudyfolks.io/database-fixture ;;
    *) echo "$*" ;;
  esac
}
database_wait_retired() { echo "wait $*"; }
retry_until() {
  [ "$1" = 300 ] || return 1
  "$2"
}
database_extras_cleanup
"""
        classes = "delete databaseclass e2e-medium e2e-small --ignore-not-found"
        for state in ("absent", "live", "leaked", "unavailable"):
            with self.subTest(state=state):
                result = self.run_bash(script, NS="web", STATE=state)
                if state in ("leaked", "unavailable"):
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("project database security groups after extras", result.stderr)
                    self.assertNotIn(classes, result.stdout)
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                retirements = []
                if state == "live":
                    for name in ("sqldb", "sqlrestore", "sqlimport", "sqlresize", "cachedb", "pgupgrade"):
                        retirements += [f"-n web delete database {name}", f"wait {name} {name}-uid"]
                self.assertEqual(result.stdout.splitlines()[2:], retirements + [classes])


if __name__ == "__main__":
    unittest.main()
