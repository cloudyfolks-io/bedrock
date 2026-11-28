"""Run the SQLite checks through an approved collector in the admitted install guest.

The launcher supplies ``collect(phase, request) -> bytes`` over its private
guest transport. See e2e-grouped-sqlite.md for the collector contract. This
module has no cluster, Lima, or credential access of its own.
"""

import hashlib
from ipaddress import IPv4Address
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from datetime import datetime, timezone
from calendar import timegm
from tempfile import TemporaryDirectory
from time import time_ns

from release_grouped_smoke import write_record_at
from release_smoke_forward import TARGET_K0S, private_bytes
from release_smoke_receipt import INDEX, REPOSITORY, SHA256, _check_binding, _matches, _require_fields, _unique


STAGE = "fresh_install_sqlite"
NAMESPACE = "bedrock-e2e-sqlite-source"
WORKER = "sqlite-worker"
ROOT = "sqlite-worker-root"
SOURCE_CLAIM = "kmc-sqlite-source-kmc-sqlite-source-0"
TARGET_CLAIM = "kmc-sqlite-restored-kmc-sqlite-restored-0"
UID = r"(?!00000000-0000-0000-0000-000000000000$)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
NAME = r"[a-z0-9][a-z0-9.-]{0,252}"
CONTAINER = r"containerd://[0-9a-f]{64}"
MARKER = hashlib.sha256(b"sqlite-worker-data-before-handoff\n").hexdigest()
LIMIT = 2 * 1024 * 1024
OBSERVER = {
    "boot_checkpoint.py": "d64f153386a6c74b7b9614c6bb5f444687f0eb67936963579c6e01a9c4c8fa6a",
    "coldboot_evidence.py": "cdb1f6c8fad9696c6c9b8d486d19311f8df041645b8b6bd1b28f1dfebac196f2",
    "sqlite_boot_observe.py": "b03a63a10c763898722b8c74f88598d8e47570fc5f303079163151e3963b8e40",
}
ASSET_FIELDS = ("k0s_version", "k0s_sha256", "airgap_sha256", "busybox_tar_sha256", "busybox_digest", "ubuntu_digest")
DISK = ("root_claim_uid", "root_volume", "root_volume_uid", "firmware_uuid")


def require(passed, message):
    if not passed:
        raise ValueError(message)


def digest(raw):
    return hashlib.sha256(raw).hexdigest()


def json_bytes(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def read_json(raw):
    require(type(raw) is bytes and 0 < len(raw) <= LIMIT, "invalid SQLite evidence size")
    return json.loads(raw.decode("utf-8"), object_pairs_hook=_unique)


def facts(doc, expected, where):
    require(all(key in doc and type(doc[key]) is type(value) and doc[key] == value
                for key, value in expected.items()), f"SQLite {where} differs from this run")


def matches(doc, fields, pattern, where):
    require(all(_matches(pattern, doc.get(field)) for field in fields), f"invalid SQLite {where}")


def lease_time(value):
    require(_matches(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,6})?Z", value), "invalid SQLite Lease time")
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def receipt(value):
    require(isinstance(value, str), "missing signed SQLite fixture output")
    raw = value.encode()
    return read_json(raw), digest(raw)


def read_observer(observer_dir):
    files = {}
    for name, expected in OBSERVER.items():
        payload = private_bytes(observer_dir / name, 64 * 1024)
        require(digest(payload) == expected, "SQLite observer pin mismatch")
        files[name] = payload
    return files


def run_observer(observer, program, raw):
    with TemporaryDirectory(prefix="sqlite-observer.") as scratch:
        for name, payload in observer.items():
            (Path(scratch) / name).write_bytes(payload)
        result = subprocess.run(
            (sys.executable, "-I", "-B", "-c",
             "import json, sys, time; sys.path.insert(0, sys.argv[1]); " + program, scratch),
            input=raw, capture_output=True, timeout=10, close_fds=True,
        )
        require(result.returncode == 0, "SQLite observer did not accept the evidence")
        return result.stdout


def check_observer(observer, raw):
    """Validate with the retained reviewed parser, never its old launcher."""
    status = run_observer(observer, "from coldboot_evidence import export; "
                          "print(export('boot-checkpoint', json.load(sys.stdin), {})['status'])", raw)
    require(status == b"passed\n", "SQLite boot checkpoint did not pass")


def capture_boot(observer_dir, console, runtime, *, nonce, binding_sha256):
    """Reduce the full, bounded current launcher log inside the admitted guest."""
    require(type(console) is bytes and 0 < len(console) < LIMIT and console.endswith(b"\n"),
            "SQLite console is empty, truncated, or oversized")
    runtime_fields = ("vmi_uid", "domain_type", "launcher_pod_uid", "compute_container_id")
    _require_fields(runtime, runtime_fields, "SQLite inner runtime sample")
    matches(runtime, ("vmi_uid", "launcher_pod_uid"), UID, "runtime UIDs")
    matches(runtime, ("compute_container_id",), CONTAINER, "runtime container")
    facts(runtime, {"domain_type": "kvm"}, "inner runtime")
    observer = read_observer(observer_dir)
    records = console.splitlines()
    binds = [(index, line) for index, line in enumerate(records)
             if b"SQLITE-COLDBOOT-BIND" in line]
    require(len(binds) == 1, "SQLite console does not have one boot binding")
    index, bind = binds[0]
    wall, _, marker = bind.partition(b" ")
    stamp = re.fullmatch(rb"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.(\d{1,9}))?"
                         rb"(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)", wall)
    require(stamp, "invalid SQLite boot binding timestamp")
    witness = datetime.fromisoformat(wall.decode().replace("Z", "+00:00"))
    witness_ns = timegm(witness.utctimetuple()) * 10**9 + int((stamp[1] or b"").ljust(9, b"0"))
    match = re.fullmatch(rb"SQLITE-COLDBOOT-BIND ([0-9a-f]{32}) ([0-9a-f]{64}) ([0-9a-f-]{36})", marker)
    require(match is not None and match[1].decode() == nonce and match[2].decode() == binding_sha256
            and _matches(UID, match[3].decode()) and
            not any(b"SQLITE-COLDBOOT " in line or b"SQLITE-CHECK " in line for line in records[:index]),
            "SQLite console boot binding differs from this run")
    raw = run_observer(observer, "from coldboot_evidence import reduce_console, receipt; "
                       "print(json.dumps(receipt(reduce_console(sys.stdin.buffer.read(), time.time_ns()))))", console)
    checkpoint = read_json(raw)
    require(checkpoint.get("status") == "passed" and checkpoint.get("native") == [] and not checkpoint.get("malformed"),
            "SQLite console does not show a healthy boot")
    first = checkpoint["records"][0][0]
    require(0 <= first - witness_ns <= 90 * 10**9, "SQLite boot binding does not precede the first checkpoint record")
    return {**runtime, "serial_nonce": nonce, "serial_binding_sha256": binding_sha256,
            "boot_id": match[3].decode(), "checkpoint": raw.decode()}


def check_deployed(value, request):
    _require_fields(value, ("guest_uid", "bedrock", "fabric"), "SQLite deployment evidence")
    facts(value, {"guest_uid": request["guest_uid"]}, "deployment guest")
    for role, expected in request["images"].items():
        image = value[role]
        _require_fields(image, (*expected, "deployment_uid", "pod_uid", "container_id", "runtime_config"),
                        f"SQLite {role} runtime")
        facts(image, {**expected, "runtime_config": expected["config"]}, f"{role} deployment pin")
        matches(image, ("deployment_uid", "pod_uid"), UID, f"{role} runtime UIDs")
        matches(image, ("container_id",), CONTAINER, f"{role} runtime container ID")


def check_live(value, worker, source, *, cluster_uid, vmi_uid):
    """Verify the collector's bracketed live API, agent and workload sample."""
    identity = {key: worker[key] for key in (*DISK, "vm_uid", "node_uid", "workload_pod_uid")}
    expected = {**identity, "cluster_uid": cluster_uid, "vmi_uid": vmi_uid, "marker_uid": source["marker_uid"],
                "agent_endpoint": source["konnectivity_endpoint"], "lease_owner_uid": worker["node_uid"],
                "system_uuid": worker["firmware_uuid"], "node_ready": True, "agent_ready": True,
                "workload_ready": True, "logs_sha256": MARKER, "exec_sha256": MARKER, "disk_sha256": MARKER,
                "workload_image_digest": worker["workload_image_digest"]}
    extra = ("boot_id", "child_cluster_uid", "agent_pod_uid", "agent_daemonset_uid", "agent_container_id",
             "workload_container_id", "lease_renew_time")
    _require_fields(value, (*expected, *extra), "SQLite live evidence")
    facts(value, expected, "live Node, agent, and workload")
    matches(value, ("boot_id", "child_cluster_uid", "agent_pod_uid", "agent_daemonset_uid"), UID, "live UIDs")
    matches(value, ("agent_container_id", "workload_container_id"), CONTAINER, "live container IDs")
    return lease_time(value["lease_renew_time"])


def check_enrolled(value, request, observer, from_ns, until_ns):
    _require_fields(value, ("source", "assets", "prejoin", "worker", "boot", "live", "service_uid"),
                    "SQLite enrollment evidence")
    source, source_sha = receipt(value["source"])
    assets, assets_sha = receipt(value["assets"])
    prejoin, _ = receipt(value["prejoin"])
    worker, worker_sha = receipt(value["worker"])
    _require_fields(source, ("namespace", "namespace_uid", "cluster", "cluster_uid", "statefulset", "service",
                             "api_endpoint", "konnectivity_endpoint", "claim", "claim_uid", "volume", "volume_uid",
                             "marker", "marker_uid"), "SQLite source fixture")
    address = str(IPv4Address(source["konnectivity_endpoint"].removesuffix(":8132")))
    facts(source, {"namespace": NAMESPACE, "cluster": "sqlite-source", "statefulset": "kmc-sqlite-source",
                   "service": "sqlite-endpoint", "api_endpoint": f"https://{address}:6443",
                   "konnectivity_endpoint": f"{address}:8132", "claim": SOURCE_CLAIM,
                   "marker": "bedrock-sqlite-continuity"}, "source fixture")
    matches(source, ("namespace_uid", "cluster_uid", "claim_uid", "volume_uid", "marker_uid"), UID, "source UIDs")
    matches(source, ("volume",), NAME, "source volume")
    _require_fields(assets, ASSET_FIELDS, "SQLite worker assets")
    facts(assets, request["assets"], "worker asset pins")
    worker_identity = ("vm_uid", "vmi_uid", "mac_address", *DISK)
    expected_prejoin = {
        "version": 1, "scope": "synthetic-sqlite-worker-prejoin", "guest_uid": request["guest_uid"],
        "source_receipt_sha256": source_sha, "assets_receipt_sha256": assets_sha,
        "namespace_uid": source["namespace_uid"], "source_cluster_uid": source["cluster_uid"],
        "service_uid": value["service_uid"], **{key: worker[key] for key in worker_identity},
    }
    bootstrap = ("join_token_request_uid", "join_token_secret_uid", "bootstrap_secret_uid")
    _require_fields(prejoin, (*expected_prejoin, *bootstrap), "SQLite prejoin fixture")
    facts(prejoin, expected_prejoin, "prejoin fixture")
    matches(prejoin, (*bootstrap, "service_uid"), UID, "prejoin UIDs")
    seed = digest(source["cluster_uid"].encode())[:10]
    expected_worker = {"source_cluster_uid": source["cluster_uid"], "worker": WORKER, "disk_serial": ROOT,
                       "root_claim": ROOT, "mac_address": "02:" + ":".join(seed[i:i+2] for i in range(0, 10, 2)),
                       "ubuntu_digest": assets["ubuntu_digest"], "k0s_sha256": assets["k0s_sha256"],
                       "workload_image_digest": assets["busybox_digest"], "workload_data_sha256": MARKER}
    _require_fields(worker, (*expected_worker, *DISK, "vm_uid", "vmi_uid", "node_uid", "lease_renew_time",
                             "workload_pod_uid"), "SQLite worker fixture")
    facts(worker, expected_worker, "worker fixture")
    matches(worker, ("vm_uid", "vmi_uid", "node_uid", "workload_pod_uid", "root_claim_uid", "root_volume_uid",
                     "firmware_uuid"), UID, "worker UIDs")
    matches(worker, ("root_volume",), NAME, "worker volume")
    require(all(source[src] != worker[root] for src, root in
                (("claim_uid", "root_claim_uid"), ("volume_uid", "root_volume_uid"), ("volume", "root_volume"))),
            "SQLite worker disk aliases the controller disk")
    live = value["live"]
    live_lease = check_live(live, worker, source, cluster_uid=source["cluster_uid"], vmi_uid=worker["vmi_uid"])
    require(live_lease >= lease_time(worker["lease_renew_time"]), "SQLite live enrollment Lease is stale")

    boot = value["boot"]
    expected_boot = {"vmi_uid": worker["vmi_uid"], "domain_type": "kvm", "boot_id": live["boot_id"],
                     "serial_nonce": request["nonce"], "serial_binding_sha256": request["binding_sha256"]}
    _require_fields(boot, (*expected_boot, "launcher_pod_uid", "compute_container_id", "checkpoint"),
                    "SQLite cold-boot evidence")
    facts(boot, expected_boot, "cold boot identity or runtime mode")
    matches(boot, ("launcher_pod_uid",), UID, "launcher pod")
    matches(boot, ("compute_container_id",), CONTAINER, "launcher container")
    checkpoint, checkpoint_sha = receipt(boot["checkpoint"])
    capture = checkpoint.get("captureUtcNs")
    require(type(capture) is int and from_ns <= capture <= until_ns, "SQLite boot capture is outside the enrollment")
    require(checkpoint.get("native") == [] and checkpoint.get("malformed") is False,
            "SQLite console contains a boot fault or malformed evidence")
    records = checkpoint.get("records")
    check_observer(observer, boot["checkpoint"].encode())
    require(all((row[0] != "device" or row[3] == "done")
            and (row[0] != "bootHistory" or all(job[3] == "done" for job in row[3]))
            and row != ["stage", "mount=recovered"] for _, _, row in records),
            "SQLite boot shows a recovered mount or failed device or target job")
    observed_boot = {key: item for key, item in boot.items() if key != "checkpoint"}
    return source, source_sha, worker, worker_sha, {
        **observed_boot, "checkpoint_sha256": checkpoint_sha, "capture_utc_ns": capture,
    }


def check_frozen(doc, request, enrolled):
    source, source_sha, _, worker_sha, _ = enrolled
    expected = {"version": 1, "guest_uid": request["guest_uid"], "namespace_uid": source["namespace_uid"],
                "source_cluster_uid": source["cluster_uid"], "source_receipt_sha256": source_sha,
                "worker_receipt_sha256": worker_sha, "service_uid": request["service_uid"]}
    _require_fields(doc, (*expected, "inventory_sha256", "kubeconfig_sha256", "old_lease_renew_time", "certificate_refs"),
                    "SQLite frozen fixture")
    facts(doc, expected, "frozen fixture")
    matches(doc, ("inventory_sha256", "kubeconfig_sha256"), SHA256, "frozen fixture digests")
    refs = doc["certificate_refs"]
    require(isinstance(refs, list), "missing SQLite frozen signer references")
    for ref in refs:
        _require_fields(ref, ("type", "name"), "SQLite frozen signer reference")
        matches(ref, ("name",), NAME, "frozen signer reference")
    require([item["type"] for item in refs] in (["ca", "proxy", "sa"], ["ca", "etcd", "proxy", "sa"])
            and len({item["name"] for item in refs}) == len(refs), "invalid SQLite frozen signer references")
    return lease_time(doc["old_lease_renew_time"])


def check_copy(doc, frozen_sha, source, worker):
    expected = {"version": 1, "scope": "synthetic-shared-snapshot", "frozen_receipt_sha256": frozen_sha,
                "snapshot": "sqlite-source-frozen", "snapshot_class": "sqlite-source-retain",
                "source_volume_uid": source["volume_uid"], "reference_claim": "sqlite-source-reference",
                "target_claim": TARGET_CLAIM}
    identities = ("snapshot_uid", "snapshot_class_uid", "content_uid", "storage_class_uid", "ceph_fsid",
                  "reference_claim_uid", "reference_volume_uid", "target_claim_uid", "target_volume_uid")
    names = ("content", "reference_volume", "target_volume")
    _require_fields(doc, (*expected, *identities, *names, "datastore_sha256", "pki_sha256"), "SQLite retained copy")
    facts(doc, expected, "retained copy")
    matches(doc, identities, UID, "retained copy UIDs")
    matches(doc, names, NAME, "retained copy names")
    matches(doc, ("datastore_sha256", "pki_sha256"), SHA256, "retained-copy verification digests")
    for key in ("claim_uid", "volume_uid", "volume"):
        values = (source[key], worker["root_" + key], doc["reference_" + key], doc["target_" + key])
        require(len(set(values)) == len(values), "SQLite copy aliases a source, worker or reference disk")


def check_restored(doc, live, enrolled, before, frozen_lease, service_uid, copy_sha):
    source, _, worker, _, _ = enrolled
    expected = {"version": 1, "service_uid": service_uid, "api_endpoint": source["api_endpoint"],
                "node_uid": worker["node_uid"], "workload_pod_uid": worker["workload_pod_uid"],
                "workload_data_sha256": MARKER, "retained_copy_sha256": copy_sha}
    _require_fields(doc, (*expected, "target_cluster_uid", "lease_renew_time", "resumed_vmi_uid"),
                    "SQLite restored fixture")
    facts(doc, expected, "restored fixture")
    matches(doc, ("target_cluster_uid", "resumed_vmi_uid"), UID, "restored UIDs")
    target, vmi = doc["target_cluster_uid"], doc["resumed_vmi_uid"]
    require(target != source["cluster_uid"] and vmi != worker["vmi_uid"], "SQLite restore did not start a distinct target and VMI")
    after = check_live(live, worker, source, cluster_uid=target, vmi_uid=vmi)
    facts(live, {"child_cluster_uid": before["child_cluster_uid"]}, "restored child cluster")
    require(live["boot_id"] != before["boot_id"], "SQLite resumed sample did not observe a fresh worker boot")
    require(after >= lease_time(doc["lease_renew_time"]) > frozen_lease, "SQLite restored Lease did not renew after freeze")


def run_sqlite(run, inputs, *, guest, guest_uid, images, assets, observer_dir, collect):
    """Return four validated coordinator observations; the install adapter adds its other checks."""
    binding = dict(inputs["binding"])
    _check_binding(binding)
    require(run.stage == STAGE and _matches(r"[0-9a-f]{32}", run.nonce) and
            digest(json_bytes(binding)) == run.binding_sha256, "SQLite stage is not bound to the coordinator")
    require(_matches(NAME, guest) and _matches(UID, guest_uid), "missing admitted SQLite guest identity")
    refs = {"bedrock": f"ghcr.io/{REPOSITORY}:{binding['tag']}@{binding['bedrock_index']}",
            "fabric": binding["fabric_ref"]}
    _require_fields(images, refs, "approved SQLite image pins")
    for role, ref in refs.items():
        _require_fields(images[role], ("ref", "manifest", "config"), "approved SQLite image pin")
        facts(images[role], {"ref": ref}, "approved image reference")
        matches(images[role], ("manifest", "config"), INDEX, "approved image digests")
    _require_fields(assets, ASSET_FIELDS, "approved SQLite assets")
    facts(assets, {"k0s_version": TARGET_K0S}, "approved k0s version")
    matches(assets, ("k0s_sha256", "airgap_sha256", "busybox_tar_sha256"), SHA256, "approved asset digests")
    matches(assets, ("busybox_digest", "ubuntu_digest"), INDEX, "approved image assets")
    observer = read_observer(observer_dir)

    request = {"schema": "bedrock-grouped-sqlite/v1", "stage": STAGE, "nonce": run.nonce,
               "binding_sha256": run.binding_sha256, "guest": guest, "guest_uid": guest_uid,
               "binding": binding, "images": images, "assets": assets}

    def phase(name, fields):
        before = time_ns()
        require(datetime.now(timezone.utc) < run.not_after, "SQLite stage input expired")
        native = read_json(collect(name, json_bytes(request)))
        after = time_ns()
        require(datetime.now(timezone.utc) < run.not_after, "SQLite stage input expired")
        expected = {key: request[key] for key in ("schema", "stage", "nonce", "binding_sha256", "guest", "guest_uid")}
        expected["phase"] = name
        _require_fields(native, (*expected, "evidence"), "SQLite phase")
        facts(native, expected, f"{name} collection")
        evidence = native["evidence"]
        _require_fields(evidence, fields, f"SQLite {name} evidence")
        return native, evidence, before, after

    fd = os.open(run.directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        require((info.st_dev, info.st_ino) == run.directory_identity, "SQLite evidence directory changed")
        native, identity, _, _ = phase("deployed", ("guest_uid", "bedrock", "fabric"))
        check_deployed(identity, request)
        deployed_sha = write_record_at(fd, "sqlite-deployed.json", native)

        native, evidence, before, after = phase("enrolled", ("source", "assets", "prejoin", "worker", "boot", "live", "service_uid"))
        enrolled = check_enrolled(evidence, request, observer, before, after)
        source, source_sha, worker, worker_sha, boot = enrolled
        live = evidence["live"]
        enrolled_sha = write_record_at(fd, "sqlite-enrolled.json", native)
        request.update(service_uid=evidence["service_uid"], source_receipt_sha256=source_sha, worker_receipt_sha256=worker_sha)

        native, evidence, _, _ = phase("frozen", ("receipt",))
        frozen, frozen_sha = receipt(evidence["receipt"])
        frozen_lease = check_frozen(frozen, request, enrolled)
        require(frozen_lease >= lease_time(live["lease_renew_time"]), "SQLite freeze Lease predates live enrollment")
        frozen_record_sha = write_record_at(fd, "sqlite-frozen.json", native)
        request["frozen_receipt_sha256"] = frozen_sha

        native, evidence, _, _ = phase("copied", ("receipt",))
        copied, copied_sha = receipt(evidence["receipt"])
        check_copy(copied, frozen_sha, source, worker)
        copy_record_sha = write_record_at(fd, "sqlite-copied.json", native)
        request["retained_copy_sha256"] = copied_sha

        native, evidence, _, _ = phase("restored", ("receipt", "live", "deployed"))
        restored, _ = receipt(evidence["receipt"])
        check_restored(restored, evidence["live"], enrolled, live, frozen_lease, request["service_uid"], copied_sha)
        check_deployed(evidence["deployed"], request)
        restored_sha = write_record_at(fd, "sqlite-restored.json", native)
        require(os.path.samestat(info, run.directory.lstat()), "SQLite evidence directory changed")
    finally:
        os.close(fd)

    common = {"schema": request["schema"], "guest": guest, "guest_uid": guest_uid, "source_cluster_uid": source["cluster_uid"]}
    return {
        "release_identity": {**common, "deployed_sha256": deployed_sha, "restored_sha256": restored_sha, **identity},
        "cold_boot": {**common, "enrolled_sha256": enrolled_sha, **boot},
        "konnectivity": {**common, "enrolled_sha256": enrolled_sha, "restored_sha256": restored_sha,
                         "before": live, "after": evidence["live"]},
        "worker_continuity": {**common, "enrolled_sha256": enrolled_sha, "frozen_sha256": frozen_record_sha,
                              "copied_sha256": copy_record_sha, "restored_sha256": restored_sha,
                              "node_uid": worker["node_uid"], "root_claim_uid": worker["root_claim_uid"],
                              "root_volume_uid": worker["root_volume_uid"], **restored},
    }
