"""Run the SQLite checks through an approved collector in the admitted install guest.

The launcher supplies ``collect(phase, request, *, max_bytes, deadline)`` over
its private guest transport. See e2e-grouped-sqlite.md for the collector
contract. This module has no cluster, Lima, or credential access of its own.
"""

from calendar import timegm
from datetime import datetime, timezone
from functools import partial
import hashlib
from ipaddress import IPv4Address
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from tempfile import TemporaryDirectory
from time import time_ns
from types import MappingProxyType

from release_core_runtime import PHASES
from release_grouped_smoke import write_record_at
from release_smoke_forward import TARGET_K0S, checked_file, private_bytes
from release_smoke_forward_stage import GUEST_SCRIPT_SHA256
from release_smoke_guest import GuestRunner
from release_smoke_receipt import INDEX, MAX_JSON_BYTES, REPOSITORY, SHA256, _check_binding, _matches, _require_fields, _unique


STAGE = "fresh_install_sqlite"
NAMESPACE = "bedrock-e2e-sqlite-source"
WORKER = "sqlite-worker"
ROOT = "sqlite-worker-root"
SOURCE_CLAIM = "kmc-sqlite-source-kmc-sqlite-source-0"
TARGET_CLAIM = "kmc-sqlite-restored-kmc-sqlite-restored-0"
UID = r"(?!00000000-0000-0000-0000-000000000000$)[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}"
NAME = r"[a-z0-9][a-z0-9.-]{0,252}"
CONTAINER = r"containerd://[0-9a-f]{64}"
CONSOLE_STAMP = re.compile(rb"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.(\d{1,9}))?"
                           rb"(?:Z|[+-](?:[01]\d|2[0-3]):[0-5]\d)")
MARKER = hashlib.sha256(b"sqlite-worker-data-before-handoff\n").hexdigest()
LIMIT = 2 * 1024 * 1024
OBSERVER = {
    "boot_checkpoint.py": "d64f153386a6c74b7b9614c6bb5f444687f0eb67936963579c6e01a9c4c8fa6a",
    "coldboot_evidence.py": "cdb1f6c8fad9696c6c9b8d486d19311f8df041645b8b6bd1b28f1dfebac196f2",
    "sqlite_boot_observe.py": "b03a63a10c763898722b8c74f88598d8e47570fc5f303079163151e3963b8e40",
}
ASSET_FIELDS = ("k0s_version", "k0s_sha256", "airgap_sha256", "busybox_tar_sha256", "busybox_digest", "ubuntu_digest")
DISK = ("root_claim_uid", "root_volume", "root_volume_uid", "firmware_uuid")
SOURCE_HANDLES = ("source", "worker")
RETAINED_HANDLES = (*SOURCE_HANDLES, "reference", "target")
SERIAL_FIELDS = ("source", "offset", "size_at_open", "watch_before_vmi", "before", "after")
SQLITE_NATIVE_RECORDS = tuple(f"sqlite-{phase}.json" for phase in ("deployed", "enrolled", "frozen", "copied", "restored"))
RUNTIME_SCRIPT = "e2e-upgrade-exact-guest.sh"
RUNTIME_CAPTURE_SECONDS = 600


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
    require(_matches(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z", value), "invalid SQLite Lease time")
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


def check_serial(serial, *, captured):
    fields = (*SERIAL_FIELDS, "bytes", "sha256", "kernel_start") if captured else SERIAL_FIELDS
    _require_fields(serial, fields, "SQLite serial coverage")
    facts(serial, {"source": "guest-console-log/cri-v1", "offset": 0, "size_at_open": 0,
                   "watch_before_vmi": True}, "serial origin")
    for side in ("before", "after"):
        info = serial[side]
        _require_fields(info, ("container_id", "device", "inode", "restart_count", "rotations"), "SQLite serial identity")
        matches(info, ("container_id",), CONTAINER, "serial container")
        facts(info, {"restart_count": 0, "rotations": 0}, "serial restart or rotation")
        require(all(type(info[key]) is int and 0 < info[key] < 2**64 for key in ("device", "inode")),
                "invalid SQLite serial file identity")
    facts(serial["after"], serial["before"], "serial identity after collection")
    if captured:
        facts(serial, {"kernel_start": True}, "serial kernel start")
        matches(serial, ("sha256",), SHA256, "serial digest")
        require(type(serial["bytes"]) is int and 0 < serial["bytes"] < LIMIT, "invalid SQLite serial byte count")


def console_point(wall):
    stamp = CONSOLE_STAMP.fullmatch(wall)
    require(stamp, "invalid SQLite CRI serial timestamp")
    instant = datetime.fromisoformat(wall.decode().replace("Z", "+00:00"))
    return timegm(instant.utctimetuple()) * 10**9 + int((stamp[1] or b"").ljust(9, b"0"))


def capture_boot(observer_dir, console, runtime, *, nonce, binding_sha256, serial):
    """Reduce the full, bounded current launcher log inside the admitted guest."""
    require(type(console) is bytes and 0 < len(console) < LIMIT and console.endswith(b"\n"),
            "SQLite console is empty, truncated, or oversized")
    check_serial(serial, captured=False)
    runtime_fields = ("vmi_uid", "domain_type", "launcher_pod_uid", "compute_container_id")
    _require_fields(runtime, runtime_fields, "SQLite inner runtime sample")
    matches(runtime, ("vmi_uid", "launcher_pod_uid"), UID, "runtime UIDs")
    matches(runtime, ("compute_container_id",), CONTAINER, "runtime container")
    facts(runtime, {"domain_type": "kvm"}, "inner runtime")
    observer = read_observer(observer_dir)
    records = []
    last_point = 0
    for line in console[:-1].split(b"\n"):
        fields = line.split(b" ", 3)
        require(len(fields) == 4 and fields[1] in (b"stdout", b"stderr") and fields[2] == b"F",
                "incomplete or malformed SQLite CRI serial record")
        point = console_point(fields[0])
        require(point >= last_point, "SQLite CRI serial timestamps regressed")
        last_point = point
        records.append(fields[0] + b" " + fields[3].removesuffix(b"\r"))
    binds = [(index, line) for index, line in enumerate(records)
             if b"SQLITE-COLDBOOT-BIND" in line]
    require(len(binds) == 1, "SQLite console does not have one boot binding")
    index, bind = binds[0]
    starts = [i for i, line in enumerate(records)
              if re.fullmatch(rb"\S+ \[\s*0\.000000\]\s+Linux version .+", line)]
    require(len(starts) == 1 and starts[0] < index, "SQLite serial has no unique initial kernel banner")
    wall, _, marker = bind.partition(b" ")
    witness_ns = console_point(wall)
    match = re.fullmatch(rb"SQLITE-COLDBOOT-BIND ([0-9a-f]{32}) ([0-9a-f]{64}) ([0-9a-f-]{36})", marker)
    require(match is not None and match[1].decode() == nonce and match[2].decode() == binding_sha256
            and _matches(UID, match[3].decode()) and
            not any(b"SQLITE-COLDBOOT " in line or b"SQLITE-CHECK " in line for line in records[:index]),
            "SQLite console boot binding differs from this run")
    raw = run_observer(observer, "from coldboot_evidence import reduce_console, receipt; "
                       "print(json.dumps(receipt(reduce_console(sys.stdin.buffer.read(), time.time_ns()))))",
                       b"\n".join(records) + b"\n")
    checkpoint = read_json(raw)
    require(checkpoint.get("status") == "passed" and checkpoint.get("native") == [] and not checkpoint.get("malformed"),
            "SQLite console does not show a healthy boot")
    first = checkpoint["records"][0][0]
    require(0 <= first - witness_ns <= 90 * 10**9, "SQLite boot binding does not precede the first checkpoint record")
    return {**runtime, "serial_nonce": nonce, "serial_binding_sha256": binding_sha256,
            "boot_id": match[3].decode(), "checkpoint": raw.decode(),
            "serial": {**serial, "kernel_start": True, "sha256": digest(console), "bytes": len(console)}}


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


def check_handles(handles, keys):
    _require_fields(handles, keys, "SQLite CSI handles")
    matches(handles, keys, SHA256, "CSI handle digests")
    require(len(set(handles.values())) == len(keys), "SQLite CSI handles alias across disks")


def check_lease(lease, node_uid):
    _require_fields(lease, ("uid", "owner_uid", "holder_identity"), "SQLite Lease")
    facts(lease, {"owner_uid": node_uid, "holder_identity": WORKER}, "Lease owner or holder")
    matches(lease, ("uid",), UID, "Lease UID")


def check_worker_runtime(sample):
    runtime = sample["runtime"]
    _require_fields(runtime, ("source", "boot_id", "agent", "workload"), "SQLite worker runtime")
    facts(runtime, {"source": "cri-v1", "boot_id": sample["boot_id"]}, "worker runtime source and boot")
    for role, namespace, name in (("agent", "kube-system", "konnectivity-agent"), ("workload", "default", "marker")):
        expected = {"namespace": namespace, "container_name": name, "state": "CONTAINER_RUNNING",
                    "pod_uid": sample[f"{role}_pod_uid"], "container_id": sample[f"{role}_container_id"]}
        _require_fields(runtime[role], expected, f"SQLite {role} CRI identity")
        facts(runtime[role], expected, f"{role} current CRI identity")


def check_live(value, worker, source, *, cluster_uid, vmi_uid, service_uid, handle_keys):
    """Verify the collector's bracketed live API, agent and workload sample."""
    identity = {key: worker[key] for key in (*DISK, "vm_uid", "node_uid", "workload_pod_uid")}
    expected = {**identity, "cluster_uid": cluster_uid, "vmi_uid": vmi_uid, "marker_uid": source["marker_uid"],
                 "service_uid": service_uid, "agent_endpoint": source["konnectivity_endpoint"],
                 "system_uuid": worker["firmware_uuid"], "node_ready": True, "agent_ready": True,
                 "workload_ready": True, "workload_image_digest": worker["workload_image_digest"]}
    extra = ("boot_id", "child_cluster_uid", "agent_pod_uid", "agent_daemonset_uid", "agent_container_id",
             "workload_container_id", "lease", "handles", "runtime")
    checks = {"logs_sha256": MARKER, "exec_sha256": MARKER, "disk_sha256": MARKER}
    _require_fields(value, (*expected, *extra, *checks, "lease_renew_time", "after"), "SQLite live evidence")
    facts(value, expected, "live Node, agent, and workload")
    facts(value, checks, "live workload contents")
    matches(value, ("boot_id", "child_cluster_uid", "agent_pod_uid", "agent_daemonset_uid"), UID, "live UIDs")
    matches(value, ("agent_container_id", "workload_container_id"), CONTAINER, "live container IDs")
    require(value["agent_container_id"] != value["workload_container_id"], "SQLite agent and workload container IDs alias")
    check_lease(value["lease"], worker["node_uid"])
    check_handles(value["handles"], handle_keys)
    after = value["after"]
    _require_fields(after, (*expected, *extra, "lease_renew_time"), "SQLite live bracket")
    check_worker_runtime(value)
    check_worker_runtime(after)
    facts(after, {key: value[key] for key in (*expected, *extra)}, "live bracket")
    valid_at = lease_time(after["lease_renew_time"])
    require(valid_at >= lease_time(value["lease_renew_time"]), "SQLite Lease regressed across the live bracket")
    return valid_at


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
    check_live(live, worker, source, cluster_uid=source["cluster_uid"], vmi_uid=worker["vmi_uid"],
               service_uid=value["service_uid"], handle_keys=SOURCE_HANDLES)
    require(lease_time(live["lease_renew_time"]) >= lease_time(worker["lease_renew_time"]), "SQLite live enrollment Lease is stale")

    boot = value["boot"]
    expected_boot = {"vmi_uid": worker["vmi_uid"], "domain_type": "kvm", "boot_id": live["boot_id"],
                     "serial_nonce": request["nonce"], "serial_binding_sha256": request["binding_sha256"]}
    _require_fields(boot, (*expected_boot, "launcher_pod_uid", "compute_container_id", "checkpoint", "serial"),
                    "SQLite cold-boot evidence")
    facts(boot, expected_boot, "cold boot identity or runtime mode")
    matches(boot, ("launcher_pod_uid",), UID, "launcher pod")
    matches(boot, ("compute_container_id",), CONTAINER, "launcher container")
    check_serial(boot["serial"], captured=True)
    require(boot["serial"]["before"]["container_id"] != boot["compute_container_id"],
            "SQLite serial evidence must identify the separate console sidecar")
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
    _require_fields(doc, (*expected, "inventory_sha256", "kubeconfig_sha256", "old_lease_renew_time", "certificate_refs", "grouped"),
                    "SQLite frozen fixture")
    facts(doc, expected, "frozen fixture")
    _require_fields(doc["grouped"], ("lease", "handles"), "SQLite frozen custody")
    facts(doc["grouped"], {key: request[key] for key in ("lease", "handles")}, "frozen Lease and disk custody")
    matches(doc, ("inventory_sha256", "kubeconfig_sha256"), SHA256, "frozen fixture digests")
    refs = doc["certificate_refs"]
    require(isinstance(refs, list), "missing SQLite frozen signer references")
    for ref in refs:
        _require_fields(ref, ("type", "name"), "SQLite frozen signer reference")
        matches(ref, ("name",), NAME, "frozen signer reference")
    require([item["type"] for item in refs] in (["ca", "proxy", "sa"], ["ca", "etcd", "proxy", "sa"])
            and len({item["name"] for item in refs}) == len(refs), "invalid SQLite frozen signer references")
    return lease_time(doc["old_lease_renew_time"])


def check_copy(doc, frozen_sha, source, worker, handles):
    expected = {"version": 1, "scope": "synthetic-shared-snapshot", "frozen_receipt_sha256": frozen_sha,
                "snapshot": "sqlite-source-frozen", "snapshot_class": "sqlite-source-retain",
                "source_volume_uid": source["volume_uid"], "reference_claim": "sqlite-source-reference",
                "target_claim": TARGET_CLAIM}
    identities = ("snapshot_uid", "snapshot_class_uid", "content_uid", "storage_class_uid", "ceph_fsid",
                  "reference_claim_uid", "reference_volume_uid", "target_claim_uid", "target_volume_uid")
    names = ("content", "reference_volume", "target_volume")
    _require_fields(doc, (*expected, *identities, *names, "datastore_sha256", "pki_sha256", "grouped"), "SQLite retained copy")
    facts(doc, expected, "retained copy")
    matches(doc, identities, UID, "retained copy UIDs")
    matches(doc, names, NAME, "retained copy names")
    matches(doc, ("datastore_sha256", "pki_sha256"), SHA256, "retained-copy verification digests")
    _require_fields(doc["grouped"], ("handles",), "SQLite retained copy custody")
    retained = doc["grouped"]["handles"]
    check_handles(retained, RETAINED_HANDLES)
    facts(retained, handles, "retained source and worker handles")
    for key in ("claim_uid", "volume_uid", "volume"):
        values = (source[key], worker["root_" + key], doc["reference_" + key], doc["target_" + key])
        require(len(set(values)) == len(values), "SQLite copy aliases a source, worker or reference disk")
    return retained


def check_restored(doc, live, enrolled, before, frozen_lease, request):
    source, _, worker, _, _ = enrolled
    expected = {"version": 1, "service_uid": request["service_uid"], "api_endpoint": source["api_endpoint"],
                "node_uid": worker["node_uid"], "workload_pod_uid": worker["workload_pod_uid"],
                "workload_data_sha256": MARKER, "retained_copy_sha256": request["retained_copy_sha256"]}
    _require_fields(doc, (*expected, "target_cluster_uid", "lease_renew_time", "resumed_vmi_uid", "grouped"),
                    "SQLite restored fixture")
    facts(doc, expected, "restored fixture")
    _require_fields(doc["grouped"], ("lease", "before_resume_renew_time", "handles"), "SQLite restored custody")
    custody = {"lease": request["lease"], "handles": request["retained_handles"]}
    facts(doc["grouped"], custody, "restored Lease and disk custody")
    matches(doc, ("target_cluster_uid", "resumed_vmi_uid"), UID, "restored UIDs")
    target, vmi = doc["target_cluster_uid"], doc["resumed_vmi_uid"]
    require(target != source["cluster_uid"] and vmi != worker["vmi_uid"], "SQLite restore did not start a distinct target and VMI")
    check_live(live, worker, source, cluster_uid=target, vmi_uid=vmi, service_uid=request["service_uid"],
               handle_keys=RETAINED_HANDLES)
    facts(live, {**custody, "child_cluster_uid": before["child_cluster_uid"]}, "restored child cluster, Lease and disks")
    require(live["boot_id"] != before["boot_id"], "SQLite resumed sample did not observe a fresh worker boot")
    containers = ("agent_container_id", "workload_container_id")
    require({live[key] for key in containers}.isdisjoint(before[key] for key in containers),
            "SQLite resumed sample reused an enrolled container")
    before_resume = lease_time(doc["grouped"]["before_resume_renew_time"])
    require(lease_time(live["lease_renew_time"]) >= lease_time(doc["lease_renew_time"]) > before_resume >= frozen_lease,
            "SQLite restored Lease did not renew after resume")


def sqlite_request(run, inputs, guest, lima_home, guest_uid, images, assets):
    binding = dict(inputs["binding"])
    _check_binding(binding)
    require(run.stage == STAGE and _matches(r"[0-9a-f]{32}", run.nonce) and
            digest(json_bytes(binding)) == run.binding_sha256, "SQLite stage is not bound to the coordinator")
    approved = getattr(run, "guest", None)
    require(approved is not None and _matches(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", guest)
            and guest == approved.name and type(lima_home) is str and isinstance(approved.lima_home, Path)
            and lima_home == str(approved.lima_home) and approved.lima_home.is_absolute()
            and approved.lima_home.resolve() == approved.lima_home and _matches(UID, guest_uid),
            "SQLite guest name or Lima home differs from the approved stage guest")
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
    return {"schema": "bedrock-grouped-sqlite/v1", "stage": STAGE, "nonce": run.nonce,
            "binding_sha256": run.binding_sha256, "guest": guest, "lima_home": lima_home, "guest_uid": guest_uid,
            "binding": binding, "images": images, "assets": assets}


def phase_record(name, fields, raw, request):
    native = read_json(raw)
    expected = {key: request[key] for key in
                ("schema", "stage", "nonce", "binding_sha256", "guest", "lima_home", "guest_uid")}
    expected["phase"] = name
    _require_fields(native, (*expected, "evidence"), "SQLite phase")
    facts(native, expected, f"{name} collection")
    evidence = native["evidence"]
    _require_fields(evidence, fields, f"SQLite {name} evidence")
    return native, evidence


ENROLLMENT_FIELDS = ("source", "assets", "prejoin", "worker", "boot", "live", "service_uid")


def validate_phases(request, observer, not_after, load, save):
    def phase(name, fields):
        raw, bounds = load(name, json_bytes(request))
        return (*phase_record(name, fields, raw, request), bounds)

    native, identity, _ = phase("deployed", ("guest_uid", "bedrock", "fabric"))
    check_deployed(identity, request)
    deployed_sha = save("sqlite-deployed.json", native)

    native, evidence, bounds = phase("enrolled", ENROLLMENT_FIELDS)
    expiry = timegm(not_after.utctimetuple()) * 10**9 + not_after.microsecond * 1000
    require(isinstance(bounds, (tuple, list)) and len(bounds) == 2 and all(type(n) is int for n in bounds)
            and 0 < bounds[0] <= bounds[1] <= expiry, "invalid trusted SQLite enrollment sampling bounds")
    enrolled = check_enrolled(evidence, request, observer, *bounds)
    source, source_sha, worker, worker_sha, boot = enrolled
    live = evidence["live"]
    enrolled_sha = save("sqlite-enrolled.json", native)
    request.update(service_uid=evidence["service_uid"], source_receipt_sha256=source_sha,
                   worker_receipt_sha256=worker_sha, lease=live["lease"], handles=live["handles"])

    native, evidence, _ = phase("frozen", ("receipt",))
    frozen, frozen_sha = receipt(evidence["receipt"])
    frozen_lease = check_frozen(frozen, request, enrolled)
    require(frozen_lease >= lease_time(live["after"]["lease_renew_time"]), "SQLite freeze Lease predates live enrollment")
    frozen_record_sha = save("sqlite-frozen.json", native)
    request["frozen_receipt_sha256"] = frozen_sha

    native, evidence, _ = phase("copied", ("receipt",))
    copied, copied_sha = receipt(evidence["receipt"])
    request["retained_handles"] = check_copy(copied, frozen_sha, source, worker, live["handles"])
    copy_record_sha = save("sqlite-copied.json", native)
    request["retained_copy_sha256"] = copied_sha

    native, evidence, _ = phase("restored", ("receipt", "live", "deployed"))
    restored, _ = receipt(evidence["receipt"])
    check_restored(restored, evidence["live"], enrolled, live, frozen_lease, request)
    check_deployed(evidence["deployed"], request)
    restored_sha = save("sqlite-restored.json", native)

    common = {key: request[key] for key in ("schema", "guest", "lima_home", "guest_uid")}
    common["source_cluster_uid"] = source["cluster_uid"]
    return {
        "release_identity": {**common, "deployed_sha256": deployed_sha, "restored_sha256": restored_sha, **identity},
        "cold_boot": {**common, "enrolled_sha256": enrolled_sha, "enrollment_bounds_utc_ns": list(bounds), **boot},
        "konnectivity": {**common, "enrolled_sha256": enrolled_sha, "restored_sha256": restored_sha,
                         "before": live, "after": evidence["live"]},
        "worker_continuity": {**common, "enrolled_sha256": enrolled_sha, "frozen_sha256": frozen_record_sha,
                              "copied_sha256": copy_record_sha, "restored_sha256": restored_sha,
                              "node_uid": worker["node_uid"], "root_claim_uid": worker["root_claim_uid"],
                              "root_volume_uid": worker["root_volume_uid"], **restored},
    }


def run_sqlite(run, inputs, *, guest, lima_home, guest_uid, images, assets, observer_dir, collect, capture_runtime=None):
    """Run each phase after validation, including optional live captures after deployed and restored saves."""
    request = sqlite_request(run, inputs, guest, lima_home, guest_uid, images, assets)
    observer = read_observer(observer_dir)

    def load(name, payload):
        before = time_ns()
        require(datetime.now(timezone.utc) < run.not_after, "SQLite stage input expired")
        raw = collect(name, payload, max_bytes=LIMIT, deadline=run.not_after)
        after = time_ns()
        require(datetime.now(timezone.utc) < run.not_after, "SQLite stage input expired")
        return raw, (before, after)

    fd = os.open(run.directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        require((info.st_dev, info.st_ino) == run.directory_identity, "SQLite evidence directory changed")

        def save(name, native):
            require(len(json_bytes(native)) + 1 <= LIMIT, "SQLite retained record exceeds its byte cap")
            retained_sha = write_record_at(fd, name, native)
            if capture_runtime is not None and native["phase"] in PHASES[STAGE]:
                capture_runtime(native["phase"])
            return retained_sha

        observations = validate_phases(request, observer, run.not_after, load, save)
        require(os.path.samestat(info, run.directory.lstat()), "SQLite evidence directory changed")
        return observations
    finally:
        os.close(fd)


def check_fresh_runner(run, runner):
    require(run.stage == STAGE and isinstance(runner, GuestRunner) and runner.identity == run.guest
             and runner.evidence == run.directory and runner.not_after == run.not_after
             and runner.ready and not runner.cleanup_attempted and not runner.reap_unconfirmed
             and (runner.evidence_info.st_dev, runner.evidence_info.st_ino) == run.directory_identity,
            "fresh SQLite requires the exact ready, owned stage guest")
    runner.check_evidence()
    runner.check_inputs()


def run_fresh_sqlite(run, inputs, *, runner, prepare_frames, guest_uid, assets, observer_dir, collect):
    """Run live SQLite on the admitted runner and return observations and immutable capture pins.

    Use the frame preparer from prepare_core_release_identity before launch to
    stage both frames and here to recover their pins independently of the mount.
    The trusted collector takes the same runner before the usual collect arguments.
    Keep the returned pins outside the evidence directory. Pass a dict copy
    of the pins to the separate runtime replay.
    """
    check_fresh_runner(run, runner)
    frame_names = {phase: f"core-runtime-inputs-{phase}.json" for phase in PHASES[STAGE]}
    frames = prepare_frames(run)
    require(frames.keys() == set(frame_names.values()), "fresh SQLite requires both prepared runtime frames")
    require({Path(RUNTIME_SCRIPT), *(Path(name) for name in frame_names.values())} <= runner.input_files,
            "fresh SQLite requires the runtime script and both prepared frames on the guest mount")
    for name in frame_names.values():
        raw, pin = frames[name]
        checked_file(runner.inputs / name, pin, MAX_JSON_BYTES, size=len(raw))

    target = json.loads(frames[frame_names["deployed"]][0])["target"]
    images = {role: {key: image[key] for key in ("ref", "manifest", "config")} for role, image in target.items()}
    capture_pins = {}

    def capture_runtime(phase):
        _, pin = frames[frame_names[phase]]
        capture_pins.update(runner.capture_sqlite_runtime(
            phase, pin, GUEST_SCRIPT_SHA256, seconds=RUNTIME_CAPTURE_SECONDS,
        ))

    observations = run_sqlite(
        run, inputs, guest=run.guest.name, lima_home=str(run.guest.lima_home), guest_uid=guest_uid,
        images=images, assets=assets, observer_dir=observer_dir, collect=partial(collect, runner),
        capture_runtime=capture_runtime,
    )
    return observations, MappingProxyType(capture_pins)


def validate_sqlite_evidence(run, inputs, *, guest, lima_home, guest_uid, images, assets, observer_dir, records, enrollment_bounds):
    """Replay the five original native file bytes against independently trusted pins and bounds."""
    _require_fields(records, SQLITE_NATIVE_RECORDS, "retained SQLite records")
    records = dict(records)
    request = sqlite_request(run, inputs, guest, lima_home, guest_uid, images, assets)
    observer = read_observer(observer_dir)

    def load(name, _payload):
        return records[f"sqlite-{name}.json"], enrollment_bounds

    def save(name, native):
        raw = records[name]
        require(raw == json_bytes(native) + b"\n", "SQLite retained record is not byte-exact")
        return digest(raw)

    return validate_phases(request, observer, run.not_after, load, save)
