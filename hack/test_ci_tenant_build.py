import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = r"""
source hack/e2e/lib.sh
source hack/e2e/tenant/build.sh
selector=bedrock.cloudyfolks.io/kind=Build,bedrock.cloudyfolks.io/name=logs-probe
kubectl() {
  case "$*" in
    'get addon kata -o jsonpath='*) echo True ;;
    '-n acme-web apply -f -') cat ;;
    "--request-timeout=5s -n acme-web get pods -l $selector -o jsonpath="*)
      [[ "$*" == *'PodScheduled'*.status* ]] || return 1
      echo scheduled-check >>"$CALLS"
      echo "$SCHEDULED" ;;
    "--request-timeout=5s -n acme-web get pods -l $selector -o json")
      cat <<'PODS'
{"items":[
  {"metadata":{"name":"other","uid":"other-uid"}},
  {"metadata":{"name":"logs-probe-pod","uid":"probe-uid","ownerReferences":[{"kind":"Job","name":"logs-probe","controller":true}]},
   "status":{"conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"Insufficient cpu"}]}}
]}
PODS
      ;;
    '--request-timeout=5s -n acme-web get events --field-selector involvedObject.kind=Pod,involvedObject.uid=probe-uid,reason=FailedScheduling -o json')
      jq -n '{items: [range(6) | {lastTimestamp: ("2026-11-29T18:00:0" + tostring + "Z"),
        reason: "FailedScheduling", message: (tostring + ":" + ("x" * 1000))}]}' ;;
    *) printf 'Unexpected kubectl: %s\n' "$*" >&2; return 1 ;;
  esac
}
sleep() { SECONDS=$((SECONDS + 121)); }
curl() {
  printf '%s\n' "$*" >>"$CALLS"
  echo '==> git-clone <=='
}
build_manifest no-secret dockerfile absent-push >"$TOKEN_DIR/default-build"
build_logs
"""


class TenantBuildTest(unittest.TestCase):
    def run_probe(self, scheduled):
        with tempfile.TemporaryDirectory() as directory:
            fixture = Path(directory)
            (fixture / "dana").write_text("owner-token\n")
            calls = fixture / "calls"
            result = subprocess.run(
                ["bash", "-euo", "pipefail", "-c", SCRIPT], cwd=ROOT, text=True,
                env=dict(os.environ, NS="acme-web", HOST="fixture.test", SCHEDULED=scheduled,
                         BEDROCK_CA="fixture-ca", TOKEN_DIR=directory, CALLS=str(calls)),
                capture_output=True, timeout=10,
            )
            self.assertNotIn("size:", (fixture / "default-build").read_text())
            self.assertIn("\n  size: s\n", result.stdout)
            return result, calls.read_text().splitlines()

    def test_scheduled_probe_reads_build_logs_as_the_owner(self):
        result, calls = self.run_probe("True")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(calls, [
            "scheduled-check",
            "-s --cacert fixture-ca -m 30 -H Authorization: Bearer owner-token "
            "https://api.fixture.test/apis/bedrock.cloudyfolks.io/v1alpha1/namespaces/acme-web/builds/logs-probe/logs",
        ])

    def test_unscheduled_probe_reports_only_owned_pod_and_bounded_events(self):
        result, calls = self.run_probe("False")
        self.assertEqual(result.returncode, 1)
        self.assertEqual(calls, ["scheduled-check", "scheduled-check"])
        self.assertIn("timeout after 120s", result.stderr)
        pod, *events = [json.loads(line) for line in result.stderr.splitlines() if line.startswith("{")]
        self.assertEqual(pod, {"pod": "logs-probe-pod", "PodScheduled": {
            "status": "False", "reason": "Unschedulable", "message": "Insufficient cpu",
        }})
        self.assertEqual([event["message"][:2] for event in events], ["5:", "4:", "3:", "2:", "1:"])
        self.assertTrue(all(len(event["message"]) == 768 for event in events))
