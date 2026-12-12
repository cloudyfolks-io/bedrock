"""Import one supplemental OCI image in the protected, owned fresh guest.

Build the independently pinned loader in hack/etcdpreload with
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o etcd-preload .
"""

import hashlib
import os
from pathlib import Path

from release_core_fresh_install import _identity
from release_core_managed_etcd import IMAGES, _uid, supplemental_etcd_archive_graph
from release_core_evidence import _json_bytes
from release_grouped_smoke import evidence_bytes, pinned_evidence
from release_smoke_forward import FORWARD_EXIT_LIMIT, checked_file, clean_guest_command_exit
from release_smoke_guest import GuestRunner, RECORD_LIMIT
from release_smoke_receipt import INDEX, SHA256, _matches, _require_fields


CHECK = "etcd-preload"
SCRIPT = Path("e2e-fresh-etcd-preload.sh")
SCRIPT_SHA256 = "8f13aee16257dc998f1cdaa7858a031b8802709d18cde0ae03b0c2e4c1a57df8"
ARCHIVE = Path("supplemental-etcd.tar")
BINARY = Path("etcd-preload")
BINARY_LIMIT = 64 * 1024**2
INPUTS = frozenset({ARCHIVE, BINARY, SCRIPT})
LOG = f"work-fresh-{CHECK}.log"
EXIT = f"work-fresh-{CHECK}-exit.json"
LIMITS = {LOG: 2048, EXIT: FORWARD_EXIT_LIMIT}
SCHEMA = "bedrock-fresh-etcd-preload/v2"


def preload_script():
    raw = Path(__file__).with_name(SCRIPT.name).read_bytes()
    if hashlib.sha256(raw).hexdigest() != SCRIPT_SHA256:
        raise ValueError("installed etcd preload script differs from the reviewed bytes")
    return raw


def _expected(run, guest_uid, image, binary_sha256):
    identity = _identity(run)
    _require_fields(image, ("ref", "digest", "manifest", "config", "archive_sha256"), "approved supplemental etcd image")
    tag = IMAGES["etcd"]
    manifest = image["manifest"]
    if (not _uid(guest_uid) or image["ref"] != tag or image["digest"] != manifest
            or not all(_matches(INDEX, value) for value in (manifest, image["config"]))
            or not _matches(SHA256, image["archive_sha256"]) or not _matches(SHA256, binary_sha256)):
        raise ValueError("etcd preload requires the independent guest UID and approved Linux/amd64 image graph")
    return {**identity, "schema": SCHEMA, "guest_uid": guest_uid, "archive_sha256": image["archive_sha256"],
            "binary_sha256": binary_sha256,
            "source": f"{tag.rsplit(':', 1)[0]}@{manifest}", "source_digest": manifest, "tag": tag, "tag_digest": manifest}


def capture_etcd_preload(run, runner, *, expected_guest_uid, expected_image, binary_sha256):
    """Run after the owned install supplied its kube-system UID, before the managed-etcd probe."""
    expected = _expected(run, expected_guest_uid, expected_image, binary_sha256)
    if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
            or runner.not_after != run.not_after or runner.disk is None or not runner.ready
            or runner.cleanup_attempted or runner.reap_unconfirmed or not INPUTS <= runner.input_files
            or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity
            or not os.statvfs(runner.inputs).f_flag & os.ST_RDONLY):
        raise ValueError("etcd preload requires the exact owned fresh runner and read-only handoff")
    runner.check_inputs()
    checked_file(runner.inputs / SCRIPT, SCRIPT_SHA256, RECORD_LIMIT)
    checked_file(runner.inputs / BINARY, binary_sha256, BINARY_LIMIT)
    image = supplemental_etcd_archive_graph(runner.inputs / ARCHIVE, expected["archive_sha256"], expected["tag_digest"])
    if image != expected_image:
        raise ValueError("mounted supplemental etcd graph differs from its approval pin")
    pins = runner.capture_fresh_check(
        SCRIPT, (run.guest.name, run.nonce, run.binding_sha256, expected_guest_uid,
                 expected["archive_sha256"], expected["tag_digest"], expected_image["config"], binary_sha256),
        seconds=600, check=CHECK,
    )
    with pinned_evidence(run) as directory:
        records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in LIMITS.items()}
    replay_etcd_preload(run, expected_guest_uid=expected_guest_uid, expected_image=expected_image,
                        binary_sha256=binary_sha256, records=records, capture_sha256=pins)
    return pins


def replay_etcd_preload(run, *, expected_guest_uid, expected_image, binary_sha256, records, capture_sha256):
    expected = _expected(run, expected_guest_uid, expected_image, binary_sha256)
    pins = dict(capture_sha256)
    _require_fields(records, LIMITS, "native etcd preload records")
    _require_fields(pins, LIMITS, "owned etcd preload capture pins")
    for name, limit in LIMITS.items():
        raw = records[name]
        if (type(raw) is not bytes or not 0 < len(raw) <= limit or hashlib.sha256(raw).hexdigest() != pins[name]):
            raise ValueError("etcd preload record differs from the owned guest command")
    clean_guest_command_exit(records[EXIT])
    record = _json_bytes(records[LOG], limit=LIMITS[LOG])
    if record != expected:
        raise ValueError("etcd preload did not prove both exact aliases on the owned guest")
    return {**expected, "native_sha256": pins}
