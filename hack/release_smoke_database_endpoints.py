"""Bind the disposable services-plane endpoint collector to grouped smoke.

The trusted launcher verifies the live deployed pair and admits the local
guest and seeded fixture before minting a request. Run the signed guest code
with the request JSON as its only argument. Capture its exit status and two
terminal JSONL records; validate both before writing any passing stage leaves.
"""

from datetime import datetime, timedelta, timezone
import hashlib
from ipaddress import IPv4Address, IPv4Network
import json
import re
import time

from release_smoke_receipt import INDEX, SHA256, TAG, _check_tag, _matches, _require_fields, _unique


ENGINES = {"postgresql": ("postgres", 5432, "17"), "mysql": ("mysql", 3306, "8.4")}
PROJECT = "acme-web"
PLATFORM = "bedrock-dbaas"
WIRE_IFACE = "br-services"
SERVICES_CIDR = IPv4Network("203.0.112.0/22")
IDENTITIES = frozenset(IPv4Network("203.0.115.240/29").hosts())
VIPS = frozenset(IPv4Network("203.0.113.128/26").hosts())
NS = 1_000_000_000
WINDOW_NS = 35 * NS
CLOCK_TOLERANCE_NS = 5_000_000
UUID = re.compile(r"(?!00000000-0000-0000-0000-000000000000)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}")
CONTAINER = re.compile(r"containerd://" + SHA256)
REQUEST_FIELDS = ("schema", "nonce", "binding_sha256", "cluster_uid", "guest", "version",
                  "bedrock_index", "opened_ns", "deadline_ns")


def epoch_ns(value):
    return (value - datetime(1970, 1, 1, tzinfo=timezone.utc)) // timedelta(microseconds=1) * 1000


def database_name(request, engine):
    return f"smoke-{request['nonce']}-{ENGINES[engine][0]}"


def validate_request(request):
    _require_fields(request, REQUEST_FIELDS, "endpoint request")
    if (type(request["schema"]) is not int or request["schema"] != 1
            or not _matches(r"[0-9a-f]{12}4[0-9a-f]{3}[89ab][0-9a-f]{15}", request["nonce"])
            or not _matches(SHA256, request["binding_sha256"])
            or not _matches(UUID, request["cluster_uid"])
            or not _matches(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", request["guest"])
            or not _matches(TAG, request["version"]) or not _matches(INDEX, request["bedrock_index"])
            or type(request["opened_ns"]) is not int or type(request["deadline_ns"]) is not int
            or not 0 < request["opened_ns"] < request["deadline_ns"] < 2**63):
        raise ValueError("invalid endpoint request")
    _check_tag(request["version"])


def endpoint_request(run, inputs, *, guest, cluster_uid):
    """Mint a challenge using the coordinator's checked release and deadline."""
    binding = dict(inputs["binding"])
    digest = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    if run.stage != "databases" or digest != run.binding_sha256:
        raise ValueError("endpoint request differs from grouped smoke")
    request = {
        "schema": 1, "nonce": run.nonce, "binding_sha256": digest, "cluster_uid": cluster_uid,
        "guest": guest, "version": binding["tag"], "bedrock_index": binding["bedrock_index"],
        "opened_ns": time.time_ns(), "deadline_ns": epoch_ns(run.not_after),
    }
    validate_request(request)
    return request


def _identity(value):
    _require_fields(value, ("database_uid", "pod_uid", "container_id"), "endpoint identity")
    if (not _matches(UUID, value["database_uid"]) or not _matches(UUID, value["pod_uid"])
            or value["database_uid"] == value["pod_uid"] or not _matches(CONTAINER, value["container_id"])):
        raise ValueError("invalid endpoint identity")


def _ipv4(value, addresses):
    return isinstance(value, str) and IPv4Address(value) in addresses


def validate_engine_proof(record, request, engine):
    """Require one same-container healthy sample and owned cleanup for one engine."""
    _require_fields(record, ("request", "engine", "database", "outcome", "sample", "cleanup"), "endpoint terminal")
    validate_request(record["request"])
    if (record["request"] != request or record["engine"] != engine or record["outcome"] != "pass"
            or record["database"] != database_name(request, engine)):
        raise ValueError("endpoint terminal differs from this engine or attempt")
    sample, cleanup = record["sample"], record["cleanup"]
    _require_fields(sample, ("before", "after", "opened_ns", "closed_ns", "elapsed_ns",
                             "accepted_ns", "healthz", "readyz", "gate_tcp", "backend", "syn"), "endpoint sample")
    _identity(sample["before"])
    _identity(sample["after"])
    if (sample["before"] != sample["after"] or type(sample["healthz"]) is not int
            or type(sample["readyz"]) is not int or sample["healthz"] != 200 or sample["readyz"] != 200
            or sample["gate_tcp"] != "active-connected" or sample["backend"] != "readyz-and-verified-mtls-config"):
        raise ValueError("endpoint sample did not prove same-container health")
    syn = sample["syn"]
    _require_fields(syn, ("interface", "source", "destination", "port", "timestamp_ns", "basis"), "translated SYN")
    if (syn["interface"] != WIRE_IFACE or syn["basis"] != "kernel-so-timestampns"
            or not _ipv4(syn["source"], IDENTITIES) or not _ipv4(syn["destination"], VIPS)
            or type(syn["port"]) is not int or syn["port"] != ENGINES[engine][1]):
        raise ValueError("translated SYN does not match the engine's services path")
    _require_fields(cleanup, ("database_uid", "database_absent", "endpoint_absent", "gate_absent", "confirmed_ns"),
                    "endpoint cleanup")
    if (cleanup["database_uid"] != sample["before"]["database_uid"]
            or any(cleanup[field] is not True for field in ("database_absent", "endpoint_absent", "gate_absent"))):
        raise ValueError("owned endpoint cleanup was not confirmed")
    opened, closed, elapsed, accepted, timestamp, confirmed = (
        sample["opened_ns"], sample["closed_ns"], sample["elapsed_ns"], sample["accepted_ns"],
        syn["timestamp_ns"], cleanup["confirmed_ns"],
    )
    if (any(type(value) is not int for value in (opened, closed, elapsed, accepted, timestamp, confirmed))
            or not request["opened_ns"] <= opened < timestamp < closed <= accepted < confirmed < request["deadline_ns"]
            or not 0 < elapsed <= WINDOW_NS or abs(closed - opened - elapsed) > CLOCK_TOLERANCE_NS):
        raise ValueError("endpoint proof is outside its accepted time window")
    return record


def endpoint_proofs(run, request, data, *, guest_exit):
    """Return the coordinator's two endpoint `observed` leaves, or raise."""
    validate_request(request)
    if (run.stage != "databases" or request["nonce"] != run.nonce
            or request["binding_sha256"] != run.binding_sha256 or request["deadline_ns"] != epoch_ns(run.not_after)
            or type(guest_exit) is not int or guest_exit != 0
            or type(data) is not bytes or not 0 < len(data) <= 16 * 1024 or not data.endswith(b"\n")):
        raise ValueError("endpoint collector did not complete for this smoke attempt")
    records = data.decode("utf-8").splitlines()
    if len(records) != len(ENGINES):
        raise ValueError("expected exactly two engine terminals")
    verified = {}
    uids = set()
    containers = set()
    previous = request["opened_ns"]
    now = time.time_ns()
    for engine, raw in zip(ENGINES, records, strict=True):
        record = validate_engine_proof(json.loads(raw, object_pairs_hook=_unique), request, engine)
        sample, cleanup = record["sample"], record["cleanup"]
        stamp = sample["before"]
        current_uids = {stamp["database_uid"], stamp["pod_uid"]}
        if (not previous <= sample["opened_ns"] < cleanup["confirmed_ns"] <= now
                or now >= request["deadline_ns"] or uids & current_uids or stamp["container_id"] in containers):
            raise ValueError("endpoint terminals are stale, out of order or reuse an identity")
        previous = cleanup["confirmed_ns"]
        uids.update(current_uids)
        containers.add(stamp["container_id"])
        verified[ENGINES[engine][0] + "_endpoint"] = record
    return verified
