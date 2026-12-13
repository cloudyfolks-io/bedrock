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
  that was down has a gap for that time; the other one has not. The panel
  and kured query `prometheus-operated`, which resolves to both replicas, and
  the `kube-prometheus-stack-prometheus` Service keeps a client on one replica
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
| nmstate operator, nmstate cert-manager | No leader election. The nmstate handler (DaemonSet) applies the policies; the nmstate webhook already scales with the nodes and has its own budget. |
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
`kubevirt/virt-operator`, and the Deployments of the table above except the
Bedrock operator, which would evict itself.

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

## nmstate needs NetworkManager

The nmstate handler applies `NodeNetworkConfigurationPolicy` objects through
NetworkManager. Ubuntu server and cloud images use systemd-networkd instead,
and the handler crash-loops there. So:

- The agent reports `status.inventory.networkManager: true` when
  `NetworkManager.service` is active.
- The operator labels the Node `bedrock.cloudyfolks.io/network-manager` with
  `true` or `false` from it.
- The handler DaemonSet runs only on Nodes with both
  `bedrock.cloudyfolks.io/managed=true` and
  `bedrock.cloudyfolks.io/network-manager=true`.
- On a Host with `spec.management.enabled: true` the agent sets the condition
  `NMStateAvailable`: `True` (reason `NetworkManagerActive`), or `False`
  (reason `NetworkManagerInactive`) with a message that names the fix.

```
kubectl get host <host> -o jsonpath='{.status.conditions[?(@.type=="NMStateAvailable")]}{"\n"}'
kubectl get nodes -L bedrock.cloudyfolks.io/managed,bedrock.cloudyfolks.io/network-manager
```

Management works without NetworkManager (packages, sysctls, units, reboots);
only the nmstate policies and `spec.network.nmstate` need it. To use them,
install NetworkManager, move the host network to it, and enable it
(`systemctl enable --now NetworkManager`). The agent reports it at its next
report and the handler starts on the host.

## Reboots with kured

On a Host with `spec.management.enabled: true`, the agent writes
`/var/run/reboot-required` when the host needs a reboot, inside the
maintenance window of the Host (apt also writes it after an update). kured
then drains and reboots the host, if the operator finds the reboot safe.

- kured reboots one host at a time (`--concurrency=1`) and keeps the lock
  for 5 minutes after the host is back (`--lock-release-delay=5m`).
- **Before the lock.** kured takes its lock and drains the host before it
  runs its reboot command, so the decision must come first. kured's
  sentinel command (`--reboot-sentinel-command`) is
  `nsenter -t 1 -n -u -- bedrock reboot-gate --check`. It reports a reboot
  (exit 0) only when `/var/run/reboot-required` exists **and** a check of the
  operator made after the command started allows it; otherwise kured sees no
  pending reboot: it does not take the lock, annotate, cordon or drain the
  host. The agent reports the sentinel in `status.rebootRequired` of the
  Host (managed hosts only). While it is set, the operator checks every 10
  seconds and writes `status.rebootPrecheck`:
  - `ceph status`, read directly (not a scrape), is `HEALTH_OK` with every PG
    `active+clean`. Before the drain no Ceph warning is accepted. The hosts
    that wait share one `ceph status` per interval (a check is dated by the
    status it used, at most 5 seconds old);
  - no other Node is `NotReady` or cordoned, and no other Host is fenced
    (any phase of `status.fencing`);
  - the host itself is not fenced;
  - **its own cordon.** A host that you cordoned (`kubectl cordon`) and that
    runs a Ceph monitor or OSD does not reboot itself. kured would drain
    it, and the monitor and OSD pods of the host do not start again on a
    cordoned Node: Ceph would stay `HEALTH_WARN` (a monitor and the OSDs of
    the host down, every PG with one copy less) until you uncordon it, one
    more host failure would leave the PGs below `min_size`, and the
    warning would hold the reboots of all other hosts. The check holds the
    reboot with the message `the host itself is cordoned and runs Ceph
    mon.<id>, osd.<id>, which would not start again after the reboot until
    the host is uncordoned (uncordon it, or set spec.maintenance: true on
    the Host to reboot it anyway)`. Either uncordon the host (it then
    reboots like any other), or put the Host in maintenance
    (`kubectl patch host <host> --type merge -p '{"spec":{"maintenance":true}}'`)
    to let it reboot while cordoned: in maintenance you expect the outage.
    kured keeps a host that was cordoned before its lock cordoned after the
    reboot, so its monitor and OSDs stay down until you uncordon it; end
    the maintenance with `kubectl uncordon <host>` and
    `spec.maintenance: false`; Ceph is `HEALTH_OK` again one or two
    minutes after the uncordon. A cordoned host without a Ceph monitor or OSD reboots
    itself (kured keeps it cordoned afterwards). In every case the other
    hosts wait while it is cordoned.

    The operator finds the monitors and OSDs of a host in the Rook objects
    of `rook-ceph`: a `rook-ceph-mon` or `rook-ceph-osd` Deployment that is
    pinned to the host (a node selector or a required node affinity on its
    hostname, or the OSD label `topology-location-host`) and not scaled to
    0, or a pod of them that runs on the Node or waits `Pending` pinned to
    it. Rook keeps these Deployments while the daemon exists, also while
    its pod is `Pending`. The roles of the Host do not count: a `ceph-osd`
    host whose disks Rook has not taken runs no OSD, and Rook places its
    monitors on any host.

    Maintenance mode (`spec.maintenance`, the switch on the host page of the
    panel) does not cordon or drain the host and sets no Ceph flag by
    itself; it holds automatic fencing (see [Host fencing](#host-fencing))
    and lets a cordoned host reboot. Do not set `noout` yourself before the
    reboot: the check wants `HEALTH_OK`, and Rook sets `noout` on the host
    by itself during kured's drain.

  The command waits up to 45 seconds for a check made after it started and
  compares no clocks. Without one (an operator, CRD or agent older than this
  check, for example during an upgrade), when the Host cannot be read, or
  when the check holds the reboot, it exits 2: kured logs
  `sentinel command ended with unexpected exit code: 2` with the reason and
  reboots nothing. Without the sentinel it exits 1 at once and reads nothing
  from the API server. kured runs it before each lock attempt (every
  `--period`, 5 minutes) and once a minute for its metric
  `kured_reboot_required`, which therefore means "required and allowed".
- kured also asks Prometheus (`prometheus-operated.monitoring.svc:9090`)
  before it takes the lock. It waits while the alert
  `BedrockRebootBlockedByCeph` fires: Ceph was not `HEALTH_OK` in the last 2
  minutes, or the Ceph metrics are missing while monitors run. kured also
  waits when it cannot reach Prometheus.
- **After the drain.** Things can change between the check and the lock
  (another host cordoned, Ceph degraded). kured's reboot command is
  `nsenter -t 1 -n -u -- bedrock reboot-gate -- /bin/systemctl reboot`: it
  waits for a second check of the operator made after it started. The
  operator makes it every 10 seconds while a Node carries kured's annotation
  `weave.works/kured-reboot-in-progress` (set right before the lock) and
  writes `status.rebootGate`: the same rules (kured cordons the host
  itself when it takes the lock; for the own cordon the check reads kured's
  lock, which records whether the Node was already cordoned then), except that the drain itself
  stops the monitor and the OSDs of the host, so Ceph is `HEALTH_WARN`; this
  check accepts that when it comes from this host only: the only checks are
  `MON_DOWN`, `OSD_DOWN`, `OSD_HOST_DOWN`, `OSD_FLAGS` (the `noout` of the
  host) and `PG_DEGRADED`, every PG is active, and every OSD that is down and
  every monitor out of quorum is on this host. The host reboots only when
  this check allows it. After 15 minutes without that, the command fails:
  kured restarts, uncordons the Node, releases the lock and tries again in
  its next period. With the check before the lock this happens only on a
  race.
- kured enters only the mount namespace of the host for both commands.
  `nsenter -n -u` runs them in the network and the hostname of the host
  too: they read the Host with the kubelet identity of
  `/var/lib/k0s/kubelet.conf`, whose server is `https://localhost:6443` on a
  controller and is not reachable from the network of the kured pod, and
  they name the Host after the hostname, which is the pod name in the pod.
- The Rook PodDisruptionBudgets block the drain of a second host while PGs
  are degraded.
- The alert `BedrockHostRebootHeld` fires when a host has needed a reboot
  for 2 hours without an allowing check (see [alerts](alerts.md#bedrockhostrebootheld)).

See which host holds the lock and why a reboot waits:

```
kubectl -n kube-system get ds kured -o jsonpath='{.metadata.annotations.weave\.works/kured-node-lock}'
kubectl -n kube-system logs ds/kured | grep -i "blocked\|reboot gate"
kubectl get host -o custom-columns=NAME:.metadata.name,REQUIRED:.status.rebootRequired,ALLOWED:.status.rebootPrecheck.allowed,CHECKED:.status.rebootPrecheck.checkedAt,WHY:.status.rebootPrecheck.message
kubectl get host -o custom-columns=NAME:.metadata.name,ALLOWED:.status.rebootGate.allowed,CHECKED:.status.rebootGate.checkedAt,WHY:.status.rebootGate.message
```

### Upgrading to the check before the lock

The release changes the arguments of the kured DaemonSet (the sentinel
command; the sentinel is no longer mounted from the host). Until every part
is new, reboots are held, not forced:

- kured new, `bedrock` on the host old: the old binary does not know
  `--check` and exits 2; no reboot.
- kured new, operator or Host CRD old: no `status.rebootPrecheck` is
  written (an old CRD drops the field); the command finds no fresh check and
  exits 2; no reboot.
- kured new, agent old: no `status.rebootRequired`, so the operator makes no
  check; no reboot.
- kured old, the rest new: kured works as before (sentinel file, Prometheus
  gate, then the reboot command after the drain), and the operator still
  makes the check after the drain.

Reboots continue once the operator, the CRD, the agents and kured are new.
A kured pod that the DaemonSet update restarts while it holds the lock
uncordons its Node and releases the lock, as after any restart.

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
- The host is not in maintenance, its Node is not cordoned, no NodeUpgrade
  step runs on it, and `bedrock node remove` does not remove it.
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
controller at a time, while etcd has all its members healthy, no upgrade runs
and the maintenance window of the host is open. The kubelets rotate their own
certificates. The CAs (10 years) and `bedrock-ca` do not renew on their own:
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

## Runbooks

- [Stop the Rook operator on a host](runbooks/stop-rook-operator.md)
- [Replace an etcd member](runbooks/replace-etcd-member.md)
- [Remove a host](runbooks/remove-host.md) (`bedrock node remove`)
- [Fence a host](runbooks/fence-host.md) (`bedrock node fence`)
- [Restore the control plane after an aborted upgrade](runbooks/restore-control-plane.md)
- [Restore the OVN databases](runbooks/restore-ovn.md)
- [Renew certificates](runbooks/renew-certificates.md)
