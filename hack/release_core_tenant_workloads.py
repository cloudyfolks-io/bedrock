"""Replay signed tenant VM and Container observations; derive storage runtime pins."""

from release_core_evidence import CORE_STAGE_CHECKS, NONCE, _attempt_identity, _checked_leaf, _checked_summary
from release_core_tenant_storage import NAME, STAGE, UID, _live_object, _runtime_pair
from release_smoke_receipt import INDEX, SHA256, _matches, _require_fields, verify_detached_signature


SCHEMA = "bedrock-core-tenant-runtime/v1"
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


def replay_tenant_workloads(summary, signature, records, *, expected_binding, expected_nonce,
                            expected_summary_sha256, keyring, allowed_signers, namespace, namespace_uid,
                            guest_uid, pins, challenges):
    """Return storage runtime pins only after signed VM and Container replay.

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
    probe. Issue each challenge only after identifying the ready runtime;
    recheck its UID and execution identity after the probe. Sign the exact
    tenant stage summary only through the protected collector.
    """
    identity = _attempt_identity(expected_binding, expected_nonce)
    if (type(signature) is not bytes or not _matches(NAME, namespace)
            or not all(_matches(UID, uid) for uid in (namespace_uid, guest_uid))):
        raise ValueError("invalid signature type or tenant workload namespace/guest pins")
    digest, leaves = _checked_summary(summary, identity=identity, stage=STAGE, checks=CORE_STAGE_CHECKS[STAGE])
    if digest != expected_summary_sha256:
        raise ValueError("tenant stage summary differs from the checked core index")
    verify_detached_signature(summary, signature, keyring=keyring, allowed_signers=allowed_signers)

    for value, label in ((records, "tenant workload leaves"), (pins, "tenant workload pins"),
                         (challenges, "tenant workload challenges")):
        _require_fields(value, CHECKS, label)
    for pair in challenges.values():
        _require_fields(pair, ("write", "read"), "workload challenge pair")
    issued = [challenge for pair in challenges.values() for challenge in pair.values()]
    if not all(_matches(NONCE, challenge) for challenge in issued) or len(set(issued + [expected_nonce])) != 5:
        raise ValueError("workload probes require four distinct fresh challenges")

    runtimes = {}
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
        _require_fields(observed, ("schema", "namespace", "namespace_uid", "guest_uid", "workload", "write", "read"), check)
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
        runtime = {}
        identities = {workload["uid"]}
        for phase in ("write", "read"):
            sample = observed[phase]
            fields = ("vm", "vmi", "domain", "boot_id") if is_vm else ("deployment", "replicaSet")
            _require_fields(sample, (*fields, "pod", "task", "exitCode", "stdout"), f"{check} {phase}")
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
            runtime[phase] = {
                "workload_uid": workload["uid"], "runtime_uid": executing[0], "execution_id": executing[-1],
                "claim": pin["claim"], "target": pin["target"],
            }
        if seen.intersection(identities):
            raise ValueError("tenant VM and Container identities overlap")
        seen.update(identities)
        storage_check = "vm_storage" if is_vm else "container_storage"
        _runtime_pair(runtime, check=storage_check)
        runtimes[storage_check] = runtime
    return runtimes
