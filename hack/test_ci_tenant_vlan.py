"""The tenant suite runs on a tagged provider network (the simulated switch fabric, hack/lab/simnet)."""

import json
import os
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def run(body: str, **env) -> subprocess.CompletedProcess:
    script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/network.sh
{body}
"""
    return subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60,
                          env={**os.environ, **env})


NFT_TABLE = 'table inet bedrock_legs {\n  set legs { type ifname; elements = { "%s", "%s" } }\n}'


class GuardLegsTest(unittest.TestCase):
    def test_the_flat_lab_keeps_the_provider_bridges(self):
        out = run('echo "$guard_leg_interface"; echo "$guard_legs"')
        self.assertEqual(out.returncode, 0, out.stderr)
        iface, legs = out.stdout.splitlines()
        self.assertEqual(iface, "br-public")
        self.assertEqual(json.loads(legs), [{"interface": "br-public"}, {"interface": "br-services"}])

    def test_a_tagged_provider_network_guards_the_vlan_interfaces(self):
        out = run('echo "$guard_leg_interface"; echo "$guard_legs"',
                  E2E_GUARD_LEG_INTERFACE="br-public.100", E2E_GUARD_SERVICES_LEG_INTERFACE="br-public.200")
        self.assertEqual(out.returncode, 0, out.stderr)
        iface, legs = out.stdout.splitlines()
        self.assertEqual(iface, "br-public.100")
        self.assertEqual(json.loads(legs), [{"interface": "br-public.100"}, {"interface": "br-public.200"}])

    def test_the_transit_leg_of_bgp_mode_keeps_the_bgp_peers_allowed(self):
        out = run('echo "$guard_legs"; echo "$guard_leg_address $guard_leg_gateway"',
                  E2E_GUARD_LEG_INTERFACE="br-public.30", E2E_GUARD_SERVICES_LEG_INTERFACE="br-public.200",
                  E2E_GUARD_LEG_ALLOW_SOURCES="100.65.0.2/32,100.65.0.3/32",
                  E2E_GUARD_LEG_ADDRESS="100.65.0.249", E2E_GUARD_LEG_GATEWAY="100.65.0.2")
        self.assertEqual(out.returncode, 0, out.stderr)
        legs, addresses = out.stdout.splitlines()
        self.assertEqual(json.loads(legs), [
            {"interface": "br-public.30", "allowSources": ["100.65.0.2/32", "100.65.0.3/32"]},
            {"interface": "br-public.200"}])
        self.assertEqual(addresses, "100.65.0.249 100.65.0.2")

    def test_the_legs_table_check_looks_for_the_configured_interfaces(self):
        env = dict(E2E_GUARD_LEG_INTERFACE="br-public.100", E2E_GUARD_SERVICES_LEG_INTERFACE="br-public.200")
        ok = run("nft() { printf '%s\\n' '" + NFT_TABLE % ("br-public.100", "br-public.200") + "'; }; legs_table_lists_interfaces", **env)
        self.assertEqual(ok.returncode, 0, ok.stderr)
        flat = run("nft() { printf '%s\\n' '" + NFT_TABLE % ("br-public", "br-services") + "'; }; legs_table_lists_interfaces", **env)
        self.assertNotEqual(flat.returncode, 0, "the flat lab's bridges are not the configured legs")


class ProviderVlanTest(unittest.TestCase):
    def vlan_check(self, vlan_id, **env):
        body = f"""
underlay_is_ready() {{ :; }}
wait_jsonpath() {{ :; }}
kubectl() {{ case "$*" in *'vlans.fabric.cloudyfolks.io public'*) echo -n {vlan_id} ;; *) return 7 ;; esac; }}
network_underlay
"""
        return run(body, **env)

    def test_the_flat_lab_expects_an_untagged_provider_network(self):
        out = self.vlan_check(100)
        self.assertIn("vlan id", out.stderr)

    def test_the_vlan_id_of_a_tagged_provider_network_is_accepted(self):
        out = self.vlan_check(100, E2E_PROVIDER_VLAN="100")
        # The vlan check passes; the next check (the provider subnet) is not stubbed and fails.
        self.assertNotIn("vlan id", out.stderr)
        self.assertIn("provider subnet", out.stderr)


class BgpModeTest(unittest.TestCase):
    """In bgp mode the tenant pool is an overlay subnet and the router ports are on the transit Vlan."""

    def underlay(self, **env):
        body = """
underlay_is_ready() { :; }
wait_jsonpath() { :; }
kubectl() {
  case "$*" in
    *'vlans.fabric.cloudyfolks.io transit'*) echo -n 30 ;;
    *'vlans.fabric.cloudyfolks.io public'*) return 1 ;;
    *'subnets.fabric.cloudyfolks.io provider-public'*'cidrBlock'*) echo -n '192.0.2.0/24 ' ;;
    *'bgp-confs'*) echo -n bedrock ;;
    *) return 7 ;;
  esac
}
network_underlay
"""
        return run(body, **env)

    def test_bgp_mode_checks_the_transit_vlan_and_the_overlay_pool(self):
        out = self.underlay(E2E_EIP_MODE="bgp")
        for check in ("transit vlan id", "provider subnet", "bgp conf"):
            self.assertNotIn(check, out.stderr)
        # The next check (the default network) is not stubbed and fails.
        self.assertIn("default network is external", out.stderr)

    def test_l2_mode_still_wants_the_public_vlan(self):
        out = self.underlay()
        self.assertIn("vlan id", out.stderr)

    def test_the_router_ports_are_on_the_transit_subnet_in_bgp_mode(self):
        self.assertEqual(run("router_port_subnet").stdout.strip(), "provider-public")
        self.assertEqual(run("router_port_subnet", E2E_EIP_MODE="bgp").stdout.strip(), "provider-transit")

    def test_the_external_peer_routes_an_elastic_ip_through_the_tor_only_in_bgp_mode(self):
        body = 'ip() { echo "ip $*"; }; provider_peer_route 192.0.2.7; provider_peer_route 192.0.2.7 del'
        self.assertEqual(run(body).stdout, "")
        out = run(body, E2E_EIP_MODE="bgp").stdout.splitlines()
        self.assertEqual(out, ["ip -n bdrext route replace 192.0.2.7/32 via 192.0.2.1 dev bdrpub0p",
                               "ip -n bdrext route del 192.0.2.7/32"])


    def test_the_guard_host_routes_its_replies_through_the_tor_only_in_bgp_mode(self):
        body = 'ip() { echo "ip $*"; }; provider_host_route 192.0.2.9 br-public.100; provider_host_route 192.0.2.9 br-public.100 del'
        self.assertEqual(run(body).stdout, "")
        out = run(body, E2E_EIP_MODE="bgp").stdout.splitlines()
        self.assertEqual(out, ["ip route replace 192.0.2.9/32 via 192.0.2.1 dev br-public.100 onlink",
                               "ip route del 192.0.2.9/32 dev br-public.100"])


if __name__ == "__main__":
    unittest.main()
