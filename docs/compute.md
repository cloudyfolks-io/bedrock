# Compute

## What the compute area does

The compute area runs virtual machines for projects.
A user creates a VirtualMachine, a Volume, a VolumeSnapshot or an SSHKey in a project namespace.
The operator turns each object into KubeVirt, CDI and CSI objects.
The operator writes the result to the `status` field of the object.
The proxy gives the VM actions and the consoles.

The project namespace must have the labels `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project`.
Without these labels the operator creates nothing.
The condition `Ready` shows the reason `NotInProject`.

## Kinds

### VirtualMachine

| Field | Meaning |
|---|---|
| `instanceType` | Name of a cluster instance type, for example `u1.medium`. Use it, or `compute`, never both. |
| `compute` | A custom size: `cores` and `memoryMiB`. Use it, or `instanceType`, never both. |
| `preference` | Name of a cluster preference. The image preference is the default. |
| `image` | Name and scope (`cluster` or `project`) of the root disk image. |
| `rootDisk` | `sizeGi` and an optional [`type`](storage.md#volume-types), or a `volumeRef` to boot from a Volume. An optional `bus` (see [Disk bus](#disk-bus)). |
| `disks` | List of Volumes with an optional bus and an optional `serial`. |
| `shares` | List of FileShares that the guest mounts through virtiofs, see [File shares in virtual machines](storage.md#file-shares-in-virtual-machines). |
| `cdroms` | List of ISO image names. |
| `networks` | List of Subnets with security groups, an optional MAC address and an optional fixed `address`. |
| `cloudInit` | `userData`, `networkData` or a `secretRef`. Without it, the VM gets an empty `#cloud-config` document. |
| `sshKeys` | Names of SSHKey objects. |
| `running` | The wanted run state. The default is `true`. |
| `evictionStrategy` | `LiveMigrate`, `LiveMigrateIfPossible` or `None`. |
| `hostDevices`, `firmware`, `cpu`, `scheduling` | Optional hardware and placement settings. |

All references are names in the namespace of the VM.
A reference must not hold `/`, `,`, `{`, a space or an upper-case letter.
The API server refuses such a reference.

### Custom size

A VM has exactly one size: an `instanceType` or `compute`.
The API server refuses a VM with both or with none.
`compute` has `cores` (at least 1) and `memoryMiB` (at least 128).
The operator writes them to `domain.cpu.cores` and `domain.memory.guest`.
The operator then sets no instance type on the KubeVirt VM.

The Settings `compute.max-cores` (default 32) and `compute.max-memory-mib` (default 131072) set the upper limits.
A VM above a limit has the condition `Ready` with the reason `InvalidSpec`.
The operator checks the VM again when a limit changes.
The limits do not apply to a VM with an `instanceType`.

You can change `compute` or switch between `compute` and `instanceType` at any time.
On a running VM the condition `RestartRequired` shows until the next restart.
The new size applies at the next start.

### Volume

A Volume is a disk with its own life.
The source is blank, an image, a VolumeSnapshot or another Volume.
The size can grow. The size cannot shrink.
The optional `type` is a [volume type](storage.md#volume-types). It cannot change.
A project user names only a type whose class is open to projects, see [Storage classes](tenancy.md#storage-classes). The same rule applies to `rootDisk.type`.

### VolumeSnapshot

A VolumeSnapshot is a point-in-time copy of one Volume.
The optional `retention` is a time to live.
The operator deletes the snapshot when the retention ends.
Without a retention the snapshot stays.

### SSHKey

An SSHKey holds one public key on one line.
The operator checks the key and sets the condition `Ready`.

## Objects the operator creates

Each object has the same name as its owner plus a fixed suffix.
Each object carries the labels `bedrock.cloudyfolks.io/kind`, `bedrock.cloudyfolks.io/name`, `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project`.
A delete of the Bedrock object removes its objects.
Each object has the Bedrock object as owner, except the DataVolume of a Volume.
See [Delete of a Volume](#delete-of-a-volume).

| Object | Name | Purpose |
|---|---|---|
| KubeVirt `VirtualMachine` | `<vm>` | The running machine. |
| DataVolume | `<vm>-root` | The root disk. The operator creates no root disk when `rootDisk.volumeRef` is set. |
| DataVolume | `<vm>-cdrom-<index>` | One claim for each ISO. |
| Secret | `<vm>-cloudinit` | The cloud-init data. |
| DataVolume | `<volume>` | The disk of a Volume. |
| CSI VolumeSnapshot | `<snapshot>` | The copy of a Volume. |

The operator creates a DataVolume once and never changes its spec.
CDI refuses such changes.
A DataVolume that is created again over a kept claim adopts the claim.

## Networks

A VM has one network interface for each Subnet in `networks`.
The first interface is `eth0` and has the default route.
The guest has no interface on the cluster network.
When `networks` is empty, the VM uses the Subnet `default` of its project.
Each Subnet can be attached once.

The operator starts a VM only when each Subnet and each security group has the condition `Ready`.
A VM never starts without its firewall.
A VM with no security group uses the default group `default-<namespace>` of its project.
The VM waits until this group exists.
Port security is on for each interface.

An entry of `networks` can have `portSecurity: false`.
The default is `true`, and a VM without the field keeps port security on.
Only an administrator can set or change `portSecurity`.
The operator writes the Fabric annotation `port_security: "false"` for this interface.
The security groups of the interface stay in place.

Fabric v1.2.1 reads `port_security` and the security groups as two separate settings.
With `port_security` set to `"false"`, Fabric clears the port security of the logical switch port.
The interface can then send any source MAC address and any source IP address, not only the addresses of its own Subnet.
The security group rules still apply, because Fabric binds them to the port through its port groups.
An egress rule matches the destination only.
A remote-group rule and the same-group rule do not match the source addresses of forwarded client traffic, so only address (CIDR) rules apply to that traffic.
Use `portSecurity: false` for a VM that forwards traffic with source addresses that are not its own, for example a VPN gateway.
A change of `portSecurity` reaches a running VM at once.
A restore from a backup keeps a `portSecurity: false` that an administrator set.

A change of the security groups reaches a running VM at once.
A change of the Subnets applies at the next restart.

The guest takes its DNS servers from the Subnet of the first network.
The operator uses `spec.dnsServers` of the Subnet, then the Setting `network.dns-servers`, then the Setting `network.services.resolver`.
It writes them as `dnsPolicy: None` and `dnsConfig.nameservers` on the KubeVirt VM.
When none is set, the guest gets the cluster DNS.
A change of the DNS servers applies at the next restart, and a running VM shows `RestartRequired` until then.

### Fixed address

An entry of `networks` can have an `address`, an IPv4 address.
The VM keeps this address in the Subnet, also after a restart.
Without an `address`, Fabric chooses the address.
The `address` cannot change after you create the VM.
You cannot add it to an entry later, and you cannot remove it.
To use another address, change it in two updates: first remove the entry, then add it again with the new address.
The new address applies when the VM starts again.
A running VM keeps its address until then.

The operator checks the address before it starts the VM.
The check fails in these cases:

- The address is not in the CIDR of the Subnet.
- The address is the gateway, the network address, the broadcast address or an address in `excludeIPs`.
- Another NIC holds the address.
  This is the pinned address of an older VM, the address of a Database in `status.addresses` or `status.proxyAddress`, or an address that Fabric gave to another VM or pod of the Subnet.

When a check fails, the VM does not start.
The conditions `Ready` and `NetworkReady` show the reason.
After you remove the cause, the VM starts.
The operator checks `AddressInUse` again every 30 seconds.
Fabric can refuse the address after the VM has started, for example when two pods ask for it at the same time.
Then the pod has no address, and the VM shows `AddressInUse` after at most 30 seconds.

## Cloud-init and SSH keys

The operator always puts cloud-init data in the Secret `<vm>-cloudinit`.
With `secretRef` the operator copies the keys `userdata` and `networkdata` of your Secret.
`secretRef` cannot be used with `userData` or `networkData`.
Cloud-init runs once for each instance.
A later change does not reach a guest that has started.

Allowed key types are `ssh-ed25519`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`, `sk-ssh-ed25519@openssh.com`, `sk-ecdsa-sha2-nistp256@openssh.com` and `ssh-rsa` with at least 2048 bits.
A key with options or a certificate is refused.
The operator keeps the key type and the key only.
The operator drops the comment.

The operator adds the keys at the end of a `#cloud-config` document.
The operator does not change the text of your document.
The keys apply to the default user of the image.
User data that is a script cannot be used together with `sshKeys`.
User data that sets `ssh_authorized_keys` cannot be used together with `sshKeys`.
User data that is not a block mapping of one document cannot be used together with `sshKeys`.
The VM then has the reason `InvalidUserData`.

## Disks

The root disk can grow. It cannot shrink.
The size of the root disk must be at least the size of the image.
When you increase `rootDisk.sizeGi`, the operator grows the claim.

### Disk bus

The root disk and the cloud-init disk use the first bus of this list:

1. `rootDisk.bus`: `virtio`, `sata` or `scsi`.
2. The bus of the root Volume, for a VM that boots from a Volume. A Volume has the bus `virtio` by default.
3. The preferred disk bus of the preference (`spec.devices.preferredDiskBus`), applied by KubeVirt.
4. `virtio`.

KubeVirt's own default is `sata`. Bedrock does not use it as default:
a Ceph stall of about 30 s makes the guest reset its SATA link, and the whole VM freezes until Ceph serves I/O again, with I/O errors in the guest.
A `virtio` disk waits for the I/O without a reset, and the VM network keeps working.
An image without virtio drivers (for example a Windows installation medium without them) needs `rootDisk.bus: sata`, or a preference that prefers `sata`.

A change of the bus takes effect at the next start of the VM. The guest then sees its boot disk under a new device name (`/dev/vda` instead of `/dev/sda`).
A VM that an older Bedrock release created keeps the bus it had, until you set `rootDisk.bus`.
The operator marks the KubeVirt VMs it renders with the new default with the annotation `bedrock.cloudyfolks.io/default-disk-bus: virtio`.

### Boot from a Volume

Set `rootDisk.volumeRef` to the name of a Volume of the same project.
The Volume is the boot disk. The operator creates no `<vm>-root` claim.
`rootDisk.volumeRef` excludes `rootDisk.sizeGi`, `rootDisk.type` and `image`.
Set `preference` when the image preference is needed.
The Volume must have the condition `Ready` and must hold a bootable disk.
Create it with `source.image` or `source.snapshotRef`.
The bus of the root disk is `rootDisk.bus`, or else the bus of the Volume (see [Disk bus](#disk-bus)).

Only one VM can use a Volume, as a root disk or as a data disk.
The older VM wins. The other VM has the reason `VolumeInUse`.
The Volume cannot be both the root disk and a data disk of one VM.

A delete of the VM keeps the Volume.
The Volume shows `Available` again.
A VolumeSnapshot of the Volume works at all times.

You can change `rootDisk.volumeRef` only while `running` is `false`.
This swap gives the VM a different boot disk at the next start.
While the VM instance still runs, the operator keeps the old boot disk and the old Volume stays `InUse`.
The VM has the reason `RootVolumeSwapPending` until the instance stops. Then the new Volume is the boot disk.
You cannot add `rootDisk.volumeRef` to a VM that has an operator root disk.
You cannot remove it from a VM that has it.
A backup of the VM includes the root Volume.

A CD-ROM is cloned from an ISO image into a claim of the VM.
The operator looks for a project image first and then for a cluster image.
The image must have the type `iso`.
The CD-ROM is read-only.

A Volume can be used by one VM only.
The VM that is older wins.
The other VM has the reason `VolumeInUse`.
You can add and remove Volumes while the VM runs.

The Volume `Ready` condition has reason `Bound` when CDI has populated the
Volume and Kubernetes reports a bound claim with capacity. A workload can use
a Volume with reason `WaitForFirstConsumer` or `PendingPopulation` while
storage provisioning completes. A lost claim gives the Volume phase `Failed`
and reason `ClaimLost`.
The disk bus is the bus of the VM entry or else the bus of the Volume.

A delete of a Volume waits until no VM lists the Volume.
In this time the Volume has the reason `InUse`.
See [Delete of a Volume](#delete-of-a-volume).
You can expand a Volume when the storage class allows it.
Without this permission the Volume has the reason `ExpansionNotSupported`.

### Delete of a Volume

The DataVolume and the claim of a Volume have no owner reference to the Volume.
The operator deletes them when the delete of the Volume ends.
While the delete waits, the disk stays usable.
This is true for every propagation policy: `Foreground`, `Background` and `Orphan`.
So `kubectl delete --cascade=foreground` and Argo CD do not take the disk of a VM.
`--cascade=orphan` does not keep the disk after the wait.

Do not remove the finalizer of a Volume by hand.
The claim then stays until you delete it or its namespace.
A new Volume with the same name in the project takes over that claim and its data.
Delete the DataVolume and the claim first when the new Volume must be empty.

A new Volume does not take a claim or a DataVolume that is being deleted.
It has the reason `NameConflict` until the old disk is gone.

## Snapshots

A VolumeSnapshot uses the snapshot class of the storage driver of the Volume.
A Volume on a class without a snapshot class has the reason `NoSnapshotClass`.

A VM snapshot is a snapshot of the whole VM.
Use the subresource `snapshot` to create one.
The default retention is 168 hours. The maximum is 720 hours.
The operator deletes the VM snapshot when the retention ends.
The area has no restore of a VM snapshot. Use backups to restore a VM.

## Actions, consoles and ports

The proxy checks the right of the caller before it runs an action.
The path is `/apis/compute.cloudyfolks.io/v1alpha1/namespaces/<namespace>/virtualmachines/<name>/<subresource>`.

| Subresource | Method | Needed right | Result |
|---|---|---|---|
| `start` | POST | `update` | 202. The VM starts. |
| `stop` | POST | `update` | 202. The VM stops. |
| `restart` | POST | `update` | 202. The VM must be Running, or the answer is 409. |
| `migrate` | POST | `update` for cluster admins | 202 with the name of the migration. |
| `snapshot` | POST | `update` | 201 with the name and the end of the retention. |
| `snapshot` | GET | `get` | 200 with the list of snapshots. |
| `console/vnc` | GET with WebSocket | `get` | 101. A byte stream to the VNC console. |
| `console/serial` | GET with WebSocket | `get` | 101. A byte stream to the serial console. |
| `portforward?port=<port>` | GET with WebSocket | `get` | 101. A byte stream to a TCP port of the VM. |

Project owners and editors can use all subresources except `migrate`.
Project viewers cannot use a subresource.
Only cluster admins can use `migrate`.

A console needs a Running or Migrating VM.
The request must be a same-origin WebSocket request.
The proxy removes the credentials of the caller before it calls KubeVirt.
The VM status shows the console paths in `status.console`.
From a terminal, use `kubectl bedrock console` and `kubectl bedrock vnc`
(`docs/kubectl-plugin.md`).

Every 30 seconds the proxy checks the right of each open console and port
forward. It ends one whose user lost the right or is disabled, or whose API
token is revoked. The WebSocket closes with the code `4403` and the reason
`access ended` (`docs/proxy.md`).

### Port forwards

`portforward` carries one TCP connection to the VM. Each binary WebSocket
message is a piece of the stream. An empty text message says that the client
sends no more: the VM sees the end of the input, and its answer still comes.
`kubectl bedrock ssh` and `kubectl bedrock port-forward` use it. It needs a Running or Migrating VM
with an IPv4 address on its first network: the first of `spec.networks`, or
the `default` Subnet without `spec.networks`.

The proxy has no route into a Network. The `portforward` subresource of
KubeVirt has none either: `virt-api` dials the address of the VM from its
own pod. So the proxy starts a relay pod for each connection:

- The pod runs in the namespace of the VM, on the Subnet of the first
  network of the VM, with the default security group of the project.
- It runs `bedrock relay wait` from the image of the proxy. It mounts
  nothing and has no token.
- The proxy opens the connection with `pods/exec` of `bedrock relay dial`
  in that pod.
- The pod ends with the connection, and after 12 hours at the latest. A
  relay pod of a stopped proxy ends when the VM closes the connection, and
  the next port forward in the namespace removes it.

The traffic to the VM comes from the address of the relay pod. A security
group of the VM must allow the port from the Subnet.
The relay pod takes an address of the Subnet. It requests 10m CPU and
32 MiB of memory, which count against the quota of the project.

The limits are 8 open port forwards for one user and 256 for all users,
on each replica of the proxy. The proxy answers 429 or 503 above them.
It sends a ping every 25 seconds and ends a connection whose client is
silent for 60 seconds. The plugin also sends a pong every 20 seconds, so a
paused output does not end a connection. The proxy ends the connections of
a panel session when the session ends.

An open port forward ends when its user loses the right, as a console
does.

The admission policy `bedrock-port-forward-relay` lets the proxy make and
delete relay pods only. It adds the annotations
`bedrock-port-forward-relay/user`, `.../virtual-machine` and `.../port` to
the audit event of the API server, so the audit log says who reached which
port of which VM. The log of the proxy says the same, with the duration
and the number of bytes. It also names the user, the VM and the port of a
refused port forward. A refused one makes no pod, so it has no such
annotations in the audit log.

## Dedicated CPUs

A VM with `cpu.dedicated: true`, or with an instance type that has `dedicatedCPUPlacement`, gets physical CPUs of its own.
It runs only on a host whose kubelet has the static CPU manager policy. KubeVirt marks such a host with the label `kubevirt.io/cpumanager=true`.

```
kubectl get nodes -l kubevirt.io/cpumanager=true
```

While no host has the label, the VM has the reason `NoDedicatedCPUHost`. It starts when a host has the label.

### Turn it on at install

Pass the Setting to `bedrock init` or `bedrock join` of each host that should offer dedicated CPUs:

```
--kubelet-setting kubelet.cpu-manager-policy=static
```

It counts for this host only. `bedrock init` also creates the cluster Setting, which does not change other hosts.

The static policy needs a CPU reservation. The Settings `kubelet.system-reserved-cpu` and `kubelet.kube-reserved-cpu` give it: the kubelet keeps their sum, rounded up to whole CPUs, out of dedicated placement. The preflight check refuses a host with no CPU left.

A pod of the Guaranteed QoS class with a whole number of CPUs also gets CPUs of its own. On an OSD host, this includes each OSD with a whole `storage.osd-cpu`.

### Turn it on for an existing host

Bedrock does not change the kubelet of an installed host. Do these steps on one host at a time.

1. Put the host in maintenance and wait for the end: `bedrock node maintenance on <host> --wait`.
2. On the host, add `--cpu-manager-policy=static` to the value of `--kubelet-extra-args` in `/etc/systemd/system/k0scontroller.service`, or `k0sworker.service` on a worker.
3. Run `systemctl daemon-reload`.
4. Stop k0s: `systemctl stop k0scontroller` or `systemctl stop k0sworker`.
5. Remove the state file: `rm /var/lib/kubelet/cpu_manager_state`. The kubelet does not start over the state of another policy.
6. Start k0s: `systemctl start k0scontroller` or `systemctl start k0sworker`.
7. Check that the node has the label `kubevirt.io/cpumanager=true`.
8. End the maintenance: `bedrock node maintenance off <host> --wait`.

Some hosts have no maintenance: the only host of a cluster, and a controller of a cluster with one or two controllers. The operator [refuses it](maintenance.md#host-maintenance). On such a host, stop its VMs first, then do steps 2 to 7.

To turn the policy off, remove the flag and do the same steps. Check that no running VM needs the host.

## Node drains

The Setting `virt.eviction-strategy` is the KubeVirt cluster setting `configuration.evictionStrategy`.
It decides what a node drain does to a VM that has no `evictionStrategy` of its own.
The `evictionStrategy` field of a VirtualMachine has priority over the Setting.
When this field is empty, the operator writes the value of the Setting into the KubeVirt VM.
The default of the Setting is `LiveMigrateIfPossible`, so a cluster that never sets it keeps its old behavior.

| Value | A drain does this to a VM that can migrate | A drain does this to a VM that cannot migrate |
|---|---|---|
| `LiveMigrate` | It migrates the VM. | It waits. The drain does not end until the VM can migrate or stops. |
| `LiveMigrateIfPossible` | It migrates the VM. | It shuts the VM down and the drain continues. |
| `None` | It shuts the VM down. | It shuts the VM down. |

A change of the Setting changes the KubeVirt VM of every VM that has no `evictionStrategy` of its own.
The strategy is part of the machine, so each of these VMs that runs shows `RestartRequired` until its next restart.
The old strategy stays in force until then.
Set the Setting before the first VM exists.
The installer sets `LiveMigrate` on ir-central-1 before any VM exists, so no VM there has a restart pending.

Before you update or reboot a host, check the `LiveMigratable` condition of each VM and drain the host with [Host maintenance](maintenance.md#host-maintenance).
Maintenance mode live-migrates each VM that can migrate.
If a VM cannot migrate, the operator refuses maintenance unless its KubeVirt VirtualMachine has the annotation `bedrock.cloudyfolks.io/allow-shutdown=true`, regardless of its eviction strategy:
`kubectl -n <namespace> annotate virtualmachines.kubevirt.io <vm> bedrock.cloudyfolks.io/allow-shutdown=true`.
With that annotation the operator can stop the VM, and KubeVirt starts it on another host that can take it.

A VM with [file shares](storage.md#file-shares-in-virtual-machines) can migrate too.

## KubeVirt upgrades

KubeVirt, CDI and AAQ come from the addon [`kubevirt`](addons.md#kubevirt).
A Bedrock release brings the patch releases of the installed minor version. An
administrator changes the minor version with `spec.version` of the addon.
A running VM stays in the launcher pod of the version that started it.
After the update, KubeVirt moves VMs into new launcher pods by live migration only.
It never stops a VM for this.

- A VM that can migrate is migrated. The Setting `migration.parallel` limits how many migrations run at the same time.
- A paused VM is migrated in the same way and stays paused.
- A VM that cannot migrate (its `LiveMigratable` condition is `False`) keeps running on the old launcher until it is restarted.
- A VM whose migration fails keeps running on the old launcher, and KubeVirt tries again with no limit. It waits 20 seconds after the first failure and doubles the wait up to about five minutes. It keeps the last five finished migrations of a VM with their target pods, and deletes older ones.

Neither the Bedrock upgrade nor the roll of the addon waits for these VMs.

### Before the next KubeVirt version

A change of the KubeVirt minor version does not start while a VM runs on an old launcher.
The condition `VersionCurrent` of the addon has the reason `WaitingForHealth` and names the VMs.
A patch release does not wait. Move these VMs before the next Bedrock upgrade too,
so their launchers do not fall further behind.
The alert [`BedrockVMOnOldLauncher`](alerts.md#bedrockvmonoldlauncher) names a VM
that runs on an old launcher for 24 hours.

1. Look at what holds the change:

   ```sh
   kubectl get addon kubevirt -o jsonpath='{.status.conditions[?(@.type=="VersionCurrent")].message}{"\n"}'
   ```

2. List the VMs on an old launcher:

   ```sh
   kubectl get virtualmachineinstances.kubevirt.io -A -l kubevirt.io/outdatedLauncherImage \
     -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,MIGRATABLE:.status.conditions[?(@.type=="LiveMigratable")].status,REASON:.status.conditions[?(@.type=="LiveMigratable")].message'
   ```

3. For a VM that can migrate, wait for the migration.
   When it stays on the list, look at its migrations in its namespace:

   ```sh
   kubectl -n <namespace> get virtualmachineinstancemigrations.kubevirt.io \
     -o custom-columns='NAME:.metadata.name,VM:.spec.vmiName,PHASE:.status.phase,REASON:.status.migrationState.failureReason'
   ```

   `status.migration` of the VM shows only the newest one.
   After a failure this is often the next attempt, which stays `Pending` and has no message.
   So read a `Failed` migration of the VM, and the events of the migration and of the VM instance. `REASON` can be empty, and then only the events show the cause.

   ```sh
   kubectl -n <namespace> describe virtualmachineinstancemigrations.kubevirt.io <migration>
   kubectl -n <namespace> describe virtualmachineinstances.kubevirt.io <vm>
   ```

   Remove the cause, or restart the VM.
4. For a VM that cannot migrate, agree on a time with its owner and restart it with the `restart` action (see [Actions, consoles and ports](#actions-consoles-and-ports)). A reboot from inside the guest keeps the old launcher.
5. The change starts by itself when the list is empty.

## Host failure

A VM with `running: true` has the KubeVirt `runStrategy: Always`. When its
host dies, KubeVirt starts it on another host only after the host is fenced:
powered off through its BMC, or confirmed off by an admin with
`bedrock node fence <host> --confirm-powered-off`. Until then the VM stays
`Running` on the dead host, because a second copy could write the same disk.
With a verified BMC the restart follows the Setting `fencing.grace-period`
(5 minutes) plus the VM boot. The guest boots from its disk as after a power
loss. See [Host fencing](maintenance.md#host-fencing) and the runbook
[Fence a host](runbooks/fence-host.md).

### A host that is cut off for a short time

The virt-launcher pod of every VM tolerates the taints
`node.kubernetes.io/not-ready` and `node.kubernetes.io/unreachable` for
300 seconds (other pods: 30 seconds, the API server default).
After that time Kubernetes marks the pod for deletion. The deletion ends only
when the kubelet of the host answers again, and then it stops the VM, which
starts again: the guest boots as after a power loss.
So a host that is cut off from the API server (switch, cable, management
network) for less than 5 minutes keeps its VMs running when it comes back.

The toleration never makes a restart later. KubeVirt starts a VM on another
host only when its old pod is gone, and the pod of a host that does not
answer is gone only after fencing. Fencing force-deletes the pods of the
host it has powered off, whatever their tolerations. So the toleration only
decides whether a host that comes back restarts its VMs. It is the default
`fencing.grace-period` (5 minutes): a host away for longer is a fencing case.
A host that is fenced and comes back with the same boot ID stays fenced, so
a VM never runs twice.

A VM created before this release keeps the 30 s toleration on its running
pod until the VM migrates or restarts.

## Volume hot-plug

KubeVirt 1.9.0 has the feature gate `DeclarativeHotplugVolumes` in state Beta.
KubeVirt enables a Beta gate unless the cluster setting disables it.
The source is `pkg/virt-config/featuregate/active.go` and `pkg/virt-config/featuregate/feature-gates.go` (function `IsEnabled`) in the KubeVirt repository at the tag `v1.9.0`.
So the operator does not list this gate in `featureGates`.
You can add and remove Volumes in `disks` while a VM runs.

## Support containers

The operator sets the limits of the KubeVirt container `guest-console-log` to 100m CPU and 120M memory.
The KubeVirt default of 15m CPU slows the console log of a VM that writes much output.
The limits apply to each new launcher pod.
A running VM keeps its limits until the next start or migration.

## Live migration status

`status.migration` shows the newest KubeVirt migration of the VM.
It has the fields `name`, `phase`, `startedAt` and `message`.
The `phase` is the phase of the KubeVirt migration, for example `Running`, `Succeeded` or `Failed`.
The `message` holds the failure reason of a failed migration.
The `startedAt` is the creation time of the migration.
The operator reads only migrations in the namespace of the VM that name the VM.
The status is empty when the VM has no migration.

## Guest identity

A guest reads its identity from the virtual hardware.
Windows activation depends on it.

The Settings `virt.smbios.manufacturer`, `virt.smbios.product`, `virt.smbios.family`, `virt.smbios.version` and `virt.smbios.sku` set the SMBIOS values of all guests.
An empty Setting keeps the KubeVirt value.
A change of one of these Settings does not restart a running VM.
The new value applies at the next start of each VM.

`firmware.uuid` and `firmware.serial` set the UUID and the serial number of one VM.
You cannot change them, add them or remove them after the VM exists.
Without them KubeVirt derives the UUID from the VM name.

`disks[].serial` sets the serial number of one disk.
Without it the serial is a fixed value that the operator derives from the Volume name.
A serial has at most 36 characters.
`rootDisk.serial` sets the serial number of the root disk with the same rules.
It cannot change after it is set.
Without it the guest sees a serial that KubeVirt derives from the disk name.
It can hold letters, digits, dot, underscore and dash.
A change applies at the next start of the VM.

## Settings

| Setting | Effect |
|---|---|
| `virt.smbios.manufacturer`, `.product`, `.family`, `.version`, `.sku` | The SMBIOS values of all guests. The default is empty. See Guest identity. |
| `overcommit.cpu` | The number of vCPUs for each physical thread. The default is 4. |
| `overcommit.memory` | The memory overcommit ratio. The minimum is 0.1. The default is 1.0. |
| `compute.max-cores` | The largest `compute.cores` of a VM. The default is 32. |
| `compute.max-memory-mib` | The largest `compute.memoryMiB` of a VM. The default is 131072. |
| `migration.parallel` | The number of live migrations at the same time in the cluster. |
| `migration.parallel-outbound` | The number of outbound live migrations at the same time on one node. The default is 4. |
| `migration.bandwidth` | The bandwidth limit of one live migration, in bytes per second. The default is `1Gi`. |
| `migration.completion-timeout-per-gib` | The seconds for each GiB of guest memory before KubeVirt aborts a live migration. The default is 800. |
| `migration.progress-timeout` | The seconds without progress before KubeVirt aborts a live migration. The default is 150. |
| `migration.compression` | Empty or `zstd`. The default is empty. |
| `virt.eviction-strategy` | `LiveMigrate`, `LiveMigrateIfPossible` or `None`. The default is `LiveMigrateIfPossible`. See Node drains. |

The migration Settings change the KubeVirt configuration.
A running VM is not restarted and not migrated by this change.

With `migration.compression` set to `zstd`, the operator creates the KubeVirt `MigrationPolicy` `bedrock-compression`.
The policy matches all VMs and compresses the migration traffic with zstd.
The compression uses CPU on the source node and is an experimental KubeVirt feature.
When you set the Setting to empty, the operator deletes the policy.

An upgrade to this release changes the migration configuration of KubeVirt.
Before, the operator wrote only the number of migrations in the cluster, and KubeVirt used its own defaults for the rest.
Now the operator writes the four values as well: 4 outbound migrations on one node, the bandwidth `1Gi`, 800 seconds for each GiB and 150 seconds without progress.
The new values apply to the migrations that start after the upgrade.
To keep other values, set the four Settings before the upgrade.

A wrong value stops the render of the KubeVirt object.
The live object does not change.
Live migration uses the pod network on the management network.

## Instance types and preferences

KubeVirt installs the common instance types and preferences.
The operator keeps this catalog on.
The role `bedrock-instancetype-reader` lets all signed-in users read the catalog.
The role does not give any other right.

## Container AppArmor profile

containerd confines each container with its AppArmor profile `cri-containerd.apparmor.d`.
Ubuntu 26.04 sets `kernel.apparmor_restrict_unprivileged_unconfined = 1`.
With this setting the container processes get the stacked label `cri-containerd.apparmor.d//&unconfined`.
The default profile of the containerd that k0s ships allows `signal` and `ptrace` for the peer with this stacked label.
QEMU needs this to signal its own vCPU threads.

`bedrock init` and `bedrock join` install this profile unchanged before k0s starts, when AppArmor is enabled on the host.
The file is `/etc/apparmor.d/bedrock-cri-containerd`.
`apparmor.service` loads it at boot, before k0s.
containerd does not generate its own profile when a profile of that name is loaded.
The agent installs the profile again (step `containerdAppArmor`).
On a host without AppArmor the step is `Skipped`.
Bedrock does not change the sysctl, and pods stay confined.

## Limits

- A VM with dedicated CPUs needs a host with the static CPU manager policy of the kubelet. See [Dedicated CPUs](#dedicated-cpus).
- `hostDevices` needs devices that the cluster permits.
- `firmware.secureBoot` needs `firmware.uefi`.
- A VM name has at most 52 characters.
- A VM has at most 8 networks, 24 disks, 4 CD-ROMs and 16 SSH keys.
- The operator never sets `nodeName` on a pod. Use `scheduling` for placement.

## Troubleshooting

Run `kubectl describe virtualmachine <name>` and read the condition `Ready`.

| Reason | Cause | Action |
|---|---|---|
| `NotInProject` | The namespace has no project labels. | Create the object in a project namespace. |
| `InvalidSpec` | A field is wrong. | Read the message and correct the field. |
| `InvalidUserData` | The user data cannot hold the SSH keys. | Use a `#cloud-config` document. |
| `ImageNotFound` | The image does not exist. | Check the name and the scope. |
| `ImageNotReady` | The image import is not complete. | Wait or check the image status. |
| `ImageWrongType` | The image type does not fit. | Use a disk image for the root disk and an ISO for a CD-ROM. |
| `RootDiskTooSmall` | The root disk is smaller than the image. | Increase `rootDisk.sizeGi`. |
| `InstanceTypeNotFound` | The instance type does not exist. | List the cluster instance types. |
| `PreferenceNotFound` | The preference does not exist. | List the cluster preferences. |
| `SubnetNotReady` | A Subnet is missing or not ready. | Check the Subnet condition. |
| `AddressOutsideSubnet` | The `address` of a network is not in the CIDR of its Subnet. | Use an address in the CIDR. |
| `AddressReserved` | The `address` of a network is the gateway, the network address, the broadcast address or an excluded address. | Use another address. |
| `AddressInUse` | Another VM pins the `address`, a Database of the Subnet has it, or Fabric gave it to another NIC of the Subnet. | Use another address, or free the address. The operator checks again in 30 seconds. |
| `SecurityGroupNotReady` | A security group is missing or not ready. | Check the security group condition. |
| `SSHKeyNotReady` | An SSHKey is missing or not valid. | Check the SSHKey condition. |
| `VolumeNotFound` | A Volume does not exist. | Create the Volume. |
| `VolumeInUse` | Another VM uses the Volume, as a root disk or as a data disk. | Remove the Volume from one VM. |
| `RootVolumeSwapPending` | `rootDisk.volumeRef` changed while the VM instance still runs. | Stop the VM. The swap happens when the instance is gone. |
| `VolumeNotUsable` | The Volume is not ready, or its claim belongs to another object. | Wait for the Volume condition `Ready`, or rename the Volume. |
| `RestoreInProgress` | A restore holds the object. | Wait until the restore ends. |
| `NoDedicatedCPUHost` | The VM wants dedicated CPUs and no host offers them. | Turn on the static CPU manager policy on a host, see [Dedicated CPUs](#dedicated-cpus). |
| `QuotaExceeded` | The quota of the project has no room for the VM, or for one of its disks or CD-ROM drives. The message of a disk names the volume type and the limit. | For CPU and memory, stop another workload or ask for a larger quota: the VM starts by itself when the quota has room. Or stop the VM, make it smaller and start it. For a disk, see [Volume type limits](tenancy.md#volume-type-limits). |
| `Unschedulable` | No host can take the VM. The message has the reason of the scheduler, for example `Insufficient memory`. | Ask an administrator for more room: the VM starts by itself when a host can take it. Or stop the VM, make it smaller or change its `scheduling`, and start it. |
| `ApplyFailed` | The cluster refused an object. | Ask an administrator to read the operator log. The operator tries again in 30 seconds. |
| `NameConflict` | An object of another owner has a name that the operator needs, or an old disk of that name is being deleted. | Rename your Volume, Secret or snapshot, or wait until the old disk is gone. |
| `WaitingForDefaultSecurityGroup` | The default security group of the project does not exist yet. | Wait. The operator checks again in 30 seconds. |
| `SourceNotReady` | The source of a Volume is not ready. | Check the image, the snapshot or the source Volume. |
| `InUse` | A VM lists the Volume that you delete. | Remove the Volume from the VM. |
| `VolumeNotFound` on a snapshot | The Volume or its claim does not exist. | Create the Volume first. |
| `NoSnapshotClass` | No snapshot class serves the Volume. | Use a storage class with a snapshot class. |
