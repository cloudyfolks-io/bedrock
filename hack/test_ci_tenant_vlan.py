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


if __name__ == "__main__":
    unittest.main()
