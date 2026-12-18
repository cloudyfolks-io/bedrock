"""Capture and replay the managed-etcd source fixture for the fresh SQLite stage.

The protected adapter stages the reviewed scripts and a pinned executable
managed-etcd-marker (CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build
-trimpath -o managed-etcd-marker ./hack/managedetcdmarker). It supplies an independently observed kube-system
UID and Linux/amd64 image graphs from approved archives, not registry readback.
Keep the returned capture pins outside the evidence directory. Replay reads
only the retained native stdout and exit record against those pins.

This checks a running, single-member managed etcd child with separate RBD
volumes and a committed child API marker. It does not check recovery.
"""

import hashlib
from ipaddress import IPv4Address
from pathlib import Path

from release_bundle_contents import (
    IMAGE_NAME, IMAGE_REF, METADATA_LIMIT, OCI_IMAGE, OCI_INDEX, amd64, amd64_manifest, checked_descriptor,
    descriptor_json, image_contents, json_mapping, read_oci_layout,
)
from release_core_evidence import CORE_STAGE_CHECKS, _attempt_identity, _json_bytes
from release_grouped_smoke import StageGuest, StageRun, evidence_bytes, pinned_evidence
from release_smoke_forward import (
    FORWARD_EXIT_LIMIT, MAX_ARCHIVE_SIZE, OBJECT_ID, RUNTIME_LIMIT, bundle_metadata, bundle_products, check_runtime_task,
    checked_file, clean_guest_command_exit, private_bytes, runtime_pod_image_ids, stable_file,
)
from release_smoke_guest import GuestRunner, RECORD_LIMIT
from release_smoke_receipt import INDEX, SHA256, _matches, _require_fields
from release_stage_assets import _digest


STAGE = "fresh_install_sqlite"
CAPTURE_CHECK = "managed-etcd"
SCRIPT = "e2e-managed-etcd-source.sh"
MARKER_PROBE = "managed-etcd-marker"
INPUT_FILES = (SCRIPT, "e2e/lib.sh", "e2e/tenant/clusters.sh", MARKER_PROBE)
LOG = f"work-fresh-{CAPTURE_CHECK}.log"
EXIT = f"work-fresh-{CAPTURE_CHECK}-exit.json"
RECORDS = {LOG: RUNTIME_LIMIT, EXIT: FORWARD_EXIT_LIMIT}
SCHEMA = "bedrock-core-managed-etcd-proof/v2"
CONTROLLER = "kmc-etcd-source"
ETCD = CONTROLLER + "-etcd"
MARKER = "bedrock-etcd-continuity"
MARKER_KEY = f"/etcd-source/configmaps/default/{MARKER}"
IMAGES = {"controller": "quay.io/k0sproject/k0s:v1.36.3-k0s.1", "etcd": "quay.io/k0sproject/etcd:v3.7.1"}
POD_FIELDS = ("statefulset", "statefulset_uid", "pod", "pod_uid", "image_id", "container_id", "restart_count")
MEMBER_FIELDS = ("cluster_id", "member_id", "peer_url", "endpoint", "version", "committed_revision",
                 "raft_term", "raft_index", "raft_applied_index")


def _supplemental_etcd_graph(archive, archive_sha256, upstream_index, upstream_index_sha256):
    raw = private_bytes(upstream_index, METADATA_LIMIT)
    if hashlib.sha256(raw).hexdigest() != upstream_index_sha256:
        raise ValueError("upstream etcd index differs from its approval pin")
    upstream = json_mapping(raw)
    if (type(upstream.get("schemaVersion")) is not int or upstream["schemaVersion"] != 2
            or upstream.get("mediaType") not in OCI_INDEX):
        raise ValueError("invalid upstream etcd image index")
    child = amd64_manifest(upstream.get("manifests"), IMAGES["etcd"])
    return supplemental_etcd_archive_graph(archive, archive_sha256, child.get("digest"), upstream=child)


def supplemental_etcd_archive_graph(archive, archive_sha256, manifest, *, upstream=None):
    """Recheck the sealed OCI tar against the exact, independently selected manifest."""
    tagged = IMAGES["etcd"]
    with stable_file(archive, MAX_ARCHIVE_SIZE) as (stream, _):
        if _digest(stream) != archive_sha256:
            raise ValueError("supplemental etcd archive differs from its approval pin")
        stream.seek(0)
        metadata, sizes, blobs = read_oci_layout(stream, tagged)
    if upstream is not None:
        checked_descriptor(upstream, sizes, OCI_IMAGE, tagged)
    layout = metadata.get("index.json", {})
    aliases = layout.get("manifests")
    if (metadata.get("oci-layout") != {"imageLayoutVersion": "1.0.0"}
            or type(layout.get("schemaVersion")) is not int or layout["schemaVersion"] != 2
            or not isinstance(aliases, list) or len(aliases) != 1):
        raise ValueError("etcd archive must contain one OCI manifest alias")
    alias, = aliases
    expected_alias = f"{tagged.rsplit(':', 1)[0]}@{manifest}"
    if (checked_descriptor(alias, sizes, OCI_IMAGE, tagged) != manifest
            or (upstream is not None and alias["mediaType"] != upstream["mediaType"])
            or not isinstance(annotations := alias.get("annotations"), dict)
            or annotations.get(IMAGE_REF) != expected_alias or annotations.get(IMAGE_NAME, expected_alias) != expected_alias):
        raise ValueError("etcd archive alias differs from the upstream Linux/amd64 manifest")
    document = descriptor_json(manifest, blobs, alias["mediaType"], tagged)
    config, image_blobs = image_contents(document, sizes, blobs, tagged)
    if not amd64(config) or set(sizes) != {manifest, *image_blobs}:
        raise ValueError("etcd archive differs from the complete Linux/amd64 image")
    # The supplemental layout contains only the platform manifest. The
    # offline tag must point there, not to the absent multi-arch index.
    return {"ref": tagged, "digest": manifest, "manifest": manifest, "config": document["config"]["digest"],
            "archive_sha256": archive_sha256}


def prepare_managed_etcd_image_pins(bundle, *, bundle_sha256, etcd_archive, etcd_archive_sha256,
                                    etcd_upstream_index, etcd_upstream_index_sha256):
    """Derive capture pins from caller-approved file hashes without importing images."""
    controller = IMAGES["controller"]
    repositories = {"controller": controller.rsplit(":", 1)[0]}
    (metadata, release), graphs = bundle_metadata(bundle, bundle_sha256, additional_products=repositories)
    image = bundle_products(metadata, repositories=repositories)["controller"]
    ref, digest = image["ref"], image["digest"]
    inventory = release.get("images")
    if (metadata.get("arch") != "amd64" or ref not in (controller, f"{controller}@{digest}")
            or not isinstance(inventory, list) or inventory.count(ref) != 1):
        raise ValueError("bundle does not declare the exact Linux/amd64 managed etcd controller image")
    return {
        "controller": {"ref": ref, "digest": digest, **graphs["controller"], "archive_sha256": bundle_sha256},
        "etcd": _supplemental_etcd_graph(etcd_archive, etcd_archive_sha256, etcd_upstream_index, etcd_upstream_index_sha256),
    }


def _uid(value):
    return _matches(OBJECT_ID, value) and value != "00000000-0000-0000-0000-000000000000"


def _decimal(value):
    if not _matches(r"[1-9][0-9]{0,19}", value) or int(value) >= 2**64:
        raise ValueError("invalid managed etcd revision or Raft counter")
    return int(value)


def _workload(value, *, statefulset, claim, extra=()):
    _require_fields(value, (*POD_FIELDS, "disk", *extra), f"native {statefulset}")
    disk = value["disk"]
    _require_fields(disk, ("claim", "claim_uid", "volume", "volume_uid", "handle_sha256"), f"native {claim}")
    if (value["statefulset"] != statefulset or value["pod"] != statefulset + "-0" or disk["claim"] != claim
            or not _matches(r"[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?", disk["volume"])
            or not _matches(SHA256, disk["handle_sha256"])):
        raise ValueError(f"invalid managed etcd source workload: {statefulset}")
    return (value["statefulset_uid"], value["pod_uid"], disk["claim_uid"], disk["volume_uid"])


def _check_marker(source, fresh):
    marker, status, stored = source["marker"], source["etcd"]["status"], fresh["stored"]
    _require_fields(stored, ("key", "value_sha256", "namespace", "name", "uid", "state", "create_revision",
                             "mod_revision", "version", "header_revision", "raft_term", "cluster_id", "member_id"),
                    "native etcd marker range")
    if (fresh["marker_recheck"] != marker or stored["key"] != MARKER_KEY
            or any(stored[key] != marker[key] for key in ("namespace", "name", "uid", "state"))
            or stored["create_revision"] != marker["revision"] or stored["mod_revision"] != marker["revision"]
            or type(stored["version"]) is not int or stored["version"] != 1
            or not _matches(SHA256, stored["value_sha256"])):
        raise ValueError("the exact etcd key does not identify the unchanged child API marker")
    recheck = fresh["member_recheck"]
    _require_fields(recheck, MEMBER_FIELDS, "native managed etcd member recheck")
    identity = ("cluster_id", "member_id", "peer_url", "endpoint", "version", "raft_term")
    revision = _decimal(stored["header_revision"])
    if (any(recheck[key] != status[key] for key in identity)
            or any(stored[key] != status[key] for key in ("cluster_id", "member_id", "raft_term"))
            or not _decimal(status["committed_revision"]) <= revision <= _decimal(recheck["committed_revision"])
            or _decimal(recheck["raft_index"]) < _decimal(status["raft_index"])
            or _decimal(recheck["raft_applied_index"]) < _decimal(status["raft_applied_index"])
            or _decimal(recheck["raft_index"]) < _decimal(recheck["raft_applied_index"])):
        raise ValueError("the etcd marker range and recheck do not identify the same stable member")


def _check_image(role, pod, task, image):
    if (not _matches("containerd://" + SHA256, pod["container_id"])
            or type(pod["restart_count"]) is not int or pod["restart_count"] < 0
            or pod["image_id"] not in runtime_pod_image_ids(IMAGES[role].rsplit(":", 1)[0], image)):
        raise ValueError(f"{role} Pod does not match the approved Linux/amd64 image")
    check_runtime_task(task, pod["container_id"], image["config"], label=role)


def _check_source(source, guest_uid, images):
    # Replay the source receipt's fixture identity, disk separation and marker
    # checks used by e2e-managed-etcd-freeze.sh, with the exact emitted fields.
    _require_fields(source, ("version", "guest_uid", "namespace", "namespace_uid", "cluster", "cluster_uid",
                             "k0s_version", "api_endpoint", "konnectivity_endpoint", "api_service",
                             "controller", "etcd", "marker", "fresh"), "native managed etcd source")
    api, controller, etcd, marker = (source[key] for key in ("api_service", "controller", "etcd", "marker"))
    _require_fields(api, ("name", "uid", "address"), "native child API service")
    _require_fields(marker, ("name", "uid", "revision", "namespace", "state"), "native child marker")
    controller_ids = _workload(controller, statefulset=CONTROLLER, claim=f"{CONTROLLER}-{CONTROLLER}-0")
    etcd_ids = _workload(etcd, statefulset=ETCD, claim=f"etcd-data-{ETCD}-0", extra=("service", "status"))
    service, status = etcd["service"], etcd["status"]
    _require_fields(service, ("name", "uid"), "native managed etcd service")
    _require_fields(status, MEMBER_FIELDS, "native managed etcd member")
    uids = (guest_uid, source["namespace_uid"], source["cluster_uid"], api["uid"], service["uid"], marker["uid"],
            *controller_ids, *etcd_ids)
    if not all(_uid(uid) for uid in uids) or len(set(uids)) != len(uids):
        raise ValueError("managed etcd source object UIDs must be distinct and nonzero")
    address = api["address"]
    if (not isinstance(address, str) or IPv4Address(address).is_unspecified
            or type(source["version"]) is not int or source["version"] != 2 or source["guest_uid"] != guest_uid
            or source["namespace"] != "bedrock-e2e-etcd-source" or source["cluster"] != "etcd-source"
            or source["k0s_version"] != "v1.36.3+k0s.1" or api["name"] != "etcd-endpoint"
            or source["api_endpoint"] != f"https://{address}:6443"
            or source["konnectivity_endpoint"] != f"{address}:8132" or marker["name"] != MARKER
            or marker["namespace"] != "default" or marker["state"] != "before-handoff"
            or service["name"] != ETCD or status["version"] != "3.7.1"
            or status["endpoint"] != f"https://{ETCD}:2379" or status["peer_url"] != f"https://{ETCD}-0.{ETCD}:2380"):
        raise ValueError("native managed etcd source differs from the isolated fixture")
    if any(controller["disk"][key] == etcd["disk"][key] for key in ("volume", "handle_sha256")):
        raise ValueError("managed etcd and its controller must have distinct disks")
    _decimal(status["raft_term"])
    if (not all(_matches(r"[0-9a-f]{16}", status[key]) and int(status[key], 16) > 0
                for key in ("cluster_id", "member_id"))
            or _decimal(status["committed_revision"]) < _decimal(marker["revision"])
            or _decimal(status["raft_index"]) < _decimal(status["raft_applied_index"])):
        raise ValueError("managed etcd member does not cover the committed marker")

    fresh = source["fresh"]
    _require_fields(fresh, ("stored", "marker_recheck", "member_recheck", "controller_recheck", "etcd_recheck",
                            "controller_task", "etcd_task", "controller_task_recheck", "etcd_task_recheck"),
                    "managed etcd runtime and exact key evidence")
    for role, image in images.items():
        pod, task = source[role], fresh[f"{role}_task"]
        recheck, task_recheck = fresh[f"{role}_recheck"], fresh[f"{role}_task_recheck"]
        _require_fields(recheck, POD_FIELDS, f"native {role} Pod recheck")
        _check_image(role, pod, task, image)
        _check_image(role, recheck, task_recheck, image)
        if any(recheck[key] != pod[key] for key in POD_FIELDS) or task_recheck != task:
            raise ValueError(f"{role} runtime changed while observing the committed marker")
    if controller["container_id"] == etcd["container_id"]:
        raise ValueError("managed etcd and its controller report the same container")
    _check_marker(source, fresh)


def prepare_core_managed_etcd(*, expected_binding, expected_guest_uid, expected_input_sha256, expected_images):
    """Return capture and replay functions for an approved fresh managed-etcd check."""
    binding = dict(expected_binding)
    inputs = dict(expected_input_sha256)
    _require_fields(inputs, INPUT_FILES, "approved managed etcd guest inputs")
    if not _uid(expected_guest_uid) or not all(_matches(SHA256, digest) for digest in inputs.values()):
        raise ValueError("invalid managed etcd guest UID or input digest pins")
    images = dict(expected_images)
    _require_fields(images, IMAGES, "approved managed etcd images")
    for role, image in images.items():
        _require_fields(image, ("ref", "digest", "manifest", "config", "archive_sha256"), f"approved {role} image")
        tagged = IMAGES[role]
        if (image["ref"] not in (tagged, f"{tagged}@{image['digest']}")
                or not all(_matches(INDEX, image[key]) for key in ("digest", "manifest", "config"))
                or not _matches(SHA256, image["archive_sha256"])):
            raise ValueError(f"invalid approved {role} Linux/amd64 image graph")
    if images["controller"]["archive_sha256"] != binding["bundle_sha256"]:
        raise ValueError("managed etcd controller image must come from the approved release bundle")
    images = {role: dict(image) for role, image in images.items()}

    def attempt(run):
        if not isinstance(run, StageRun) or run.stage != STAGE or run.checks != CORE_STAGE_CHECKS[STAGE]:
            raise ValueError("managed etcd capture requires the approved fresh SQLite stage")
        identity = _attempt_identity(binding, run.nonce)
        if run.binding_sha256 != identity["binding_sha256"]:
            raise ValueError("managed etcd attempt differs from the approved artifact")
        guest = run.guest
        if (not isinstance(guest, StageGuest) or not _matches(r"br-[0-9a-f]{16}", guest.name)
                or guest.lima_home != Path("/var/tmp") / f"brup.{guest.name[3:]}"):
            raise ValueError("managed etcd capture requires the approved core guest")
        return {**identity, "stage": STAGE, "guest": guest.name, "lima_home": str(guest.lima_home),
                "guest_uid": expected_guest_uid, "input_sha256": dict(inputs),
                "images": {role: dict(image) for role, image in images.items()}}

    def replay(run, records, *, capture):
        pinned = attempt(run)
        _require_fields(records, RECORDS, "native managed etcd records")
        _require_fields(capture, (*pinned, "native_sha256"), "owned managed etcd capture")
        if any(capture[key] != value for key, value in pinned.items()):
            raise ValueError("managed etcd capture differs from the approved attempt, guest or inputs")
        native_pins = capture["native_sha256"]
        _require_fields(native_pins, RECORDS, "owned managed etcd capture pins")
        for name, limit in RECORDS.items():
            raw = records[name]
            if (type(raw) is not bytes or not 0 < len(raw) <= limit
                    or hashlib.sha256(raw).hexdigest() != native_pins[name]):
                raise ValueError(f"managed etcd record differs from the owned command capture: {name}")

        clean_guest_command_exit(records[EXIT])
        source = _json_bytes(records[LOG], limit=RUNTIME_LIMIT)
        _check_source(source, expected_guest_uid, images)
        return {"schema": SCHEMA, **pinned, "native_sha256": dict(native_pins),
                "cluster_uid": source["cluster_uid"], "etcd_member_id": source["etcd"]["status"]["member_id"],
                "marker_revision": source["fresh"]["stored"]["mod_revision"], "marker_uid": source["marker"]["uid"]}

    def capture(run, runner, *, seconds):
        """Return the validated managed_etcd observation and the host-owned replay pins."""
        pinned = attempt(run)
        if (not isinstance(runner, GuestRunner) or runner.identity != run.guest or runner.evidence != run.directory
                or (runner.evidence_info.st_dev, runner.evidence_info.st_ino) != run.directory_identity):
            raise ValueError("managed etcd capture requires the exact owned guest runner")
        if not all(Path(name) in runner.input_files for name in inputs):
            raise ValueError("managed etcd inputs are missing from the owned guest mount")
        for name, digest in inputs.items():
            maximum = 32 * 1024**2 if name == MARKER_PROBE else RECORD_LIMIT
            checked_file(runner.inputs / name, digest, maximum)
        args = ("--fresh-smoke", expected_guest_uid, images["controller"]["digest"], images["etcd"]["digest"])
        digests = runner.capture_fresh_check(
            SCRIPT, args, seconds=seconds, check=CAPTURE_CHECK,
        )
        pins = {**pinned, "native_sha256": dict(digests)}
        with pinned_evidence(run) as directory:
            records = {name: evidence_bytes(name, directory, limit=limit) for name, limit in RECORDS.items()}
        return replay(run, records, capture=pins), pins

    return capture, replay
