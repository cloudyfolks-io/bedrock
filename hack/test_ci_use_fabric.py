import os
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path


HACK = Path(__file__).resolve().parent
OLD_DIGEST = "sha256:" + "1" * 64
NEW_DIGEST = "sha256:" + "2" * 64
VALUES = f"""global:
  registry:
    address: ghcr.io/cloudyfolks-io
  images:
    fabric:
      repository: fabric
      tag: v1.2.9@{OLD_DIGEST}
features:
  enableOvnLbSvc: true
"""
COMPONENTS = """components:
  - name: kube-vip
    version: v1.0.0
  - name: fabric
    order: 20
    chart: charts/fabric
    version: 1.2.9
    namespace: kube-system
  - name: coredns
    version: 1.13.2
"""


PATCH = """--- a/charts/fabric/templates/rules.yaml
+++ b/charts/fabric/templates/rules.yaml
@@ -1 +1,2 @@
 alert: Down
+runbook_url: here
"""


def write(root, name, text):
    path = root / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)


def git(cwd, *args):
    env = {**os.environ, "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.invalid",
           "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.invalid"}
    return subprocess.run(["git", "-c", "commit.gpgsign=false", *args], cwd=cwd, env=env, check=True,
                          capture_output=True, text=True).stdout.strip()


class UseFabricTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.fabric, self.bedrock = root / "fabric", root / "bedrock"
        # The release that the tree pins before the pairing.
        write(self.fabric, "charts/fabric/templates/old.yaml", "old\n")
        write(self.fabric, "charts/fabric/templates/rules.yaml", "alert: Down\n")
        git(self.fabric, "init", "-q")
        git(self.fabric, "add", "-A")
        git(self.fabric, "commit", "-qm", "release")
        git(self.fabric, "tag", "-am", "v1.2.9", "v1.2.9")
        (self.fabric / "charts/fabric/templates/old.yaml").unlink()
        write(self.fabric, "charts/fabric/Chart.yaml", "name: fabric\nversion: 1.3.0\nappVersion: v1.3.0\n")
        write(self.fabric, "charts/fabric/templates/new.yaml", "new\n")
        git(self.fabric, "add", "-A")
        git(self.fabric, "commit", "-qm", "chart")
        self.sha = git(self.fabric, "rev-parse", "HEAD")
        # The chart must come from the commit, not from the newest state of the repository.
        write(self.fabric, "charts/fabric/templates/later.yaml", "later\n")
        git(self.fabric, "add", "-A")
        git(self.fabric, "commit", "-qm", "later")

        write(self.bedrock, "hack/use-fabric.sh", (HACK / "use-fabric.sh").read_text())
        write(self.bedrock, "hack/fabric-chart.patch", PATCH)
        write(self.bedrock, "release/values/fabric.yaml", VALUES)
        write(self.bedrock, "release/components.yaml", COMPONENTS)
        write(self.bedrock, "charts/fabric/templates/old.yaml", "old\n")
        write(self.bedrock, "charts/fabric/templates/rules.yaml", "alert: Down\nrunbook_url: here\n")
        self.crane = root / "crane"
        write(root, "crane", textwrap.dedent(f"""\
            #!/bin/sh
            [ "$1 $2" = "digest ghcr.io/cloudyfolks-io/fabric:dev-{self.sha}" ] || {{ echo "MANIFEST_UNKNOWN $2" >&2; exit 1; }}
            echo {NEW_DIGEST}
        """))
        self.crane.chmod(0o755)

    def run_script(self, *args):
        env = {**os.environ, "CRANE": str(self.crane), "FABRIC_REPO": str(self.fabric)}
        return subprocess.run(["bash", str(self.bedrock / "hack/use-fabric.sh"), *args], cwd=self.bedrock.parent,
                              env=env, capture_output=True, text=True, timeout=60)

    def tree(self):
        return {str(p.relative_to(self.bedrock)): p.read_text() for p in self.bedrock.rglob("*")
                if p.is_file() and ".git" not in p.parts}

    def test_pairs_the_chart_and_the_image_of_one_commit(self):
        result = self.run_script(self.sha)
        self.assertEqual(result.returncode, 0, result.stderr)
        tree = self.tree()
        self.assertEqual(sorted(name for name in tree if name.startswith("charts/")),
                         ["charts/fabric/Chart.yaml", "charts/fabric/templates/new.yaml",
                          "charts/fabric/templates/rules.yaml"])
        self.assertEqual(tree["charts/fabric/templates/rules.yaml"], "alert: Down\nrunbook_url: here\n")
        self.assertEqual(tree["release/values/fabric.yaml"],
                         VALUES.replace(f"v1.2.9@{OLD_DIGEST}", f"dev-{self.sha}@{NEW_DIGEST}"))
        self.assertEqual(tree["release/components.yaml"], COMPONENTS.replace("version: 1.2.9", "version: 1.3.0"))
        self.assertIn("hack/regen.sh", result.stdout)

    def test_refuses_and_changes_nothing(self):
        before = self.tree()
        later = git(self.fabric, "rev-parse", "HEAD")
        for args, message in (([later], "no pushed image"), ([self.sha[:12]], "usage"), (["main"], "usage"), ([], "usage")):
            with self.subTest(args=args):
                result = self.run_script(*args)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(message, result.stderr)
                self.assertEqual(self.tree(), before)

    def test_refuses_a_chart_that_the_changes_of_bedrock_do_not_fit(self):
        write(self.bedrock, "hack/fabric-chart.patch", PATCH.replace("Down", "Gone"))
        before = self.tree()
        result = self.run_script(self.sha)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("hack/fabric-chart.patch", result.stderr)
        self.assertEqual(self.tree(), before)

    def assert_refuses_to_drop(self, sha):
        write(self.bedrock, "charts/fabric/templates/rules.yaml", "alert: Down\nrunbook_url: here\nby: hand\n")
        write(self.bedrock, "charts/fabric/templates/mine.yaml", "mine\n")
        before = self.tree()
        result = self.run_script(sha)
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("rules.yaml", result.stderr)
        self.assertIn("mine.yaml", result.stderr)
        self.assertEqual(self.tree(), before)

    def test_refuses_to_drop_a_change_to_the_chart_of_a_release(self):
        self.assert_refuses_to_drop(self.sha)

    def test_refuses_to_drop_a_change_to_the_chart_of_a_paired_commit(self):
        self.assertEqual(self.run_script(self.sha).returncode, 0)
        result = self.run_script(self.sha)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assert_refuses_to_drop(self.sha)

    def test_takes_a_patch_that_is_made_again_for_the_new_commit(self):
        git(self.bedrock, "init", "-q")
        git(self.bedrock, "add", "-A")
        git(self.bedrock, "commit", "-qm", "paired")
        write(self.fabric, "charts/fabric/templates/rules.yaml", "alert: Gone\n")
        git(self.fabric, "commit", "-qam", "renamed alert")
        sha = git(self.fabric, "rev-parse", "HEAD")
        write(self.bedrock, "hack/fabric-chart.patch", PATCH.replace("Down", "Gone"))
        self.crane.write_text(f"#!/bin/sh\necho {NEW_DIGEST}\n")
        result = self.run_script(sha)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.tree()["charts/fabric/templates/rules.yaml"], "alert: Gone\nrunbook_url: here\n")

    def test_the_vendored_chart_carries_the_changes_of_bedrock(self):
        result = subprocess.run(["git", "apply", "--reverse", "--check", "hack/fabric-chart.patch"],
                                cwd=HACK.parent, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)


class ReleaseGuardTest(unittest.TestCase):
    MESSAGE = "a release must not carry a development image of Fabric"

    def check(self, version, image):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            write(root, "release.yaml", f"version: {version}\n")
            write(root, "images.txt", image + "\n")
            (root / "manifests").mkdir()
            # The directory holds only what the guard reads, so the later checks fail.
            return subprocess.run(["bash", str(HACK / "check-release.sh"), str(root)],
                                  env={**os.environ, "REQUIRE_PINNED_IMAGE": ""}, capture_output=True, text=True)

    def test_a_release_with_a_development_image_fails(self):
        image = f"ghcr.io/cloudyfolks-io/fabric:dev-{'a' * 40}@{NEW_DIGEST}"
        result = self.check("v1.0.0-rc.6", image)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(self.MESSAGE, result.stderr)

    def test_builds_of_ci_and_releases_with_a_released_image_pass_the_guard(self):
        for version, tag in (("dev", "dev-" + "a" * 40), ("ci", "dev-" + "a" * 40), ("v1.0.0-rc.6", "v1.2.9")):
            with self.subTest(version=version, tag=tag):
                result = self.check(version, f"ghcr.io/cloudyfolks-io/fabric:{tag}@{NEW_DIGEST}")
                self.assertNotIn(self.MESSAGE, result.stderr)


if __name__ == "__main__":
    unittest.main()
