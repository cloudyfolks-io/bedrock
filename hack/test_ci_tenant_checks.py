import pathlib
import subprocess
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parent.parent
USER = '"bedrock-port-forward-relay/user":"bedrock:dana"'
PORT = '"bedrock-port-forward-relay/port":"22"'
TARGET = '"bedrock-port-forward-relay/virtual-machine":"acme-web/vm1"'


def run(script, *args):
    return subprocess.run(
        ["bash", "-c", "set -euo pipefail\nNS=acme-web\n" + script, "bash", *map(str, args)],
        cwd=ROOT, capture_output=True, text=True, timeout=60, check=False)


def event(*annotations):
    return "{" + ",".join(annotations) + ',"pad":"' + "x" * 1500 + '"}\n'


class SSHAuditTest(unittest.TestCase):
    def audited(self, files):
        with tempfile.TemporaryDirectory() as directory:
            for name, lines in files.items():
                (pathlib.Path(directory) / name).write_text("".join(lines), encoding="utf-8")
            return run('. hack/e2e/tenant/compute.sh\nAUDIT_LOG_DIR=$1\ncompute_ssh_audited', directory).returncode == 0

    def test_finds_the_event_among_many_of_its_kind(self):
        other = event('"pad2":"' + "y" * 1200 + '"')
        for count in (1, 6, 60):
            with self.subTest(count=count):
                self.assertTrue(self.audited({"audit.log": [event(PORT, USER, TARGET), other * 300] * count}))

    def test_finds_the_event_after_the_log_moved_to_a_new_file(self):
        self.assertTrue(self.audited({
            "audit-2026-12-23T17-28-30.123.log": [event(PORT, USER, TARGET)],
            "audit.log": [event()],
        }))

    def test_needs_the_user_the_port_and_the_machine_in_one_event(self):
        self.assertFalse(self.audited({"audit.log": [event(PORT, USER), event(TARGET, USER), event(PORT, TARGET)]}))


class ShareGuestTest(unittest.TestCase):
    def said(self, text, wanted):
        with tempfile.NamedTemporaryFile("w", encoding="utf-8") as console:
            console.write(text)
            console.flush()
            return run('. hack/e2e/tenant/container.sh\nconsole=$1\nguest_console_log() { cat "$console"; }\n'
                       'container_share_vm_said "$2"', console.name, wanted).returncode == 0

    def test_finds_an_early_line_of_a_long_console(self):
        self.assertTrue(self.said("SHARE-READ from-writer\r\n" + "boot message\r\n" * 50000, "READ from-writer"))

    def test_misses_a_line_that_the_guest_did_not_write(self):
        self.assertFalse(self.said("SHARE-READ \r\n" + "boot message\r\n" * 50000, "READ from-writer"))


if __name__ == "__main__":
    unittest.main()
