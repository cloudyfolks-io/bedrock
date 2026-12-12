import subprocess
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]
RESTORE = REPO / "hack" / "e2e" / "multinode" / "restore.sh"


def listing(vmis: dict, boots: dict) -> str:
    """Run vm_listing with kubectl and the guest helpers stubbed."""
    stubs = "\n".join(
        [
            "set -euo pipefail",
            "NS=acme-web",
            f"declare -A uids=({' '.join(f'[{k}]={v}' for k, v in vmis.items())})",
            f"declare -A boots=({' '.join(f'[{k}]={v}' for k, v in boots.items())})",
            'kubectl() { local name=${@: -3:1}; [ -n "${uids[$name]:-}" ] || return 1; echo "${uids[$name]}"; }',
            'vm_node() { echo "node-$2"; }',
            'guest_boot() { echo "${boots[$2]:-}"; }',
            f'. "{RESTORE}"',
            "vm_listing",
            'listing_complete && echo complete || echo incomplete',
        ]
    )
    return subprocess.run(["bash", "-c", stubs], check=True, capture_output=True, text=True).stdout


class VMListingTest(unittest.TestCase):
    def test_a_guest_without_a_new_boot_line_is_listed_by_its_vmi(self):
        # After a restart cirros prints no boot line, the user-data ran on the first boot only.
        out = listing({"lab-rs-1": "uid-1", "lab-rs-2": "uid-2b", "lab-rs-3": "uid-3b"}, {"lab-rs-1": "boot-1"})
        self.assertIn("lab-rs-1 node-lab-rs-1 uid-1/boot-1\n", out)
        self.assertIn("lab-rs-2 node-lab-rs-2 uid-2b/\n", out)
        self.assertTrue(out.endswith("complete\n") and not out.endswith("incomplete\n"), out)

    def test_a_missing_vmi_and_boot_line_keeps_the_listing_incomplete(self):
        out = listing({"lab-rs-1": "uid-1", "lab-rs-2": "uid-2"}, {"lab-rs-1": "boot-1", "lab-rs-2": "boot-2"})
        self.assertTrue(out.endswith("incomplete\n"), out)

    def test_a_new_vmi_differs_from_the_listing_before_the_restore(self):
        before = listing({"lab-rs-1": "uid-1", "lab-rs-2": "uid-2", "lab-rs-3": "uid-3"}, {"lab-rs-1": "b1", "lab-rs-2": "b2", "lab-rs-3": "b3"})
        after = listing({"lab-rs-1": "uid-1", "lab-rs-2": "uid-2b", "lab-rs-3": "uid-3"}, {"lab-rs-1": "b1", "lab-rs-3": "b3"})
        fields = lambda out: {line.split()[0]: line.split()[2] for line in out.splitlines() if len(line.split()) == 3}
        b, a = fields(before), fields(after)
        self.assertEqual(b["lab-rs-1"], a["lab-rs-1"])
        self.assertEqual(b["lab-rs-3"], a["lab-rs-3"])
        self.assertNotEqual(b["lab-rs-2"], a["lab-rs-2"])


if __name__ == "__main__":
    unittest.main()
