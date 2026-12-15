"""The lean release lists no upgrade source, so its gate has no forward smoke.

`e2e-upgrade-exact.md` upgrades the published v0.5.0 in place. It can pass
only for a target that lists v0.5.0 in `upgradeFrom`. The lean release has
`upgradeFrom: []`, so the fresh-only core smoke is its gate.
"""

import re
import shutil
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import patch

import release_core_evidence as core
from release_core_evidence import check_fresh_bundle
from release_grouped_smoke import CHECKS
from test_release_smoke_forward import TARGET_VERSION, binding_for, forward, make_bundle

COMPONENTS = Path(__file__).resolve().parent.parent / "release" / "components.yaml"


def release_upgrade_sources():
    """Read the top-level upgradeFrom list of release/components.yaml."""
    lines = [line for line in COMPONENTS.read_text().splitlines() if line.startswith("upgradeFrom:")]
    if len(lines) != 1:
        raise ValueError("release/components.yaml must have one top-level upgradeFrom")
    match = re.fullmatch(r"upgradeFrom:\s*\[([^\]]*)\]\s*(#.*)?", lines[0])
    if match is None:
        raise ValueError("release/components.yaml must write upgradeFrom as a flow list")
    return [item.strip().strip("\"'") for item in match[1].split(",") if item.strip()]


class LeanGateTest(unittest.TestCase):
    def test_the_release_lists_no_upgrade_source(self):
        self.assertEqual(release_upgrade_sources(), [])

    def test_the_core_gate_runs_no_forward_check(self):
        self.assertEqual(core.CORE_PROFILE, "fresh-install-only")
        self.assertNotIn("forward", core.CORE_STAGE_CHECKS)
        forward_only = set(CHECKS["forward"]) - {"release_identity"}
        for stage, checks in core.CORE_STAGE_CHECKS.items():
            with self.subTest(stage=stage):
                self.assertFalse(forward_only & set(checks))

    @unittest.skipUnless(shutil.which("zstd"), "requires zstd for a packed bundle fixture")
    def test_the_exact_forward_smoke_cannot_qualify_the_release(self):
        with TemporaryDirectory() as temp, patch.object(forward, "yaml_mapping", forward.json_mapping):
            root = Path(temp).resolve()
            name, binary, digest, sums, products = make_bundle(
                root, TARGET_VERSION, forward.TARGET_K0S, target=True, upgrade_sources=release_upgrade_sources(),
            )
            binding = binding_for(products, digest, sums)
            check_fresh_bundle(root / name, expected_binding=binding)
            metadata, _ = forward.bundle_metadata(root / name, digest)
            with self.assertRaisesRegex(ValueError, "admit the published upgrade"):
                forward.release_identity(metadata, TARGET_VERSION, forward.TARGET_K0S, binary, target=binding)
            bundle, release = metadata
            listed = (bundle, {**release, "upgradeFrom": [forward.SOURCE_VERSION]})
            forward.release_identity(listed, TARGET_VERSION, forward.TARGET_K0S, binary, target=binding)


if __name__ == "__main__":
    unittest.main()
