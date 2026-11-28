"""Bind the disposable services-plane endpoint collector to grouped smoke.

The trusted launcher admits the local guest and seeded fixture before minting
a request. The current fixture can collect diagnostics only. Missing active
HAProxy revision and probe-specific NAT proof block passing stage leaves.
"""

from datetime import datetime, timedelta, timezone
import hashlib
from ipaddress import IPv4Address, IPv4Network
import json
import re
import time

from release_smoke_receipt import FABRIC_REF, INDEX, SHA256, TAG, _check_tag, _matches, _require_fields, _unique


ENGINES = {"postgresql": ("postgres", 5432, "17"), "mysql": ("mysql", 3306, "8.4")}
RUNTIME_ROLES = {
    "bedrock": ("bedrock", "bedrock-system", "Deployment", "bedrock-operator", "operator"),
    "fabric": ("fabric", "kube-system", "Deployment", "fabric-controller", "fabric-controller"),
    "fabric_cni": ("fabric", "kube-system", "DaemonSet", "fabric-cni", "cni-server"),
    "ovn_central": ("fabric", "kube-system", "Deployment", "ovn-central", "ovn-central"),
    "openvswitch": ("fabric", "kube-system", "DaemonSet", "ovs-ovn", "openvswitch"),
}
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
                  "bedrock_index", "fabric_ref", "opened_ns", "deadline_ns")
DIAGNOSTIC_EXIT = 3
BLOCKED = "active-haproxy-revision-and-probe-nat-correlation-required"


class EndpointProofUnavailable(ValueError):
    pass


def epoch_ns(value):
    return (value - datetime(1970, 1, 1, tzinfo=timezone.utc)) // timedelta(microseconds=1) * 1000


def database_name(request, engine):
    return f"smoke-{request['nonce']}-{ENGINES[engine][0]}"


def release_refs(request):
    return {
        "bedrock": f"ghcr.io/cloudyfolks-io/bedrock:{request['version']}@{request['bedrock_index']}",
        "fabric": request["fabric_ref"],
    }


def validate_request(request):
    _require_fields(request, REQUEST_FIELDS, "endpoint request")
    if (type(request["schema"]) is not int or request["schema"] != 2
            or not _matches(r"[0-9a-f]{12}4[0-9a-f]{3}[89ab][0-9a-f]{15}", request["nonce"])
            or not _matches(SHA256, request["binding_sha256"])
            or not _matches(UUID, request["cluster_uid"])
            or not _matches(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", request["guest"])
            or not _matches(TAG, request["version"]) or not _matches(INDEX, request["bedrock_index"])
            or not _matches(FABRIC_REF, request["fabric_ref"])
            or type(request["opened_ns"]) is not int or type(request["deadline_ns"]) is not int
            or not 0 < request["opened_ns"] < request["deadline_ns"] < 2**63):
        raise ValueError("invalid endpoint request")
    _check_tag(request["version"])
    _check_tag(FABRIC_REF.fullmatch(request["fabric_ref"])[1])


def endpoint_request(run, inputs, *, guest, cluster_uid):
    """Mint a challenge using the coordinator's checked release and deadline."""
    binding = dict(inputs["binding"])
    digest = hashlib.sha256(json.dumps(binding, sort_keys=True, separators=(",", ":")).encode()).hexdigest()
    if run.stage != "databases" or digest != run.binding_sha256:
        raise ValueError("endpoint request differs from grouped smoke")
    request = {
        "schema": 2, "nonce": run.nonce, "binding_sha256": digest, "cluster_uid": cluster_uid,
        "guest": guest, "version": binding["tag"], "bedrock_index": binding["bedrock_index"],
        "fabric_ref": binding["fabric_ref"],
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
    if not isinstance(value, str):
        return False
    try:
        return IPv4Address(value) in addresses
    except ValueError:
        return False


def _runtime(runtime, request):
    _require_fields(runtime, RUNTIME_ROLES, "runtime snapshot")
    refs = release_refs(request)
    configs = {}
    for role, (product, *_) in RUNTIME_ROLES.items():
        obs = runtime[role]
        _require_fields(obs, ("reference", "manifest_digest", "config_digest", "pod_uid", "container_id", "pid"),
                        "running release identity")
        if (obs["reference"] != refs[product] or not _matches(INDEX, obs["manifest_digest"])
                or not _matches(INDEX, obs["config_digest"]) or not _matches(UUID, obs["pod_uid"])
                or not _matches(CONTAINER, obs["container_id"]) or type(obs["pid"]) is not int
                or not 0 < obs["pid"] < 2**31):
            raise ValueError("running release identity differs from the request")
        image = obs["manifest_digest"], obs["config_digest"]
        if configs.setdefault(product, image) != image:
            raise ValueError("running product workloads have unequal image digests")


def validate_engine_diagnostic(record, request, engine):
    """Validate allowlisted diagnostics and cleanup; never certify an endpoint."""
    _require_fields(record, ("request", "engine", "database", "outcome", "sample", "cleanup"), "endpoint terminal")
    validate_request(record["request"])
    if (record["request"] != request or record["engine"] != engine or record["outcome"] != "diagnostic-only"
            or record["database"] != database_name(request, engine)):
        raise ValueError("endpoint terminal differs from this engine or attempt")
    sample, cleanup = record["sample"], record["cleanup"]
    _require_fields(sample, ("before", "after", "opened_ns", "closed_ns", "elapsed_ns",
                             "checked_ns", "healthz", "readyz", "gate_tcp", "backend", "syn", "blocked",
                             "runtime_before", "runtime_after"), "endpoint sample")
    _identity(sample["before"])
    _identity(sample["after"])
    _runtime(sample["runtime_before"], request)
    _runtime(sample["runtime_after"], request)
    if (sample["before"] != sample["after"] or type(sample["healthz"]) is not int
            or type(sample["readyz"]) is not int or sample["healthz"] != 200 or sample["readyz"] != 200
            or sample["gate_tcp"] != "active-connected" or sample["backend"] != "readyz-and-projected-config"
            or sample["runtime_before"] != sample["runtime_after"] or sample["blocked"] != BLOCKED):
        raise ValueError("invalid same-container endpoint diagnostics")
    syn = sample["syn"]
    _require_fields(syn, ("interface", "source", "destination", "port", "timestamp_ns", "basis"), "translated SYN")
    if (syn["interface"] != WIRE_IFACE or syn["basis"] != "kernel-timestamp-passive-only"
            or not _ipv4(syn["source"], IDENTITIES) or not _ipv4(syn["destination"], VIPS)
            or type(syn["port"]) is not int or syn["port"] != ENGINES[engine][1]):
        raise ValueError("translated SYN does not match the engine's services path")
    _require_fields(cleanup, ("database_uid", "database_absent", "endpoint_absent", "gate_absent", "confirmed_ns"),
                    "endpoint cleanup")
    if (cleanup["database_uid"] != sample["before"]["database_uid"]
            or any(cleanup[field] is not True for field in ("database_absent", "endpoint_absent", "gate_absent"))):
        raise ValueError("owned endpoint cleanup was not confirmed")
    opened, closed, elapsed, checked, timestamp, confirmed = (
        sample["opened_ns"], sample["closed_ns"], sample["elapsed_ns"], sample["checked_ns"],
        syn["timestamp_ns"], cleanup["confirmed_ns"],
    )
    if (any(type(value) is not int for value in (opened, closed, elapsed, checked, timestamp, confirmed))
            or not request["opened_ns"] <= opened < timestamp < closed <= checked < confirmed < request["deadline_ns"]
            or not 0 < elapsed <= WINDOW_NS or abs(closed - opened - elapsed) > CLOCK_TOLERANCE_NS):
        raise ValueError("endpoint diagnostics are outside the sample window")
    return record


def endpoint_diagnostics(run, request, data, *, guest_exit):
    """Validate both diagnostic records without producing stage leaves."""
    validate_request(request)
    if (run.stage != "databases" or request["nonce"] != run.nonce
            or request["binding_sha256"] != run.binding_sha256 or request["deadline_ns"] != epoch_ns(run.not_after)
            or type(guest_exit) is not int or guest_exit != DIAGNOSTIC_EXIT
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
        record = validate_engine_diagnostic(json.loads(raw, object_pairs_hook=_unique), request, engine)
        sample, cleanup = record["sample"], record["cleanup"]
        stamp = sample["before"]
        current_uids = {stamp["database_uid"], stamp["pod_uid"]}
        if (not previous <= sample["opened_ns"] < cleanup["confirmed_ns"] <= now
                or now >= request["deadline_ns"] or uids & current_uids or stamp["container_id"] in containers):
            raise ValueError("endpoint terminals are stale, out of order or reuse an identity")
        previous = cleanup["confirmed_ns"]
        uids.update(current_uids)
        containers.add(stamp["container_id"])
        verified[engine] = record
    return verified


def endpoint_proofs(run, request, data, *, guest_exit):
    endpoint_diagnostics(run, request, data, guest_exit=guest_exit)
    raise EndpointProofUnavailable(BLOCKED)
