import json
import os
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class ServicesFixtureTest(unittest.TestCase):
    def test_database_addresses_are_reserved_before_prepare_mutates_the_fixture(self):
        script = """
source hack/e2e/lib.sh
source hack/e2e/tenant/database.sh
services_network_entry
kubectl() {
  case "$*" in
    'get subnets.fabric.cloudyfolks.io provider-services -o json') echo "$SUBNET" ;;
    'patch addon cnpg '*) ;;
    'apply -f -') cat >/dev/null ;;
    *) return 1 ;;
  esac
}
database_setting() { printf '%s\\n' "$*"; }
ip() { printf '%s\\n' "$*"; }
wait_condition() { :; }
wait_not_empty() { :; }
database_prepare
"""
        exclusions = ["203.0.112.249..203.0.112.250", "203.0.113.0..203.0.113.255",
                      "203.0.115.240..203.0.115.254"]
        for vip_range, live_exclusions, error in (
            ("203.0.113.128/26", exclusions, ""),
            ("203.0.113.0/24", exclusions, ""),
            ("203.0.114.0/26", exclusions, "must be an IPv4 CIDR inside 203.0.113.0/24"),
            ("203.0.113.128/30", exclusions, "no longer than /29"),
            ("203.0.113.128/26", exclusions[1:], "provider-services must exclude"),
            ("203.0.113.128/26", exclusions[::2], "provider-services must exclude"),
        ):
            with self.subTest(vip_range=vip_range, live_exclusions=live_exclusions):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, E2E_DATABASE_VIP_RANGE=vip_range,
                             SUBNET=json.dumps({"spec": {"excludeIps": ["203.0.112.1", *live_exclusions]}})),
                    capture_output=True, timeout=10,
                )
                rendered, *changes = result.stdout.splitlines()
                self.assertIn(f"excludeIPs: {json.dumps(exclusions)}", rendered)
                self.assertEqual(result.returncode, int(bool(error)), result.stderr)
                if error:
                    self.assertIn(error, result.stderr)
                    self.assertEqual(changes, [])
                else:
                    self.assertEqual(changes, [
                        "database.enabled true", "addr replace 203.0.112.249/22 dev br-services",
                        f"database.vip-range {vip_range}", "database.vip-interface br-services",
                    ])

    def test_endpoint_diagnostics_preserve_readiness_failure(self):
        script = """
source hack/e2e/tenant/database.sh
NS=acme-web
timeout() { shift 3; "$@"; }
wait_jsonpath() { return 1; }
wget() {
  case "${@: -1}" in
    'http://127.0.0.1:8404/healthz') echo 'HTTP/1.1 200 OK' >&2 ;;
    'http://127.0.0.1:8404/readyz') echo 'HTTP/1.1 503 Service Unavailable' >&2; return 1 ;;
    *) return 1 ;;
  esac
}
nc() {
  if [[ "$*" == '--help' ]]; then
    echo '-e PROG'
    return 1
  fi
  [[ "$*" == '-w 3 203.0.113.129 5432 -e /bin/true' ]]
}
export -f timeout wget nc
kubectl() {
  case "$*" in
    '-n acme-web apply -f -') cat >/dev/null ;;
    '--request-timeout=5s -n acme-web get database orders '*) echo 12345678-1234-1234-1234-123456789abc ;;
    '--request-timeout=5s -n bedrock-dbaas get service db-12345678-1234-1234-1234-123456789abc-vip '*kube-vip*loadbalancerIPs*) echo "$GATE_VIP" ;;
    '--request-timeout=5s -n acme-web get pods -l app.kubernetes.io/instance=db-12345678-1234-1234-1234-123456789abc,app.kubernetes.io/component=endpoint '*) echo pod/orders-endpoint-one ;;
    '--request-timeout=5s -n acme-web logs pod/orders-endpoint-one '*) echo 'reason: Layer6 invalid response, private-data' ;;
    '--request-timeout=10s -n acme-web exec pod/orders-endpoint-one '*)
      bash -c "${@: -3:1}" "${@: -2}" ;;
    *) return 1 ;;
  esac
}
database_create
"""
        for vip, tcp in (("203.0.113.129", "connected"), ("", "no-vip")):
            with self.subTest(vip=vip):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, GATE_VIP=vip), capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("reason: Layer6 invalid response\n", result.stdout)
                self.assertNotIn("private-data", result.stdout)
                self.assertIn(f"healthz=200\nreadyz=503\ngate_tcp={tcp}\n", result.stdout)
