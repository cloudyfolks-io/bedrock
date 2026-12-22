import errno
import hashlib
import json
import os
import shutil
import struct
import subprocess
import sys
import unittest
from datetime import datetime, timezone
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest.mock import Mock, patch

import release_core_panel_fixture as fixture
from release_core_evidence import CORE_STAGE_CHECKS
from release_grouped_smoke import StageGuest, StageRun


GUEST_UID = "10000000-0000-0000-0000-000000000001"
VM_UID = "10000000-0000-0000-0000-000000000002"
NONCE = "1" * 32
BINDING = "2" * 64
GUEST = StageGuest("br-1234567890abcdef", Path("/var/tmp/brup.1234567890abcdef"))
CIRROS = "quay.io/kubevirt/cirros-container-disk-demo:v1.9.0@sha256:" + "3" * 64
SOURCE = Path(__file__).parent.parent


def fixture_record():
    return {
        "schema": "bedrock-fresh-panel-fixture/v1", "guest": GUEST.name, "guest_uid": GUEST_UID,
        "nonce": NONCE, "binding_sha256": BINDING, "vm_uid": VM_UID,
    }


class OwnedPanelFixtureTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        directory = root / "evidence"
        directory.mkdir(mode=0o700)
        info = directory.stat()
        self.run = StageRun(NONCE, BINDING, fixture.STAGE, directory, (info.st_dev, info.st_ino),
                            CORE_STAGE_CHECKS[fixture.STAGE], (), datetime.now(timezone.utc), GUEST, None)
        self.runner = Mock(
            identity=GUEST, evidence=directory, evidence_info=info, not_after=self.run.not_after,
            inputs=root / "inputs", input_files=fixture.INPUTS,
            ready=True, cleanup_attempted=False, reap_unconfirmed=False,
        )
        self.input_digests = {}
        for path in fixture.INPUTS:
            file = self.runner.inputs / path
            file.parent.mkdir(parents=True, exist_ok=True)
            raw = (str(path) + "\n").encode()
            file.write_bytes(raw)
            file.chmod(0o400)
            self.input_digests[path] = hashlib.sha256(raw).hexdigest()

    def prepare(self):
        with patch.object(fixture, "GuestRunner", type(self.runner)):
            return fixture.prepare_panel_fixture(
                self.run, self.runner, expected_guest_uid=GUEST_UID, input_sha256=self.input_digests,
            )

    def write_capture(self, record, **status):
        exit_record = {"exit": 0, "group_empty": True, "interrupted": False, "process_group": 10} | status
        pins = {}
        for name, value in ((fixture.LOG, record), (fixture.EXIT, exit_record)):
            raw = json.dumps(value).encode() + b"\n"
            path = self.run.directory / name
            path.write_bytes(raw)
            path.chmod(0o600)
            pins[name] = hashlib.sha256(raw).hexdigest()
        self.runner.capture_fresh_check.return_value = pins
        return pins

    def test_derives_vm_uid_from_exact_owned_capture(self):
        pins = self.write_capture(fixture_record())
        self.assertEqual(self.prepare(), (VM_UID, pins))
        self.runner.capture_fresh_check.assert_called_once_with(
            fixture.SCRIPT, (GUEST_UID, GUEST.name, NONCE, BINDING), seconds=3600, check="panel-fixture",
        )

        (self.run.directory / fixture.LOG).write_bytes(b"edited")
        with self.assertRaisesRegex(ValueError, "differs from the owned guest capture"):
            self.prepare()

    def test_rejects_mismatched_runner_and_bundle_pin_before_capture(self):
        self.runner.reap_unconfirmed = True
        with self.assertRaisesRegex(ValueError, "exact owned runner"):
            self.prepare()
        self.runner.reap_unconfirmed = False
        self.input_digests[Path("release/images.txt")] = "4" * 64
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.prepare()
        self.runner.capture_fresh_check.assert_not_called()

    def test_rejects_wrong_guest_raw_diagnostics_invalid_vm_and_unclean_exit(self):
        for record, status in (
            (fixture_record() | {"guest_uid": VM_UID}, {}),
            (fixture_record() | {"raw": "private-token"}, {}),
            (fixture_record() | {"vm_uid": ""}, {}),
            (fixture_record() | {"vm_uid": "00000000-0000-0000-0000-000000000000"}, {}),
            (fixture_record() | {"vm_uid": GUEST_UID}, {}),
            (fixture_record(), {"group_empty": False}),
        ):
            with self.subTest(record=record, status=status):
                self.write_capture(record, **status)
                with self.assertRaises(ValueError):
                    self.prepare()


@unittest.skipUnless(sys.platform == "linux" and shutil.which("jq"), "requires GNU file tools and jq")
class GuestPanelFixtureTest(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(TemporaryDirectory())).resolve()
        self.state = root / "state"
        self.state.mkdir(mode=0o700)
        self.password = self.state / "e2e-admin-password"
        self.password.write_text("private-password\n")
        self.password.chmod(0o600)
        self.tokens = self.state / "e2e-panel-tokens"
        self.script = root / "input" / fixture.SCRIPT
        self.script.parent.mkdir(parents=True)
        self.manifest = root / "input/release/images.txt"
        self.manifest.parent.mkdir()
        self.manifest.write_text(CIRROS + "\n")
        for path in fixture.INPUTS - {Path("release/images.txt")}:
            shutil.copyfile(SOURCE / path, root / "input" / path)

        self.audit = root / "audit"
        for name, overrides in {
            "tenancy": """
tenancy_users() {
    [[ $* == 'admin carol' ]]
    [[ $(command stat -c %a "$workdir") == 700 && $(command stat -c %a "$TOKEN_DIR") == 700 ]]
    mark users
    for user; do
        [[ -f $TOKEN_DIR/$user && $(command stat -c %a "$TOKEN_DIR/$user") == 600 ]]
        printf '%s' "private-$user" >"$TOKEN_DIR/$user"
        printf '%s\\n' "private-$user" >&2
    done
}
tenancy_tenant() { mark tenant; }
tenancy_projects() { mark projects; }
""",
            "images": """
images_cluster_image() { [[ $(cirros_reference "$1") == "$CIRROS" ]]; mark images; }
""",
            "compute": """
compute_prepare() { mark compute_prepare; }
compute_vm() {
    mark compute_vm
    if [[ $MODE == unsafe_token ]]; then chmod 0644 "$TOKEN_DIR/carol"; fi
    [[ $MODE != vm_failed ]]
}
""",
        }.items():
            with (self.script.parent / f"{name}.sh").open("a") as source:
                source.write("\n" + overrides)

    def invoke(self, mode="normal"):
        return subprocess.run(
            ("/bin/bash", "-c", r'''
set -euo pipefail
SCRIPT=$1 STATE=$2 AUDIT=$3 MODE=$4 CIRROS=$5 GUEST_UID=$6 VM_UID=$7
shift 7
mark() {
    echo "$1" >>"$AUDIT"
    printf 'private diagnostic\n'
}
kubectl() {
    case "$*" in
      *'get namespace kube-system '*)
        if [[ $MODE == wrong_uid || ( $MODE == replaced && -f $AUDIT ) ]]; then
            printf '%s' "$VM_UID"
        else
            printf '%s' "$GUEST_UID"
        fi ;;
      *'get cluster.platform.cloudyfolks.io cluster '*) printf '10.0.0.2' ;;
      *'get setting platform.host '*) printf 'fixture.test' ;;
      *'get --ignore-not-found '*)
        [[ $MODE != lookup_failed ]] || return 1
        if [[ $MODE == occupied ]]; then echo tenant/acme; fi ;;
      *'-n acme-web get virtualmachine.compute.cloudyfolks.io vm1 '*) printf '%s' "$VM_UID" ;;
      *) return 1 ;;
    esac
}
ip() {
    if [[ $MODE == foreign_vip ]]; then printf '[]'; else printf '[{"addr_info":[{"local":"10.0.0.2"}]}]'; fi
}
k0s() {
    tag=${CIRROS%@*}
    digest=${CIRROS##*@}
    printf '%s type %s\n' "$tag" "$digest"
    if [[ $MODE != missing_image ]]; then
        printf '%s type %s\n' "${tag%:*}@$digest" "$digest"
    fi
}
stat() {
    command stat "$@" | sed "s/^$(id -u):/0:/"
}
source "$SCRIPT"
panel_fresh_fixture "$STATE" "$GUEST_UID" "$@"
''', "test", str(self.script), str(self.state), str(self.audit), mode, CIRROS, GUEST_UID, VM_UID,
             GUEST.name, NONCE, BINDING),
            capture_output=True, timeout=10,
        )

    def assert_private_fixture(self):
        result = self.invoke()
        self.assertEqual(result.returncode, 0)
        self.assertEqual(result.stderr, b"")
        self.assertEqual(json.loads(result.stdout), fixture_record())
        self.assertEqual(self.tokens.stat().st_mode & 0o777, 0o700)
        self.assertEqual({path.name for path in self.tokens.iterdir()}, {"admin", "carol"})
        for path in self.tokens.iterdir():
            self.assertEqual(path.stat().st_mode & 0o777, 0o600)
        self.assertEqual(self.audit.read_text().splitlines(),
                         ["users", "tenant", "projects", "images", "compute_prepare", "compute_vm"])
        self.assertEqual(set(self.state.iterdir()), {self.password, self.tokens})

    def test_keeps_only_root_private_credentials_and_allowlisted_identity(self):
        self.assert_private_fixture()

    def test_fails_before_mutation_if_guest_or_local_prerequisites_are_wrong(self):
        for mode in ("wrong_uid", "foreign_vip", "missing_image", "occupied", "lookup_failed"):
            with self.subTest(mode=mode):
                result = self.invoke(mode)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual((result.stdout, result.stderr), (b"", b""))
                self.assertFalse(self.audit.exists())
        self.manifest.write_text((CIRROS + "\n") * 2)
        self.assertNotEqual(self.invoke().returncode, 0)
        self.assertFalse(self.audit.exists())

    def test_strips_inherited_acl_before_creating_credentials(self):
        acl_name = "system.posix_acl_default"
        # Linux ACL xattr v2: user::rwx, user:65534:rwx, group::rwx, mask::rwx, other::rwx.
        entries = ((1, 0xffffffff), (2, 65534), (4, 0xffffffff), (16, 0xffffffff), (32, 0xffffffff))
        acl = struct.pack("<I", 2) + b"".join(struct.pack("<HHI", tag, 7, entry_id) for tag, entry_id in entries)
        try:
            os.setxattr(self.state, acl_name, acl)
        except OSError as error:
            if error.errno == errno.EOPNOTSUPP:
                self.skipTest("test filesystem does not support POSIX ACLs")
            raise

        probe = self.state / "probe"
        probe.mkdir(mode=0o700)
        self.assertIn(acl_name, os.listxattr(probe))
        self.assertIn("system.posix_acl_access", os.listxattr(probe))
        probe.rmdir()
        self.assert_private_fixture()
        for path in (self.tokens, *self.tokens.iterdir()):
            self.assertFalse(any(name.startswith("system.posix_acl_") for name in os.listxattr(path)))
        self.assertEqual(os.getxattr(self.state, acl_name), acl)

    def test_does_not_publish_credentials_on_late_failure(self):
        for mode in ("vm_failed", "replaced", "unsafe_token"):
            with self.subTest(mode=mode):
                result = self.invoke(mode)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual((result.stdout, result.stderr), (b"", b""))
                self.assertEqual(set(self.state.iterdir()), {self.password})
                self.audit.unlink()

    def test_authentication_check_keeps_token_out_of_kubectl_args(self):
        self.tokens.mkdir(mode=0o700)
        (self.tokens / "carol").write_text("private-carol")
        command = r'''
set -euo pipefail
source "$1"
TOKEN_DIR=$2 VIP=10.0.0.2
kubectl() {
    [[ $1 == --kubeconfig && $* != *private-carol* ]]
    jq -e '.users == [{"name":"fixture","user":{"token":"private-carol"}}]' "$2" >/dev/null
    printf 'bedrock:carol'
}
token_authenticates carol
'''
        result = subprocess.run(
            ("/bin/bash", "-c", command, "test", str(SOURCE / "hack/e2e/tenant/tenancy.sh"), str(self.tokens)),
            capture_output=True, timeout=10,
        )
        self.assertEqual((result.returncode, result.stdout, result.stderr), (0, b"", b""))


if __name__ == "__main__":
    unittest.main()
