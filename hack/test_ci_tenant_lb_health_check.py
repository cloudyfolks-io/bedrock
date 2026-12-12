import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

CONTAINER = Path(__file__).resolve().parent / "e2e" / "tenant" / "container.sh"


def default_health_check(kubectl_body):
    with tempfile.TemporaryDirectory() as tmp:
        kubectl = Path(tmp) / "kubectl"
        kubectl.write_text("#!/bin/sh\n" + kubectl_body + "\n")
        kubectl.chmod(kubectl.stat().st_mode | stat.S_IXUSR)
        env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}")
        done = subprocess.run(["bash", "-c", 'source "$1"; lb_default_health_check', "bash", str(CONTAINER)],
                              env=env, capture_output=True, text=True, check=True)
        return done.stdout.strip()


class TenantLoadBalancerHealthCheckTest(unittest.TestCase):
    def test_a_new_cluster_checks_an_omitted_tcp_listener(self):
        self.assertEqual(default_health_check("echo -n true"), "true")

    def test_a_cluster_without_the_setting_keeps_the_check_off(self):
        self.assertEqual(default_health_check("echo 'NotFound' >&2; exit 1"), "false")

    def test_the_companion_assertion_follows_the_setting(self):
        harness = CONTAINER.read_text()
        self.assertIn('expect_equal "$(lb_default_health_check)"', harness)
        self.assertNotIn("expect_equal false \"$(fabric_by_label switch-lb-rules", harness)

    def test_the_probe_vip_is_expected_only_with_health_checks(self):
        harness = CONTAINER.read_text()
        check = harness[harness.index("container_lb_probe_vip_check() {"):]
        check = check[:check.index("\n}\n")]
        self.assertIn('if [ "$(lb_default_health_check)" = true ]', check)
        self.assertIn("probe-vip-users", check)
        self.assertIn('wait_gone 10 vips.fabric.cloudyfolks.io "$subnet"', check)
        scale = harness[harness.index("container_scale_to_zero() {"):]
        scale = scale[:scale.index("\n}\n")]
        self.assertIn("wait_gone 120 vips.fabric.cloudyfolks.io", scale)


if __name__ == "__main__":
    unittest.main()
