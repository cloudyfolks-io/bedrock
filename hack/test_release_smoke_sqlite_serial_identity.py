"""Verify the SQLite pre-release check with local fixtures only."""

from contextlib import contextmanager, ExitStack
import copy
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import release_smoke_sqlite_serial_guest as serial
import release_smoke_sqlite_serial_identity as identity


POD = "virt-launcher-sqlite-worker"
NAMESPACE = "bedrock-e2e-sqlite-source"
POD_UID = "48d25f8a-370b-4ce8-92c7-fc5382124ca3"
SANDBOX_ID = "b" * 64
CONTAINER_ID = "c" * 64
LABELS = {"io.kubernetes.pod.name": POD, "io.kubernetes.pod.namespace": NAMESPACE,
          "io.kubernetes.pod.uid": POD_UID, "io.kubernetes.container.name": identity.SIDECAR}


class IdentityTest(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.log_root = Path("/var/log/pods")
        self.sandbox = {"id": SANDBOX_ID, "state": "SANDBOX_READY",
                        "metadata": {"name": POD, "namespace": NAMESPACE, "uid": POD_UID, "attempt": 0}}
        self.container = {"id": CONTAINER_ID, "podSandboxId": SANDBOX_ID, "state": "CONTAINER_CREATED",
                          "metadata": {"name": identity.SIDECAR, "attempt": 0}, "labels": LABELS.copy()}
        self.status = copy.deepcopy(self.container)
        self.sandboxes = [self.sandbox]
        self.containers = [self.container]
        self.version = b"Version:  0.1.0\nRuntimeName:  containerd\nRuntimeVersion:  2.3.3\nRuntimeApiVersion:  v1\n"

    @property
    def log(self):
        return self.log_root / f"{NAMESPACE}_{POD}_{POD_UID}" / identity.SIDECAR / "0.log"

    def query(self, *args):
        self.calls.append(args)
        if args[0] == "version":
            return self.version
        if args[0] == "pods":
            return json.dumps({"items": self.sandboxes})
        if args[0] == "ps":
            return json.dumps({"containers": self.containers})
        return json.dumps({"status": {"logPath": str(self.log), **self.status}})

    def check_cri_identity(self):
        return identity._cri_identity(self.query, POD, NAMESPACE, POD_UID, self.log)

    def test_exact_created_sidecar(self):
        self.assertEqual(self.check_cri_identity(), CONTAINER_ID)
        self.assertEqual(self.calls, [
            ("version",), ("pods", "--output", "json"),
            ("ps", "--all", "--pod", SANDBOX_ID, "--output", "json"),
            ("inspect", "--quiet", "--output", "json", CONTAINER_ID),
        ])

    def test_rejects_bad_runtime_and_ambiguous_or_restarted_sandbox(self):
        version = self.version
        self.version = version.replace(b"2.3.3", b"2.3.30")
        with self.assertRaisesRegex(ValueError, "pinned containerd"):
            self.check_cri_identity()
        self.version = version
        duplicate = copy.deepcopy(self.sandbox)
        duplicate["metadata"]["uid"] = "ee4e110a-0b2d-47ad-8431-1b1727338473"
        self.sandboxes.append(duplicate)
        with self.assertRaisesRegex(ValueError, "sandbox is missing or ambiguous"):
            self.check_cri_identity()
        self.sandboxes.pop()
        self.sandbox["metadata"]["attempt"] = 1
        with self.assertRaisesRegex(ValueError, "sandbox identity"):
            self.check_cri_identity()

    def test_rejects_other_sidecar_attempt_even_when_exited(self):
        duplicate = copy.deepcopy(self.container)
        duplicate.update(id="a" * 64, state="CONTAINER_EXITED")
        duplicate["metadata"]["attempt"] = 1
        self.containers.append(duplicate)
        with self.assertRaisesRegex(ValueError, "sidecar is missing or ambiguous"):
            self.check_cri_identity()

    def test_rejects_wrong_sidecar_binding(self):
        for key, value in (("id", "c" * 12), ("state", "CONTAINER_RUNNING"), ("podSandboxId", "a" * 64),
                           ("metadata", {"name": identity.SIDECAR, "attempt": 1}),
                           ("labels", {**LABELS, "io.kubernetes.pod.uid": "other"})):
            with self.subTest(key=key):
                with patch.dict(self.container, {key: value}):
                    with self.assertRaisesRegex(ValueError, "sidecar identity"):
                        self.check_cri_identity()

    def test_rejects_wrong_status_binding(self):
        for key, value in (("id", "a" * 64), ("state", "CONTAINER_RUNNING"),
                           ("metadata", {"name": identity.SIDECAR, "attempt": 1}),
                           ("labels", {**LABELS, "io.kubernetes.pod.name": "other"}),
                           ("logPath", str(self.log.with_name("1.log")))):
            with self.subTest(key=key):
                with patch.dict(self.status, {key: value}):
                    with self.assertRaisesRegex(ValueError, "status does not bind"):
                        self.check_cri_identity()

    def test_requires_an_event_pidfd_before_accessing_cri(self):
        for missing in (None, -1, -2):
            with self.subTest(missing=missing), patch.object(identity, "_cri") as query:
                with self.assertRaisesRegex(ValueError, "missing its writer pidfd"):
                    identity.verify_first_log_identity(
                        None, -1, -1, event_pidfd=missing, pod_name=POD, namespace=NAMESPACE,
                        pod_uid=POD_UID, crictl_fd=-1)
                query.assert_not_called()

    @unittest.skipUnless(sys.platform == "linux" and os.geteuid() == 0, "requires a root Linux socket and log inode")
    def test_checks_local_peer_and_event_inode(self):
        with tempfile.TemporaryDirectory() as work, socket.socket(socket.AF_UNIX) as listener, ExitStack() as fds:
            path = str(Path(work) / "cri.sock")
            listener.bind(path)
            listener.listen()
            self.log_root = Path(work) / "pods"
            self.log.parent.mkdir(parents=True)
            self.log.touch()
            (self.log.parent / "other.log").touch()
            with (self.log.open("rb") as event, (self.log.parent / "other.log").open("rb") as other,
                  patch.object(identity, "CRI_SOCKET", path), patch.object(identity, "LOG_ROOT", self.log_root),
                  patch.object(identity, "_cri", side_effect=lambda *args: self.query(*args[3:])) as query):
                directory = os.open(self.log.parent, os.O_PATH | os.O_DIRECTORY)
                fds.callback(os.close, directory)
                mount = serial._LogMount(directory, serial._mount(directory))
                writer = os.pidfd_open(os.getpid())
                fds.callback(os.close, writer)
                unrelated = os.pidfd_open(os.getppid())
                fds.callback(os.close, unrelated)

                def check(pidfd, event_file=event):
                    return identity.verify_first_log_identity(
                        mount, directory, event_file.fileno(), event_pidfd=pidfd, pod_name=POD, namespace=NAMESPACE,
                        pod_uid=POD_UID, crictl_fd=-1)

                with self.assertRaisesRegex(ValueError, "writer is not the local CRI socket peer"):
                    check(unrelated)
                with self.assertRaisesRegex(ValueError, "writer pidfd is dead or invalid"):
                    check(directory)
                query.assert_not_called()
                self.assertEqual(check(writer), CONTAINER_ID)
                with self.assertRaisesRegex(ValueError, "original named inode"):
                    check(writer, other)
                with patch.object(identity.time, "monotonic", side_effect=(0, 0, 3)):
                    with self.assertRaisesRegex(TimeoutError, "deadline expired"):
                        check(writer)
                with socket.socket(socket.AF_UNIX) as replacement:
                    def replace_socket(*args):
                        if args[3] == "version":
                            os.unlink(path)
                            replacement.bind(path)
                            replacement.listen()
                            # The held endpoint descriptor still connects to the old listener.
                            with socket.socket(socket.AF_UNIX) as client:
                                client.connect(f"/proc/self/fd/{args[1]}")
                            self.assertNotEqual(os.fstat(args[1]).st_ino, os.stat(path).st_ino)
                        return self.query(*args[3:])

                    query.side_effect = replace_socket
                    with self.assertRaisesRegex(ValueError, "CRI peer changed"):
                        check(writer)


@unittest.skipUnless(sys.platform == "linux", "requires Linux procfd and memfd")
class LocalProcessTest(unittest.TestCase):
    def test_command_reply_is_bytes_and_capped(self):
        with tempfile.TemporaryDirectory() as work, tempfile.TemporaryFile() as nonce:
            program = Path(work) / "crictl"
            program.write_text("#!/bin/sh\nprintf '%s\\n' 'RuntimeVersion:  2.3.3'\n")
            program.chmod(0o500)
            fd = os.open(program, os.O_RDONLY)
            try:
                reply = identity._cri(fd, nonce.fileno(), time.monotonic() + 1, "version")
                self.assertEqual(set(reply.splitlines()), {b"RuntimeVersion:  2.3.3"})
                with patch.object(identity, "REPLY_LIMIT", 4):
                    with self.assertRaisesRegex(ValueError, "exceeds its byte cap"):
                        identity._cri(fd, nonce.fileno(), time.monotonic() + 1, "version")
            finally:
                os.close(fd)

    def test_deadline_rejects_stalled_command(self):
        with tempfile.TemporaryFile() as nonce, tempfile.NamedTemporaryFile() as program:
            program.write(b"#!/bin/sh\nexec /bin/sleep 30\n")
            program.flush()
            os.fchmod(program.fileno(), 0o500)
            fd = os.open(program.name, os.O_RDONLY)
            try:
                # Close the writable descriptor before exec.
                program.close()
                started = time.monotonic()
                with self.assertRaisesRegex(TimeoutError, "deadline expired"):
                    identity._cri(fd, nonce.fileno(), started + 0.2, "version")
                self.assertLess(time.monotonic() - started, 2)
            finally:
                os.close(fd)

    def test_pins_and_seals_executable_bytes(self):
        with tempfile.TemporaryDirectory() as work:
            fd = os.open(work, os.O_RDONLY | os.O_DIRECTORY)
            self.addCleanup(os.close, fd)

            @contextmanager
            def mount(_path):
                yield fd, serial._mount(fd)

            binary = Path(work) / "crictl"
            raw = b"\x7fELF\x02\x01\x01" + bytes(9) + b"\x02\x00\x3e\x00"
            binary.write_bytes(raw)
            with patch.object(identity, "pinned_mount", mount):
                with self.assertRaisesRegex(ValueError, "differs from its approval pin"):
                    with identity.pinned_crictl(work, "e" * 64):
                        self.fail("unapproved crictl was accepted")
                with identity.pinned_crictl(work, hashlib.sha256(raw).hexdigest()) as crictl:
                    self.assertEqual(os.pread(crictl, len(raw), 0), raw)
                    with self.assertRaises(PermissionError):
                        os.pwrite(crictl, b"0", 0)


if __name__ == "__main__":
    unittest.main()
