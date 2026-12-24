# Maintenance

This page describes the work that Bedrock does on the control-plane hosts by
itself and the runbooks for work that an admin does by hand.

## Etcd defragmentation

Etcd keeps freed pages in its database file. The file grows, but the data
does not. A file near the quota of 2 GiB makes etcd refuse writes. A large
file also slows the leader election and the Helm installs.

The agent on each control-plane host defragments the local etcd member. The
rules are:

- The run is weekly, on Sunday, in UTC.
- The start time is 03:00 plus 15 minutes times the controller index modulo 4.
  The controller index is the position of the host name in the sorted list of
  the control-plane hosts. The first host runs at 03:00, the second at 03:15,
  the third at 03:30, the fourth at 03:45, the fifth at 03:00 again. The members
  never defragment together when the cluster has up to four controllers. A
  cluster with more than four controllers has members with the same slot.
- Each run handles one member. The agent defragments only the member on its own
  host, through `https://127.0.0.1:2379`. It uses the files
  `apiserver-etcd-client.crt`, `apiserver-etcd-client.key` and `etcd/ca.crt`
  under `/var/lib/k0s/pki`.
- The agent runs only inside the slot of its own member, in the current week.
  The slot lasts 15 minutes. A missed slot does not run later. It waits for the
  next week. A change of the clock never gives a run outside the slot.
- The agent checks that the member is healthy before the defragmentation. When
  the member is not healthy, the agent writes the error to the journal and skips
  this week. It does not try again in the same slot. The agent checks the
  health again after the defragmentation and reports an error when the member
  is not healthy.
- The agent skips the run when the database file is less than 268435456 bytes
  (256 MiB) larger than the data in it.
- The agent saves the start of the last slot it handled in
  `/var/lib/bedrock/etcd-defrag`. A run, a skip and a failed health check all
  count as handled.
- On a control plane with one member, the defragmentation blocks the API for
  its duration, because no other member serves requests. Plan the Sunday slot
  for a quiet time.

The agent writes `etcd member defragmented` to the journal of `bedrock-agent`
after a defragmentation. Find the line on a controller:

```
sudo journalctl -u bedrock-agent --since "7 days ago" | grep defrag
```

Child clusters have their own defragmentation in k0smotron. Bedrock does not
change it.

### The alert EtcdDatabaseNearQuota

The PrometheusRule `bedrock-etcd` in the namespace `monitoring` holds the alert
`EtcdDatabaseNearQuota`. It fires when the database is larger than 1503238554
bytes, which is 70 percent of the 2 GiB quota, for 15 minutes. Bedrock does not
set a quota, so etcd uses its default of 2147483648 bytes. The k0s etcd listens
only on `127.0.0.1`, so Prometheus reads the size from the API server series
`apiserver_storage_size_bytes`. The alert also accepts the etcd series
`etcd_mvcc_db_total_size_in_bytes`.

When the alert fires, find the cause. A defragmentation does not help when the
data itself is large. The agent skips a member when the free space in the file
is less than 256 MiB. In that case, find the objects that fill etcd.

## Control component replicas

With 3 or more Hosts with the role `control-plane`, the operator runs these
components with 2 replicas. Below 3 controllers they keep 1 replica. The
operator changes the count when a controller joins or leaves, and a release
apply sets the same count.

| Component | Why a second replica is safe |
|---|---|
| Bedrock operator | Leader election (lease `bedrock-system/bedrock-operator`) |
| cert-manager controller, cainjector | Leader election |
| cert-manager webhook | No state |
| metrics-server | No state |
| Prometheus (`monitoring/kube-prometheus-stack-prometheus`) | Each replica scrapes on its own and keeps its own volume |
| Alertmanager (`monitoring/kube-prometheus-stack-alertmanager`) | The replicas form a cluster and send each alert once |
| CDI operator, CDI controller | Leader election |
| CDI API server, CDI upload proxy | No state |

The CDI controller, API server and upload proxy are scaled through the
`CDI` resource (`spec.infra.*Replicas`), the others through their
`spec.replicas`.

The replicas prefer different hosts (preferred pod anti-affinity on
`kubernetes.io/hostname`). Each has a PodDisruptionBudget with
`maxUnavailable: 1` and `unhealthyPodEvictionPolicy: AlwaysAllow`. A drain
can always evict a single replica, so a single-node cluster drains as before.
With 2 replicas a second drain waits until the first replica runs again
elsewhere.

Only the operator that holds the lease `bedrock-system/bedrock-operator`
exports the `bedrock_*` status series, so the alerts do not see them twice.
Check the leader:

```
kubectl -n bedrock-system get lease bedrock-operator -o jsonpath='{.spec.holderIdentity}'
```

### Prometheus and Alertmanager with 2 replicas

- **Storage.** Every Prometheus replica has its own PersistentVolumeClaim
  (`prometheus-kube-prometheus-stack-prometheus-db-prometheus-kube-prometheus-stack-prometheus-0`
  and `-1`) of 50 Gi on the `block` StorageClass. With Ceph replica 3 the
  second replica adds 150 Gi of raw Ceph capacity. Check the free space
  before the third controller joins (`ceph df` in the Rook toolbox). The
  claim of the second replica stays when the cluster shrinks below 3
  controllers; delete it by hand if you need the space.
- **Data.** The replicas scrape the same targets on their own. A replica
  that was down has a gap for that time. The panel queries
  `prometheus-operated`, which resolves to both replicas. The
  `kube-prometheus-stack-prometheus` Service keeps a client on one replica
  (`sessionAffinity: ClientIP`).
- **Alerts.** Both replicas evaluate every rule. The Prometheus operator
  drops the `prometheus_replica` label before it sends an alert, and the
  Alertmanager cluster sends each alert once. The upstream alerts
  `AlertmanagerClusterDown`, `AlertmanagerMembersInconsistent` and
  `AlertmanagerClusterFailedToSendAlerts` watch the cluster.
- **Gossip.** The Alertmanager replicas talk over port 9094 (TCP and UDP)
  through the Service `alertmanager-operated`. No NetworkPolicy in the
  `monitoring` namespace selects the Alertmanager pods, so nothing blocks it.
  Silences replicate between the replicas, so a silence survives the restart
  of one replica (each replica keeps them on an `emptyDir`).

### Still one replica

| Component | Why |
|---|---|
| Rook operator | No leader election (Rook 1.21 starts its manager with `LeaderElection: false`, and the chart fixes `replicas` to 1). Two would reconcile at the same time. Ceph itself, the CSI drivers and the mons keep running while it moves. |
| AAQ operator, Prometheus operator, Grafana, kube-state-metrics | AAQ and the Prometheus operator only reconcile. Grafana keeps its state in a single SQLite file. Two kube-state-metrics replicas would export every series twice. |

A host failure stops these until Kubernetes starts them elsewhere (about
30 seconds after the Node is `NotReady`, plus the image start).

### Replicas that share a host

A preferred anti-affinity counts only when the scheduler places a pod.
`bedrock init` starts `bedrock-authn` and `bedrock-proxy` with 2 replicas
on the only host, and the second CoreDNS replica comes with the first join,
while the new Node is not ready yet. These replicas stayed on the first host
for good.

The operator now moves them. For each of these Deployments it checks every
5 minutes, and when a Node becomes ready, schedulable or changes its taints:

`kube-system/coredns`, `bedrock-system/bedrock-authn`,
`bedrock-system/bedrock-proxy`, `kube-system/snapshot-controller`,
`kubevirt/virt-operator`, the CSI controller plugins
`rook-ceph/rook-ceph.rbd.csi.ceph.com-ctrlplugin` and
`rook-ceph/rook-ceph.cephfs.csi.ceph.com-ctrlplugin`, and the Deployments of
the table above except the Bedrock operator, which would evict itself.

When the rollout is complete, all running replicas are on one host and
another Node is ready, schedulable, matches the node selector and the
required node affinity and has no taint that the pods do not tolerate, the
operator evicts one replica. The eviction respects the PodDisruptionBudget.
The ReplicaSet makes a new pod, and its anti-affinity puts it on another
host. The operator writes the time in the annotation
`bedrock.cloudyfolks.io/spread-evicted-at` of the Deployment and evicts
again at the earliest one hour later, so a pod that the scheduler puts back
on the same host (for example for lack of memory elsewhere) does not loop.

Each of these Deployments prefers one replica per host and has a
PodDisruptionBudget with `maxUnavailable: 1`. Bedrock adds the
anti-affinity and the budget to the upstream manifest of the snapshot
controller, and the budget of `virt-operator`. The anti-affinity stays a preference, not a rule: a single-node
cluster, or a cluster with one ready host, keeps running all replicas.

## Host management

With `spec.management.enabled: true` on a Host, its agent keeps the files that
the runtime of Bedrock needs:

| Step | What the agent keeps |
|---|---|
| `modules` | `/etc/modules-load.d/bedrock.conf`, and the modules loaded. |
| `sysctls` | `/etc/sysctl.d/90-bedrock.conf`, and the values set. |
| `tenantLegs` | The tenant leg guard of `spec.tenantLegs` of the `Cluster` (see [Host guard](network.md#host-guard)). |
| `containerdMirrors` | The mirror of `spec.registry.mirror` of the `Cluster`, the CA of the hosted registry and the [registry mirrors](registry.md#hosts-pull-through-the-mirrors). |
| `containerdDevices` | The device ownership setting of containerd. |
| `containerdAppArmor` | The AppArmor profile of containerd. |
| `lvmFilter` | The LVM filter for guest volumes. |

Host management changes nothing beyond these steps. Bedrock installs no
packages.

The agent applies the steps when their input changes: the `Cluster` or the
release of the agent. It keeps a hash of the input in
`/var/lib/bedrock/host-runtime`, written after an apply in which no step
failed. It applies again when the file does not match, when a step failed, or
when the Host has no result yet. It runs `containerdMirrors` again while that
step has a message. `bedrock reset` removes the file.

The result is in `status.applied` and in the condition `ManagementApplied` of
the Host. An agent that cannot read the `Cluster` leaves the host as it is
(reason `ClusterUnreadable`). It still loads the tenant leg guard of the host
again when the table differs. With management off, the agent does not touch
these files. The one exception is the CA of the
[hosted registry](registry.md#hosts-builds-and-images-trust-the-registry),
which the agent writes on every Host.

While the API server does not answer, the agent cannot know whether management
is on, and it keeps the guard whose files are on the host. To end the guard of
a host without management:

```
systemctl disable --now bedrock-tenant-legs
rm /etc/bedrock/tenant-legs.nft
nft delete table inet bedrock_legs
```

```
kubectl get host <host> -o jsonpath='{.status.applied}{"\n"}'
```

## Host maintenance

Bedrock does not update or reboot the host OS. The administrator is
responsible for package and security updates and any required reboots.

Use maintenance mode to drain one host at a time before you update or
reboot it, power it off or work on its hardware or firmware. Wait for the
phase `InMaintenance` before you start work. When its Kubernetes Node is
Ready again (`kubectl wait --for=condition=Ready node/<host> --timeout=10m`),
end maintenance and wait for `NotInMaintenance` before moving to the next
host. The `Ready` condition of the Host object does not show this.

The operator refuses maintenance on a cluster with one host, and for a
controller when etcd would lose its quorum (two controllers). Plan an
outage for work on those hosts.

Use the switch on the host page of the panel or run these commands on a
controller. On another machine, run them as `kubectl bedrock node ...`
(`docs/kubectl-plugin.md`).

```
sudo bedrock node maintenance on <host> [--wait] [--timeout 30m]    # enter
sudo bedrock node maintenance status <host>
sudo bedrock node maintenance off <host> [--wait] [--timeout 30m]   # leave
```

`on` and `off` only set `spec.maintenance` and return; the operator does
the work. With `--wait` the command prints each new message of the
condition `MaintenanceMode` (also the reasons of a refusal; the operator
checks again every 30 s) until the host is in maintenance (`on`) or back
in service (`off`), and exits 1 after `--timeout` (default 30 minutes)
while the operator goes on. `off` on a host whose maintenance was refused
(or has not started) only cancels the request: the host was not changed.
`status` shows what is asked for, the phase
(`NotInMaintenance`, `MaintenanceRefused`, `Entering`, `InMaintenance`,
`Leaving`), the condition with its message (a refusal as a list of
reasons), the start, entry and leaving times, the OSDs with `noout` and the
number of VMs that live-migrated. The time of the condition is when its
status (`True` or `False`) last changed, as for every Kubernetes condition,
not when its reason changed: after a refused maintenance is cancelled the
condition stays `False` since the refusal, with the reason
`NotInMaintenance`; the times of the phases are `started`, `entered` and
`leaving`:

```
host:      e2e-2
requested: on (spec.maintenance)
phase:     InMaintenance
condition: True since 2026-12-13T12:54:56Z (1s ago), reason InMaintenance
progress:  Node cordoned and drained; noout on osd.1; 0 VMs live-migrated; entered in 2m12s
started:   2026-12-13T12:52:44Z (2m13s ago)
entered:   2026-12-13T12:54:56Z (1s ago), took 2m12s
noout:     osd.1
migrated:  0 VMs
```

The same with kubectl:

```
kubectl patch host <host> --type merge -p '{"spec":{"maintenance":true}}'    # enter
kubectl patch host <host> --type merge -p '{"spec":{"maintenance":false}}'   # leave
kubectl get host                                                             # column Maintenance
kubectl get host <host> -o jsonpath='{.status.conditions[?(@.type=="MaintenanceMode")]}'
```

The condition `MaintenanceMode` of the Host shows where it is:

| Status | Reason | Meaning |
|---|---|---|
| `False` | `MaintenanceRefused` | Asked for, but the checks refuse it. The message lists the reasons. Nothing was changed. |
| `False` | `EnteringMaintenance` | The host enters maintenance. The message shows the progress: VMs and pods left. |
| `True` | `InMaintenance` | The host runs only DaemonSet pods and pods that tolerate the cordon. You may power it off or reboot it. |
| `True` | `LeavingMaintenance` | The host comes back. The message shows what it waits for. |
| `False` | `NotInMaintenance` | The host is back in service (or was never in maintenance). |

`status.maintenance` of the Host holds the phase (`Entering`,
`InMaintenance`, `Leaving`), the times (`startedAt`, `enteredAt`,
`leavingAt`), the OSDs on which the operator set `noout` (`noOutOSDs`) and
the number of VMs that live-migrated (`migrated`). The operator writes each
step there before it acts, and every step reads the live state, so a
restarted operator (or a new leader) continues where the old one stopped.

### The checks before a maintenance

The operator refuses a maintenance that would leave the cluster without
the margin for one more failure, or that would run beside another planned
outage. It refuses when:

- another host is in maintenance (any phase, also `Leaving`): one host at
  a time;
- an addon that blocks host maintenance rolls out, for less than one hour
  (see [Rolls](addons.md#rolls)). [`rook-ceph`](addons.md#rook-ceph) and
  [`kubevirt`](addons.md#kubevirt) do;
- another Node is not `Ready` or is cordoned, another host is fenced (any
  phase of `status.fencing`), or `bedrock node remove` removes another
  host;
- the Node of the host itself is not `Ready` (its VMs cannot migrate and its
  pods cannot be drained), or the host itself is fenced;
- no other `Ready` and schedulable Node can take the VMs and pods;
- the host is a controller and the other controllers would not hold an
  etcd majority: the controllers that count are `Ready`, report a healthy
  etcd member and reported in the last minutes, and are not in maintenance
  themselves. A single controller, or two, are always refused;
- Ceph is not at full redundancy. The maintenance takes one copy of every
  PG of the host away for as long as it lasts, so a PG that already misses a
  copy would go below `min_size` (its I/O stops) or lose its last copy. In
  detail:
  - `HEALTH_ERR` refuses;
  - every health check refuses except the informational ones, which say
    nothing about the redundancy or the availability of the data:
    `RECENT_CRASH`, `RECENT_MGR_MODULE_CRASH`,
    `AUTH_INSECURE_GLOBAL_ID_RECLAIM(_ALLOWED)`, `POOL_APP_NOT_ENABLED`,
    `TELEMETRY_CHANGED`. So an OSD or monitor down, degraded or undersized
    PGs, a `noout` or other flag (of another maintenance or of an admin),
    near-full OSDs or slow operations refuse;
  - every PG must be `active+clean` (no recovery, backfill or remap);
  - a monitor of the host in quorum: the quorum without it must keep a
    majority of the monitor map;
  - every pool must keep `min_size` other hosts with an OSD up and in
    (the failure domain is the host); below `size` but at `min_size` is
    allowed: that is the degradation a maintenance brings;
  - when the operator cannot read Ceph, it refuses;
- a VM on the host cannot live-migrate (its `LiveMigratable` condition is
  not `True`: a local disk, a host device, a ReadWriteOnce volume) and its
  VirtualMachine lacks the annotation `bedrock.cloudyfolks.io/allow-shutdown=true`.
  This is the rule of the maintenance: it never stops a VM
  without that consent, whatever its KubeVirt eviction strategy. The
  message lists each such VM.

No roll of an addon starts while a Host has `spec.maintenance` or is in
maintenance. The first install of an addon is the exception.

A refusal is not final. `spec.maintenance` stays `true`, the condition says
`refused, checked again every 30 s`, and the operator starts the
maintenance by itself as soon as the checks pass. Set `spec.maintenance:
false` to cancel. A refused maintenance still holds automatic fencing (see
[Host fencing](#host-fencing)). The alert `BedrockHostMaintenanceRefused`
fires after an hour.

### Entering

When the checks pass, the operator writes `status.maintenance` (phase
`Entering`) and then, step by step:

1. **Cordons the Node.**
2. **Sets `noout` on the OSDs of the host**, one flag per OSD
   (`ceph osd add-noout osd.<id>`), and records them in `noOutOSDs`. Ceph
   then does not mark these OSDs out while they are down, so nothing
   rebalances during the maintenance, however long. The flag is per OSD,
   never on the whole cluster and not on the CRUSH host: Rook's disruption
   controller clears the `noout` of every CRUSH host that it does not drain
   itself (`ceph osd unset-group noout <host>`), and the one of the host it
   drains after its `osdMaintenanceTimeout` (30 minutes). An OSD that
   appears on the host later gets the flag too.
3. **Live-migrates the VMs** of the host: for each VMI on the Node, a
   `VirtualMachineInstanceMigration` labelled
   `bedrock.cloudyfolks.io/maintenance-host=<host>`, one at a time per VM,
   up to three attempts each. A VM that cannot live-migrate but allows a
   shutdown is stopped (its virt-launcher pod is deleted) and KubeVirt
   starts it on another host. A VM that can do neither (it became
   unmigratable after the checks) waits; the message says so.
4. **Drains the other pods**, when no VMI runs on the Node any more,
   through the eviction API: PodDisruptionBudgets hold, and the operator
   never deletes a pod that a budget protects. DaemonSet pods, mirror pods,
   finished pods and pods that tolerate the cordon (a `NoSchedule`
   toleration of `node.kubernetes.io/unschedulable` or of every taint, as
   ovn-central and the fabric controller have) stay: the scheduler would put
   such a pod straight back after each eviction. They stop when the host
   does. This also stops the Ceph monitor and OSDs of
   the host gracefully (they tell Ceph that they go down, so client I/O
   does not stall until a heartbeat timeout), and the Rook operator, the
   Bedrock operator or any other control pod that ran there moves.
5. When the Node runs nothing else, the phase is `InMaintenance` and the
   condition `True`, with the time it took.

While it enters, the message reads for example `Node cordoned; noout on
osd.1; VMs left 1: tenant-a/web migrating (attempt 1)`, then `VMs left 0;
pods left 12 (evictions wait for PodDisruptionBudgets): ...`. The alert
`BedrockHostMaintenanceStuck` fires after 30 minutes.

### In maintenance

The host can be powered off, rebooted or repaired. Ceph is `HEALTH_WARN`
(the monitor and the OSDs of the host down, PGs undersized, `noout` on the
OSDs of the host). Alertmanager holds the Ceph and Kubernetes alerts that
the maintenance of this host explains, until 5 minutes after it ended (see
[BedrockHostInMaintenance](alerts.md#bedrockhostinmaintenance)); an OSD or a
monitor of another host that goes down still fires. The operator keeps the cordon and the flags: an uncordon by hand
is undone (event `Recordoned`), and the pods that the scheduler put on the
host meanwhile (its monitor and OSDs wait for it, `Pending`, and start
within a second) are drained again; end the maintenance instead.

- **Reboots.** If you reboot the host, it stays cordoned. Its monitor and
  OSD pods stay `Pending` until you end maintenance. With `noout` nothing
  rebalances.
- **Other hosts** cannot enter maintenance while this host is in maintenance.
- **The Ceph monitor of the host** is out of quorum. Rook replaces a
  monitor that is out of quorum for about 20 minutes (its 10-minute timeout,
  once more because the pod is not scheduled) when another host without a
  monitor can take it: it scales the monitor to 0 and places a canary
  Deployment `rook-ceph-mon-<id>-canary` for the new one. On a 3-host
  cluster no other host can; the canary waits `Pending` for about 4 minutes,
  then Rook gives up, scales the old monitor back and tries again later.
  The maintenance does not uncordon the host while such a canary exists
  (the host would take it, and Rook would replace the monitor of the host
  with a new ID and Service IP), so leaving can wait up to those 4 minutes.
  On larger clusters a long maintenance can end with the monitor on
  another host; that is normal.

### Leaving

When `spec.maintenance` is `false` again, the operator writes the phase
`Leaving` (condition `True`, reason `LeavingMaintenance`) and:

1. deletes the migrations it created (a cancelled entering stops its
   running migrations; the VMs that moved stay where they are);
2. uncordons the Node, once no monitor failover of Rook runs (no
   `rook-ceph-mon-*-canary` Deployment, see below);
3. waits until the OSDs of the host are up, then clears their `noout`
   (`ceph osd rm-noout`). Cleared earlier, Ceph would mark them out at once:
   they were down longer than `mon_osd_down_out_interval`;
4. waits until the monitors of the host are back in quorum and every PG
   is `active+clean` again: Ceph recovers the writes the host missed. The
   message shows the PGs left;
5. drops `status.maintenance`; the condition is `False`, reason
   `NotInMaintenance`, with the times.

A host whose Node is gone leaves at once and clears its flags. Asking for
the maintenance again while the host leaves takes it straight back in,
without the checks: it never stopped being out of service.

VMs do not move back by themselves. The descheduler addon, when it is on,
may move VMs to the quiet host later (see [Descheduler](#descheduler)).

Rook also sets `noout` on the CRUSH host while the host's OSDs are down
and PGs are not clean (its own drain handling, `host <host> has flags
noout`). It clears that flag by itself some seconds after the PGs are
clean; the warning `OSD_FLAGS` can thus outlive the maintenance briefly.

### How long it takes

On a three-host lab (one OSD per host, 3 copies, 8 GiB of data, one small
VM):

| Step | Time |
|---|---|
| Refusal (from `spec.maintenance: true` to the condition) | 3 to 5 s |
| Refusal lifted (Ceph `HEALTH_OK` again) to `Entering` | 3 s |
| Entering, from the request to `InMaintenance` | 53 s: VM migration 2 s, drain 38 s |
| Reboot of a host in maintenance, to Ready | 2 min; OSD kept `in`, no data moved |
| Leaving, to `NotInMaintenance` | 47 s to 3 min, mostly the OSD start (BlueFS expansion) |
| Leaving to `HEALTH_OK` | 5 to 20 s more, for Rook to clear its host flag |

### Fencing and node removal

- **Fencing.** Automatic fencing holds for a host with `spec.maintenance`
  and while it leaves. A manual `bedrock node fence` still works.
- **`bedrock node remove`.** The operator leaves a host that is removed
  alone (annotation `bedrock.cloudyfolks.io/removing`): it neither
  uncordons it nor touches its OSDs. A host in maintenance can be removed;
  the removal deletes the migrations of the maintenance and drops the
  finalizer (below) itself, because its Node is deleted and its OSDs are
  purged.
- **Deleting a Host.** While a Host has `status.maintenance`, it carries
  the finalizer `bedrock.cloudyfolks.io/maintenance`. A Host out of
  maintenance has none, so Hosts that never enter maintenance, and the
  Hosts of an existing cluster, are deleted as before; a
  Host that entered maintenance under an older operator gets the finalizer
  from the new one. When such a Host is deleted, the operator deletes the
  `VirtualMachineInstanceMigrations` of the maintenance (KubeVirt cancels a
  running one), uncordons the Node and clears the `noout` flags of
  `status.maintenance.noOutOSDs` at once, without waiting for the OSDs to
  be up: no one would clear them later, and Ceph recovers the copies of an
  OSD that stays down. Then the Host goes. A step that fails (Ceph does not
  answer) is tried again every 10 s for 10 minutes after the deletion; then
  the operator gives up, records the Warning event `MaintenanceLeftovers`
  on the Host that names what is left and the command to undo it (for
  example `ceph osd rm-noout osd.2`), and lets the Host go. A `noout` left
  behind shows as the Ceph health warning `OSD_FLAGS`. Without a running
  operator the Host stays `Terminating`; the operator ends it when it runs
  again. The Host controller creates a new Host for a Node that is still
  there, out of maintenance.
- **Your own `noout`.** Do not set a cluster-wide `noout` for a host
  maintenance: Bedrock sets the flag per OSD itself, and a cluster flag
  makes the checks refuse every maintenance (`OSDMAP_FLAGS`).

## A plain reboot or power-off

For planned work, drain the host with [Host maintenance](#host-maintenance)
first. If you run `reboot` or `shutdown` or press the power button briefly
outside maintenance, the host shuts down gracefully but its VMs do not
live-migrate.

1. The kubelet has the graceful node shutdown on (`shutdownGracePeriod` 60 s,
   `shutdownGracePeriodCriticalPods` 20 s, in
   `/etc/bedrock/kubelet.conf.d/50-graceful-shutdown.conf`, read through the
   kubelet flag `--config-dir`). It holds the shutdown with a logind delay
   lock and stops the pods of the host: first the workloads, VMs included
   (virt-launcher shuts the guest down; the VM starts again on another host,
   it does not live-migrate), so their CephFS mounts and RBD devices are
   released while the network and the CSI node plugins still run; then, in
   the last 20 s, the node-critical pods (Open vSwitch, the CSI node plugins,
   kube-proxy).
   The kubelet refuses every new pod from then on (reason `NodeShutdown`).
   When logind announces the shutdown, the Bedrock agent marks the node:
   - it cordons it (annotation `bedrock.cloudyfolks.io/shutdown-cordoned-at`),
     unless it was cordoned already, by a maintenance for example;
   - it sets the label `bedrock.cloudyfolks.io/shutting-down` to the boot ID
     that the kubelet reports (`status.nodeInfo.bootID`). While the label
     matches, the ValidatingAdmissionPolicy `bedrock-node-shutdown` refuses
     to bind any pod to the node. The pod stays Pending and the scheduler
     tries again; it lands on the host when it is back, or elsewhere.

   The cordon alone does not stop new pods: DaemonSet pods tolerate it, and
   ovn-central and fabric-controller tolerate every `NoSchedule` taint. Their
   controllers got their next pod on the host at once, the kubelet refused
   it, and so on until the host was down: 346 Failed pods in one plain
   reboot of a 3-host lab, 400 to 500 on the simulated fabric. With the
   label, a plain reboot leaves only the pods that the shutdown itself
   stopped. The agent takes the cordon and the label off when the host is
   back, or when logind takes the shutdown back. A label that stays behind
   refuses nothing after a boot, because the boot ID changes. The node's own
   credentials may set a label but not a taint (NodeRestriction), so this is
   a label and not a taint. The operator still deletes, every minute, the
   Failed pods that a node shutdown leaves (reason `NodeShutdown`, or
   `Terminated` by the kubelet), at most 500 a run.
2. logind allows such a lock for `InhibitDelayMaxSec`. Ubuntu limits it to
   30 s (`unattended-upgrades-logind-maxdelay.conf`), so Bedrock sets 90 s in
   `/etc/systemd/logind.conf.d/zz-bedrock-graceful-shutdown.conf`.
3. `bedrock-volumes.service` stops before k0s. It lazily unmounts what the
   kubelet could not tear down in time (`bedrock reset --volumes-only
   --unmount-only`), for example the hot-plugged Volume of a VM. It does not
   unmap RBD devices: the monitors may be out of reach by then.
4. The kubelet releases its lock at the end of the 20 s whether the critical
   pods are gone or not. A container whose first process ignores SIGTERM (a
   shell, such as the log-rotator of the Ceph CSI controller plugins or the
   frr container of Fabric) uses its whole grace period, and a pod that the
   taint eviction deletes during the shutdown keeps its own grace period
   (30 s for the CSI controller plugins). systemd stops k0s right after the
   lock, and k0s keeps the containers and their containerd shims (its unit
   has `KillMode=process`, so that a restart of k0s keeps the pods). Without
   more, `systemd-shutdown` waited 90 s for them before it killed them: on
   two of three plain reboots a host took 2m47s instead of about 1m50s.
   So the drop-in `zz-bedrock-shutdown.conf` of `k0scontroller.service` and
   `k0sworker.service` runs `bedrock reset --leftover-processes` after k0s
   stopped: while systemd is stopping (a shutdown or reboot, never a restart
   or crash of k0s), it sends SIGTERM to every process left in the pod
   cgroups (`kubepods`) and in the k0s unit, SIGKILL to those still there
   3 s later, and waits up to 10 s in all. The network is still up at that
   point.
5. When a stop hangs anyway, a hardware watchdog resets the host after
   3 minutes (`RebootWatchdogSec=3min` in
   `/etc/systemd/system.conf.d/bedrock-shutdown-watchdog.conf`). Without a
   watchdog device this does nothing.

`bedrock init` and `bedrock join` set this up. The k0s
drop-in alone needs only a `systemctl daemon-reload`, no restart.

Without it, the kubelet left the mounts, k0s stopped the network and the
kernel Ceph clients waited for the monitors in `systemd-shutdown`: on the
simulated fabric a plain reboot took 7 to 8.5 minutes. With it, a reboot
takes about 1m20s from the command to a booting host on the lab (60 s of it
are the kubelet's graceful shutdown), 79 to 81 s on six measured reboots;
before the leftover kill, two of three took 2m46s to 2m48s.

## Host fencing

When a host dies hard (power loss, kernel panic, mainboard), its Node goes
`NotReady`, but Kubernetes does not delete its pods: it cannot tell a dead
host from one that is only cut off. KubeVirt starts a VM again only when the
old virt-launcher pod is gone, so without fencing the VMs of a dead host stay
down until the host returns. Fencing makes sure that the host is really off,
then tells Kubernetes so.

The operator fences a host in these steps. Each step is written to
`status.fencing` of the Host first, so a new operator leader continues.

1. **Detect.** The Node is not `Ready`, its lease is not renewed, and the
   agent does not report, each for the Setting `fencing.grace-period` (5
   minutes). The phase is `Suspected` once the Node is not `Ready` and the
   kubelet has missed its lease for 40 seconds, then `AwaitingConfirmation`
   or `PoweringOff`. A Node that is not `Ready` while its kubelet renews the
   lease, such as a host that joins, is not suspected and gets no `Fenced`
   condition.
2. **Confirm the isolation.** Either the BMC of the host (`spec.bmc`,
   Redfish) powers it off and reports the power state `Off` twice, or an
   admin runs `bedrock node fence <host> --confirm-powered-off`. Nothing else
   counts: not a timeout, and not a Ceph blocklist alone.
3. **Isolate.** The operator adds every address of the host to the Ceph OSD
   blocklist (`ceph osd blocklist add <ip>:0/0`), so even a host that still
   runs cannot write an RBD image. Then it sets the taint
   `node.kubernetes.io/out-of-service=nodeshutdown:NoExecute`, force-deletes
   the pods of the Node and deletes its VolumeAttachments. The phase is
   `Isolating`, then `Fenced`.
4. **Restart elsewhere.** KubeVirt marks the VMIs of the host `Failed` and
   starts VMs with `runStrategy: Always` (every Bedrock VM that is `running`)
   or `RerunOnFailure` on other hosts. Deployments and StatefulSets start
   their pods elsewhere.
5. **Release.** When the host is back, `Ready`, with a new boot ID, the
   operator lifts the blocklist, then the taint, and clears the status. A host
   that comes back with the same boot ID did not restart: it stays fenced
   (reason `SameBoot`) until you restart it or run `bedrock node unfence`.

The operator powers off a host by itself only when all of these hold:

- `fencing.automatic` is `true` (the default) and the host has a BMC whose
  identity is verified (condition `BMCVerified`: the Redfish system UUID or a
  MAC address matches the host inventory; checked every hour).
- At most `fencing.max-unhealthy-hosts` (1) hosts are not Ready. Several hosts
  down at once can be a network partition; an admin decides then.
- The host is not in maintenance, its Node is not cordoned, and `bedrock node remove` does not remove it.
- Ceph does not see the host alive: its OSDs are down and its monitor is out
  of quorum.
- For a controller: the other controllers that are healthy hold an etcd
  majority without it. For a Ceph monitor host: the monitor quorum survives
  without it.
- The cluster has at least two Nodes and another Ready Node. A single-node
  cluster is never fenced.

Otherwise the host waits in `AwaitingConfirmation` and the alert
`BedrockHostFencingAwaitingConfirmation` fires. The operator only acts while
it holds its leader lease and reads the Node and its lease live from the API
server; an operator on the minority side of a partition cannot read and so
cannot act.

### Settings

| Setting | Default | Meaning |
|---|---|---|
| `fencing.automatic` | `true` | Fence a dead host with a verified BMC without asking. Hosts without `spec.bmc` are never fenced automatically. |
| `fencing.grace-period` | `5m` | How long a host must be dead before an automatic fence. At least `1m`. |
| `fencing.max-unhealthy-hosts` | `1` | Automatic fencing holds while more hosts than this are not Ready. |

`bedrock node fence` works with every value of these Settings.

### Configure a BMC

Only Redfish is supported. IPMI-only BMCs use the manual confirmation. The
operator pod must reach the BMC address; it connects from the pod network,
so the hosts need a route to the BMC network.

```
kubectl -n bedrock-system create secret generic bmc-host-1 \
  --from-literal=username=fence --from-literal=password='...' \
  --from-file=ca.crt=bmc-ca.pem          # optional
kubectl patch host host-1 --type merge -p '{"spec":{"bmc":{
  "address":"https://10.1.0.11","secretRef":"bmc-host-1",
  "systemID":"System.Embedded.1"}}}'
kubectl get host host-1 -o jsonpath='{.status.conditions[?(@.type=="BMCVerified")]}'
```

The operator watches the Secret: when you change it, the BMC is checked
again at once, without a change to the Host. One trailing newline of
`username` or `password` (`\n` or `\r\n`, as `--from-file` of a file
written by an editor or `echo` adds) is dropped; any other whitespace is
part of the value.

`systemID` is needed only when the BMC lists more than one system.
`insecureSkipVerify: true` accepts a self-signed BMC certificate; prefer
`ca.crt`. Give the BMC user the right to power the system (Redfish role
Operator); it needs no other right.

### Commands

```
bedrock node fence <host>                         # power off through the BMC now
bedrock node fence <host> --confirm-powered-off   # you checked that it is off
bedrock node unfence <host>                       # release a host that came back without a restart
kubectl get host                                  # column Fencing
kubectl get host <host> -o jsonpath='{.status.fencing}'
```

The commands write annotations on the Host
(`bedrock.cloudyfolks.io/fence-requested`, `fence-confirmed-off` with
`fence-confirmed-by`, `unfence`). Writing the same annotations with
`kubectl annotate` is the API way. A confirmation counts only when it is newer
than the start of the outage and than the last lease renewal of the host.

See the runbook [Fence a host](runbooks/fence-host.md).

## Descheduler

The addon `descheduler` moves VMs from a busy host to a quiet host. See
[Descheduler](addons.md#descheduler). The addon is off by default. An adopted
cluster turns it on with `spec.addons.descheduler: true` in the cluster
configuration. The addon needs the KubeVirt eviction strategy `LiveMigrate` or
`LiveMigrateIfPossible`, as the Setting `virt.eviction-strategy` describes in
[Node drains](compute.md#node-drains).

## Certificate renewal

k0s signs the certificates of the API server, etcd and the other control
components for one year, and signs them again only when the controller
starts. 60 days before they expire, the operator restarts k0s on one
controller at a time, while etcd has all its members healthy. If you set `Host.spec.maintenanceWindow`, the operator waits for that
window to renew the certificates. For the first host, `bedrock init` takes
the window from `ClusterConfig.spec.host.maintenanceWindow`.

The kubelets rotate their own certificates. The CAs (10 years) and
`bedrock-ca` do not renew on their own:
`bedrock cert renew-ca` renews the k0s CAs and `bedrock-ca` with their keys,
so no client breaks. See [Renew certificates](runbooks/renew-certificates.md).

The operator renews the OVN certificate in `kube-system/fabric-tls` (2 years)
14 months before it expires, from the OVN CA whose key it keeps in
`bedrock-pki/fabric-tls-ca`, and signs that CA again for its key 2 years
before it expires. A cluster made before Bedrock kept the key moves to a new
CA in three steps without a break of OVN. See
[fabric-tls](runbooks/renew-certificates.md#fabric-tls).

The control planes of the KubernetesClusters have certificates of one year
that k0smotron does not renew: the etcd Secrets of a cluster with three
replicas, and the k0s certificates in every control plane pod. 60 days
before, Bedrock has k0smotron sign the etcd Secrets again and replaces the
etcd pods and the control plane pods one at a time while a quorum is ready.
See [Child clusters](runbooks/renew-certificates.md#child-clusters).

| Setting | Default | Meaning |
|---|---|---|
| `certificates.auto-renew` | `true` | Restart k0s on a controller 60 days before its k0s certificates expire. |
| `clusters.certificate-auto-renew` | `true` | Renew the etcd certificates and replace the control plane pods of a KubernetesCluster 60 days before its certificates expire, one cluster at a time. |
| `network.ovn-tls-auto-renew` | `true` | Renew the OVN certificate in `fabric-tls` from the kept OVN CA, and move a cluster without the kept CA key to a new CA in three steps. |

## Losing the etcd quorum

etcd needs a majority of its members: 2 of 3 controllers. It loses the
quorum when two controllers are down, or when the controllers cannot reach
each other on the management network for more than a few seconds.

What stops:

- The Kubernetes API, on every path: through the API VIP, through the
  `kubernetes` Service (which lists the controllers' own addresses), and on
  the controller that still runs. Its kube-apiserver cannot read or write
  etcd. kubectl, the console, the Bedrock operator and every controller
  (Kubernetes, KubeVirt, Fabric, Rook) make no change. The in-cluster path
  of the `kubernetes` Service helps when the VIP moves, not here (S1-C: the
  Service failed together with the VIP during an etcd peer outage).
- kube-vip cannot renew its lease. After the renew deadline of 10 s the
  holder gives the VIP up, and no controller takes it until etcd answers.
- Nothing new happens: no new VM, no migration, no elastic IP change, no
  fencing, no `bedrock node remove` (they all need the API).

What keeps running:

- The pods that run stay up: the kubelets do not stop containers because the
  API is gone. VMs (their virt-launcher pods) keep running.
- The network data path keeps the flows it has: `ovn-controller` on each host
  forwards with its local flows, and elastic IPs stay where they are.
  `ovn-central` has its own raft cluster on the same controllers; it loses
  its quorum in the same case, so no network change applies until it is back.
- When two controllers are really down (not only cut off), a 3-host cluster
  also loses two of the three Ceph monitors and two of the three copies of
  the data. The pools (3 copies, at least 2 to serve IO) stop serving IO,
  and the disks of the VMs on the remaining host block until a host returns.
  The VMs of the two down hosts are down with them.

Recovery:

1. **Bring a controller back.** Power it on or repair its management
   network. etcd gets its quorum back by itself, and the API, the VIP, Ceph
   and the controllers follow without a manual step. On the simulated
   fabric, all management links of all three hosts were cut for 150 s: the
   API answered 17 s after the links came back, the VIP 18 s, and nothing
   needed a step. Check on a controller:

   ```sh
   k0s etcd member-list
   kubectl get nodes
   kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config status
   ```

   A controller that comes back with a broken etcd member (a lost disk, a
   damaged data directory) is replaced once the quorum is back:
   [Replace an etcd member](runbooks/replace-etcd-member.md).
2. **When no second controller can come back**, etcd cannot reach a
   majority again, and the remaining member cannot serve alone. Restore the
   control plane from an etcd snapshot on the controller that still runs:
   - What Bedrock keeps: the agent of each controller takes a k0s backup
     (`k0s backup`: etcd, the PKI, the manifests, the Helm home) and a copy of
     the OVN databases, as the sealed file
     `/var/lib/bedrock/backups/etcd-<stamp>.tar.gz.age`. The Setting
     `backup.etcd-schedule` sets the time, daily at 02:00 by default; the
     host keeps the newest 7. With `backup.target` set, the agent also
     uploads each file to `<prefix>/etcd/<host>/` in the bucket. See [Etcd snapshots](backup.md#etcd-snapshots).
   - Every change after the snapshot is lost (up to a day with the default
     schedule). The restore also brings back the Nodes and Hosts of that
     time.
   - Open the snapshot with the admin identity and restore it with the
     script of [Etcd snapshots](backup.md#etcd-snapshots) (`bedrock backup
     decrypt`, then `k0s restore`, then `systemctl start k0scontroller`).
     The controller then runs a one-member etcd. Then do sections 3 to 6 of
     [Restore the control plane](runbooks/restore-control-plane.md): join
     the other controllers (new hosts, or the old ones after `bedrock reset`),
     restart the kubelets of the workers and run `bedrock restart-workloads`.
     Delete the Nodes and Hosts of the hosts that are gone.
   - On a 3-host cluster that lost two hosts for good, Ceph has one monitor
     and one copy of the data left. Rook must restore the monitor quorum from
     the remaining monitor before any volume works again (the Rook
     disaster-recovery guide, "Restoring Mon Quorum"). Bedrock has no runbook
     for this case, and it was not tested.

## Replace a dead host

In a 3-host cluster with 3 controllers and `storage.replicas` 3, a dead host
cannot be replaced by joining the new host first: etcd refuses a new member
while one of its 3 members is down. Remove the dead host first with
`bedrock node remove <host> --dead --confirm-powered-off`, then join the
replacement. Until it joins, the cluster runs degraded: 2 controllers and
pools with 2 copies. See
[Replace a dead host in a 3-host cluster](runbooks/remove-host.md#replace-a-dead-host-in-a-3-host-cluster).

## Runbooks

- [Stop the Rook operator on a host](runbooks/stop-rook-operator.md)
- [Replace an etcd member](runbooks/replace-etcd-member.md)
- [Remove a host](runbooks/remove-host.md) (`bedrock node remove`)
- [Replace a dead host in a 3-host cluster](runbooks/remove-host.md#replace-a-dead-host-in-a-3-host-cluster) (`bedrock node remove --dead --confirm-powered-off`)
- [Fence a host](runbooks/fence-host.md) (`bedrock node fence`)
- [Restore the control plane from a backup](runbooks/restore-control-plane.md)
- [Restore the OVN databases](runbooks/restore-ovn.md)
- [Renew certificates](runbooks/renew-certificates.md)
