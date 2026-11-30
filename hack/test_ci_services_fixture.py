import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class ServicesFixtureTest(unittest.TestCase):
    def test_failed_endpoint_retirement_preserves_host_fixtures(self):
        driver = (ROOT / "hack/e2e-tenant.sh").read_text()
        dump = "dump() {" + driver.split("\ndump() {", 1)[1].split("\ntrap dump EXIT", 1)[0]
        script = dump + """
endpoint_scope_ready=1
E2E_DATABASE_ENDPOINT_DIAGNOSTIC=1
database_endpoint_cleanup() { return 1; }
database_backup_failure() { :; }
e2e_cleanup() { echo 'unexpected host cleanup'; }
workdir=$1
dump
"""
        with tempfile.TemporaryDirectory() as scratch:
            result = subprocess.run(["bash", "-euo", "pipefail", "-c", script,
                                     "--", str(Path(scratch) / "owned-workdir")],
                                    cwd=ROOT, text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, 1)
        self.assertIn("Managed database diagnostic cleanup incomplete", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_endpoint_observes_gate_before_running_pod(self):
        script = """
source hack/e2e/tenant/database.sh
NS=acme-web
E2E_DATABASE_ENDPOINT_DIAGNOSTIC=1
timeout() { shift 3; "$@"; }
kubectl() {
  case "$*" in
    *'get database orders -o jsonpath={.metadata.uid}') echo 12345678-1234-1234-1234-123456789abc ;;
    *'get database orders -o jsonpath={range '*) echo 'EngineReady True EngineHealthy' ;;
    *'get service db-'*) echo 203.0.113.129 ;;
    *'get endpointslices -l '*) echo 'gate_endpoint=10.16.0.141 ready=true' ;;
    *'get pods -l '*) ;;
    *) return 1 ;;
  esac
}
database_endpoint_diagnostics orders
"""
        result = subprocess.run(["bash", "-euo", "pipefail", "-c", script],
                                cwd=ROOT, text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, 1)
        self.assertIn("EngineReady True EngineHealthy\n", result.stdout)
        self.assertIn("gate_endpoint=10.16.0.141 ready=true\n", result.stdout)
        self.assertIn("Unique running database endpoint pod unavailable\n", result.stdout)

    def test_endpoint_cleanup_refuses_replacement_database(self):
        script = """
source hack/e2e/tenant/database.sh
NS=acme-web PROJECT=web TENANT=acme
database_endpoint_uid=12345678-1234-1234-1234-123456789abc
kubectl() {
  case "$*" in
    *'get database orders --ignore-not-found '*) echo "$FOUND_UID" ;;
    *'delete --raw /apis/bedrock.cloudyfolks.io/v1alpha1/namespaces/acme-web/databases/orders -f -')
      jq -e '.kind == "DeleteOptions" and .preconditions.uid == "12345678-1234-1234-1234-123456789abc"' >/dev/null || return 1
      echo "UID precondition rejected a replacement" >&2
      return 1 ;;
    *) echo "unexpected write: $*" ;;
  esac
}
database_endpoint_cleanup
"""
        for uid, rejected in (
            ("98765432-1234-1234-1234-123456789abc", False),
            ("12345678-1234-1234-1234-123456789abc", True),
        ):
            with self.subTest(uid=uid):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, FOUND_UID=uid), capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 1)
                self.assertEqual(result.stdout, "")
                self.assertEqual("UID precondition rejected a replacement" in result.stderr, rejected)

    def test_endpoint_cleanup_waits_for_owned_tenancy(self):
        script = """
source hack/e2e/tenant/database.sh
NS=acme-web PROJECT=web TENANT=acme
endpoint_web_project_uid=web-uid endpoint_tenant_uid=tenant-uid
timeout() { shift 3; "$@"; }
wait_gone() {
  echo "wait $*" >&2
  [[ "$MODE:$3" != timeout:acme-web ]]
}
kubectl() {
  [[ "$1" == --request-timeout=5s ]] || return 1
  shift
  case "$*" in
    '-n acme-web get database orders --ignore-not-found '*) ;;
    'get projects.bedrock.cloudyfolks.io web --ignore-not-found '*) echo "$WEB_UID" ;;
    'get projects.bedrock.cloudyfolks.io data --ignore-not-found '*) ;;
    'get projects.bedrock.cloudyfolks.io -o json')
      if [[ "$MODE" == reappeared ]]; then
        echo '{"items":[{"spec":{"tenantRef":"acme"}}]}'
      else
        echo '{"items":[]}'
      fi ;;
    'get tenants.bedrock.cloudyfolks.io acme --ignore-not-found '*) echo tenant-uid ;;
    'delete --raw /apis/bedrock.cloudyfolks.io/v1alpha1/projects/web -f -')
      jq -e '.kind == "DeleteOptions" and .preconditions.uid == "web-uid"' >/dev/null &&
        echo "deleted web" >&2 ;;
    'delete --raw /apis/bedrock.cloudyfolks.io/v1alpha1/tenants/acme -f -')
      jq -e '.kind == "DeleteOptions" and .preconditions.uid == "tenant-uid"' >/dev/null &&
        echo "deleted acme" >&2 ;;
    'get namespace acme-web --ignore-not-found -o json') echo "$NAMESPACE" ;;
    'get namespace acme-data --ignore-not-found -o json') echo "private-error" >&2; return 124 ;;
    *) echo "unexpected kubectl: $*" >&2; return 1 ;;
  esac
}
database_endpoint_cleanup
"""
        namespace = {
            "metadata": {
                "uid": "namespace-uid", "ownerReferences": [{"uid": "web-uid", "name": "private-data"}],
                "deletionTimestamp": "2026-11-30T14:10:59Z", "annotations": {"private-data": "hidden"},
            },
            "status": {"conditions": [{
                "type": "NamespaceContentRemaining", "status": "True", "reason": "SomeResourcesRemain",
                "message": "private-data",
            }]},
        }
        for mode in ("gone", "timeout", "replaced", "reappeared"):
            with self.subTest(mode=mode):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, MODE=mode, WEB_UID="replacement" if mode == "replaced" else "web-uid",
                             NAMESPACE=json.dumps(namespace)),
                    capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 0 if mode == "gone" else 1, result.stderr)
                self.assertEqual(result.stdout, "")
                self.assertNotIn("unexpected kubectl:", result.stderr)
                if mode == "replaced":
                    self.assertEqual(result.stderr, "Refusing to delete unowned projects/web\n")
                    continue
                self.assertIn("wait 600 namespace acme-web --request-timeout=5s", result.stderr)
                if mode == "gone":
                    self.assertIn("wait 300 namespace acme-data --request-timeout=5s", result.stderr)
                    self.assertIn("deleted acme\nwait 180 tenants.bedrock.cloudyfolks.io acme", result.stderr)
                elif mode == "reappeared":
                    self.assertNotIn("deleted acme", result.stderr)
                    self.assertIn("Could not verify that tenant/acme has no projects", result.stderr)
                else:
                    self.assertNotIn("deleted acme", result.stderr)
                    self.assertNotIn("private-", result.stderr)
                    evidence = next(line for line in result.stderr.splitlines() if line.startswith("namespace/acme-web get=present "))
                    self.assertEqual(json.loads(evidence.split(" ", 2)[2]), {
                        "uid": "namespace-uid", "ownerUIDs": ["web-uid"], "deletionTimestamp": "2026-11-30T14:10:59Z",
                        "conditions": [{"type": "NamespaceContentRemaining", "status": "True", "reason": "SomeResourcesRemain"}],
                    })
                    self.assertIn("namespace/acme-data get=error exit=124", result.stderr)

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
        # Match Fabric's canonical exclusions, including the gateway, in order.
        gateway = "203.0.112.1"
        host = "203.0.112.249..203.0.112.250"
        vip = "203.0.113.0..203.0.113.255"
        identities = "203.0.115.240..203.0.115.254"
        exclusions = [gateway, host, vip, identities]
        for vip_range, live_exclusions, error in (
            ("203.0.113.128/26", exclusions, ""),
            ("203.0.113.0/24", exclusions, ""),
            ("203.0.114.0/26", exclusions, "must be an IPv4 CIDR inside 203.0.113.0/24"),
            ("203.0.113.128/30", exclusions, "no longer than /29"),
            ("203.0.113.128/26", [gateway, vip, identities], "provider-services must exclude"),
            ("203.0.113.128/26", [gateway, host, identities], "provider-services must exclude"),
        ):
            with self.subTest(vip_range=vip_range, live_exclusions=live_exclusions):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, E2E_DATABASE_VIP_RANGE=vip_range,
                             SUBNET=json.dumps({"spec": {"excludeIps": live_exclusions}})),
                    capture_output=True, timeout=10,
                )
                rendered, *changes = result.stdout.splitlines()
                self.assertIn(f"gateway: {gateway}, ", rendered)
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
  if [[ "$*" == '-w 3 127.0.0.1 5432' ]]; then
    [[ "$(od -An -tx1 | tr -d ' \\n')" == 0000000804d2162f ]] || return 1
    printf '%s' "$PG_REPLY"
    return
  fi
  [[ "$*" == '-w 3 203.0.113.129 5432 -e /bin/true' ]]
}
socat() {
  local target=OPENSSL-CONNECT:203.0.113.129:5432,cert=/certs/tenant.pem,key=/certs/tenant.pem,cafile=/certs/ca.crt,verify=1,openssl-commonname=12345678-1234-1234-1234-123456789abc.dbaas.internal,openssl-no-sni,openssl-min-proto-version=TLS1.2
  case "$*" in
    "-u OPEN:/dev/null $target") [[ "$STAT_MODE" == L6TOUT ]]; return ;;
    "STDIO,ignoreeof $target")
      [[ "$(od -An -tx1 | tr -d ' \\n')" == 0000000804d2162f ]] || return 1
      [[ "$STAT_MODE" == L6TOUT ]] || return 1
      printf 'S'; return ;;
  esac
  [[ "$*" == '-T 2 - UNIX-CONNECT:/tmp/bedrock-haproxy.sock' ]] || return 1
  read -r query
  [[ "$STAT_MODE" != missing ]] || return 1
  case "$query" in
    'show stat gate 4 -1')
      printf '%s\\n' '# pxname,svname,check_duration,check_status,status,private' \\
        "gate,gate,2001,$STAT_MODE,DOWN,private-data" ;;
    'show servers state gate')
      printf '%s\\n' 1 '# be_id be_name srv_id srv_name srv_port srv_addr private' \\
        '1 gate 1 gate 5432 203.0.113.129 private-data' ;;
    *) return 1 ;;
  esac
}
export -f timeout wget nc socat
kubectl() {
  case "$*" in
    '-n acme-web apply -f -') cat >/dev/null ;;
    '--request-timeout=5s -n acme-web get database orders '*) echo 12345678-1234-1234-1234-123456789abc ;;
    '--request-timeout=5s -n bedrock-dbaas get service db-12345678-1234-1234-1234-123456789abc-vip '*kube-vip*loadbalancerIPs*) echo "$GATE_VIP" ;;
    '--request-timeout=5s -n acme-web get pods -l app.kubernetes.io/instance=db-12345678-1234-1234-1234-123456789abc,app.kubernetes.io/component=endpoint '*) echo pod/orders-endpoint-one ;;
    '--request-timeout=5s -n acme-web logs pod/orders-endpoint-one '*--timestamps)
      echo '2026-11-30T10:49:26.7164824Z reason: Layer4 timeout, private-data' ;;
    '--request-timeout=40s -n acme-web exec pod/orders-endpoint-one '*)
      bash -c "${@: -4:1}" "${@: -3}" ;;
    *) return 1 ;;
  esac
}
database_create
"""
        for vip, tcp, pg_reply, observed, check in (
            ("203.0.113.129", "connected", "", "no-response", "L6TOUT"),
            ("203.0.113.129", "connected", "E", "unexpected-response", "L6RSP"),
            ("", "no-vip", "", "no-response", "missing"),
        ):
            with self.subTest(vip=vip, pg_reply=pg_reply):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, GATE_VIP=vip, PG_REPLY=pg_reply, STAT_MODE=check),
                    capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("2026-11-30T10:49:26.7164824Z reason: Layer4 timeout\n", result.stdout)
                self.assertNotIn("private-data", result.stdout)
                self.assertIn("healthz=200\nreadyz=503\n", result.stdout)
                self.assertIn(f"endpoint_sslrequest={observed}\n", result.stdout)
                self.assertIn(f"gate_tcp={tcp}\n", result.stdout)
                if vip:
                    tls_result = "verified" if check == "L6TOUT" else "failed"
                    gate_reply = "S" if check == "L6TOUT" else "no-response"
                    self.assertIn(f"gate_tls_server={tls_result}\n", result.stdout)
                    self.assertIn(f"gate_sslrequest={gate_reply}\n", result.stdout)
                if check == "missing":
                    self.assertIn("haproxy_before=unavailable\n", result.stdout)
                    self.assertIn("haproxy_target=unavailable\n", result.stdout)
                else:
                    self.assertIn("haproxy_target=203.0.113.129:5432\n", result.stdout)
                    for phase in ("before", "after"):
                        self.assertIn(f"haproxy_{phase} status=DOWN check={check} duration_ms=2001\n", result.stdout)
