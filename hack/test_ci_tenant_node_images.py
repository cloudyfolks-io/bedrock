"""The tenant suite puts its test images on every host, not only on its own.

In round 7 the second replica of the Container web started on e2e-2, which
had no busybox (the suite imported its archives on e2e-0 only), and stayed
in ImagePullBackOff: container_lifecycle failed. storage_parallel_delete
starts twelve busybox pods across the hosts and fails the same way.

Since 2026-12-01 a Container pulls its image at every start, and an offline
host has nothing to pull from: every host gets a registry on localhost.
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


def run(nodes, fail_import_on=None, fail_delete_registry=False, image=IMAGE, call="node_images_import {tmp}/busybox.tar {tmp}/aws-cli.tar"):
    with tempfile.TemporaryDirectory() as tmp:
        tmp = Path(tmp)
        (tmp / "busybox.tar").write_bytes(b"busybox-archive")
        (tmp / "aws-cli.tar").write_bytes(b"aws-cli-archive")
        log = tmp / "kubectl.log"
        script = f"""
set -euo pipefail
source hack/e2e/lib.sh
source hack/e2e/tenant/restore.sh
source hack/e2e/tenant/node-images.sh
workdir={tmp}
hostname() {{ echo E2E-0; }}
bash() {{ echo "self $(cksum <<<"$2")" >>{log}; }}
kubectl() {{
  case "$*" in
    'get nodes -o json') echo '{json.dumps({"items": nodes})}' ;;
    '-n kube-system get daemonset fabric-cni -o jsonpath={{.spec.template.spec.containers[0].image}}') echo -n '{image}' ;;
    'apply -f -') read -r _; read -r _ kind; if [ "$kind" = DaemonSet ]; then echo "registry $(awk '/image:/ {{print $2}}')" >>{log}; return; fi
      echo "apply $(awk '/nodeName:/ {{n=$2}} /image:/ {{i=$2}} /privileged:/ {{p=$2}} /hostPID:/ {{h=$2}} END {{print n, i, "privileged=" p, "hostPID=" h}}')" >>{log} ;;
    '-n kube-system wait --for=condition=Ready pod/'*) echo "wait ${{5#pod/}}" >>{log} ;;
    '-n kube-system exec -i '*' -- nsenter -t 1 -m -u -i -n -- /usr/local/bin/k0s ctr --namespace k8s.io images import -')
      echo "import $5 $(cat)" >>{log}
      [ "$5" != "e2e-images-{fail_import_on}" ] ;;
    '-n kube-system exec -i '*' -- nsenter -t 1 -m -u -i -n -- bash -c '*) echo "run $5 $(cksum <<<"${{@: -1}}")" >>{log} ;;
    '-n kube-system rollout status daemonset/e2e-registry --timeout=180s') echo rollout >>{log} ;;
    '-n kube-system delete daemonset e2e-registry '*) echo "delete registry" >>{log}; {"return 1" if fail_delete_registry else ":"} ;;
    '-n kube-system delete pod '*) echo "delete $5" >>{log} ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}}
{call.format(tmp=tmp)}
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

    def test_every_ready_node_serves_the_images_and_stops_at_the_end(self):
        out, calls = run([node("e2e-0"), node("e2e-1"), node("e2e-2", ready=False)], call="node_images_serve docker.io/library/busybox:1.37.0; restore_run")
        self.assertEqual(out.returncode, 0, out.stderr)
        serve, stop = calls[2].removeprefix("self "), calls[7].removeprefix("self ")
        self.assertNotEqual(serve, stop)
        other = [f"apply e2e-1 {IMAGE} privileged=true hostPID=true", "wait e2e-images-e2e-1"]
        self.assertEqual(calls, [
            "registry docker.io/library/registry:3", "rollout",
            f"self {serve}", *other, f"run e2e-images-e2e-1 {serve}", "delete e2e-images-e2e-1",
            f"self {stop}", *other, f"run e2e-images-e2e-1 {stop}", "delete e2e-images-e2e-1",
            "delete registry",
        ])

    def test_a_registry_that_cannot_be_deleted_leaves_no_mirror_entry(self):
        out, calls = run([node("e2e-0"), node("e2e-1")], fail_delete_registry=True, call="node_images_unserve")
        self.assertNotEqual(out.returncode, 0)
        self.assertEqual([call.split()[0] for call in calls], ["self", "apply", "wait", "run", "delete", "delete"])

    def test_the_script_pushes_each_image_into_the_registry_of_the_host(self):
        script = "source hack/e2e/tenant/node-images.sh; node_images_serve_script docker.io/library/busybox:1.37.0 docker.io/amazon/aws-cli:2.37.10"
        out = subprocess.run(["bash", "-c", script], cwd=ROOT, capture_output=True, text=True, timeout=60)
        self.assertEqual(out.returncode, 0, out.stderr)
        push = "/usr/local/bin/k0s ctr --namespace k8s.io images push --plain-http 127.0.0.1:5099/"
        self.assertEqual([line for line in out.stdout.splitlines() if " push " in line], [
            push + "library/busybox:1.37.0 docker.io/library/busybox:1.37.0 >/dev/null",
            push + "amazon/aws-cli:2.37.10 docker.io/amazon/aws-cli:2.37.10 >/dev/null",
        ])

    def test_the_scripts_leave_a_mirror_of_an_admin_alone(self):
        with tempfile.TemporaryDirectory() as tmp:
            hosts = Path(tmp) / "docker.io"
            script = f"""
source hack/e2e/tenant/restore.sh
source hack/e2e/tenant/node-images.sh
node_images_hosts_dir={hosts}
kubectl() {{ [ "$1" = get ] && echo '{{"items": []}}' || true; }}
restore_record() {{ :; }}
hostname() {{ echo e2e-0; }}
"""
            def call(function):
                return subprocess.run(["bash", "-c", script + function], cwd=ROOT, capture_output=True, text=True, timeout=60)

            self.assertEqual(call("node_images_serve").returncode, 0)
            self.assertEqual((hosts / "hosts.toml").read_text(), 'server = "http://127.0.0.1:5099"\n')
            self.assertEqual(call("node_images_serve").returncode, 0)
            self.assertEqual(call("node_images_unserve").returncode, 0)
            self.assertFalse(hosts.exists())
            hosts.mkdir()
            (hosts / "hosts.toml").write_text('server = "https://mirror.example"\n')
            kept = call("node_images_serve docker.io/library/busybox:1.37.0")
            self.assertEqual(kept.returncode, 0, kept.stderr)
            self.assertIn("docker.io has a mirror already, it stays", kept.stderr)
            self.assertEqual(call("node_images_unserve").returncode, 0)
            self.assertEqual((hosts / "hosts.toml").read_text(), 'server = "https://mirror.example"\n')

    def test_the_suite_imports_on_every_node_after_its_own_host(self):
        suite = (ROOT / "hack/e2e-tenant.sh").read_text()
        local = max(suite.index(f'k0s ctr --namespace k8s.io images import "$cache/{name}.tar"') for name in ("seaweedfs", "aws-cli", "busybox", "registry"))
        sourced = suite.index("for step_file in restore node-images ")
        remote = suite.index('  node_images_import "$cache/seaweedfs.tar" "$cache/aws-cli.tar" "$cache/busybox.tar" "$cache/registry.tar" "${extra_archives[@]}"')
        serve = suite.index('  node_images_serve docker.io/library/busybox:1.37.0 "${extra_images[@]}"\n')
        first_step = suite.index('    ensure_fixture "$shard_fixture"')
        self.assertLess(local, sourced)
        self.assertLess(sourced, remote)
        self.assertLess(remote, serve)
        self.assertLess(serve, first_step)

if __name__ == "__main__":
    unittest.main()
