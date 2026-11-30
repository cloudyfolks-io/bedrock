# database_endpoint_wire ENDPOINT_NS ENDPOINT_POD GATE_NS GATE_POD DATABASE_UID VIP PORT -- COMMAND [ARG...]
# Single-node Linux diagnostic for acme-web and bedrock-dbaas. Pass one bounded, non-interactive probe.
# Setup failure exits 125. Propagate probe failure; a successful probe with incomplete evidence exits 124.
database_endpoint_wire() (
  exec python3 - "$@" <<'PY'
import fcntl
import ipaddress
import json
import os
import re
import selectors
import signal
import socket
import subprocess
import sys
import time
from typing import NamedTuple


class Incomplete(Exception):
    pass


stop_signal = 0


def request_stop(signum, _):
    global stop_signal
    stop_signal = stop_signal or signum


def require(condition, reason):
    if not condition:
        raise Incomplete(reason)


def read(*argv, pass_fds=()):
    require(not stop_signal, "interrupted")
    return subprocess.check_output(
        argv, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL, text=True,
        timeout=5, pass_fds=pass_fds,
    ).strip()


def kube(*argv):
    return read("kubectl", "--request-timeout=4s", *argv)


def uid(value):
    return re.fullmatch(r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", value or "")


def pod_identity(namespace, name, component, runtime, instance, node):
    pod = json.loads(kube("-n", namespace, "get", "pod", name, "-o", "json"))
    metadata, spec, status = (pod[field] for field in ("metadata", "spec", "status"))
    labels = metadata["labels"]
    reason = f"{component} pod identity"
    require(
        metadata["namespace"] == namespace and metadata["name"] == name
        and uid(metadata["uid"]) and metadata.get("deletionTimestamp") is None
        and labels.get("app.kubernetes.io/instance") == instance
        and labels.get("app.kubernetes.io/component") == component
        and spec["nodeName"] == node and not spec.get("hostNetwork")
        and spec.get("runtimeClassName") == runtime and status["phase"] == "Running",
        reason,
    )
    containers = [c for c in status["containerStatuses"] if c["name"] == "haproxy"]
    require(len(containers) == 1 and isinstance(containers[0]["state"].get("running"), dict), reason)
    container_id = containers[0]["containerID"]
    require(re.fullmatch(r"containerd://[0-9a-f]{64}", container_id), reason)
    return metadata["uid"], str(ipaddress.IPv4Address(status["podIP"])), container_id.split("://")[1]


def endpoint_sandbox_identity(container_id, pod_uid, namespace, name, fabric_path):
    # k0s v1.36.3+k0s.1 embeds containerd 2.3.3. CRI sets SandboxID via WithSandbox;
    # the default podsandbox controller writes its CNI namespace into the sandbox OCI spec.
    ctr = ("k0s", "ctr", "--namespace", "k8s.io", "containers", "info")
    container = json.loads(read(*ctr, container_id))
    sandbox_id = container.get("SandboxID")
    require(container["ID"] == container_id and re.fullmatch(r"[0-9a-f]{64}", sandbox_id or ""),
            "endpoint CRI sandbox ID")
    sandbox = json.loads(read(*ctr, sandbox_id))
    labels = {
        "io.kubernetes.pod.uid": pod_uid,
        "io.kubernetes.pod.namespace": namespace,
        "io.kubernetes.pod.name": name,
    }
    require(
        sandbox["ID"] == sandbox_id
        and sandbox["Runtime"]["Name"] == "io.containerd.kata-qemu.v2"
        and sandbox["Labels"].get("io.cri-containerd.kind") == "sandbox"
        and all(sandbox["Labels"].get(key) == value for key, value in labels.items()),
        "endpoint Kata sandbox identity",
    )
    paths = [ns.get("path") for ns in sandbox["Spec"]["linux"]["namespaces"] if ns["type"] == "network"]
    require(len(paths) == 1 and os.path.isabs(paths[0] or "") and os.path.isabs(fabric_path),
            "endpoint sandbox network namespace path")
    try:
        with open(paths[0], "rb") as netns:
            # NS_GET_NSTYPE == CLONE_NEWNET also rejects an unmounted CNI placeholder.
            require(fcntl.ioctl(netns, 0xb703) == 0x40000000, "endpoint sandbox network namespace type")
            stat = os.fstat(netns.fileno())
            # Both lookups follow aliases such as /var/run and /run.
            require(os.path.samestat(stat, os.stat(fabric_path)), "endpoint OVS network namespace identity")
    except OSError as error:
        raise Incomplete("endpoint network namespace unavailable") from error
    return sandbox_id, stat.st_dev, stat.st_ino


def snapshot(endpoint_ns, endpoint_name, gate_ns, gate_name, instance, vip, port, node):
    endpoint = pod_identity(endpoint_ns, endpoint_name, "endpoint", "kata", instance, node)
    gate = pod_identity(gate_ns, gate_name, "gate", None, instance, node)
    route = kube("-n", endpoint_ns, "exec", endpoint_name, "-c", "haproxy", "--",
                 "ip", "-4", "route", "get", vip)
    require(re.findall(r"(?:^|\s)dev\s+(\S+)", route) == ["eth0"]
            and re.findall(r"(?:^|\s)src\s+(\S+)", route) == [endpoint[1]], "endpoint source route")
    service = f"{instance}-vip"
    service_json = json.loads(kube("-n", gate_ns, "get", "service", service, "-o", "json"))
    metadata = service_json["metadata"]
    service_uid = metadata["uid"]
    require(
        uid(service_uid) and metadata.get("deletionTimestamp") is None
        and metadata["annotations"]["kube-vip.io/loadbalancerIPs"] == vip,
        "gate VIP identity",
    )
    slices = json.loads(kube("-n", gate_ns, "get", "endpointslices",
                            "-l", f"kubernetes.io/service-name={service}", "-o", "json"))
    ready = [(s, e) for s in slices["items"] if s["addressType"] == "IPv4"
             for e in s["endpoints"] if e["conditions"].get("ready") is True]
    require(len(ready) == 1, "unique ready gate EndpointSlice target")
    endpoint_slice, target = ready[0]
    slice_metadata = endpoint_slice["metadata"]
    ref = target["targetRef"]
    require(
        uid(slice_metadata["uid"]) and slice_metadata.get("deletionTimestamp") is None
        and slice_metadata["labels"]["kubernetes.io/service-name"] == service
        and any(owner["kind"] == "Service" and owner["name"] == service
                and owner["uid"] == service_uid for owner in slice_metadata["ownerReferences"])
        and any(p["protocol"] == "TCP" and p["port"] == port for p in endpoint_slice["ports"])
        and ref["kind"] == "Pod" and ref["namespace"] == gate_ns and ref["name"] == gate_name
        and ref["uid"] == gate[0] and target["addresses"] == [gate[1]]
        and target["conditions"].get("terminating") is not True,
        "gate EndpointSlice target identity",
    )

    # The hosted runner has the OVS socket; Fabric supplies the client in its existing pod.
    ovs_pods = json.loads(kube("-n", "kube-system", "get", "pods",
                              "-l", "app.kubernetes.io/name=kube-ovn-ovs",
                              "--field-selector", f"spec.nodeName={node}", "-o", "json"))
    ovs_names = [p["metadata"]["name"] for p in ovs_pods["items"]
                 if p["spec"]["nodeName"] == node and p["metadata"].get("deletionTimestamp") is None
                 and p["status"]["phase"] == "Running"]
    require(len(ovs_names) == 1 and re.fullmatch(r"[a-z0-9][a-z0-9-]*", ovs_names[0]), "local Fabric OVS pod")
    ovs = ("-n", "kube-system", "exec", ovs_names[0], "-c", "openvswitch", "--", "ovs-vsctl", "--timeout=3")
    lsp = f"{endpoint_name}.acme-web.default.acme-web.fabric"
    row = kube(*ovs, "--format=csv", "--data=bare", "--no-headings",
               "--columns=_uuid,name,ofport,ifindex", "find", "Interface", f"external_ids:iface-id={lsp}")
    require("\n" not in row and row.count(",") == 3, "unique endpoint OVS interface")
    interface_uid, interface, ofport, ifindex = row.split(",")
    link = rf"^{ifindex}: {re.escape(interface)}(?:@[^ :]+)?: "
    require(
        uid(interface_uid) and re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}", interface)
        and re.fullmatch(r"[1-9][0-9]*", ofport) and re.fullmatch(r"[1-9][0-9]*", ifindex)
        and kube(*ovs, "port-to-br", interface) == "br-int"
        and kube(*ovs, "get", "Interface", interface_uid, "external_ids:ip").strip('"') == endpoint[1]
        and re.match(link, read("ip", "-o", "link", "show", "dev", interface)),
        "endpoint OVS interface identity",
    )
    fabric_netns = kube(*ovs, "get", "Interface", interface_uid, "external_ids:pod_netns").strip('"')
    endpoint_netns = endpoint_sandbox_identity(endpoint[2], endpoint[0], endpoint_ns, endpoint_name, fabric_netns)

    tasks = read("k0s", "ctr", "--namespace", "k8s.io", "tasks", "ls")
    rows = [r.split() for r in tasks.splitlines() if r.split() and r.split()[0] == gate[2]]
    require(len(rows) == 1 and len(rows[0]) == 3 and rows[0][2] == "RUNNING"
            and re.fullmatch(r"[1-9][0-9]*", rows[0][1]), "unique running gate task")
    pid = rows[0][1]
    # Pin the namespace so PID reuse cannot redirect tcpdump to another pod.
    netns = open(f"/proc/{pid}/ns/net", "rb")
    try:
        fd = netns.fileno()
        addr = read("nsenter", f"--net=/proc/self/fd/{fd}", "--", "ip", "-4", "-o", "addr", "show", "dev", "eth0",
                    pass_fds=(fd,))
        eth = re.fullmatch(r"([1-9][0-9]*): eth0(?:@[^ ]+)? +inet ([0-9.]+)/[0-9]+ [^\r\n]+", addr)
        require(eth and eth[2] == gate[1], "gate eth0 identity")
        ns_stat = os.fstat(fd)
        identity = (endpoint, endpoint_netns, gate, service_uid, slice_metadata["uid"], row, pid,
                    ns_stat.st_dev, ns_stat.st_ino, eth[1])
        return identity, netns, interface, endpoint[1], gate[1]
    except BaseException:
        netns.close()
        raise


class Header(NamedTuple):
    stamp: str
    src: str
    sport: int
    dst: str
    dport: int
    flags: str
    seq: str | None
    ack: str | None
    length: int

    def text(self):
        return (f"{self.stamp} {self.src}.{self.sport} > {self.dst}.{self.dport} "
                f"flags={self.flags} seq={self.seq or '-'} ack={self.ack or '-'} length={self.length}")


def headers(output, near, far, port):
    address = r"([0-9]{1,3}(?:\.[0-9]{1,3}){3})\.([0-9]{1,5})"
    pattern = re.compile(
        rf"([0-9]{{1,12}}\.[0-9]{{6}}) IP {address} > {address}: "
        r"Flags \[([FSRP.UEW]+|none)\](?:, seq ([0-9]{1,10})(?::([0-9]{1,10}))?)?"
        r"(?:, ack ([0-9]{1,10}))?, win [0-9]{1,5}"
    )
    for line in output.decode("ascii", errors="replace").splitlines():
        match = pattern.match(line)
        if not match:
            continue
        stamp, src, sport, dst, dport, flags, seq, end, ack = match.groups()
        inbound = dst == near and int(dport) == port and (far is None or src == far)
        outbound = src == near and int(sport) == port and (far is None or dst == far)
        if inbound or outbound:
            # tcpdump prints a seq range for data before truncated TCP options.
            length = (int(end) - int(seq)) % (1 << 32) if end else 0
            yield Header(stamp, src, int(sport), dst, int(dport), flags, seq, ack, length)


def sql_probe_flow(endpoint, gate, endpoint_ip, vip, gate_ip, port):
    # The only active wire probe uses a reserved source port in the fixture's network namespace.
    syns = {row.seq for row in endpoint if row.src == endpoint_ip and row.sport == 21080
            and row.dst == vip and row.dport == port and "S" in row.flags and "." not in row.flags}
    require(len(syns) == 1 and None not in syns, "missing or ambiguous SQL probe SYN")
    sequence = syns.pop()
    peers = {(row.src, row.sport) for row in gate if row.dst == gate_ip and row.dport == port
             and "S" in row.flags and "." not in row.flags and row.seq == sequence}
    require(len(peers) <= 1, "ambiguous SQL probe translation")
    if not peers:
        require(not any(row.src == vip and row.sport == port and row.dst == endpoint_ip
                        and row.dport == 21080 and "S" in row.flags and "." in row.flags
                        for row in endpoint), "SQL probe SYN-ACK without a matching gate SYN")
        return f"wire_sql_probe=endpoint-syn-only syn_seq={sequence}"
    peer_ip, peer_port = peers.pop()
    expected_ack = str((int(sequence) + 1) % (1 << 32))
    replies = {
        (row.seq, row.ack)
        for rows, local_ip, remote_ip, remote_port in (
            (endpoint, vip, endpoint_ip, 21080), (gate, gate_ip, peer_ip, peer_port),
        )
        for row in rows if row.src == local_ip and row.sport == port
        and row.dst == remote_ip and row.dport == remote_port and "S" in row.flags and "." in row.flags
    }
    require(len(replies) <= 1 and all(seq and ack == expected_ack for seq, ack in replies),
            "ambiguous SQL probe SYN-ACK")
    return f"wire_sql_probe=matched-syn syn_seq={sequence} gate_peer={peer_ip}.{peer_port}"


def observe(specs, command, probe):
    observers = []
    capture_env = dict(os.environ, LC_ALL="C")
    with selectors.DefaultSelector() as reader:
        def pump(deadline):
            require(not stop_signal, "interrupted")
            remaining = deadline - time.monotonic()
            require(remaining > 0, "observer deadline")
            for key, _ in reader.select(min(remaining, 0.05)):
                data = os.read(key.fd, 4096)
                key.data.extend(data)
                require(len(key.data) <= 32768, "observer output limit")
                if not data:
                    reader.unregister(key.fileobj)

        def running():
            require(not stop_signal, "interrupted")
            require(all(p.poll() is None for p, _, _, _ in observers), "observer stopped early")

        try:
            for interface, packet_filter, fd in specs:
                argv = ["tcpdump", "-p", "-nn", "-tt", "-S", "-s54", "-y", "EN10MB",
                        "--immediate-mode", "-l", "-c", "80", "-i", interface, packet_filter]
                if fd is not None:
                    argv[:0] = ["nsenter", f"--net=/proc/self/fd/{fd}", "--"]
                child = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                         pass_fds=() if fd is None else (fd,), start_new_session=True, env=capture_env)
                out, err = bytearray(), bytearray()
                observers.append((child, interface, out, err))
                reader.register(child.stdout, selectors.EVENT_READ, out)
                reader.register(child.stderr, selectors.EVENT_READ, err)

            startup = time.monotonic() + 4
            while not all(re.search(rb"(?m)^(?:tcpdump: )?listening on " + re.escape(interface.encode())
                                    + rb", link-type EN10MB \([^\n]+\), snapshot length 54 bytes\n", err)
                          for _, interface, _, err in observers):
                running()
                pump(startup)
            running()
            deadline = time.monotonic() + 25
            probe.append(subprocess.Popen(command, stdin=subprocess.DEVNULL))
            while probe[0].poll() is None:
                running()
                pump(deadline)
            running()
            for child, _, _, _ in observers:
                child.terminate()
            shutdown = time.monotonic() + 1
            while reader.get_map():
                pump(shutdown)
            captures = []
            for child, _, out, err in observers:
                count = re.search(rb"(?m)^([0-9]{1,2}) packets? captured$", err)
                received = re.search(rb"(?m)^([0-9]{1,2}) packets? received by filter$", err)
                require(child.wait(timeout=1) == 0
                        and count and int(count[1]) < 80
                        and received and received[1] == count[1]
                        and re.search(rb"(?m)^0 packets dropped by kernel$", err)
                        and not re.search(rb"(?m)^[1-9][0-9]* packets? dropped", err),
                        "observer did not finish cleanly")
                captures.append((out, int(count[1])))
            return captures
        finally:
            for child, _, _, _ in observers:
                if child.poll() is None:
                    child.kill()
                child.wait()
                child.stdout.close()
                child.stderr.close()


def main(args):
    probe = []
    complete = False
    for signum in (signal.SIGHUP, signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, request_stop)
    try:
        require(len(args) >= 9 and args[7] == "--", "invalid arguments")
        endpoint_ns, endpoint_name, gate_ns, gate_name, db_uid, vip, port = args[:7]
        require(endpoint_ns == "acme-web" and gate_ns == "bedrock-dbaas" and uid(db_uid)
                and all(re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", name) for name in (endpoint_name, gate_name))
                and re.fullmatch(r"[1-9][0-9]{0,4}", port) and int(port) <= 65535, "invalid fixture arguments")
        vip, port = str(ipaddress.IPv4Address(vip)), int(port)
        identity_args = (endpoint_ns, endpoint_name, gate_ns, gate_name, f"db-{db_uid}", vip, port,
                         socket.gethostname().lower())
        before, netns, interface, endpoint_ip, gate_ip = snapshot(*identity_args)
        # A 54-byte Ethernet/IPv4 snapshot ends at or before the end of the base TCP header.
        tcp = "ip and tcp and ip[0] & 0x0f >= 5 and ip[6:2] & 0x3fff = 0 and tcp[12] & 0xf0 >= 0x50"
        endpoint_filter = (f"{tcp} and ((src host {endpoint_ip} and dst host {vip} and dst port {port}) or "
                           f"(src host {vip} and src port {port} and dst host {endpoint_ip}))")
        # The observed gate tuple may be translated; only constrain its local address and listener.
        gate_filter = (f"{tcp} and ((dst host {gate_ip} and dst port {port}) or "
                       f"(src host {gate_ip} and src port {port}))")
        with netns:
            endpoint_out, gate_out = observe([(interface, endpoint_filter, None),
                                              ("eth0", gate_filter, netns.fileno())], args[8:], probe)
            after, after_netns, *_ = snapshot(*identity_args)
            with after_netns:
                require(before == after, "capture identity changed")
        report = []
        decoded = []
        for label, (output, count), near, far in (
            ("endpoint_vip", endpoint_out, vip, endpoint_ip),
            ("gate_pod", gate_out, gate_ip, None),
        ):
            matches = list(headers(output, near, far, port))
            require(len(matches) == count, "observer header count mismatch")
            decoded.append(matches)
            report.append(f"wire_plane={label} matching_headers={count}")
            report.extend(f"wire_plane={label} {header.text()}" for header in matches)
        require(not stop_signal, "interrupted")
        report.insert(0, sql_probe_flow(*decoded, endpoint_ip, vip, gate_ip, port))
        print("\n".join(report))
        complete = True
    except Incomplete as error:
        print(f"wire_observation=incomplete reason={error}", file=sys.stderr)
    except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError):
        print("wire_observation=incomplete reason=identity or observer unavailable", file=sys.stderr)
    if probe:
        status = probe[0].wait()
        if status:
            return 128 - status if status < 0 else status
        if not stop_signal:
            return 0 if complete else 124
    return 128 + stop_signal if stop_signal else 125


sys.exit(main(sys.argv[1:]))
PY
)
