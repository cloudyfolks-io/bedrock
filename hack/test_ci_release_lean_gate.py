"""The lean release is a fresh install only, so its gate has no forward smoke."""

import unittest

import release_core_evidence as core
from release_grouped_smoke import CHECKS


class LeanGateTest(unittest.TestCase):
    def test_the_core_gate_runs_no_forward_check(self):
        self.assertEqual(core.CORE_PROFILE, "fresh-install-only")
        self.assertNotIn("forward", core.CORE_STAGE_CHECKS)
        forward_only = set(CHECKS["forward"]) - {"release_identity"}
        for stage, checks in core.CORE_STAGE_CHECKS.items():
            with self.subTest(stage=stage):
                self.assertFalse(forward_only & set(checks))


if __name__ == "__main__":
    unittest.main()
