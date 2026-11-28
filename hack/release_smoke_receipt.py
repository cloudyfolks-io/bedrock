#!/usr/bin/env python3
"""Validate the JSON body of an authenticated Bedrock smoke receipt.

The caller verifies the annotated tag signature and target. Derive the receipt
hash and primary fingerprint from that verification. Build the expected binding
from the tag, qualified run/attempt metadata, and independently verified image
and asset bytes. Parsing alone only provides coordinates for read-only lookups.
The trusted signer attests the desktop results and evidence hashes after build.
The stage evidence lives outside the staged build artifact.
"""

import argparse
import hashlib
import json
import os
import re
import stat
import sys

MAX_JSON_BYTES = 4096
REPOSITORY = "cloudyfolks-io/bedrock"
TAG = r"v[0-9][0-9A-Za-z_.-]{0,126}"
SHA256 = r"(?!0{64}$)[0-9a-f]{64}"
INDEX = "sha256:" + SHA256
FINGERPRINT = r"(?:[0-9A-F]{40}|[0-9A-F]{64})"
FABRIC_REF = re.compile(r"ghcr\.io/cloudyfolks-io/fabric:(" + TAG + ")@" + INDEX)
STRING_FIELDS = {
    "repository": re.escape(REPOSITORY),
    "tag": TAG,
    "source_sha": r"(?!0{40}$)[0-9a-f]{40}",
    "bedrock_index": INDEX,
    "fabric_ref": FABRIC_REF,
    "bundle_sha256": SHA256,
    "sha256sums_sha256": SHA256,
    "artifact_digest": INDEX,
}
ID_FIELDS = ("run_id", "run_attempt", "artifact_id")
STAGES = ("forward", "fresh_install_sqlite", "databases", "teardown")


def _unique(items):
    result = dict(items)
    if len(result) != len(items):
        raise ValueError("duplicate JSON field")
    return result


def _load_json(data):
    if not 0 < len(data) <= MAX_JSON_BYTES:
        raise ValueError("JSON size out of range")
    try:
        return json.loads(data.decode("utf-8"), object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError, RecursionError) as exc:
        raise ValueError("invalid UTF-8 JSON") from exc


def _require_fields(value, fields, name):
    if not isinstance(value, dict) or value.keys() != set(fields):
        raise ValueError(f"unexpected fields in {name}")


def _matches(pattern, value):
    return isinstance(value, str) and re.fullmatch(pattern, value) is not None


def _check_tag(tag):
    if ".." in tag or tag.endswith((".", ".lock")):
        raise ValueError("invalid release tag")


def _check_binding(binding):
    _require_fields(binding, (*STRING_FIELDS, *ID_FIELDS), "release binding")
    for field, pattern in STRING_FIELDS.items():
        if not _matches(pattern, binding[field]):
            raise ValueError(f"invalid {field}")
    _check_tag(binding["tag"])
    _check_tag(FABRIC_REF.fullmatch(binding["fabric_ref"])[1])
    for field in ID_FIELDS:
        value = binding[field]
        if type(value) is not int or not 0 < value < 2**63:
            raise ValueError(f"invalid {field}")


def parse_receipt(data):
    """Parse a schema-v1 receipt; the Fabric tag and index share one OCI reference."""
    receipt = _load_json(data)
    _require_fields(receipt, ("schema", "binding", "stages"), "receipt")
    if type(receipt["schema"]) is not int or receipt["schema"] != 1:
        raise ValueError("unsupported receipt schema")
    _check_binding(receipt["binding"])
    _require_fields(receipt["stages"], STAGES, "stages")
    for name, stage in receipt["stages"].items():
        _require_fields(stage, ("result", "evidence_sha256"), name)
        if stage["result"] != "pass" or not _matches(SHA256, stage["evidence_sha256"]):
            raise ValueError(f"missing passing evidence for {name}")
    return receipt


def validate_receipt(data, *, expected, verified_receipt_sha256, verified_signer, allowed_signers):
    """Match the authenticated receipt to the caller's independently verified binding."""
    if type(data) is not bytes:
        raise ValueError("receipt must be immutable bytes")
    if (
        not _matches(SHA256, verified_receipt_sha256)
        or hashlib.sha256(data).hexdigest() != verified_receipt_sha256
    ):
        raise ValueError("receipt differs from authenticated bytes")
    allowed_signers = tuple(allowed_signers)
    if not allowed_signers or not all(_matches(FINGERPRINT, key) for key in allowed_signers):
        raise ValueError("invalid signer allowlist")
    if verified_signer not in allowed_signers:
        raise ValueError("receipt signer is not allowed")
    receipt = parse_receipt(data)
    _check_binding(expected)
    for field in expected:
        if receipt["binding"][field] != expected[field]:
            raise ValueError(f"receipt binding mismatch: {field}")
    return receipt


def _read_json_file(path):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            raise ValueError("JSON input must be a regular file")
        return handle.read(MAX_JSON_BYTES + 1)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--receipt", required=True, help="JSON body extracted from the verified tag")
    parser.add_argument("--expected-binding", required=True, help="independently verified release binding as JSON")
    parser.add_argument("--verified-receipt-sha256", required=True, help="hash of the authenticated JSON bytes")
    parser.add_argument("--verified-signer", required=True, help="primary fingerprint from signature verification")
    parser.add_argument("--allow-signer", required=True, action="append", help="trusted primary fingerprint; repeatable")
    args = parser.parse_args()
    try:
        receipt = validate_receipt(
            _read_json_file(args.receipt),
            expected=_load_json(args.expected_binding.encode("utf-8")),
            verified_receipt_sha256=args.verified_receipt_sha256,
            verified_signer=args.verified_signer,
            allowed_signers=args.allow_signer,
        )
    except (OSError, ValueError) as exc:
        parser.exit(1, f"smoke receipt rejected: {exc}\n")
    print(json.dumps(receipt, sort_keys=True))


if __name__ == "__main__":
    main()
