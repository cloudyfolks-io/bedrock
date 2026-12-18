import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class ServicesFixtureTest(unittest.TestCase):
    def test_database_addresses_are_reserved_before_prepare_mutates_the_fixture(self):
        script = """
source hack/e2e/lib.sh
source hack/e2e/tenant/database.sh
state_read() { :; }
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

    def test_hosted_services_match_the_measured_uplink_before_database_enable(self):
        script = """
source hack/e2e/lib.sh
source hack/e2e/tenant/database.sh
ip() {
  case "$*" in
    'link show bdrpub0'|'link show bdrsvc0') return 1 ;;
    '-d link show bdrpub0') echo veth ;;
    '-n bdrext -4 addr show dev bdrpub0p') echo 192.0.2.250/24 ;;
    '-json link show dev node-uplink')
      test "$E2E_HOSTED_TENANT" = 1 && echo '[{"mtu":1800}]' ;;
    '-json link show dev bdrsvc0'|'-n bdrext -json link show dev bdrsvc0p')
      mtu=1800
      [[ "$MODE:${*: -1}" != host-link-mismatch:bdrsvc0 && "$MODE:${*: -1}" != peer-link-mismatch:bdrsvc0p ]] || mtu=1500
      printf '[{"mtu":%s}]\\n' "$mtu" ;;
    '-json link show dev br-services') printf '[{"mtu":%s}]\\n' "$BRIDGE_MTU" ;;
    '-json link show dev br-int') printf '[{"mtu":%s}]\\n' "$OVERLAY_MTU" ;;
    'netns list')
      if [[ "$MODE" == cleanup-failure ]]; then echo 'bdrext (id: 42)'; fi ;;
    'netns del bdrext') return 1 ;;
    'netns add bdrext'|'link add bdrpub0 type veth peer name bdrpub0p'|'link set bdrpub0 up'|\\
    'link set bdrpub0p netns bdrext'|'-n bdrext link set lo up'|'-n bdrext link set bdrpub0p up'|\\
    '-n bdrext addr add 192.0.2.250/24 dev bdrpub0p'|'link set bdrsvc0 up'|'-n bdrext link set bdrsvc0p up'|\\
    '-n bdrext addr add 203.0.112.250/22 dev bdrsvc0p'|'addr replace 203.0.112.249/22 dev br-services') ;;
    'link add bdrsvc0 '*)
      echo "$*"
      [[ "$MODE" != create-failure ]] ;;
    *) echo "Unexpected ip call: $*" >&2; return 1 ;;
  esac
}
kubectl() {
  case "$*" in
    'get subnets.fabric.cloudyfolks.io provider-services -o json')
      printf '{"spec":{"excludeIps":["%s","%s"]}}\\n' "$e2e_services_host_exclusion" "$e2e_database_vip_exclusion" ;;
    'apply -f -') cat >/dev/null ;;
  esac
}
database_setting() { if [ "$1" = database.enabled ]; then echo "$*"; fi; }
wait_condition() { :; }
wait_not_empty() { :; }
if [[ "$MODE" == cleanup-failure ]]; then
  state_write netns bdrext
  state_write veth bdrpub0
  state_write services-mtu 1800
fi
provider_underlay_up node-uplink
if [[ "$MODE" == missing-receipt ]]; then
  state_clear services-mtu
fi
database_prepare
"""
        for mode, hosted, bridge_mtu, overlay_mtu, error in (
            ("normal", "", 1500, 1700, ""),
            ("normal", "1", 1800, 1700, ""),
            ("bridge-mismatch", "1", 1500, 1700, "br-services MTU: want '1800', got '1500'"),
            ("host-link-mismatch", "1", 1800, 1700, "bdrsvc0 MTU: want '1800', got '1500'"),
            ("peer-link-mismatch", "1", 1800, 1700, "bdrsvc0p MTU: want '1800', got '1500'"),
            ("overlay-mismatch", "1", 1800, 1900, "Hosted services MTU 1800 is lower than br-int MTU 1900"),
            ("missing-receipt", "1", 1800, 1700, "Missing or invalid hosted services MTU receipt"),
            ("create-failure", "1", 1800, 1700, ""),
            ("cleanup-failure", "1", 1800, 1700, "Could not remove owned fixture namespace bdrext"),
        ):
            with self.subTest(mode=mode, hosted=hosted), tempfile.TemporaryDirectory() as state:
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, E2E_HOSTED_TENANT=hosted, MODE=mode, BRIDGE_MTU=str(bridge_mtu),
                             OVERLAY_MTU=str(overlay_mtu),
                             E2E_STATE_DIR=state, E2E_DATABASE_VIP_RANGE="203.0.113.128/26"),
                    capture_output=True, timeout=10,
                )
                mtu_option = " mtu 1800" if hosted else ""
                changes = [f"link add bdrsvc0{mtu_option} type veth peer name bdrsvc0p{mtu_option} netns bdrext"]
                self.assertEqual(result.returncode, int(bool(error) or mode == "create-failure"), result.stderr)
                if error:
                    self.assertIn(error, result.stderr)
                self.assertNotIn("Unexpected ip call", result.stderr)
                if mode == "cleanup-failure":
                    changes = []
                    self.assertEqual([p.name for p in sorted(Path(state).iterdir())], ["netns", "services-mtu", "veth"])
                elif mode == "create-failure":
                    self.assertFalse((Path(state) / "services-mtu").exists())
                elif not error:
                    if hosted:
                        changes.append("Hosted MTUs: br-services=1800 bdrsvc0=1800 bdrsvc0p=1800 br-int=1700")
                    changes.append("database.enabled true")
                self.assertEqual(result.stdout.splitlines(), changes)

    def test_hosted_cleanup_keeps_link_custody_on_inventory_failure(self):
        script = """
source hack/e2e/lib.sh
state_write netns bdrext
state_write services-veth bdrsvc0
state_write services-mtu 9001
ip() {
  case "$*" in
    'netns del bdrext') ;;
    '-o link show')
      [[ "$MODE" != unreadable ]] || return 1
      if [[ "$MODE" == link-remains ]]; then echo '19: bdrsvc0@if20: <BROADCAST,UP>'; fi ;;
    'link del bdrsvc0')
      echo "$*"
      [[ "$MODE" == open-reference ]] ;;
    *) echo "Unexpected ip call: $*" >&2; return 1 ;;
  esac
}
osd_loop_remove() { echo osd-cleanup; }
e2e_cleanup
"""
        for mode in ("open-reference", "removed-with-namespace", "unreadable", "link-remains"):
            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as state:
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, MODE=mode, E2E_STATE_DIR=state), capture_output=True, timeout=10,
                )
                self.assertEqual(result.stderr, "Could not remove owned fixture link bdrsvc0\n" if mode == "link-remains" else "")
                self.assertEqual(result.stdout.splitlines(), ["link del bdrsvc0", "osd-cleanup"])
                if mode in ("unreadable", "link-remains"):
                    self.assertEqual(result.returncode, 1)
                    self.assertEqual(sorted(p.name for p in Path(state).iterdir()), ["netns", "services-mtu", "services-veth"])
                else:
                    self.assertEqual(result.returncode, 0)
                    self.assertEqual(list(Path(state).iterdir()), [])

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
export -f timeout wget nc
kubectl() {
  case "$*" in
    '-n acme-web apply -f -') cat >/dev/null ;;
    '--request-timeout=5s -n acme-web get database orders '*) echo 12345678-1234-1234-1234-123456789abc ;;
    '--request-timeout=5s -n bedrock-dbaas get service db-12345678-1234-1234-1234-123456789abc-vip '*kube-vip*loadbalancerIPs*) echo "$GATE_VIP" ;;
    '--request-timeout=5s -n acme-web get pods -l app.kubernetes.io/instance=db-12345678-1234-1234-1234-123456789abc,app.kubernetes.io/component=endpoint '*) echo pod/orders-endpoint-one ;;
    '--request-timeout=5s -n acme-web logs pod/orders-endpoint-one '*--timestamps)
      echo '2026-11-30T10:49:26.7164824Z reason: Layer4 timeout, private-data' ;;
    '--request-timeout=14s -n acme-web exec pod/orders-endpoint-one '*)
      bash -c "${@: -3:1}" "${@: -2}" ;;
    *) return 1 ;;
  esac
}
database_create
"""
        for vip, tcp, pg_reply, observed in (
            ("203.0.113.129", "connected", "N", "N"),
            ("203.0.113.129", "connected", "E", "unexpected-response"),
            ("", "no-vip", "", "no-response"),
        ):
            with self.subTest(vip=vip, pg_reply=pg_reply):
                result = subprocess.run(
                    ["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, text=True,
                    env=dict(os.environ, GATE_VIP=vip, PG_REPLY=pg_reply), capture_output=True, timeout=10,
                )
                self.assertEqual(result.returncode, 1, result.stderr)
                self.assertIn("2026-11-30T10:49:26.7164824Z reason: Layer4 timeout\n", result.stdout)
                self.assertNotIn("private-data", result.stdout)
                self.assertIn("healthz=200\nreadyz=503\n", result.stdout)
                self.assertIn(f"endpoint_sslrequest={observed}\ngate_tcp={tcp}\n", result.stdout)
