"""The tenant suite puts its test images on every host, not only on its own.

In round 7 the second replica of the Container web started on e2e-2, which
had no busybox (the suite imported its archives on e2e-0 only), and stayed
in ImagePullBackOff: container_lifecycle failed. storage_parallel_delete
starts twelve busybox pods across the hosts and fails the same way.
"""

import json
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
IMAGE = "localhost:5001/fabric:v1.2.8@sha256:" + "e" * 64


def node(name, ready=True):
    return {"metadata": {"name": name}, "status": {"conditions": [{"type": "Ready", "status": "True" if ready else "False"}]}}


def run(nodes, fail_import_on=None, image=IMAGE):
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        (tmp / "busybox.tar").write_bytes(b"busybox-archive")
        (tmp / "aws-cli.tar").write_bytes(b"aws-cli-archive")
        log = tmp / "kubectl.log"
        script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/node-images.sh
hostname() {{ echo E2E-0; }}
kubectl() {{
  case "$*" in
    'get nodes -o json') echo '{json.dumps({"items": nodes})}' ;;
    '-n kube-system get daemonset fabric-cni -o jsonpath={{.spec.template.spec.containers[0].image}}') echo -n '{image}' ;;
    'apply -f -') echo "apply $(awk '/nodeName:/ {{n=$2}} /image:/ {{i=$2}} /privileged:/ {{p=$2}} /hostPID:/ {{h=$2}} END {{print n, i, "privileged=" p, "hostPID=" h}}')" >>{log} ;;
    '-n kube-system wait --for=condition=Ready pod/'*) echo "wait ${{5#pod/}}" >>{log} ;;
    '-n kube-system exec -i '*' -- nsenter -t 1 -m -u -i -n -- /usr/local/bin/k0s ctr --namespace k8s.io images import -')
      echo "import $5 $(cat)" >>{log}
      [ "$5" != "e2e-images-{fail_import_on}" ] ;;
    '-n kube-system delete pod '*) echo "delete $5" >>{log} ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}}
node_images_import {tmp}/busybox.tar {tmp}/aws-cli.tar
"""
        out = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60)
        calls = log.read_text().splitlines() if log.exists() else []
        return out, calls


class NodeImagesTest(unittest.TestCase):
    def test_every_other_ready_node_gets_every_archive(self):
        out, calls = run([node("e2e-0"), node("e2e-1"), node("e2e-2", ready=False), node("e2e-3")])
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(calls, [
            f"apply e2e-1 {IMAGE} privileged=true hostPID=true",
            "wait e2e-images-e2e-1",
            "import e2e-images-e2e-1 busybox-archive",
            "import e2e-images-e2e-1 aws-cli-archive",
            "delete e2e-images-e2e-1",
            f"apply e2e-3 {IMAGE} privileged=true hostPID=true",
            "wait e2e-images-e2e-3",
            "import e2e-images-e2e-3 busybox-archive",
            "import e2e-images-e2e-3 aws-cli-archive",
            "delete e2e-images-e2e-3",
        ])

    def test_a_single_host_needs_nothing(self):
        out, calls = run([node("e2e-0")], image="")
        self.assertEqual(out.returncode, 0, out.stderr)
        self.assertEqual(calls, [])

    def test_a_failed_import_fails_and_removes_the_pod(self):
        out, calls = run([node("e2e-0"), node("e2e-1"), node("e2e-2")], fail_import_on="e2e-1")
        self.assertNotEqual(out.returncode, 0)
        self.assertIn("could not import", out.stderr)
        self.assertEqual(calls[-1], "delete e2e-images-e2e-1")
        self.assertFalse(any("e2e-2" in call for call in calls), calls)

    def test_no_image_of_fabric_fails(self):
        out, _ = run([node("e2e-0"), node("e2e-1")], image="")
        self.assertNotEqual(out.returncode, 0)
        self.assertIn("daemonset/fabric-cni has no image", out.stderr)

    def test_the_suite_imports_on_every_node_after_its_own_host(self):
        suite = (ROOT / "hack/e2e-tenant.sh").read_text()
        local = suite.index('k0s ctr --namespace k8s.io images import "$cache/busybox.tar"')
        sourced = suite.index("for step_file in restore node-images ")
        remote = suite.index('  node_images_import "$cache/seaweedfs.tar" "$cache/aws-cli.tar" "$cache/busybox.tar"')
        first_step = suite.index('  run_step "$step"')
        self.assertLess(local, sourced)
        self.assertLess(sourced, remote)
        self.assertLess(remote, first_step)

if __name__ == "__main__":
    unittest.main()
