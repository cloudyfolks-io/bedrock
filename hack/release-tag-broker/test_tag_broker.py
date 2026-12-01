"""In-process HTTPS and Unix peer fixtures, with real Git receive-pack in scratch."""

import hashlib
import http.client
import io
import os
import socket
import ssl
import struct
import subprocess
import sys
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from unittest.mock import Mock, mock_open, patch

from tag_broker import OwnerConfig, Refused, UncertainWrite, _kernel_overflow_uid, serve_once

VERIFIER_UID = 65001
REF = b"refs/tags/v1.2.3"
ADVERTISE = ("GET", "/cloudyfolks-io/bedrock.git/info/refs?service=git-receive-pack")
RECEIVE = ("POST", "/cloudyfolks-io/bedrock.git/git-receive-pack")
ADVERT_TYPE = "application/x-git-receive-pack-advertisement"
RESULT_TYPE = "application/x-git-receive-pack-result"
CA_PEM = Path(__file__).with_name("fixture-ca.pem").read_bytes()
CA_PIN = "283fd555713ed4ecfcb4935f5ed5d4a9bb776236803e2910eb46e70903a3511f"
OVERFLOW_PATH = "/proc/sys/kernel/overflowuid"
NOT_AFTER = 2_000_000_000


def http_response(content_type, body, status=200, *, framing=None):
    if framing is None:
        framing = f"Content-Length: {len(body)}\r\n".encode("ascii")
    wire = f"HTTP/1.1 {status} Fixture\r\nContent-Type: {content_type}\r\n".encode("ascii")
    stream = io.BytesIO(wire + framing + b"\r\n" + body)
    response = http.client.HTTPResponse(Mock(makefile=Mock(return_value=stream)))
    response.begin()
    return response


CHUNKED = b"Transfer-Encoding: chunked\r\n"


def chunk(body, extension=b""):
    return f"{len(body):x}".encode("ascii") + extension + b"\r\n" + body + b"\r\n"


def chunked_response(content_type, body):
    wire = chunk(body[:7], b'; x="quoted \\"value";flag') + chunk(body[7:])
    wire += b"00;end=yes\r\nX-Fixture: trailer\r\n\r\n"
    return http_response(content_type, wire, framing=CHUNKED)


class BrokerTest(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory(dir=Path(__file__).resolve().parent)
        self.addCleanup(scratch.cleanup)
        self.path = Path(scratch.name)
        self.repo = self.path / "remote.git"
        self.env = {
            "HOME": str(self.path), "XDG_CONFIG_HOME": str(self.path), "PATH": "/usr/bin:/bin",
            "LC_ALL": "C", "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_ALLOW_PROTOCOL": "",
        }
        self.git("init", "--bare", "--template=", "--object-format=sha1", str(self.repo))
        self.tree = self.git("mktree", data=b"").strip()
        self.commit = self.git("-c", "user.email=fixture@example.invalid", "-c", "user.name=Fixture",
                               "commit-tree", self.tree.decode(), data=b"source\n").strip()
        self.git("update-ref", "refs/heads/main", self.commit.decode())
        self.raw = self.make_tag(self.commit)
        self.oid = self.tag_id(self.raw)
        self.message = self.approval(self.commit, self.oid, self.raw)
        self.peer_uids = {}
        self.owner = OwnerConfig(VERIFIER_UID, 11, 22, 33, CA_PEM, CA_PIN, self.issue)
        self.calls = []
        self.issued = []
        self.now_ns = NOT_AFTER * 10**9 - 1
        self.before_connect = None
        self.before_receive = None
        self.after_receive = None
        self.advertise_response = None
        self.malformed_advertisement = False
        self.redirect = False

        def peer_credentials(peer, level, option, size):
            self.assertEqual((level, option, size), (socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
            return struct.pack("=iII", 1, self.peer_uids[peer], 1)

        self.enterContext(patch.object(socket, "SO_PEERCRED", 17, create=True))
        self.enterContext(patch.object(socket.socket, "getsockopt", new=peer_credentials))
        self.enterContext(patch("tag_broker.os.geteuid", return_value=65002))
        self.overflow_file = self.enterContext(
            patch("tag_broker.open", mock_open(read_data=b"65534\n"), create=True),
        )
        self.enterContext(patch("tag_broker.http.client.HTTPSConnection", self.connection))
        self.enterContext(patch("tag_broker.time.time_ns", lambda: self.now_ns))

    def peer(self, message=None, uid=VERIFIER_UID):
        reader, writer = socket.socketpair()
        self.addCleanup(reader.close)
        self.peer_uids[reader] = uid
        with writer:
            writer.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 64 * 1024)
            writer.settimeout(2)
            writer.sendall(self.message if message is None else message)
        return reader

    def git(self, *args, data=b""):
        return subprocess.run(
            ["/usr/bin/git", f"--git-dir={self.repo}", *args], cwd=self.path, env=self.env,
            check=True, input=data, capture_output=True, timeout=5,
        ).stdout

    @staticmethod
    def make_tag(commit, message=b"fixture"):
        return (
            b"object " + commit + b"\ntype commit\ntag v1.2.3\n"
            b"tagger Fixture <fixture@example.invalid> 0 +0000\n\n" + message
            + b"\n-----BEGIN PGP SIGNATURE-----\n\nAA==\n-----END PGP SIGNATURE-----\n"
        )

    @staticmethod
    def tag_id(raw):
        return hashlib.sha1(f"tag {len(raw)}\0".encode() + raw, usedforsecurity=False).hexdigest().encode()

    @staticmethod
    def approval(commit, oid, raw, deadline=str(NOT_AFTER).encode("ascii")):
        return b"\n".join((b"bedrock-tag-approval/v2", REF, commit, oid, deadline, raw))

    def issue(self, *ids):
        self.issued.append(ids)
        return b"synthetic-placeholder"

    def connection(self, host, port, timeout, context):
        self.assertEqual((host, port, timeout), ("github.com", 443, 15))
        self.assertTrue(context.check_hostname)
        self.assertEqual(context.verify_mode, ssl.CERT_REQUIRED)
        self.assertIsNone(context.keylog_filename)
        self.assertEqual(context.get_ca_certs(binary_form=True), [ssl.PEM_cert_to_DER_cert(CA_PEM.decode("ascii"))])
        return self

    def connect(self):
        if self.before_connect:
            self.before_connect()

    def request(self, method, path, *, body, headers):
        self.calls.append((method, path))
        self.assertTrue(headers["Authorization"].startswith("Basic "))
        self.assertEqual(headers["Connection"], "close")
        if (method, path) == ADVERTISE:
            self.assertIsNone(body)
            if self.redirect:
                self.response = http_response(ADVERT_TYPE, b"", 307)
                return
            advertisement = b"001f# service=git-receive-pack\n0000" + self.git(
                "receive-pack", "--stateless-rpc", "--advertise-refs", str(self.repo),
            )
            if self.malformed_advertisement:
                advertisement = advertisement[:-1]
            reply = self.advertise_response or http_response
            self.response = reply(ADVERT_TYPE, advertisement)
        elif (method, path) == RECEIVE:
            self.assertEqual(headers["Content-Type"], "application/x-git-receive-pack-request")
            if self.before_receive:
                self.before_receive()
            status = self.git("receive-pack", "--stateless-rpc", str(self.repo), data=body)
            self.response = self.after_receive(status) if self.after_receive else http_response(RESULT_TYPE, status)
        else:
            self.fail(f"unexpected outgoing request {(method, path)}")

    def getresponse(self):
        if isinstance(self.response, BaseException):
            raise self.response
        return self.response

    def close(self):
        pass

    def set_ref(self, raw):
        oid = self.git("hash-object", "-w", "-t", "tag", "--stdin", data=raw).strip()
        self.git("update-ref", REF.decode(), oid.decode())

    def stored(self):
        return self.git("cat-file", "tag", REF.decode())

    def test_exact_private_egress_and_tag_bytes(self):
        before = self.git("cat-file", "--batch-check=%(objecttype)", "--batch-all-objects").splitlines()
        self.assertEqual(serve_once(self.peer(), self.owner), self.oid.decode())
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.issued, [(11, 22, 33)])
        self.assertEqual(self.stored(), self.raw)
        after = self.git("cat-file", "--batch-check=%(objecttype)", "--batch-all-objects").splitlines()
        self.assertEqual(sorted(after), sorted(before + [b"tag"]))
        self.assertEqual(self.git("for-each-ref", "--format=%(refname)").splitlines(), [b"refs/heads/main", REF])

    def test_chunked_advertisement_and_status_create_exact_tag(self):
        self.advertise_response = chunked_response
        self.after_receive = lambda body: chunked_response(RESULT_TYPE, body)
        self.assertEqual(serve_once(self.peer(), self.owner), self.oid.decode())
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.stored(), self.raw)

    def test_missing_owner_wrong_peer_and_invalid_approval_never_get_credential(self):
        with self.assertRaisesRegex(Refused, "owner configuration"):
            serve_once(self.peer())
        with patch("tag_broker.os.geteuid", return_value=0), self.assertRaises(Refused):
            serve_once(self.peer(), self.owner)
        with self.assertRaisesRegex(Refused, "Unix stream"):
            serve_once(object(), self.owner)
        with self.assertRaisesRegex(Refused, "UID"):
            serve_once(self.peer(uid=VERIFIER_UID + 1), self.owner)
        with self.assertRaisesRegex(Refused, "differs"):
            serve_once(self.peer(self.approval(self.commit, self.oid, self.make_tag(self.commit, b"tampered"))), self.owner)
        with self.assertRaises(Refused):
            serve_once(self.peer(self.message.replace(REF, b"refs/heads/main")), self.owner)
        with self.assertRaises(Refused):
            serve_once(self.peer(self.message + b"x" * 17000), self.owner)
        self.assertEqual(self.issued, [])
        self.assertEqual(self.calls, [])

    def test_invalid_deadlines_and_legacy_frames_never_get_credential(self):
        for expiry in (b"", b"0", b"-1", b"+1", b"00001", b"123.0", b"1e9", b" 123", b"123\r", b"1" * 13):
            with self.subTest(expiry=expiry), self.assertRaisesRegex(Refused, "deadline"):
                serve_once(self.peer(self.approval(self.commit, self.oid, self.raw, expiry)), self.owner)
        legacy = b"\n".join((b"bedrock-tag-approval/v1", REF, self.commit, self.oid, self.raw))
        with self.assertRaises(Refused):
            serve_once(self.peer(legacy), self.owner)
        without_expiry = legacy.replace(b"approval/v1", b"approval/v2", 1)
        with self.assertRaisesRegex(Refused, "deadline"):
            serve_once(self.peer(without_expiry), self.owner)
        self.assertEqual((self.issued, self.calls), ([], []))

    def test_expired_frame_never_gets_credential(self):
        self.now_ns = NOT_AFTER * 10**9
        with self.assertRaisesRegex(Refused, "expired before tag POST"):
            serve_once(self.peer(), self.owner)
        self.assertEqual((self.issued, self.calls), ([], []))

    def test_slow_issuer_expires_before_discovery(self):
        def slow_issuer(*ids):
            token = self.issue(*ids)
            self.now_ns = NOT_AFTER * 10**9
            return token

        with self.assertRaisesRegex(Refused, "expired before tag POST"):
            serve_once(self.peer(), replace(self.owner, issue_token=slow_issuer))
        self.assertEqual((self.issued, self.calls), ([(11, 22, 33)], []))

    def test_slow_discovery_expires_before_post(self):
        def slow_discovery(content_type, body):
            self.now_ns = NOT_AFTER * 10**9
            return http_response(content_type, body)

        self.advertise_response = slow_discovery
        with self.assertRaisesRegex(Refused, "expired before tag POST"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE])
        self.assertEqual(self.git("for-each-ref", "--format=%(refname)"), b"refs/heads/main\n")

    def test_slow_post_connection_expires_before_dispatch(self):
        def slow_connect():
            if self.calls:
                self.now_ns = NOT_AFTER * 10**9

        self.before_connect = slow_connect
        with self.assertRaisesRegex(Refused, "expired before tag POST"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE])
        self.assertEqual(self.git("for-each-ref", "--format=%(refname)"), b"refs/heads/main\n")

    def test_failed_post_connection_is_a_definite_refusal(self):
        def failed_connect():
            if self.calls:
                raise ConnectionResetError("fixture TLS failure before request")

        self.before_connect = failed_connect
        with self.assertRaisesRegex(Refused, "exchange failed before tag POST"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE])

    def test_overflow_uid_and_missing_or_invalid_kernel_evidence_refuse_before_token(self):
        for evidence, reason in (
            (f"{VERIFIER_UID}\n".encode(), "overflow UID cannot be"),
            (b"", "invalid Linux kernel"),
            (b"4294967295\n", "invalid Linux kernel"),
            (b"65534\njunk extra", "invalid Linux kernel"),
        ):
            with self.subTest(evidence=evidence):
                read_proc = mock_open(read_data=evidence)
                with patch("tag_broker.open", read_proc), self.assertRaisesRegex(Refused, reason):
                    serve_once(self.peer(), self.owner)
                read_proc.assert_called_once_with(OVERFLOW_PATH, "rb")
        with patch("tag_broker.open", side_effect=FileNotFoundError), self.assertRaisesRegex(Refused, "unavailable"):
            serve_once(self.peer(), self.owner)
        self.assertEqual((self.issued, self.calls), ([], []))

    def test_pinned_ca_mismatch_and_invalid_anchors_refuse_before_token(self):
        with self.assertRaisesRegex(Refused, "SHA-256 pin"):
            serve_once(self.peer(), replace(self.owner, ca_pem=CA_PEM + b"\n"))
        corrupt_pem = b"not a certificate\n"
        with self.assertRaisesRegex(Refused, "invalid pinned"):
            serve_once(self.peer(), replace(
                self.owner, ca_pem=corrupt_pem, ca_pem_sha256=hashlib.sha256(corrupt_pem).hexdigest(),
            ))
        self.assertEqual((self.issued, self.calls), ([], []))

    def test_ambient_tls_and_key_logging_refuse_before_token(self):
        path = self.path / "must-not-be-opened"
        for name in ("SSLKEYLOGFILE", "SSL_CERT_FILE", "SSL_CERT_DIR", "OPENSSL_CONF", "OPENSSL_MODULES"):
            with self.subTest(name=name), patch.dict(os.environ, {name: str(path)}):
                with self.assertRaisesRegex(Refused, "ambient OpenSSL"):
                    serve_once(self.peer(), self.owner)
        self.assertFalse(path.exists())
        self.assertEqual((self.issued, self.calls), ([], []))

    def test_existing_identical_tag_is_not_written(self):
        self.set_ref(self.raw)
        with self.assertRaisesRegex(Refused, "already exists"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE])

    def test_concurrent_different_tag_is_not_overwritten(self):
        other = self.make_tag(self.commit, b"other")
        self.before_receive = lambda: self.set_ref(other)
        with self.assertRaisesRegex(UncertainWrite, "read-only access; do not retry"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.stored(), other)

    def test_concurrent_identical_tag_is_not_reported_as_created(self):
        self.before_receive = lambda: self.set_ref(self.raw)
        with self.assertRaises(UncertainWrite):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.stored(), self.raw)

    def test_redirect_malformed_advertisement_and_missing_atomic_stop_before_post(self):
        for mode in ("redirect", "malformed_advertisement"):
            with self.subTest(mode=mode):
                setattr(self, mode, True)
                with self.assertRaises(Refused):
                    serve_once(self.peer(), self.owner)
                setattr(self, mode, False)
        self.git("config", "receive.advertiseAtomic", "false")
        with self.assertRaisesRegex(Refused, "atomic"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE] * 3)

    def test_missing_remote_commit_cannot_create_tag(self):
        missing = b"1" * 40
        raw = self.make_tag(missing)
        with self.assertRaises(UncertainWrite):
            serve_once(self.peer(self.approval(missing, self.tag_id(raw), raw)), self.owner)
        self.assertEqual(self.git("for-each-ref", "--format=%(refname)"), b"refs/heads/main\n")

    def test_post_dispatch_unconfirmed_responses_are_uncertain_without_retry(self):
        for reply in (
            ConnectionResetError("fixture reply lost"),
            KeyboardInterrupt(),
            http_response(RESULT_TYPE, b"", 500),
            http_response("text/html", b""),
            http_response(RESULT_TYPE, b"0010broken"),
            http_response(RESULT_TYPE, b"x" * (16 * 1024 + 1)),
        ):
            with self.subTest(reply=type(reply).__name__):
                self.calls.clear()
                self.after_receive = lambda _: reply
                with self.assertRaisesRegex(UncertainWrite, "read-only access; do not retry"):
                    serve_once(self.peer(), self.owner)
                self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
                self.assertEqual(self.stored(), self.raw)
                self.git("update-ref", "-d", REF.decode())

    def test_complete_git_status_in_truncated_http_response_is_uncertain(self):
        self.after_receive = lambda body: http_response(
            RESULT_TYPE, body, framing=f"Content-Length: {len(body) + 4}\r\n".encode("ascii"),
        )
        with self.assertRaisesRegex(UncertainWrite, "read-only access; do not retry"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.stored(), self.raw)

    def test_ambiguous_advertisement_framing_stops_before_post(self):
        for framing in (
            b"",
            b"Content-Length: +1\r\n",
            b"Content-Length: 1, 1\r\n",
            b"Content-Length: 1\r\nContent-Length: 2\r\n",
            b"Content-Length: 1\r\nContent-Length: 1\r\n",
            CHUNKED + b"Content-Length: 1\r\n",
            CHUNKED + CHUNKED,
            b"Transfer-Encoding: gzip, chunked\r\n",
            b"Content-Length: 1\r\n Transfer-Encoding: chunked\r\n",
            b"Content-Length: 1\r\nTransfer-Encoding : chunked\r\n",
        ):
            with self.subTest(framing=framing):
                self.calls.clear()
                self.advertise_response = lambda content_type, body: http_response(content_type, body, framing=framing)
                with self.assertRaisesRegex(Refused, "framing headers|Content-Length|transfer coding"):
                    serve_once(self.peer(), self.owner)
                self.assertEqual(self.calls, [ADVERTISE])

    def test_conflicting_post_framing_is_uncertain_despite_complete_git_status(self):
        for name in ("conflicting lengths", "transfer coding with length", "overlong fixed body"):
            with self.subTest(name=name):
                def respond(body):
                    length = f"Content-Length: {len(body)}\r\n".encode("ascii")
                    if name == "conflicting lengths":
                        return http_response(RESULT_TYPE, body, framing=length + b"Content-Length: 999\r\n")
                    if name == "transfer coding with length":
                        return http_response(RESULT_TYPE, chunk(body) + b"0\r\n\r\n", framing=CHUNKED + length)
                    return http_response(RESULT_TYPE, body + b"x", framing=length)

                self.after_receive = respond
                self.assert_uncertain_after_git_write()

    def test_incomplete_or_invalid_chunked_post_is_uncertain_despite_git_status(self):
        complete_trailer = b"X-Fixture: present\r\n"
        for name, tail in (
            ("no last chunk", b""),
            ("no final blank", b"0\r\n"),
            ("no final blank after trailer", b"0\r\n" + complete_trailer),
            ("bare LF terminator", b"0\r\n\n"),
            ("bad trailer", b"0\r\nmissing-colon\r\n\r\n"),
            ("forbidden framing trailer", b"0\r\nContent-Length: 1\r\n\r\n"),
            ("malformed chunk extension", b'0;invalid="unclosed\r\n\r\n'),
            ("body above bound", b"4001\r\n"),
            ("chunk size line above bound", b"0;" + b"x" * 8192 + b"\r\n"),
            ("total metadata above bound", b"0\r\n" + (b"X: " + b"x" * 4096 + b"\r\n") * 16 + b"\r\n"),
            ("trailing wire data", b"0\r\n\r\nextra"),
        ):
            with self.subTest(name=name):
                self.after_receive = lambda body: http_response(RESULT_TYPE, chunk(body) + tail, framing=CHUNKED)
                self.assert_uncertain_after_git_write()

    def test_chunk_data_requires_crlf_and_full_declared_length(self):
        for delimiter in (b"\n", b""):
            with self.subTest(delimiter=delimiter):
                self.after_receive = lambda body: http_response(
                    RESULT_TYPE, chunk(body)[:-2] + delimiter, framing=CHUNKED,
                )
                self.assert_uncertain_after_git_write()
        self.after_receive = lambda body: http_response(
            RESULT_TYPE, f"{len(body) + 1:x}\r\n".encode("ascii") + body, framing=CHUNKED,
        )
        self.assert_uncertain_after_git_write()

    def assert_uncertain_after_git_write(self):
        self.calls.clear()
        with self.assertRaisesRegex(UncertainWrite, "read-only access; do not retry"):
            serve_once(self.peer(), self.owner)
        self.assertEqual(self.calls, [ADVERTISE, RECEIVE])
        self.assertEqual(self.stored(), self.raw)
        self.git("update-ref", "-d", REF.decode())


@unittest.skipUnless(sys.platform == "linux", "real procfs proof requires Linux")
class LinuxKernelEvidenceTest(unittest.TestCase):
    def test_reads_real_kernel_overflow_uid(self):
        self.assertEqual(_kernel_overflow_uid(), int(Path(OVERFLOW_PATH).read_bytes()))
