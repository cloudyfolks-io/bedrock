import os
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
OFFLINE_INSTALL_JOBS = ("e2e-authn", "e2e-tenant")


def ci_jobs():
    workflow = (ROOT / ".github/workflows/ci.yml").read_text()
    return dict(re.findall(
        r"^  ([a-z][a-z0-9-]*):\n(.*?)(?=^  [a-z][a-z0-9-]*:\n|\Z)",
        workflow.partition("\njobs:\n")[2], re.M | re.S,
    ))


class PreparationTest(unittest.TestCase):
    def test_kubernetes_absence_checks_require_a_successful_response(self):
        script = """
set -euo pipefail
source "$1"
kubectl() {
  [[ " $* " == *" -o name "* ]] || return 2
  if [[ " $* " == *" pod fixture "* && " $* " != *" --ignore-not-found "* ]]; then
    return 2
  fi
  case "$response" in
    absent) return 0 ;;
    present) printf 'pod/fixture\\n' ;;
    unavailable) return 1 ;;
  esac
}
response=absent
kubectl_absent pod fixture
list_empty get pods
for response in present unavailable; do
  if kubectl_absent pod fixture || list_empty get pods; then
    exit 1
  fi
done
"""
        subprocess.run(["bash", "-c", script, "test", str(ROOT / "hack/e2e/lib.sh")], check=True)

    def test_embedded_release_is_rendered_before_each_docker_build(self):
        containerfile = (ROOT / "Containerfile").read_text().splitlines()
        self.assertIn("COPY --from=build /src/dist/release /release", containerfile)
        jobs = ci_jobs()
        for job in OFFLINE_INSTALL_JOBS:
            with self.subTest(job=job):
                self.assertIn(job, jobs)
                before_build, build, after_build = jobs[job].partition("- run: docker build")
                self.assertTrue(build, "the job must build the Bedrock image")
                before_push, push, after_push = after_build.partition("- run: docker push")
                self.assertTrue(push, "the job must push the built Bedrock image")
                self.assertIn("make build binaries release-from-build", before_build)
                self.assertNotIn("bundle-from-release", before_build + before_push)
                self.assertIn("make release-from-build bundle-from-release", after_push)
                pin = "IMAGE=localhost:5000/bedrock:dev PIN_DIGESTS=1"
                self.assertIn(pin, before_build)
                self.assertIn(pin, after_push)
                if job == "e2e-tenant":
                    config = "RELEASE_CONFIG=dist/components-e2e.yaml"
                    self.assertIn(config, before_build)
                    self.assertIn(config, after_push)

    def test_containerfile_base_images_are_pinned_by_digest(self):
        # The release image embeds what these stages produce; a moving tag changes it silently.
        stages = [line for line in (ROOT / "Containerfile").read_text().splitlines() if line.startswith("FROM ")]
        self.assertEqual(len(stages), 3)
        for line in stages:
            with self.subTest(stage=line):
                self.assertRegex(line, r"^FROM (--platform=\$BUILDPLATFORM )?\S+:\S+@sha256:[0-9a-f]{64}( AS \w+)?$")

    def test_host_install_runners_are_supported(self):
        jobs = ci_jobs()
        supported = (ROOT / "release/components.yaml").read_text().splitlines()
        for job in OFFLINE_INSTALL_JOBS:
            with self.subTest(job=job):
                self.assertIn(job, jobs)
                runners = re.findall(r"^    runs-on: (\S+)$", jobs[job], re.M)
                self.assertEqual(runners, ["blacksmith-4vcpu-ubuntu-2404"])
                host = re.sub(r"^blacksmith-\d+vcpu-ubuntu-(\d\d)(\d\d)$", r"ubuntu-\1.\2", runners[0])
                self.assertIn(f"  - {host}", supported)
