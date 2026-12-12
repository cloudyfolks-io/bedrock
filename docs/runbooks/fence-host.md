# Fence a host

Use this runbook when a host is dead and its VMs do not start on other
hosts, when the alert `BedrockHostFencingAwaitingConfirmation` or
`BedrockHostFencingFailed` fires, or when a fenced host comes back. How
fencing works is in [Maintenance](../maintenance.md#host-fencing).

**The one rule.** Never confirm that a host is off unless you checked it.
If the host still runs, its VMs and the copies that Bedrock starts elsewhere
write the same disks, and the guest file systems break. Ceph refuses the old
host's writes after the blocklist, but its VMs keep their network addresses,
and its other workloads keep running.

## 1. Read the state

On a controller that is up:

```
kubectl get host,nodes
kubectl get host <host> -o jsonpath='{.status.fencing}{"\n"}'
kubectl get host <host> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
kubectl get events --field-selector involvedObject.name=<host> --sort-by=.lastTimestamp | tail
```

| `status.fencing.phase` | Meaning | What you do |
|---|---|---|
| (none) | The host is healthy, or its Node is not Ready while its kubelet still renews the lease (a host that joins, or a kubelet that reports NotReady itself) | nothing |
| `Suspected` | The Node is not Ready and its kubelet has not renewed the lease for 40 s; the grace period runs | wait, or fence by hand now (step 2) |
| `AwaitingConfirmation` | dead, but Bedrock does not fence it by itself; the message says why | step 2 |
| `PoweringOff` | the BMC was asked to power off; `failures` counts failed attempts | wait; after failures, step 2 |
| `Failed` | the BMC reported Off but the host kept renewing its lease: the BMC is wrong | check `spec.bmc`; step 2 when the host is off |
| `Isolating` | power-off confirmed; blocklist, taint, pod deletion run | wait; a message about Ceph means Ceph cannot be reached (check `ceph -s`) |
| `Fenced` | done; workloads run elsewhere | repair the host (step 4) |
| `Recovering` | the host is back; the blocklist and the taint are being lifted | wait |

A host that was never suspected has no `Fenced` condition. When a suspicion
ends before any fence step (the Node is Ready again), the condition is
`Fenced=False` with the reason `NotFenced`. `Cancelled` means that a fence
had gone further (`AwaitingConfirmation`, or a requested fence) and stopped
without an isolation.

## 2. Fence the host

**With a BMC** (the Host has `spec.bmc`), to fence without waiting for the
grace period, or while automatic fencing is held:

```
bedrock node fence <host>
```

The operator still refuses a power-off that could break the etcd or the Ceph
monitor quorum.

**Without a BMC, or when the BMC fails.** First make sure that the host is
off: look at its console, the PDU, the hypervisor or the BMC web page, or
unplug it. A host that you cannot check but that is cut from every network
(switch ports shut, including the storage network) also counts, as long as it
stays cut until it is restarted. Then:

```
bedrock node fence <host> --confirm-powered-off
```

The command refuses a Ready Node, asks you to type the host name, writes the
confirmation with your user name on the Host and follows the progress until
the phase is `Fenced` (`--wait 0` returns at once). A confirmation counts only
for the current outage: it must be newer than the moment the Node went
NotReady and than the last lease renewal of the host.

## 3. Check that the workloads moved

```
kubectl get node <host> -o jsonpath='{.spec.taints}{"\n"}'      # node.kubernetes.io/out-of-service
kubectl get pods -A --field-selector spec.nodeName=<host>      # only Pending pods created after the power-off
kubectl get vmi -A -o wide | grep -v <host>                     # the VMIs run on other hosts
kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph osd blocklist ls --conf=/var/lib/rook/rook-ceph/rook-ceph.config
```

The DaemonSets, and Deployments whose pods tolerate every taint such as
`ovn-central`, put new pods on the Node at once. They never ran on the
powered-off host, hold no volume and stay Pending until the host is back;
the fence does not wait for them.

VMs with `runStrategy: Always` (every Bedrock VM with `running: true`) or
`RerunOnFailure` start again on another host. KubeVirt fails the old VMI once
its pod is gone; this can take a few minutes after the fence, until the
virt-handler heartbeat of the host is stale. VMs with `Manual`, `Once` or
`Halted` stay stopped; start them by hand.

The blocklist holds every address of the host, among them the Fabric join
address (`ovn0`, `100.64.x.x`), from which the host's kernel RBD clients
reach Ceph.

## 4. Bring the host back

Repair the host and start it. When its Node is Ready with a new boot ID, the
operator lifts the Ceph blocklist, then the taint, and clears
`status.fencing`. The condition `Fenced` turns `False` with reason
`Recovered`. Pods and VMs then may run on it again.

If the host comes back **without a restart** (a network cut that healed, a
wrong confirmation), it keeps its old boot ID, and the operator keeps it
fenced (reason `SameBoot`): its old processes could still hold RBD mappings
that would write again without the blocklist. Restart the host (a power
cycle, or `sudo systemctl reboot`). Only when you know that none of its old
VMs and pods runs, release it without a restart:

```
bedrock node unfence <host>
```

A host that does not come back: remove it with
[`bedrock node remove`](remove-host.md). The removal lifts the blocklist
entries of the fence.

## 5. The BMC

```
kubectl get host <host> -o jsonpath='{.status.conditions[?(@.type=="BMCVerified")]}{"\n"}'
```

| Reason | Fix |
|---|---|
| `IdentityMatched` | nothing |
| `Unreachable` | the operator pod cannot reach the BMC, or the BMC answered with an error (401: wrong user or password); check the route from the hosts to the BMC network and the user. A fixed Secret is checked again at once; one trailing newline of the password is dropped |
| `InvalidConfig` | the Secret is missing or lacks `username`/`password`, or `ca.crt` holds no certificate |
| `UnsupportedProtocol` | the address is not `https://` or `http://` (IPMI is not supported); use the manual confirmation |
| `IdentityMismatch` | the Redfish system UUID (or its MAC addresses) is not the host's: the address points to another machine. Fix `spec.bmc` |
| `PowerOffMismatch` | the BMC reported Off while the host was Ready, or kept running after a power-off. Automatic fencing stays off until `spec.bmc` changes |

The agent reports the host UUID (`status.inventory.firmware.systemUUID`) and
its NIC MAC addresses; the check compares them with Redfish.

## 6. Turn automatic fencing off

```
kubectl patch setting fencing.automatic --type merge -p '{"spec":{"value":"false"}}'
```

Dead hosts then always wait for `bedrock node fence`.
