"""Private, one-shot egress broker for an independently verified Bedrock tag."""

import base64
import hashlib
import http.client
import os
import re
import socket
import ssl
import struct
import time
import zlib
from collections.abc import Callable
from dataclasses import dataclass

HOST = "github.com"
REPOSITORY = "/cloudyfolks-io/bedrock.git"
APPROVAL = b"bedrock-tag-approval/v2"
TAG_LIMIT = 16 * 1024
TIMEOUT = 15
OID = rb"(?!0{40}$)[0-9a-f]{40}"
ZERO = b"0" * 40
OVERFLOW_UID_PATH = "/proc/sys/kernel/overflowuid"
HTTP_TOKEN = rb"[!#$%&'*+\-.^_`|~0-9A-Za-z]+"
HTTP_QUOTED = rb'"(?:[\t \x21\x23-\x5b\x5d-\x7e\x80-\xff]|\\[\t \x21-\x7e\x80-\xff])*"'
CHUNK_LINE = re.compile(
    rb"([0-9a-fA-F]+)(?:[ \t]*;[ \t]*" + HTTP_TOKEN
    + rb"(?:[ \t]*=[ \t]*(?:" + HTTP_TOKEN + rb"|" + HTTP_QUOTED + rb"))?)*"
)
TRAILER_LINE = re.compile(rb"(" + HTTP_TOKEN + rb"):[\t \x21-\x7e\x80-\xff]*")
FORBIDDEN_TRAILERS = {
    b"connection", b"content-encoding", b"content-length", b"content-type",
    b"host", b"trailer", b"transfer-encoding",
}


class Refused(ValueError):
    pass


class UncertainWrite(RuntimeError):
    """The POST was attempted without exact success confirmation. Never retry it."""


@dataclass(frozen=True)
class OwnerConfig:
    verifier_uid: int
    app_id: int
    installation_id: int
    repository_id: int
    ca_pem: bytes
    ca_pem_sha256: str
    # Owner-managed issuer, outside the writer and approval channel.
    issue_token: Callable[[int, int, int], bytes]


def _kernel_overflow_uid():
    try:
        with open(OVERFLOW_UID_PATH, "rb") as stream:
            evidence = stream.read(12)
    except OSError:
        raise Refused("Linux kernel overflow UID evidence unavailable") from None
    if not re.fullmatch(rb"(?:0|[1-9][0-9]{0,9})\n", evidence) or int(evidence) >= 2**32 - 1:
        raise Refused("invalid Linux kernel overflow UID evidence")
    return int(evidence)


def _read_approval(peer, verifier_uid):
    if (
        type(peer) is not socket.socket
        or peer.family != socket.AF_UNIX
        or peer.type != socket.SOCK_STREAM
        or not hasattr(socket, "SO_PEERCRED")
    ):
        raise Refused("connected Linux Unix stream with peer credentials required")
    _, uid, _ = struct.unpack("=iII", peer.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
    if uid != verifier_uid:
        raise Refused("untrusted verifier UID")

    limit = TAG_LIMIT + 512
    deadline = time.monotonic() + TIMEOUT
    message = bytearray()
    while len(message) <= limit:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise Refused("approval read timed out")
        peer.settimeout(remaining)
        chunk = peer.recv(limit + 1 - len(message))
        if not chunk:
            break
        message.extend(chunk)
    if len(message) > limit:
        raise Refused("oversized approval")
    return _parse_approval(bytes(message))


def _parse_approval(message):
    try:
        schema, ref, target, oid, not_after, raw = message.split(b"\n", 5)
    except ValueError:
        raise Refused("invalid approval frame") from None

    if (
        schema != APPROVAL
        or not re.fullmatch(rb"refs/tags/v[0-9][0-9A-Za-z_.-]{0,126}", ref)
        or b".." in ref or ref.endswith((b".", b".lock"))
        or not re.fullmatch(OID, target) or not re.fullmatch(OID, oid)
        or not re.fullmatch(rb"[1-9][0-9]{0,11}", not_after)
        or not 0 < len(raw) <= TAG_LIMIT
    ):
        raise Refused("invalid approved ref, object ID, deadline, or size")
    headers, _, body = raw.partition(b"\n\n")
    lines = headers.split(b"\n")
    expected = [b"object " + target, b"type commit", b"tag " + ref.removeprefix(b"refs/tags/")]
    if (
        len(lines) != 4 or lines[:3] != expected or not lines[3].startswith(b"tagger ")
        or b"\n-----BEGIN PGP SIGNATURE-----\n" not in b"\n" + body
        or not body.endswith(b"\n-----END PGP SIGNATURE-----\n")
        or _sha1(f"tag {len(raw)}\0".encode("ascii") + raw).hex().encode("ascii") != oid
    ):
        raise Refused("tag object differs from the approval")
    return ref, oid, raw, int(not_after)


def _require_fresh(not_after):
    if time.time_ns() >= not_after * 10**9:
        raise Refused("pre-tag approval expired before tag POST")


def _sha1(data):
    # Git's SHA-1 object format. Signature trust stays with the verifier.
    return hashlib.sha1(data, usedforsecurity=False).digest()


def _packet(payload):
    return f"{len(payload) + 4:04x}".encode("ascii") + payload


def _read_packets(data):
    offset = 0
    while offset < len(data):
        header = data[offset:offset + 4]
        if not re.fullmatch(rb"[0-9a-f]{4}", header):
            raise Refused("invalid Git packet header")
        size = int(header, 16)
        if size == 0:
            yield None
            offset += 4
        elif 4 < size <= 65520 and offset + size <= len(data):
            yield data[offset + 4:offset + size]
            offset += size
        else:
            raise Refused("invalid Git packet size")


def _require_absent(data, ref):
    packets = iter(_read_packets(data))
    if next(packets, b"") != b"# service=git-receive-pack\n" or next(packets, b"") is not None:
        raise Refused("invalid Git receive-pack advertisement")
    first = next(packets, None)
    if first is None:
        raise Refused("missing Git receive-pack capabilities")
    first_ref, separator, advertised = first.partition(b"\0")
    capabilities = set(advertised.split())
    object_formats = {item for item in capabilities if item.startswith(b"object-format=")}
    if (
        not separator or not {b"atomic", b"report-status"} <= capabilities
        or (object_formats and object_formats != {b"object-format=sha1"})
    ):
        raise Refused("atomic SHA-1 receive-pack with status reporting required")
    _check_advertised_ref(first_ref, ref)
    for line in packets:
        if line is None:
            if next(packets, b"") != b"":
                raise Refused("unexpected Git advertisement data")
            return
        _check_advertised_ref(line, ref)
    raise Refused("unterminated Git advertisement")


def _check_advertised_ref(line, ref):
    oid, sep, name = line.rstrip(b"\n").partition(b" ")
    if not sep or not re.fullmatch(rb"[0-9a-f]{40}", oid) or not name or b"\0" in name:
        raise Refused("invalid advertised ref")
    if name in (ref, ref + b"^{}"):
        raise Refused("version ref already exists")


def _receive_request(ref, oid, raw):
    # One zero-old-ID command and one undeltified tag object. The commit already
    # exists on approved main; never accept a pack or ref commands from a caller.
    length, remaining = len(raw) & 15, len(raw) >> 4
    header = bytearray((0x40 | length | (0x80 if remaining else 0),))
    while remaining:
        digit, remaining = remaining & 127, remaining >> 7
        header.append(digit | (0x80 if remaining else 0))
    pack = b"PACK" + struct.pack(">II", 2, 1) + header + zlib.compress(raw)
    command = _packet(ZERO + b" " + oid + b" " + ref + b"\0report-status atomic\n")
    return command + b"0000" + pack + _sha1(pack)


def _owner_tls(owner):
    # The launcher must also clear its environment before Python imports OpenSSL.
    if any(
        name.startswith(("OPENSSL_", "SSL_")) or name in ("SSLKEYLOGFILE", "RANDFILE", "CTLOG_FILE")
        for name in os.environ
    ):
        raise Refused("ambient OpenSSL settings are forbidden")
    if (
        type(owner.ca_pem) is not bytes or not owner.ca_pem
        or type(owner.ca_pem_sha256) is not str
        or hashlib.sha256(owner.ca_pem).hexdigest() != owner.ca_pem_sha256
    ):
        raise Refused("owner CA bundle does not match its SHA-256 pin")
    try:
        context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        context.keylog_filename = None
        context.load_verify_locations(cadata=owner.ca_pem.decode("ascii"))
    except (OSError, ValueError):
        raise Refused("invalid pinned owner CA bundle") from None
    if not context.get_ca_certs():
        raise Refused("pinned owner CA bundle contains no trusted CA")
    return context


def _read_chunked(stream, limit):
    result = bytearray()
    framing_left = 64 * 1024

    def read_line():
        nonlocal framing_left
        line_limit = min(8192, framing_left)
        line = stream.readline(line_limit + 1)
        if len(line) > line_limit or not line.endswith(b"\r\n"):
            raise Refused("invalid or excessive Git HTTPS chunk framing")
        framing_left -= len(line)
        return line[:-2]

    while True:
        match = CHUNK_LINE.fullmatch(read_line())
        if not match:
            raise Refused("invalid Git HTTPS chunk size or extension")
        digits = match[1].lstrip(b"0")
        if not digits:
            break
        remaining = limit - len(result)
        if len(digits) > len(f"{remaining:x}") or (size := int(digits, 16)) > remaining:
            raise Refused("Git HTTPS response exceeds the limit")
        data = stream.read(size)
        if len(data) != size or stream.read(2) != b"\r\n":
            raise Refused("incomplete Git HTTPS chunk data or delimiter")
        result.extend(data)

    while trailer := read_line():
        match = TRAILER_LINE.fullmatch(trailer)
        if not match or match[1].lower() in FORBIDDEN_TRAILERS:
            raise Refused("invalid Git HTTPS trailer")
    return bytes(result)


def _read_http_body(response, limit):
    headers = response.headers
    lengths = headers.get_all("Content-Length", ())
    codings = headers.get_all("Transfer-Encoding", ())
    if (
        headers.defects or any("\n" in value or "\r" in value for _, value in headers.raw_items())
        or len(lengths) + len(codings) != 1
    ):
        raise Refused("missing, invalid, or ambiguous Git HTTPS framing headers")

    # HTTPResponse.begin() leaves fp at the body. Its decoded read can accept
    # EOF before the final chunk CRLF and hides bytes past Content-Length.
    stream = response.fp
    if stream is None:
        raise Refused("Git HTTPS response has no body stream")
    if codings:
        if response.version != 11 or codings[0].strip(" \t").lower() != "chunked":
            raise Refused("unsupported Git HTTPS transfer coding")
        result = _read_chunked(stream, limit)
    else:
        text = lengths[0].strip(" \t")
        if not re.fullmatch(r"[0-9]+", text):
            raise Refused("invalid Git HTTPS Content-Length")
        digits = text.lstrip("0") or "0"
        if len(digits) > len(str(limit)) or (length := int(digits)) > limit:
            raise Refused("Git HTTPS response exceeds the limit")
        result = stream.read(length)
        if len(result) != length:
            raise Refused("Git HTTPS response ended before its declared length")
    # Each request asks the peer to close and carries exactly one response.
    if stream.read(1):
        raise Refused("unexpected data after the Git HTTPS response body")
    return result


def _broker_http(auth, context, *, not_after, receive=None):
    # No caller-controlled HTTP method, path, host, headers or request body.
    service = "application/x-git-receive-pack"
    if receive is None:
        method = "GET"
        receive_body = None
        path = REPOSITORY + "/info/refs?service=git-receive-pack"
        response_type, limit = service + "-advertisement", 8 * 1024**2
        headers = {"Authorization": auth, "Accept": response_type}
    else:
        ref, receive_body = receive
        method = "POST"
        path = REPOSITORY + "/git-receive-pack"
        response_type, limit = service + "-result", 16 * 1024
        headers = {"Authorization": auth, "Accept": response_type, "Content-Type": service + "-request"}

    headers["Connection"] = "close"
    attempted_post = False
    try:
        conn = http.client.HTTPSConnection(HOST, port=443, timeout=TIMEOUT, context=context)
        try:
            # DNS and the TLS handshake can overrun the deadline without dispatching a POST.
            conn.connect()
            _require_fresh(not_after)
            attempted_post = receive is not None
            conn.request(method, path, body=receive_body, headers=headers)
            with conn.getresponse() as response:
                if response.status != 200 or response.getheader("Content-Type") != response_type:
                    raise Refused("Git HTTPS endpoint returned an unexpected result")
                result = _read_http_body(response, limit)
                if attempted_post and list(_read_packets(result)) != [b"unpack ok\n", b"ok " + ref + b"\n", None]:
                    raise Refused("Git did not confirm the exact new tag")
                return result
        finally:
            conn.close()
    except BaseException as exc:
        if attempted_post:
            raise UncertainWrite("tag write unconfirmed; reconcile with read-only access; do not retry") from None
        if isinstance(exc, Refused):
            raise
        raise Refused("Git HTTPS exchange failed before tag POST") from None


def serve_once(peer, owner: OwnerConfig | None = None) -> str:
    """Owner's isolated broker calls this on a connected, private verifier socket."""
    broker_uid = os.geteuid()
    if (
        broker_uid == 0 or owner is None or not callable(owner.issue_token)
        or any(type(value) is not int or value <= 0 for value in (
            owner.verifier_uid, owner.app_id, owner.installation_id, owner.repository_id,
        ))
        or owner.verifier_uid >= 2**32 - 1
        or owner.verifier_uid == broker_uid
    ):
        raise Refused("trusted owner configuration required")
    if owner.verifier_uid == _kernel_overflow_uid():
        raise Refused("kernel overflow UID cannot be the trusted verifier")
    try:
        ref, oid, raw, not_after = _read_approval(peer, owner.verifier_uid)
    except OSError:
        raise Refused("could not read approval from the verifier") from None

    context = _owner_tls(owner)
    _require_fresh(not_after)
    try:
        token = owner.issue_token(owner.app_id, owner.installation_id, owner.repository_id)
    except Exception:
        raise Refused("private installation credential unavailable") from None
    if type(token) is not bytes or not 0 < len(token) <= 4096:
        raise Refused("private installation credential unavailable")
    auth = "Basic " + base64.b64encode(b"x-access-token:" + token).decode("ascii")
    del token

    _require_fresh(not_after)
    _require_absent(_broker_http(auth, context, not_after=not_after), ref)
    body = _receive_request(ref, oid, raw)
    _require_fresh(not_after)
    _broker_http(auth, context, not_after=not_after, receive=(ref, body))
    return oid.decode("ascii")


if __name__ == "__main__":
    raise SystemExit("Bedrock tag broker has no owner deployment configuration.")
