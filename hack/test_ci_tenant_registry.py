import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
# run_e2e_tenant of local-ci.sh with every build step and the VM faked.
LOCAL_CI = r"""
eval "$(sed -n '/^run_e2e_tenant() {$/,/^}$/p' "$LOCAL_CI_SH")"
build_offline_release() { :; }
vm_up() { :; }
vm_down() { :; }
emulation_flag() { echo false; }
rm() { :; }
go() { printf 'go %s %s %s\n' "${GOOS:-}" "${GOARCH:-}" "$*" >>"$CALLS"; }
in_vm() { printf 'vm %s %s\n' "$1" "$2" >>"$CALLS"; }
arch=arm64
port=5001
run_e2e_tenant
"""


class TenantRegistryTest(unittest.TestCase):
    def test_local_ci_gives_the_vm_a_crane_of_its_architecture(self):
        with tempfile.TemporaryDirectory() as directory:
            calls, hack = Path(directory, "calls"), Path(directory, "hack")
            hack.mkdir()
            for name in ("e2e-release-config.sh", "e2e-tenant-images.sh"):
                (hack / name).write_text("#!/bin/sh\n")
                (hack / name).chmod(0o755)
            subprocess.run(
                ["bash", "-euo", "pipefail", "-c", LOCAL_CI], cwd=directory, text=True, check=True,
                env=dict(os.environ, CALLS=str(calls), LOCAL_CI_SH=str(ROOT / "hack/local-ci.sh")),
                capture_output=True, timeout=10,
            )
            lines = calls.read_text().splitlines()
        self.assertIn(
            "go linux arm64 build -o dist/e2e-crane github.com/google/go-containerregistry/cmd/crane", lines)
        suite = [line for line in lines if line.endswith(" hack/e2e-tenant.sh")]
        self.assertEqual(len(suite), 1)
        self.assertIn(" CRANE=dist/e2e-crane ", suite[0])

    def test_the_mirror_step_moves_the_offline_block_aside_and_back(self):
        steps = (ROOT / "hack/e2e/tenant/registry.sh").read_text()
        step = steps[steps.index("\nregistry_mirror_pull() {"):]
        order = ["registry_mirror_is_held", 'test ! -e "$hosts_file"\n    restore_record registry/default-block',
                 'mv -T "$registry_default_block"', 'retry_until 300 test -f "$hosts_file"',
                 "delete registrymirror e2e", "restore_run registry/default-block"]
        self.assertEqual(sorted(order, key=step.index), order)
        with tempfile.TemporaryDirectory() as directory:
            block, saved = Path(directory, "certs.d/_default"), Path(directory, "data/certs-default")
            saved.mkdir(parents=True)
            block.parent.mkdir()
            (saved / "hosts.toml").write_text("x")
            script = ("source hack/e2e/lib.sh; source hack/e2e/tenant/registry.sh\n"
                      f"mv() {{ [ \"$1\" = -T ] && shift; command mv \"$@\"; }}; registry_default_block={block}\n"
                      "registry_default_block_restore; registry_default_block_restore")
            subprocess.run(["bash", "-euo", "pipefail", "-c", script], cwd=ROOT, check=True,
                           env=dict(os.environ, E2E_DATA_DIR=str(saved.parent), workdir=directory, cache=directory))
            self.assertEqual((block / "hosts.toml").read_text(), "x")
            self.assertFalse(saved.exists())

    def test_suite_stops_before_the_first_step_without_crane(self):
        with tempfile.TemporaryDirectory() as directory:
            password, calls = Path(directory, "password"), Path(directory, "calls")
            password.write_text("x\n")
            for tool, body in (("kubectl", 'echo "$*" >>"$CALLS"\nexit 1\n'), ("jq", "exit 0\n")):
                path = Path(directory, tool)
                path.write_text("#!/bin/sh\n" + body)
                path.chmod(0o755)
            result = subprocess.run(
                ["bash", "hack/e2e-tenant.sh"], cwd=ROOT, text=True, capture_output=True, timeout=30,
                env=dict(os.environ, PATH=f"{directory}:/usr/bin:/bin", CALLS=str(calls),
                         ADMIN_PASSWORD_FILE=str(password), E2E_TEST="/bin/sh", E2E_ONLY="registry_enable",
                         CRANE=str(Path(directory, "no-crane"))),
            )
            log = calls.read_text() if calls.exists() else ""
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("crane is required", result.stderr)
        self.assertNotIn("get cluster.platform.cloudyfolks.io cluster", log)


if __name__ == "__main__":
    unittest.main()
