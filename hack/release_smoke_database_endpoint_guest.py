"""Collect endpoint evidence from the approved, already seeded smoke guest."""

from contextlib import contextmanager
from contextvars import ContextVar
from datetime import datetime
from ipaddress import IPv4Address, IPv4Interface, ip_address
import json
import os
from pathlib import Path
import runpy
import signal
import stat
import subprocess
import sys
import time
from uuid import UUID as UUIDValue

from release_smoke_database_endpoint_probe import observe, syn_timestamp, wire_capture
from release_smoke_database_endpoints import (
    CONTAINER, ENGINES, IDENTITIES, NS, PLATFORM, PROJECT, SERVICES_CIDR, UUID, VIPS, WIRE_IFACE,
    database_name, epoch_ns, validate_engine_proof, validate_request,
)
from release_smoke_receipt import _matches, _unique


ADMIN = Path("/var/lib/k0s/pki/admin.conf")
API = "bedrock.cloudyfolks.io/v1alpha1"
FABRIC = ".fabric.cloudyfolks.io"
SNAT_CIDRS = ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
SETTINGS = {
    "database.vip-range": "203.0.113.128/26",
    "network.services.provider-network": "services",
    "network.services.identity-range": "203.0.115.240/29",
    "network.services.resolver": "203.0.112.10",
}
driver = runpy.run_path(str(Path(__file__).resolve().parent / "e2e/tenant/database-backup-egress-run.py"))
require = driver["require"]
BUDGET = ContextVar("budget", default=(float("inf"), lambda: None))


class Deadline(Exception):
    pass


class IdentityChanged(Exception):
    pass


class EngineUnavailable(Exception):
    pass


@contextmanager
def bounded(seconds, interrupt=None):
    prior, check = BUDGET.get()
    token = BUDGET.set((min(time.monotonic() + seconds, prior), interrupt or check))
    try:
        yield
    finally:
        BUDGET.reset(token)


def remaining(limit):
    deadline, interrupt = BUDGET.get()
    interrupt()
    seconds = min(limit, deadline - time.monotonic())
    if seconds <= 0:
        raise Deadline()
    return seconds


def command(*args, body=None, timeout=20):
    payload = json.dumps(body) if body is not None else None
    deadline = time.monotonic() + remaining(timeout)
    with subprocess.Popen(args, stdin=subprocess.DEVNULL if payload is None else subprocess.PIPE,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, errors="replace") as child:
        try:
            while True:
                wait = deadline - time.monotonic()
                if wait <= 0:
                    remaining(1)
                    raise subprocess.TimeoutExpired("endpoint command", timeout)
                try:
                    out, err = child.communicate(payload, timeout=remaining(min(wait, 0.25)))
                except subprocess.TimeoutExpired:
                    payload = None
                    continue
                remaining(1)
                return subprocess.CompletedProcess(args, child.returncode, out, err)
        except BaseException:
            if child.poll() is None:
                child.kill()
            raise


def invoke(*args, body=None, timeout=20):
    result = command(*args, body=body, timeout=timeout)
    require(result.returncode == 0)
    return result.stdout.strip()


def poll(seconds, check, *, interval=3):
    with bounded(seconds):
        while True:
            value = check()
            pause = remaining(interval)
            if value:
                return value
            time.sleep(pause)


def kube(*args):
    return driver["kube"](*args)


def get(kind, name, namespace=None, *, optional=False):
    scope = ["-n", namespace] if namespace else []
    raw = kube(*scope, "get", kind, name, "-o", "json", *(["--ignore-not-found"] if optional else []))
    return json.loads(raw) if raw else None


def guard(request):
    """Refuse a remote API endpoint before making any API call."""
    require(os.geteuid() == 0 and os.environ.get("KUBECONFIG") == str(ADMIN)
            and invoke("hostname", "-s") == request["guest"] and ADMIN.resolve(strict=True) == ADMIN)
    info = ADMIN.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == 0 and stat.S_IMODE(info.st_mode) in (0o400, 0o600))
    view = json.loads(kube("config", "view", "--minify", "-o", "json"))
    cluster, = view["clusters"]
    user, = view["users"]
    options, auth = cluster["cluster"], user["user"]
    require(set(options) == {"server", "certificate-authority-data"} and options["certificate-authority-data"]
            and set(auth) == {"client-certificate-data", "client-key-data"} and all(auth.values()))
    links = json.loads(invoke("ip", "-j", "-4", "addr", "show"))
    local = {IPv4Address(addr["local"]) for link in links for addr in link.get("addr_info", ())}
    server = options["server"]
    if server == "https://localhost:6443":
        addresses = {ip_address(line.split()[0]) for line in invoke("getent", "ahosts", "localhost").splitlines()}
        require(addresses and all(address.is_loopback for address in addresses))
    else:
        require(server in {f"https://{address}:6443" for address in local})
    node, = json.loads(kube("get", "nodes", "-o", "json"))["items"]
    node_ip, = [IPv4Address(addr["address"]) for addr in node["status"]["addresses"] if addr["type"] == "InternalIP"]
    name = node["metadata"]["name"]
    require(node_ip in local and not node_ip.is_loopback and (name == request["guest"] or (
        name.startswith(request["guest"] + ".") and name == invoke("hostname", "-f"))))
    require(get("namespace", "kube-system")["metadata"]["uid"] == request["cluster_uid"]
            and get("setting", "platform.host")["spec"]["value"] == "e2e.bedrock.test"
            and get("cluster", "cluster")["status"]["version"] == request["version"])
    image = f"ghcr.io/cloudyfolks-io/bedrock:{request['version']}@{request['bedrock_index']}"
    require(get("release", request["version"])["spec"]["image"] == image)
    return node_ip


def services_identity():
    network = get("networks.bedrock.cloudyfolks.io", "acme")
    status = network["status"]
    identity = IPv4Address(status["servicesIdentity"])
    require(network["spec"]["enableExternal"] is True and status["vpc"] == "acme" and identity in IDENTITIES
            and any((c["type"], c["status"], c["reason"]) == ("ExternalReady", "True", "Connected")
                    for c in status["conditions"]))
    return identity


def fixture(node_ip):
    driver["prerequisite"]()
    for name, value in SETTINGS.items():
        require(get("setting", name)["status"]["applied"] == value)
    links = json.loads(invoke("ip", "-j", "-4", "addr", "show", "dev", WIRE_IFACE))
    link, = links
    require(link["ifname"] == WIRE_IFACE and "UP" in link["flags"]
            and {(addr["local"], addr["prefixlen"]) for addr in link["addr_info"]} == {("203.0.115.254", 22)})
    identity = str(services_identity())
    vpc = get("vpcs" + FABRIC, "acme")
    for state in ("spec", "status"):
        require(vpc[state]["enableExternal"] is True
                and sorted(vpc[state]["extraExternalSubnets"]) == ["provider-public", "provider-services"])
    eip = get("ovn-eips" + FABRIC, "acme-services-snat")
    require(eip["status"]["ready"] is True and eip["spec"]["type"] == "nat"
            and eip["spec"]["externalSubnet"] == "provider-services"
            and eip["spec"]["v4Ip"] == eip["status"]["v4Ip"] == identity)
    subnet = get("subnets" + FABRIC, "provider-services")
    require(subnet["spec"]["cidrBlock"] == str(SERVICES_CIDR) and subnet["spec"]["vlan"] == "services"
            and "203.0.115.240..203.0.115.254" in subnet["spec"]["excludeIps"])

    def nb(columns, *args):
        raw = kube("-n", "kube-system", "exec", "deployment/ovn-central", "-c", "ovn-central", "--",
                   "ovn-nbctl", "--timeout=8", f"--db=ssl:{node_ip}:6641", "-p", "/var/run/tls/key",
                   "-c", "/var/run/tls/cert", "-C", "/var/run/tls/cacert", "--format=json",
                   "--columns=" + ",".join(columns), *args)
        table = json.loads(raw)
        require(sorted(table["headings"]) == sorted(columns))
        return [dict(zip(table["headings"], map(driver["ovs_atom"], row), strict=True)) for row in table["data"]]

    lrp_name = "acme-provider-services"
    lrp = get("ovn-eips" + FABRIC, lrp_name)
    require(lrp["spec"]["externalSubnet"] == "provider-services" and lrp["spec"]["type"] == "lrp"
            and lrp["status"]["ready"] is True)
    router, = nb(("ports", "nat"), "list", "Logical_Router", "acme")
    port, = nb(("_uuid", "networks"), "list", "Logical_Router_Port", lrp_name)
    ovs_set = driver["ovs_set"]
    addresses = [IPv4Interface(addr) for addr in ovs_set(port["networks"])]
    require(port["_uuid"] in ovs_set(router["ports"]) and any(
        str(addr.ip) == lrp["status"]["v4Ip"] and addr.network == SERVICES_CIDR for addr in addresses))
    rows = nb(("_uuid", "type", "logical_ip", "gateway_port"), "find", "NAT", "external_ip=" + identity)
    snat = [r for r in rows if r["type"] == "snat" and r["_uuid"] in ovs_set(router["nat"])]
    require(sorted(r["logical_ip"] for r in snat) == sorted(SNAT_CIDRS)
            and all(r["gateway_port"] in ([], port["_uuid"]) for r in snat))


def created_for_attempt(obj, request):
    created = epoch_ns(datetime.fromisoformat(obj["metadata"]["creationTimestamp"].replace("Z", "+00:00")))
    # Kubernetes creation timestamps have second precision.
    return request["opened_ns"] // NS * NS <= created <= time.time_ns()


def controller(obj, api, kind):
    owner, = [row for row in obj["metadata"].get("ownerReferences", []) if row.get("controller") is True]
    if ((owner["apiVersion"], owner["kind"]) != (api, kind)
            or not _matches(UUID, owner["uid"]) or not owner["name"]):
        raise IdentityChanged()
    return owner["name"], owner["uid"]


def endpoint_selector(uid):
    return f"app.kubernetes.io/instance=db-{uid},app.kubernetes.io/component=endpoint"


def endpoint_stamp(request, name, uid, port):
    instance = "db-" + uid
    service = get("service", instance + "-vip", PLATFORM)
    md, spec = service["metadata"], service["spec"]
    annotations = md["annotations"]
    vip = IPv4Address(annotations["kube-vip.io/loadbalancerIPs"])
    require(md["namespace"] == PLATFORM and _matches(UUID, md["uid"]) and created_for_attempt(service, request)
            and not md.get("deletionTimestamp") and annotations["bedrock.cloudyfolks.io/owner-uid"] == uid
            and annotations["kube-vip.io/serviceInterface"] == WIRE_IFACE and vip in VIPS
            and spec["type"] == "LoadBalancer" and spec["externalTrafficPolicy"] == "Local"
            and spec["selector"] == {"app.kubernetes.io/instance": instance, "app.kubernetes.io/component": "gate"})
    listener, = spec["ports"]
    require((listener["protocol"], listener["port"], listener["targetPort"]) == ("TCP", port, port))
    endpoint_pods = json.loads(kube("-n", PROJECT, "get", "pods", "-l", endpoint_selector(uid), "-o", "json"))["items"]
    pod, = [row for row in endpoint_pods if not row["metadata"].get("deletionTimestamp")]
    pod_md, pod_spec, state = pod["metadata"], pod["spec"], pod["status"]
    require(pod_md["namespace"] == PROJECT and _matches(UUID, pod_md["uid"]) and created_for_attempt(pod, request)
            and pod_md["labels"]["bedrock.cloudyfolks.io/name"] == name
            and pod_md["annotations"]["v1.multus-cni.io/default-network"] == PROJECT + "/default"
            and pod_spec["runtimeClassName"] == "kata" and not pod_spec.get("hostNetwork")
            and state["phase"] == "Running" and driver["conditions"](pod, "Ready"))
    rs_name, rs_uid = controller(pod, "apps/v1", "ReplicaSet")
    rs = get("replicasets.apps", rs_name, PROJECT)
    deploy_name, deploy_uid = controller(rs, "apps/v1", "Deployment")
    deploy = get("deployments.apps", deploy_name, PROJECT)
    if (rs["metadata"]["uid"] != rs_uid or deploy["metadata"]["uid"] != deploy_uid
            or deploy_name != name + "-endpoint" or controller(deploy, API, "Database") != (name, uid)
            or any(obj["metadata"].get("deletionTimestamp") or not created_for_attempt(obj, request)
                   for obj in (rs, deploy))):
        raise IdentityChanged()
    container, = pod_spec["containers"]
    running, = state["containerStatuses"]
    require(container["name"] == running["name"] == "haproxy"
            and container["command"] == ["haproxy", "-f", "/certs/haproxy.cfg"] and not container.get("args")
            and running["ready"] is True and isinstance(running["state"].get("running"), dict)
            and _matches(CONTAINER, running["containerID"]))
    identity = {"database_uid": uid, "pod_uid": pod_md["uid"], "container_id": running["containerID"]}
    return (identity, pod_md["name"], rs_uid, deploy_uid, md["uid"], vip, services_identity())


def sample(request, name, uid, port):
    before = endpoint_stamp(request, name, uid, port)
    identity, pod, *_, vip, snat = before
    with wire_capture() as wire:
        opened = time.time_ns(), time.monotonic_ns()
        status = observe(command, PROJECT, pod, vip, port, uid)
        closed = time.time_ns(), time.monotonic_ns()
        if status != "healthy":
            return None, status
        timestamp = syn_timestamp(wire, snat, vip, port, opened, closed)
    if timestamp is None:
        return None, "translated-syn-missing"
    after = endpoint_stamp(request, name, uid, port)
    if before != after:
        raise IdentityChanged()
    return {
        "before": identity, "after": after[0], "opened_ns": opened[0], "closed_ns": closed[0],
        "elapsed_ns": closed[1] - opened[1], "healthz": 200, "readyz": 200, "gate_tcp": "active-connected",
        "backend": "readyz-and-verified-mtls-config",
        "syn": {"interface": WIRE_IFACE, "source": str(snat), "destination": str(vip), "port": port,
                "basis": "kernel-so-timestampns", "timestamp_ns": timestamp},
    }, "healthy"


def cleanup_owned(request, lifecycle, ref):
    guard(request)
    lifecycle.delete(ref)

    def absent():
        return (ref.get() is None and get("deployments.apps", ref.name + "-endpoint", PROJECT, optional=True) is None
                and get("service", f"db-{ref.uid}-vip", PLATFORM, optional=True) is None
                and not json.loads(kube("-n", PROJECT, "get", "pods", "-l", endpoint_selector(ref.uid),
                                        "-o", "json"))["items"])
    require(_matches(UUID, ref.uid))
    poll(60, absent)
    guard(request)
    return {"database_uid": ref.uid, "database_absent": True, "endpoint_absent": True,
            "gate_absent": True, "confirmed_ns": time.time_ns()}


def qualify(request, emit):
    lifecycle = driver["Run"]()
    lifecycle.marker = str(UUIDValue(hex=request["nonce"]))
    cancelled = False

    def cancel(_signum, _frame):
        nonlocal cancelled
        cancelled = True

    def check():
        if cancelled or not request["opened_ns"] <= time.time_ns() < request["deadline_ns"]:
            raise Deadline()

    handlers = {sig: signal.signal(sig, cancel) for sig in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM)}
    try:
        with bounded(120, check):
            fixture(guard(request))
        all_passed = True
        safe_to_continue = True
        for engine, (_, port, version) in ENGINES.items():
            name = database_name(request, engine)
            terminal = {"request": request, "engine": engine, "database": name}
            if not safe_to_continue:
                emit({**terminal, "outcome": "unreached"})
                continue
            ref = driver["root_ref"](name)
            manifest = lifecycle.owned(ref.manifest({"engine": engine, "version": version, "class": "e2e-small",
                                                      "subnetRef": "default", "storageGi": 5, "backup": {"enabled": False}}))

            def ready():
                try:
                    root = ref.get()
                except driver["OP_ERRORS"]:
                    return False
                if root is None:
                    raise IdentityChanged()
                try:
                    lifecycle.validate(ref, root, manifest)
                    require(created_for_attempt(root, request) and not root["metadata"].get("deletionTimestamp"))
                except driver["OP_ERRORS"]:
                    raise IdentityChanged() from None
                status = root.get("status", {})
                if status.get("phase") == "Failed":
                    raise EngineUnavailable()
                return (status.get("phase") == "Ready" and status.get("instances") == 1
                        and status.get("applied", {}).get("instances") == 1)

            measurement = "not-run"

            def attempt():
                nonlocal measurement
                try:
                    result, measurement = sample(request, name, ref.uid, port)
                except driver["OP_ERRORS"]:
                    measurement = "endpoint-read-or-capture-error"
                    return None
                if result and ready():
                    guard(request)
                    remaining(1)
                    result["accepted_ns"] = time.time_ns()
                    if not result["closed_ns"] <= result["accepted_ns"] < request["deadline_ns"]:
                        raise Deadline()
                    return result
                return None

            result = cleanup = None
            phase = "admission"
            try:
                with bounded(120, check):
                    guard(request)
                    if ref.get() is not None:
                        raise IdentityChanged()
                    phase = "provision"
                    lifecycle.dry_run(ref, manifest)
                    lifecycle.create(ref, manifest)
                phase = "readiness"
                with bounded(1800, check):
                    poll(1800, ready)
                phase = "measurement"
                with bounded(600, check):
                    result = poll(600, attempt)
            except IdentityChanged:
                phase = "ownership"
                safe_to_continue = False
            except (Deadline, EngineUnavailable):
                safe_to_continue = not cancelled and phase in ("readiness", "measurement")
            except Exception:
                safe_to_continue = False
            finally:
                if ref in lifecycle.pending:
                    try:
                        # Cleanup remains owed after a signal or an expired approval.
                        with bounded(480):
                            cleanup = cleanup_owned(request, lifecycle, ref)
                    except Exception:
                        safe_to_continue = False
            if result and cleanup and not cancelled:
                proof = {**terminal, "outcome": "pass", "sample": result, "cleanup": cleanup}
                try:
                    validate_engine_proof(proof, request, engine)
                except ValueError:
                    phase = "terminal"
                    safe_to_continue = False
                else:
                    emit(proof)
                    continue
            all_passed = False
            safe_to_continue &= not cancelled
            emit({**terminal, "outcome": "fail", "phase": phase, "measurement": measurement,
                  "cleanup": "confirmed-absent" if cleanup else "unconfirmed"})
        return 0 if all_passed and not cancelled else 1
    finally:
        for sig, handler in handlers.items():
            signal.signal(sig, handler)


def main():
    try:
        if len(sys.argv) != 2 or not 0 < len(sys.argv[1]) <= 4096 or sys.platform != "linux":
            return 1
        request = json.loads(sys.argv[1], object_pairs_hook=_unique)
        validate_request(request)
        os.environ.clear()
        os.environ.update(PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
                          LC_ALL="C", HOME="/root", KUBECONFIG=str(ADMIN))
        os.umask(0o077)
        driver["kube"].__globals__.update(invoke=invoke, poll=poll)
        return qualify(request, lambda record: print(json.dumps(record, separators=(",", ":")), flush=True))
    except Exception:
        # API errors and command payloads can contain sensitive values.
        print("Database endpoint collector failed.", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
