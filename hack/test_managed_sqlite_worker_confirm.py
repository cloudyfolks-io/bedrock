import ast
import base64
import binascii
import copy
import gzip
import io
from pathlib import Path
import re
import unittest


def load_functions(names, namespace):
    script = Path(__file__).with_name("e2e-managed-sqlite-worker-confirm.sh").read_text()
    python = script.split("<<'PY'\n", 1)[1].rsplit("\nPY\n", 1)[0]
    functions = [node for node in ast.parse(python).body if isinstance(node, ast.FunctionDef) and node.name in names]
    exec(compile(ast.Module(body=functions, type_ignores=[]), str(Path(__file__)), "exec"), namespace)


class OriginalTokenTest(unittest.TestCase):
    def test_terminal_lf(self):
        namespace = dict(base64=base64, gzip=gzip, io=io, re=re,
                         require=self.assertTrue, bootstrap="sqlite-worker-bootstrap",
                         identity=lambda secret, uid: self.assertEqual(secret["metadata"]["uid"], uid))

        endpoint = "https://192.0.2.1:6443"
        token = base64.b64encode(gzip.compress(f"server: {endpoint}\ntoken: abcdef.0123456789abcdef\n".encode()))
        files = {
            "k0s_sha256": "/usr/local/bin/k0s",
            "airgap_sha256": "/var/lib/k0s/images/k0s-airgap.tar",
            "busybox_tar_sha256": "/var/lib/k0s/images/busybox.tar",
        }
        assets = {key: char * 64 for key, char in zip(files, "abc")}
        checksums = "".join(f"'{assets[key]}' {path}\n" for key, path in files.items()).encode()
        load_functions({"original_token"}, namespace)
        for name, value, valid in (
            ("absent", token, True),
            ("present", token + b"\n", True),
            ("repeated", token + b"\n\n", False),
            ("embedded", token[:8] + b"\n" + token[8:], False),
        ):
            with self.subTest(lf=name):
                userdata = b"    content: " + base64.b64encode(value) + b"\n" + checksums
                secret = {"metadata": {"uid": "fixture"}, "data": {"userdata": base64.b64encode(userdata)}}
                namespace["parent"] = lambda *_: secret
                args = ({"api_endpoint": endpoint}, {"bootstrap_secret_uid": "fixture"}, assets)
                if valid:
                    self.assertEqual(namespace["original_token"](*args), "abcdef")
                else:
                    with self.assertRaises(binascii.Error):
                        namespace["original_token"](*args)


class KonnectivityTest(unittest.TestCase):
    def test_ready_requires_worker_agent_and_exact_endpoint(self):
        namespace = {"worker": "sqlite-worker"}
        load_functions({"agent_state"}, namespace)
        address = "192.0.2.1"
        name = "konnectivity-agent"
        daemonset_uid = "094289e4-7508-47b7-bb07-98d3bfbd1c79"
        pod = {
            "metadata": {"ownerReferences": [
                {"controller": True, "kind": "DaemonSet", "name": name, "uid": daemonset_uid}
            ]},
            "spec": {
                "nodeName": namespace["worker"], "serviceAccountName": name,
                "containers": [{"name": name, "args": ["--proxy-server-port=8132", "--proxy-server-host=" + address]}],
            },
            "status": {
                "phase": "Running",
                "containerStatuses": [{"name": name, "ready": True, "state": {"running": {}}}],
            },
        }
        def state(*pods, host=address):
            return namespace["agent_state"]({"items": list(pods)}, host, daemonset_uid)

        self.assertEqual(state(pod), "ready")
        self.assertEqual(state(pod, host="192.0.2.2"), "wrong-endpoint")
        self.assertEqual(state(pod, pod), "ambiguous")
        standalone = copy.deepcopy(pod)
        standalone["metadata"] = {}
        self.assertEqual(state(standalone), "wrong-owner")
        old_agent = copy.deepcopy(pod)
        old_agent["metadata"]["ownerReferences"][0]["uid"] = "ebfca862-b536-4a84-981d-370f040bcee0"
        self.assertEqual(state(old_agent), "wrong-owner")
        other_node = copy.deepcopy(pod)
        other_node["spec"]["nodeName"] = "other-worker"
        self.assertEqual(state(other_node), "absent")
        for extra_args in (["--proxy-server-port=1234"], ["--proxy-server-port", "1234"]):
            override = copy.deepcopy(pod)
            override["spec"]["containers"][0]["args"].extend(extra_args)
            self.assertEqual(state(override), "wrong-endpoint")
        status = pod["status"]["containerStatuses"][0]
        status["ready"] = False
        self.assertEqual(state(pod), "not-ready")
        status["state"] = {"waiting": {"reason": "ImagePullBackOff", "message": "private detail"}}
        self.assertEqual(state(pod), "ImagePullBackOff")
        status["state"]["waiting"]["reason"] = "private detail"
        self.assertEqual(state(pod), "not-ready")


if __name__ == "__main__":
    unittest.main()
