"""Replay signed tenant VM, container and storage observations together."""

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _attempt_identity, _checked_leaf, _checked_summary
from release_core_tenant_storage import NAME, STAGE, STORAGE, UID, _live_object, _replay_tenant_storage
from release_smoke_receipt import INDEX, SHA256, _matches, _require_fields, verify_detached_signature


SCHEMA = "bedrock-core-tenant-runtime/v3"
LEAF_LIMIT = 16 * 1024
CHECKS = ("tenant_vm", "tenant_container")
BEDROCK = "bedrock.cloudyfolks.io/v1alpha1"
KUBEVIRT = "kubevirt.io/v1"
APPS = "apps/v1"


def _owned(obj, parent, *, api, kind, namespace, label, fields=()):
    _live_object(obj, ("name", "namespace", "owner", *fields), label)
    if not _matches(NAME, obj["name"]) or obj["namespace"] != namespace or obj["owner"] != {
        "apiVersion": api, "kind": kind, "name": parent["name"], "uid": parent["uid"], "controller": True,
    } or obj["owner"]["controller"] is not True:
        raise ValueError(f"{label} lacks the exact controller owner")


def _pod_task(pod, task, *, name, image, claim, target):
    _require_fields(pod["container"], ("name", "image", "ready", "id"), "runtime Pod container")
    container = pod["container"]
    _require_fields(task, ("id", "pod_uid", "name", "state", "config", "pid"), "CRI task")
    if (pod["phase"] != "Running" or not _matches(NAME, pod["node"]) or container["ready"] is not True
            or container["name"] != name or container["image"] != image["ref"]
            or not _matches("containerd://" + SHA256, container["id"])
            or (task["id"], task["pod_uid"], task["name"], task["state"], task["config"])
            != (container["id"], pod["uid"], name, "CONTAINER_RUNNING", image["config"])
            or type(task["pid"]) is not int or task["pid"] <= 0):
        raise ValueError(f"{name} Pod does not identify a live pinned CRI task")
    if name == "app" and (pod["mount"] != {"claim": claim, "path": target, "readOnly": False}
                          or pod["mount"]["readOnly"] is not False):
        raise ValueError("app Pod does not mount the approved tenant claim")
    return task["id"]


def _vm(sample, *, workload, namespace, pin, image):
    vm, vmi, pod = (sample[key] for key in ("vm", "vmi", "pod"))
    _owned(vm, workload, api=BEDROCK, kind="VirtualMachine", namespace=namespace, label="KubeVirt VM")
    _owned(vmi, vm, api=KUBEVIRT, kind="VirtualMachine", namespace=namespace, label="KubeVirt VMI",
           fields=("phase", "node", "firmware", "disk"))
    _owned(pod, vmi, api=KUBEVIRT, kind="VirtualMachineInstance", namespace=namespace, label="launcher Pod",
           fields=("phase", "node", "container"))
    disk = {"claim": pin["claim"], "serial": pin["target"], "readOnly": False}
    if (vm["name"] != workload["name"] or vmi["name"] != vm["name"] or vmi["phase"] != "Running"
            or vmi["node"] != pod["node"] or vmi["firmware"] != pin["firmware"]
            or vmi["disk"] != disk or vmi["disk"]["readOnly"] is not False
            or sample["domain"] != {"type": "kvm", "vmi_uid": vmi["uid"], "state": "running"}
            or not _matches(UID, sample["boot_id"])):
        raise ValueError("tenant VM lacks the pinned KVM domain, firmware, boot or disk")
    task = _pod_task(pod, sample["task"], name="compute", image=image, claim=None, target=None)
    return (vm["uid"],), (vmi["uid"], pod["uid"], task, sample["boot_id"])


def _container(sample, *, workload, namespace, pin, image):
    deployment, rs, pod = (sample[key] for key in ("deployment", "replicaSet", "pod"))
    _owned(deployment, workload, api=BEDROCK, kind="Container", namespace=namespace, label="Deployment")
    _owned(rs, deployment, api=APPS, kind="Deployment", namespace=namespace, label="ReplicaSet")
    _owned(pod, rs, api=APPS, kind="ReplicaSet", namespace=namespace, label="app Pod",
           fields=("phase", "node", "container", "mount"))
    if deployment["name"] != workload["name"]:
        raise ValueError("tenant Deployment differs from the approved workload")
    task = _pod_task(pod, sample["task"], name="app", image=image, claim=pin["claim"], target=pin["target"])
    return (deployment["uid"], rs["uid"]), (pod["uid"], task)


def _check_lifecycle(observed, attachments, *, check, controller_uid):
    lifecycle = observed["lifecycle"]
    _require_fields(lifecycle, ("write_before", "write_after", "old_stopped", "resume_requested", "replacement_ready",
                                "read_before", "read_after"), f"{check} runtime lifecycle")
    for checkpoint, phase in (
        ("write_before", "write"), ("write_after", "write"), ("replacement_ready", "read"),
        ("read_before", "read"), ("read_after", "read"),
    ):
        sample = lifecycle[checkpoint]
        _require_fields(sample, ("at_ns", "runtime_uids", "pod_uids", "attached"), f"{check} {checkpoint}")
        attached = attachments[phase]
        if (sample["runtime_uids"] != [attached["runtime_uid"]] or sample["pod_uids"] != [attached["pod_uid"]]
                or sample["attached"] != attached
                or type(sample["attached"]["task"]["pid"]) is not int):
            raise ValueError(f"{check} {checkpoint} requires exactly one attached runtime")

    stopped = lifecycle["old_stopped"]
    old = attachments["write"]
    expected_stop = {
        "controller_uid": controller_uid, "controller_state": "Halted" if check == "tenant_vm" else "ScaledToZero",
        "runtime_uids": [], "pod_uids": [], "previous_runtime_uid": old["runtime_uid"],
        "previous_pod_uid": old["pod_uid"], "previous_task_id": old["task"]["id"], "previous_task_state": "ABSENT",
    }
    if check == "tenant_vm":
        expected_stop["previous_domain_state"] = "ABSENT"
    _require_fields(stopped, ("at_ns", *expected_stop), f"{check} stopped runtime")
    if any(stopped[field] != expected for field, expected in expected_stop.items()):
        raise ValueError(f"{check} old runtime was not confirmed stopped")

    resume = lifecycle["resume_requested"]
    _require_fields(resume, ("at_ns", "controller_uid"), f"{check} resume request")
    if resume["controller_uid"] != controller_uid:
        raise ValueError(f"{check} resume request differs from the stopped controller")

    write, read = observed["write"], observed["read"]
    times = (
        lifecycle["write_before"]["at_ns"], write["started_ns"], write["finished_ns"],
        lifecycle["write_after"]["at_ns"], stopped["at_ns"], resume["at_ns"], lifecycle["replacement_ready"]["at_ns"],
        lifecycle["read_before"]["at_ns"], read["started_ns"], read["finished_ns"], lifecycle["read_after"]["at_ns"],
    )
    if (any(type(value) is not int or not 0 < value < 2**63 for value in times)
            or any(before >= after for before, after in zip(times, times[1:]))):
        raise ValueError(f"{check} must observe write, stop, replacement readiness and read in order")


def replay_tenant_workloads(summary, signature, records, *, expected_binding, expected_nonce,
                            expected_summary_sha256, keyring, allowed_signers, namespace, namespace_uid,
                            guest_uid, pins, challenges, ceph_uid, ceph_fsid, pvc_uids, payload_sha256):
    """Replay the four native tenant workload and storage leaves as one signed unit.

    The VM claim pin identifies the disposable data disk used for persistence.
    That disk and the declared VMI boot order cannot identify the mounted guest
    root. This replay cannot satisfy a boot-root or consumed CDI source gate.

    The protected caller pins the collector signer/keyring independently of
    the tag signer, the core-index summary digest,
    fixture namespace and guest UIDs, created workload UIDs, fixture image
    references/config digests from verified OCI inputs, and four per-probe
    challenges. A trusted collector projects one controlling owner per
    object (refusing ambiguity) and resolves the effective writable PVC
    mapping for each runtime from its volume and disk or mount specs.
    Collect CRI task facts on the Pod's node; inspect the VM domain through
    the exact launcher. Capture stdout from a VM command that reads DMI
    firmware UUID and kernel boot ID, or from the running container's app
    probe. Run one owned command per challenge: collect the workload response
    and perform the storage operation inside that command's measured start
    and finish. The protected runner retains the actual exit, fsync exit and
    readback in the storage result and commits its canonical digest in the
    workload leaf. Use one protected-host monotonic clock for these times and
    each checkpoint. Collect live ownership and node-local task evidence
    immediately before and after each probe. Enumerate all owned runtimes
    and their launcher/app Pods, including pending and terminating ones.
    The stopped checkpoint requires the controller to have observed the halt
    or zero scale, an empty inventory, and a node-local lookup showing the
    exact old task (and VM domain) absent. Resume only after this checkpoint. Observe the
    replacement ready before beginning the read probe. Sign the exact tenant
    stage summary only through the protected collector. Replay does not
    collect these observations or establish the operator's authority itself.
    """
    identity = _attempt_identity(expected_binding, expected_nonce)
    if (type(signature) is not bytes or not _matches(NAME, namespace)
            or not all(_matches(UID, uid) for uid in (namespace_uid, guest_uid))):
        raise ValueError("invalid signature type or tenant workload namespace/guest pins")
    digest, leaves = _checked_summary(summary, identity=identity, stage=STAGE, checks=CORE_STAGE_CHECKS[STAGE])
    if digest != expected_summary_sha256:
        raise ValueError("tenant stage summary differs from the checked core index")
    verify_detached_signature(summary, signature, keyring=keyring, allowed_signers=allowed_signers)

    _require_fields(records, (*CHECKS, *STORAGE), "tenant workload and storage leaves")
    for value, label in ((pins, "tenant workload pins"), (challenges, "tenant workload challenges")):
        _require_fields(value, CHECKS, label)
    for pair in challenges.values():
        _require_fields(pair, ("write", "read"), "workload challenge pair")
    issued = [challenge for pair in challenges.values() for challenge in pair.values()]
    if not all(_matches(NONCE, challenge) for challenge in issued) or len(set(issued + [expected_nonce])) != 5:
        raise ValueError("workload probes require four distinct fresh challenges")

    probes = {}
    seen = set()
    for check in CHECKS:
        is_vm = check == "tenant_vm"
        pin = pins[check]
        fields = ("firmware",) if is_vm else ()
        _require_fields(pin, ("name", "uid", "claim", "target", "image", *fields), f"{check} fixture")
        image = pin["image"]
        _require_fields(image, ("ref", "config"), "workload image pin")
        if (not _matches(NAME, pin["name"]) or not _matches(NAME, pin["claim"]) or not _matches(UID, pin["uid"])
                or not _matches(r"[!-~]{1,253}", image["ref"]) or not _matches(INDEX, image["config"])
                or (is_vm and not _matches(UID, pin["firmware"]))):
            raise ValueError(f"invalid {check} fixture or image pin")
        observed = _checked_leaf(records[check], identity=identity, stage=STAGE, check=check,
                                 digest=leaves[check], limit=LEAF_LIMIT)
        _require_fields(observed, ("schema", "namespace", "namespace_uid", "guest_uid", "workload", "lifecycle",
                                   "write", "read"), check)
        if (observed["schema"], observed["namespace"], observed["namespace_uid"], observed["guest_uid"]) != (
            SCHEMA, namespace, namespace_uid, guest_uid,
        ):
            raise ValueError(f"{check} differs from the approved guest or namespace")
        workload = observed["workload"]
        _live_object(workload, ("name", "namespace", "phase"), check)
        if (workload["name"], workload["uid"], workload["namespace"], workload["phase"]) != (
            pin["name"], pin["uid"], namespace, "Running",
        ):
            raise ValueError(f"{check} differs from the approved live workload")

        stable = None
        phase_probes = {}
        attachments = {}
        identities = {workload["uid"]}
        for phase in ("write", "read"):
            sample = observed[phase]
            fields = ("vm", "vmi", "domain", "boot_id") if is_vm else ("deployment", "replicaSet")
            _require_fields(sample, (*fields, "pod", "task", "started_ns", "finished_ns", "exitCode", "stdout",
                                     "storage_operation_sha256"), f"{check} {phase}")
            if not _matches(SHA256, sample["storage_operation_sha256"]):
                raise ValueError(f"{check} {phase} lacks an exact storage operation digest")
            owners, executing = (_vm if is_vm else _container)(
                sample, workload=workload, namespace=namespace, pin=pin, image=image,
            )
            if stable is not None and owners[0] != stable:
                raise ValueError(f"{check} replaced its workload controller")
            if len(set(owners + executing + (workload["uid"],))) != len(owners) + len(executing) + 1:
                raise ValueError(f"{check} workload identities overlap")
            if identities.intersection(executing):
                raise ValueError(f"{check} reused a runtime identity")
            stable = owners[0]
            identities.update(owners + executing)
            reply = (pin["firmware"], executing[-1]) if is_vm else ("app",)
            stdout = "\n".join((SCHEMA, identity["nonce"], identity["binding_sha256"], check, phase,
                                challenges[check][phase], *reply, ""))
            if type(sample["exitCode"]) is not int or sample["exitCode"] != 0 or sample["stdout"] != stdout:
                raise ValueError(f"{check} {phase} lacks a fresh successful workload response")
            phase_probes[phase] = {
                "runtime": {
                    "workload_uid": workload["uid"], "runtime_uid": executing[0], "execution_id": executing[-1],
                    "claim": pin["claim"], "target": pin["target"],
                },
                "pod_uid": sample["pod"]["uid"], "task_id": sample["task"]["id"],
                "started_ns": sample["started_ns"], "finished_ns": sample["finished_ns"],
                "challenge": challenges[check][phase], "operation_sha256": sample["storage_operation_sha256"],
            }
            attachments[phase] = {
                "runtime_uid": executing[0], "pod_uid": sample["pod"]["uid"], "execution_id": executing[-1],
                "node": sample["pod"]["node"], "task": sample["task"],
            }
            if is_vm:
                attachments[phase]["domain"] = sample["domain"]
        _check_lifecycle(observed, attachments, check=check, controller_uid=stable)
        if seen.intersection(identities):
            raise ValueError("tenant VM and Container identities overlap")
        seen.update(identities)
        storage_check = "vm_storage" if is_vm else "container_storage"
        probes[storage_check] = phase_probes
    _replay_tenant_storage(records, identity=identity, digests=leaves, probes=probes, namespace=namespace,
                           ceph_uid=ceph_uid, ceph_fsid=ceph_fsid, pvc_uids=pvc_uids, payload_sha256=payload_sha256)
