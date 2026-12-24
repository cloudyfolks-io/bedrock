import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


class ServicesFixtureTest(unittest.TestCase):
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
