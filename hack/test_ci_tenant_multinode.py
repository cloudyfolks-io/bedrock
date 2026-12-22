"""The tenant suite runs on a cluster of any size and on multi-NIC hosts."""

import json
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# e2e-0 of the three-node lab: the default route on enp1s0 (10.0.0.0/24), the
# management network on the VXLAN mgmt0 (172.31.250.0/24) with the VIP as /32.
LAB_ADDRESSES = [
    {"ifname": "lo", "addr_info": [{"family": "inet", "local": "127.0.0.1", "prefixlen": 8}]},
    {"ifname": "enp1s0", "addr_info": [{"family": "inet", "local": "10.0.0.11", "prefixlen": 24}]},
    {"ifname": "mgmt0", "addr_info": [
        {"family": "inet", "local": "172.31.250.11", "prefixlen": 24},
        {"family": "inet", "local": "172.31.250.250", "prefixlen": 32},
    ]},
]
LAB_ROUTES = [{"dst": "default", "gateway": "10.0.0.1", "dev": "enp1s0"}]


def run(body: str, cluster: dict, nodes=("e2e-0", "e2e-1", "e2e-2"), ready=3) -> subprocess.CompletedProcess:
    pods = {"items": [
        {"metadata": {"name": f"fabric-frr-{n}"}, "spec": {"nodeName": n}, "status": {"phase": "Running"}} for n in nodes
    ]}
    script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/network.sh
sleep() {{ SECONDS=$((SECONDS + 301)); }}
hostname() {{ echo E2E-0; }}
ip() {{
  case "$*" in
    '-json -4 addr show') echo '{json.dumps(LAB_ADDRESSES)}' ;;
    '-json route show default') echo '{json.dumps(LAB_ROUTES)}' ;;
    *) echo "unexpected ip $*" >&2; return 1 ;;
  esac
}}
kubectl() {{
  case "$*" in
    'get cluster.platform.cloudyfolks.io cluster -o jsonpath={{.spec.managementCIDR}}') echo -n '{cluster.get("managementCIDR", "")}' ;;
    'get cluster.platform.cloudyfolks.io cluster -o jsonpath={{.spec.api.vip}}') echo -n '{cluster.get("vip", "")}' ;;
    *'external-gw}}'*) echo -n true ;;
    'get nodes -l fabric.cloudyfolks.io/external-gw=true -o jsonpath='*) printf '%s\\n' {' '.join(nodes)} ;;
    '-n kube-system get daemonset fabric-frr -o jsonpath={{.status.numberReady}}') echo -n {ready} ;;
    '-n kube-system get pods -o json') echo '{json.dumps(pods)}' ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}}
{body}
"""
    return subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60)


class ManagementNetworkTest(unittest.TestCase):
    def test_the_cidr_of_the_cluster_wins_over_the_default_route(self):
        out = run("host_management_cidr; host_management_address", {"managementCIDR": "172.31.250.0/24"})
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.split(), ["172.31.250.0/24", "172.31.250.11"])

    def test_without_a_cidr_the_interface_of_the_vip_is_the_management_network(self):
        out = run("host_management_cidr; host_management_address", {"vip": "172.31.250.250"})
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.split(), ["172.31.250.0/24", "172.31.250.11"])

    def test_a_single_nic_host_falls_back_to_the_default_route(self):
        out = run("host_management_cidr", {})
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.split(), ["10.0.0.0/24"])

    def test_a_host_without_an_address_in_the_cidr_fails(self):
        out = run("host_management_address", {"managementCIDR": "192.0.2.0/24"})
        self.assertNotEqual(out.returncode, 0)
        self.assertIn("no IPv4 address of this host", out.stderr)


class FRRAgentTest(unittest.TestCase):
    def test_three_gateway_nodes_want_three_ready_pods(self):
        out = run("network_frr_agent; echo PASS", {})
        self.assertIn("PASS", out.stdout, out.stderr)

    def test_one_gateway_node_wants_one_ready_pod(self):
        out = run("network_frr_agent; echo PASS", {}, nodes=("e2e-0",), ready=1)
        self.assertIn("PASS", out.stdout, out.stderr)

    def test_a_missing_pod_on_a_gateway_node_fails(self):
        out = run("network_frr_agent; echo PASS", {}, ready=2)
        self.assertNotIn("PASS", out.stdout)
        self.assertIn("want '3'", out.stderr)


class HostGuardManagementTest(unittest.TestCase):
    """TenantLegsGuarded counts every Host, so the guard enables management on all of them."""

    def run_guard(self, hosts, applied):
        script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/network.sh
sleep() {{ SECONDS=$((SECONDS + 301)); }}
hostname() {{ echo E2E-0; }}
condition_status() {{
  case " {' '.join(applied)} " in *" $2 "*) echo True ;; *) echo False ;; esac
}}
kubectl() {{
  case "$*" in
    'get hosts -o jsonpath='*) printf '%s\\n' {' '.join(hosts)} ;;
    'patch host '*' --type merge -p {{"spec":{{"management":{{"enabled":true}}}}}}') echo "patched $3" ;;
    *' get host '*) echo '[]' ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}}
enable_management_on_every_host
echo PASS
"""
        return subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60)

    def test_three_hosts_get_management(self):
        nodes = ("e2e-0", "e2e-1", "e2e-2")
        out = self.run_guard(nodes, nodes)
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual([line for line in out.stdout.splitlines() if line.startswith("patched")],
                         [f"patched {n}" for n in nodes])
        self.assertIn("PASS", out.stdout)

    def test_a_single_host_still_works(self):
        out = self.run_guard(("e2e-0",), ("e2e-0",))
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertIn("patched e2e-0", out.stdout)

    def test_a_host_without_the_guard_fails(self):
        out = self.run_guard(("e2e-0", "e2e-1", "e2e-2"), ("e2e-0", "e2e-2"))
        self.assertNotIn("PASS", out.stdout)
        self.assertIn("ManagementApplied of host/e2e-1", out.stderr)

    def test_the_step_no_longer_enables_only_the_local_host(self):
        checks = (ROOT / "hack/e2e/tenant/network.sh").read_text().split("host_guard_checks() {", 1)[1].split("\n}\n", 1)[0]
        self.assertIn("enable_management_on_every_host", checks)
        self.assertNotIn("host_node_name", checks)


if __name__ == "__main__":
    unittest.main()


class OVNNorthboundLeaderTest(unittest.TestCase):
    """ovn-nbctl answers only on the leader of the Raft Northbound database.

    On three hosts an exec into deployment/ovn-central lands on a follower two
    times in three, and ovn-nbctl fails there with "database connection
    failed" (round 7: network_elastic_ip failed on its nat row check).
    """

    def run_nbctl(self, leaders, body="ovn_nbctl lr-nat-list acme"):
        # leaders: the pod each lookup of the label ovn-nb-leader=true returns
        # ('' for none); only the last of them answers.
        script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/network.sh
sleep() {{ :; }}
leaders=({' '.join(repr(l) for l in leaders)})
lookups=$(mktemp)
trap 'rm -f "$lookups"' EXIT
answers={leaders[-1]!r}
kubectl() {{
  case "$*" in
    '--request-timeout=8s -n kube-system get pods -l app=ovn-central,ovn-nb-leader=true -o jsonpath={{.items[0].metadata.name}}')
      # a file: the lookup runs in a command substitution
      n=$(wc -c <"$lookups"); echo -n . >>"$lookups"; echo -n "${{leaders[$n]:-${{leaders[-1]}}}}" ;;
    "--request-timeout=8s -n kube-system exec $answers -c ovn-central -- ovn-nbctl "*)
      [ -n "$answers" ] || return 1; echo "TRANSLATED_ROWS of ${{*: -1}}" ;;
    *'exec '*'ovn-nbctl'*)
      echo 'ovn-nbctl: unix:/var/run/ovn/ovnnb_db.sock: database connection failed ()' >&2; return 1 ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}}
{body}
"""
        return subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60)

    def test_the_leader_answers(self):
        out = self.run_nbctl(["ovn-central-leader"])
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.strip(), "TRANSLATED_ROWS of acme")

    def test_a_leader_change_between_lookup_and_exec_is_tried_again(self):
        out = self.run_nbctl(["ovn-central-old", "ovn-central-new"])
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(out.stdout.strip(), "TRANSLATED_ROWS of acme")

    def test_no_leader_fails(self):
        out = self.run_nbctl([""])
        self.assertNotEqual(out.returncode, 0)
        self.assertIn("no answer from the leader of the OVN Northbound database", out.stderr)

    def test_no_step_execs_into_any_replica(self):
        for path in ("hack/e2e-tenant.sh", "hack/e2e/tenant/network.sh",
                     "hack/e2e/tenant/container.sh", "hack/e2e/tenant/database-import.sh"):
            text = (ROOT / path).read_text()
            self.assertNotIn("exec deployment/ovn-central -- ovn-nbctl", text, path)
