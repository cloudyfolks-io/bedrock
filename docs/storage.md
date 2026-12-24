# Storage keys

Bedrock runs Ceph with Rook. Ceph uses cephx keys to identify its daemons and its clients.
The setting `storage.cephx-cipher` selects the key type.

| Value | Meaning |
|-------|---------|
| `aes` | The key type of Rook 1.20. The CephCluster has no `allowedCiphers`. The `AUTH_*` health warnings are muted. This is the default of a cluster that has no setting. |
| `aes256k` | Only `aes256k` keys are allowed. The `AUTH_*` health warnings are not muted. |

## Kernel rule

The CSI drivers mount RBD and CephFS volumes with the kernel clients.
Rook says that `aes256k` CSI keys need Linux kernel 7.0 or newer.
Keep `aes` until every host runs kernel 7.0 or newer.
Bedrock checks the rule in these places:

- `bedrock init` chooses `aes256k` only when the kernel of the first host is 7.0 or newer. Otherwise it chooses `aes`.
  Set `spec.storage.cephxCipher` in the cluster config to choose it yourself.
- An adopted cluster keeps its live mode. The mode is `aes256k` when `adopt.cephx.csi.keyType` is `aes256k`.
- `bedrock join` refuses a host with a kernel older than 7.0 when the cluster uses `aes256k`.
- When you change the setting from `aes` to `aes256k` and one host reports an older kernel, Bedrock keeps `aes`.
  The condition `StorageCephxRestricted` names the host.

Rook v1.21 also requires Ceph msgr2 by default. This needs kernel 5.11 or newer.

## Change from aes to aes256k

Rook must rotate every key before it restricts the ciphers.
If a core daemon key is still `aes` when the ciphers are restricted, Ceph refuses the connection and Rook cannot update the cluster.
Bedrock does the change in two stages:

1. Stage A: the daemon generation is 2, the CSI generation is 3, the `rbdMirrorPeer` generation is 2, `keepPriorKeyCountMax` is 1, and the key type is `aes256k`.
   There is no `allowedCiphers`. The `AUTH_*` warnings stay muted. The condition `StorageCephxRestricted` is `False` with the reason `RotatingKeys`.
2. Stage B: Bedrock adds `allowedCiphers: [aes256k]` and stops muting the `AUTH_*` warnings.
   It does this only when `status.cephx` of the CephCluster shows every key at the target generation with key type `aes256k`, and `ceph auth dump-keys` lists no `aes` key.

If Bedrock cannot prove this, it stays in stage A. The message of the condition tells why.

A new cluster and an adopted cluster whose `adopt.cephx` has `allowedCiphers` go to stage B at once.
A key generation cannot go down in Rook. Do not set `aes` again after stage A started.

## Upgrade from Rook 1.20

A cluster with no `storage.cephx-cipher` setting keeps `aes`. The upgrade to Rook 1.21 does not rotate keys.
Change the setting when every host runs kernel 7.0 or newer:

```sh
kubectl patch setting storage.cephx-cipher --type=merge -p '{"spec":{"value":"aes256k"}}'
```

Watch the stages with `kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.conditions[?(@.type=="StorageCephxRestricted")]}'`.

## LVM on the hosts

The CSI driver maps the RBD image of each VM volume on the host of the VM, as `/dev/rbdN`.
For an encrypted volume it opens a LUKS mapping `/dev/mapper/luks-rbd-<volume>` on that device.
The host sees the partitions and the LVM volumes of the guest on this device.
Without a filter, the LVM tools of the host scan these devices, and udev activates the volume groups of the guests on the host.
When the host loses the Ceph cluster with a device still mapped (after `k0s reset`, or when the network stops first), I/O to the device waits forever.
`lvm2-monitor.service` then blocks the shutdown for more than 4 minutes, until systemd kills it.

Bedrock therefore keeps the LVM of every host off these devices with this filter in `/etc/lvm/lvmlocal.conf`:

```
devices {
	global_filter = [ "r|^/dev/rbd|", "r|^/dev/nbd|", "r|^/dev/mapper/luks-rbd-|" ]
}
```

`bedrock init` and `bedrock join` write it (step `lvm filter for guest volumes`), so every host has it, also with host management off.
With host management on, the agent keeps it (step `lvmFilter`).
The lines sit between the markers `# BEGIN bedrock` and `# END bedrock`.
When `lvmlocal.conf` already has a `devices` section, the lines go into that section.

The Ceph OSDs do not use LVM, and the filter does not hide the disks of the host.
On a host without lvm2 the step does nothing (`Skipped` for the agent).
When `lvm.conf` or `lvmlocal.conf` sets `global_filter`, Bedrock leaves the file alone: `init` and `join` print `skipped:` and the agent step is `Skipped`.
Then add `"r|^/dev/rbd|"`, `"r|^/dev/nbd|"` and `"r|^/dev/mapper/luks-rbd-|"` to your filter yourself.

## Reset a host with guest volumes

`k0s reset` stops the network and the Ceph clients of the host first.
An RBD device that is still mapped then waits for its I/O forever: `k0s reset` hangs, and a mount of the device blocks the shutdown.
The hosts have no `rbd` command, so `rbd unmap` is not available either.

Run `bedrock reset` instead of `k0s reset`:

```sh
kubectl drain <node> --ignore-daemonsets --delete-emptydir-data   # first, from a controller
sudo bedrock reset --yes
sudo reboot
```

`bedrock reset` does these steps, each with a timeout, and goes on when one step does not answer:

1. While k0s and the Ceph monitors still run, it force-unmounts (`umount -f -l`) every CephFS mount of the host (type `ceph` or `fuse.ceph-fuse`: pod volumes and the staging mounts of Volumes hot-plugged into VMs), unmounts (`umount -l`) the mounts of `/dev/rbd*`, `/dev/nbd*` and the LUKS mappings, detaches the loop devices that kubelet holds on them, removes the LUKS mappings of encrypted volumes (`dmsetup remove --force`), force-unmaps each RBD device through `/sys/bus/rbd/remove_single_major` (or `/sys/bus/rbd/remove`), and stops the `rbd-nbd` server of each NBD device. Each call has `--device-timeout` (30 s).
2. It stops `bedrock-agent.service`, removes the units `bedrock-agent.service` and `bedrock-vip.service` and the API VIP address that `bedrock-vip.service` added, and runs `k0s stop`. Without this, the host would put the old API VIP on its interface at every boot when the VIP does not answer a ping.
3. It disables the k0s unit (`k0scontroller.service` or `k0sworker.service`), so a reboot before `k0s reset` ends does not start the old cluster again, and releases the devices again, because kubelet can map a volume again until it stops.
4. It runs `k0s reset --data-dir /var/lib/k0s --kubelet-root-dir /var/lib/kubelet` with `--k0s-timeout` (10 minutes). Without `--kubelet-root-dir`, `k0s reset` keeps `/var/lib/kubelet` and the kubelet serving certificate of the old cluster, and the API server of a new cluster refuses that kubelet for `kubectl logs`, `exec` and metrics.
5. It removes the OVN databases `/etc/origin/ovn/ovnnb_db.db` and `ovnsb_db.db`. `ovn-central` trusts an existing database: on a new cluster it would start as a member of the old raft cluster and wait for ever for the old peers. The raft headers (`*.hdr`) stay, so a host that joins the same cluster again (for example after a control-plane restore) rejoins under its old raft server ID.
6. It removes the Open vSwitch database `/etc/origin/openvswitch/conf.db` (and its lock). `ovs-ovn` loads an existing database at its next start, so a new cluster on the host would get the bridges and ports of the old one, for example a provider bridge of a provider network the new cluster does not have, holding an interface that now serves something else. The system id (`system-id.conf`) stays.
7. It removes the CNI configuration of multus and Fabric (`/etc/cni/net.d/00-multus.conf`, `multus.d`, `01-fabric.conflist` and `/etc/cni/multus`). A new cluster installs Fabric before multus; with the old multus configuration, no pod would get a network until multus runs, and the install would stop.
8. It removes `/var/lib/rook`: the Ceph monitor stores and the Rook files of the host. Rook names the monitors of a new cluster `a`, `b`, `c` again and keeps a monitor store that is already there, so a new cluster would start its first monitor with the monitor map and keys of the old cluster. A host that joins the same cluster again gets a new store from the monitor quorum. The OSD data stays on the OSD disks. To adopt the Ceph cluster of a host later (`docs/runbooks/adopt-ceph.md`), copy `/var/lib/rook` off the host first, as that runbook says, or use `k0s reset`.
9. It removes the image archive `/var/lib/bedrock/images` and `/var/lib/bedrock/join-images.json`. `init` and `join` archive the images of their bundle again. The etcd snapshots in `/var/lib/bedrock/backups` stay.

A CephFS kernel mount that outlives the monitors makes `k0s reset` wait until its timeout, and every later `sync`, `umount` or disk wipe then waits in the kernel (D state) for ever; only a reboot ends it.

When a device does not unmap, the command names it and goes on. When `k0s reset` does not end, the command lists the RBD devices that are still mapped and the CephFS mounts that are still there, and stops. Do not run `sync`, `umount` or `sgdisk` on such a host: reboot the host, then run `sudo bedrock reset --yes` again to finish the steps after `k0s reset`. The LVM filter keeps the shutdown from waiting for the devices, and the disabled k0s unit keeps the old cluster from starting at boot.

A device does not unmap when Ceph has no monitor quorum, for example on the last host when you reset every host of a cluster. Reset the hosts with mapped guest volumes (`ls /sys/bus/rbd/devices`) while the others still run.

Drain the node first. A force unmap under a running VM gives the guest I/O errors.

`sudo bedrock reset --volumes-only` does step 1 only and keeps k0s.
A force unmount of a CephFS volume under a running pod or VM gives it I/O errors, as the force unmap does.

### What reset does with /etc/bedrock and /var/lib/bedrock

After `k0s stop`, and before `k0s reset`, `bedrock reset` copies the PKI and the configuration of the old cluster to `/var/lib/bedrock/reset-backup/<UTC time>/` and removes them.
The directory and its parent have mode `0700`; the copies keep the paths and modes of the files.
A new cluster on the host then makes its own authn CA, Secrets key and backup key.
Before this, `bedrock init` took over the authn CA and the Secrets key that it found, and the agent took over the host backup key.

| Path | What it is | Reset |
|---|---|---|
| `/var/lib/bedrock/authn` | The authn CA, its key and the webhook bearer token. | Copied, removed |
| `/etc/bedrock/authn` | The authentication config, the webhook kubeconfig and the webhook bearer of the API server. | Copied, removed |
| `/etc/bedrock/encryption` | The Secrets key, the retired keys and the markers of the agent. | Copied, removed |
| `/etc/bedrock/backup` | The host key that seals the backups, and the retired host keys. | Copied, removed |
| `/etc/bedrock/audit` | The audit policy. | Copied, removed |
| `/var/lib/bedrock/ca-backup` | The copies that `bedrock cert` made of the old k0s CAs. | Copied, removed |
| `/etc/bedrock/cluster-identity.json` | The cluster that the PKI above belongs to (see below). | Copied, removed |
| `certificate-renew`, `etcd-ship.json`, `etcd-defrag`, `ovn-backup-ok`, `image-sync.json`, `image-unnamed`, `image-links` in `/var/lib/bedrock` | Records of the agent about the old cluster. | Removed |
| `/var/lib/bedrock/backups` | The etcd snapshots. | Kept. They are sealed to the host key and the admin recipients: open them with the admin identity or with the copy of `host.key` in the reset backup. |
| `/var/lib/bedrock/depot` | A directory of older releases. | Removed |
| `/etc/bedrock/tenant-legs.nft`, `tenant-legs.applied` and `bedrock-tenant-legs.service` | The firewall that drops host-bound traffic from the tenant legs. | Kept, so the legs stay closed. The agent of the next cluster rewrites or removes it. |
| `/var/lib/bedrock/reset-backup` | The copies of earlier resets. | Kept. Delete a copy when you no longer need the keys in it. |

The copy holds the Secrets key and the authn CA key of the old cluster. Keep it like the key copies in your vault, or delete it.

`bedrock init` and `bedrock join` write `/etc/bedrock/cluster-identity.json`: the SHA-256 of the public key of the k0s CA of the cluster.
On a host where k0s does not run and has no etcd data, they check the PKI that they find before they change the host:

- `bedrock init` refuses PKI of a cluster that the record names, and PKI without a record, for example after `k0s reset` or a `bedrock reset` of an older release.
  It takes PKI that its own unfinished run made.
  A Secrets key in `/etc/bedrock/encryption` without a record is the exception: `bedrock init` keeps a key that you put there before the install (see `docs/secrets-at-rest.md`), and prints a `WARNING`.
- `bedrock join` takes only PKI of the cluster of its token, and refuses other PKI and PKI without a record.

To go on, run `sudo bedrock reset --yes`, or move the named paths off the host.

## CSI controller plugins

The RBD and the CephFS driver each run their controller plugin (`rook-ceph.rbd.csi.ceph.com-ctrlplugin`, `rook-ceph.cephfs.csi.ceph.com-ctrlplugin` in `rook-ceph`) with 2 replicas.
The controller plugin attaches volumes, so a VM migration that attaches a volume on the target host waits for it.

- The replicas prefer different hosts (preferred pod anti-affinity on `kubernetes.io/hostname`). A cluster with one ready host runs both on it; the operator moves one when another host is ready (see [Replicas that share a host](maintenance.md#replicas-that-share-a-host)).
- Each has a PodDisruptionBudget with `maxUnavailable: 1` and `unhealthyPodEvictionPolicy: AlwaysAllow`. A drain evicts one replica at a time.
- One replica is the leader (a lease of 137 s). `csi-attacher` runs with `--feature-gates=ReleaseLeaderElectionOnExit=true`, so an evicted leader hands its lease back and the other replica takes it within 26 s. Without it the other replica waited for the lease to expire: with one replica, a drain of its host held every attach for about 3 minutes.
- After a host failure, the lease expires first: attaches wait up to about 2.5 minutes.

## Placement of the metadata servers and the object gateways

With two or more OSD hosts, the file system has an active and a standby metadata server, and the object store two gateways.
Rook creates the second of each when the second OSD host registers. That host still imports its bundle images then and takes no pods, so without a rule both would run on the first host, and a failure of that host would stop the file system and the object store.
Bedrock therefore sets a pod anti-affinity on the host name in the CephFilesystem and the CephObjectStore:

- With three OSD hosts or more, the rule is required: the two never run on one host. A drain or a reboot of one host leaves another host for the moved one.
- With two OSD hosts, the rule is a preference, so a drain does not leave a metadata server or a gateway `Pending`.

A cluster installed before this rule gets it at the next reconcile of the operator. Rook then replaces the metadata server and gateway pods once, one at a time.

## Resources of the Ceph pods

Bedrock sets requests and limits on the Ceph pods in the CephCluster, CephFilesystem and CephObjectStore specs. An adopted CephCluster gets the same values.
The OSD request is equal to its limit for memory and CPU. This gives the OSD pods the Guaranteed QoS class, so the kernel kills them last.

| Setting | Default | Use |
|---|---|---|
| `storage.osd-memory` | `5Gi` | Request and limit of each OSD. |
| `storage.osd-memory-target` | `4Gi` | `osd_memory_target` of each OSD. It must be lower than `storage.osd-memory`. |
| `storage.osd-cpu` | `2` | CPU request and limit of each OSD. |
| `storage.mon-memory` | `2Gi` | Request of each mon. The limit is 1.5 times the request. |
| `storage.mgr-memory` | `1Gi` | Request of each mgr. The limit is twice the request. |
| `storage.mds-memory` | `2Gi` | Request of each metadata server. The limit is twice the request. |
| `storage.rgw-memory` | `2Gi` | Request of each object gateway. The limit is twice the request. |

The OSD memory target of 4 GiB is the value of the old ir-central-1 cluster. The limit is 25 percent higher, because an OSD can use more than its target for a short time.
The CPU requests are 500m for mon, mgr and mds, and 1 CPU (limit 2) for rgw. The old cluster used 1 CPU for mgr and 2 CPU for each OSD.
Two OSDs, one mon, one mgr, one mds and one rgw on a host request 16 GiB of memory. Size the memory of the hosts with this value and with the kubelet reservations in `docs/upgrade.md`. A lab with small nodes must lower these settings before the first install.

Bedrock also carries these settings of the old cluster:

- `rbd_blocklist_on_break_lock=false`, `rbd_blocklist_expire_seconds=60` and `mon_osd_blocklist_default_expire=60`, so a host that comes back after a crash is not blocked for an hour.
- The object gateway options `rgw_gc_max_concurrent_io=20`, `rgw_override_bucket_index_max_shards=101`, `rgw_bucket_quota_ttl=60`, `rgw_user_quota_bucket_sync_interval=60` and `rgw_user_quota_sync_interval=60`.
- The object gateway APIs `s3`, `admin` and `iam`.

Bedrock does not carry `osd_pool_default_pg_autoscale_mode=on` (this is the Ceph default), the crash collector retention (the crash collector is off), the pool option `bulk` and `enableRBDStats` (adopted pools keep them), and the dashboard.

## Disk I/O of VMs after a host failure

When a host stops without warning (power loss, hard reset), writes to the
placement groups whose primary OSD was on that host wait until Ceph marks
those OSDs down. The other OSDs report a peer down after
`osd_heartbeat_grace` (20 s) without heartbeats, so a VM whose disk has data
there stalls for about 20 to 30 seconds and then continues; no data is lost
and the VM does not restart. In the lab a VM on another host stalled 26 s
(OSD marked down 24 s after the host stopped), while a VM whose writes went
to OSDs on healthy hosts paused about 1 s. A host that shuts down cleanly
(maintenance, drain, `bedrock node` commands) marks its OSDs down at once
and causes no such stall. Bedrock keeps the Ceph defaults: a shorter grace
marks OSDs of a busy but healthy host down and moves data for nothing.

## CephFS sessions of a host that is cut off

The kernel client of each host holds one session with the active metadata server (MDS) for its CephFS mounts: pod volumes and the Volumes hot-plugged into VMs. When the host stops answering, the MDS marks the session stale after the file system's `session_timeout` (60 s) and takes back its caps, so the clients of other hosts go on. After `session_autoclose` it evicts the session and blocklists the client; a mount that comes back after that gets I/O errors on its open files, and a VM whose disk is on that mount pauses with `PausedIOError` until it is restarted.

Bedrock sets `session_autoclose` of `bedrock-fs` to the Setting `fencing.grace-period` plus 5 minutes (600 s with the default grace; the Ceph default is 300 s) and sets it again when the Setting changes. Only the fence cuts off a host that is away: it blocklists the host's addresses, among them its join address, which ends its MDS sessions at once. A host that comes back before that keeps its sessions.

One case is not covered. When the host that is cut off also runs the active MDS, the standby takes over and waits `mds_reconnect_timeout` (45 s) for the clients to reconnect; a client that is still cut off then is evicted. In the lab a 90 s cut of the host with the active MDS and a VM with a CephFS volume left that VM paused (`PausedIOError`); a restart of the VM (`virtctl restart <vm>`, or deleting its VirtualMachineInstance) recovered it. A longer reconnect timeout would stall every CephFS client of the cluster for that long whenever the host of the active MDS really dies, so Bedrock keeps 45 s. Put VM disks on RBD volumes (the `block` StorageClasses), which keep their I/O through such a cut: in the same run a VM with only RBD disks on that host ran on with no I/O error, as it did through a 3-minute cut.

## Monitor sessions after a host failure

Bedrock writes the ConfigMap `rook-config-override` in `rook-ceph` (Rook mounts it as `/etc/ceph/ceph.conf` in every Ceph pod) with:

```
[mon]
ms_connection_idle_timeout = 60
```

A monitor keeps the same address (its Service IP) when it restarts, so the other monitors cannot tell the new process from the old one. When a host stops without closing its connections (power loss, hard reset), they keep the session to its monitor: its packets go to the old pod IP, which nothing answers after the restart, and TCP retries them for about 15 minutes. While that session exists they refuse every connection of the restarted monitor as stale, so it stays `probing` and Rook replaces it after 10 minutes. With the Ceph default of 900 s the cluster had two of three monitors for 10 to 13 minutes after each single-host power loss. With 60 s the dead session is closed one to two minutes after the failure and the monitor joins the quorum as soon as it runs again. Monitors ping each other every second and clients ping them every 10 seconds, so a working session is never idle for a minute.

A monitor reads the file only when it starts, and each connection keeps the value it was created with. On a cluster installed before this setting, it takes effect when each monitor restarts (an upgrade of Ceph or Rook does that). To apply it at once, restart the monitors one at a time and wait for the quorum after each:

```
kubectl -n rook-ceph rollout restart deploy/rook-ceph-mon-<id>
kubectl -n rook-ceph rollout status deploy/rook-ceph-mon-<id>
```

Bedrock owns the `config` key of this ConfigMap and writes it back on each reconcile.

## Volume types

A VolumeType is a kind of block storage that an administrator offers.
A Volume names it in `spec.type`, a VirtualMachine in `spec.rootDisk.type`.
A project never names a StorageClass.
Every signed-in user can read the VolumeTypes. Only an administrator writes them.

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VolumeType
metadata:
  name: fast
spec:
  description: A type for databases.
```

The name is a DNS label of at most 40 characters.

Bedrock creates the type `block` and never changes it afterwards. It cannot be deleted.
Its class is the StorageClass `block` of the storage add-on.
For every other type Bedrock keeps the StorageClass `vt-<name>`, with the provisioner and the parameters of the class `block`.
A type without `deviceClass` and `erasureCoded` uses the same pool as `block`.
See [Pools by device class and erasure coding](#pools-by-device-class-and-erasure-coding).

A type is open to projects like its class, see [Storage classes](tenancy.md#storage-classes).
The class of a new type is open. To close a type, label its class.

```
kubectl label storageclass vt-fast storage.bedrock.cloudyfolks.io/open-to-tenants=false --overwrite
```

A disk without a type gets the type of its source, when it has a snapshot or a Volume as source.
Otherwise it gets the type that the Setting `storage.default-volume-type` names, `block` by default.
A disk gets its type once, when its claim is made. A later change of the Setting moves no disk.
`status.type` of a Volume shows the type. A VolumeSnapshot records it in `status.volumeType`.

The type of a disk cannot be added, changed or removed.
To move a data disk to another type, detach it, create a Volume with `source.volumeRef` and the new `type`, and attach the new Volume.
A root disk that is a claim of its VM cannot move this way.
A snapshot restores only into its own type.

| Reason of `Ready` | Object | Meaning |
| --- | --- | --- |
| `Ready` | VolumeType | New disks can use the type. |
| `StorageNotReady` | VolumeType | The storage add-on has no class `block` yet. |
| `DefaultDeviceClassRequired` | VolumeType | Its pool would overlap other pools. Set `storage.device-class` and wait until it is applied. |
| `DeviceClassNotFound` | VolumeType | No OSD that is up has the device class. |
| `NotEnoughHosts` | VolumeType | The hosts of the device class are too few for the pool or its new replicas. |
| `NotEnoughReplicas` | VolumeType | The type is erasure coded and `storage.replicas`, or the pool with its image headers, is below 3. |
| `PoolNameTaken` | VolumeType | A pool with the name that the type needs exists and Bedrock did not make it. |
| `PoolNotReady` | VolumeType | Rook still makes the pool, or Ceph is not healthy or cannot be read. |
| `PoolNotEmpty` | VolumeType | The type is being deleted. Its pool holds data, or Rook has not deleted it yet. |
| `KeyNotReady` | VolumeType | The Secret of the volume key has no passphrase or is being deleted. |
| `KeyMissing` | VolumeType | The volume key is gone or is another key than before. See [The volume key](secrets-at-rest.md#the-volume-key). |
| `InUse` | VolumeType | The type is being deleted and a PersistentVolume, a claim, a DataVolume, a snapshot or the Setting uses it. The message says which kind. The operator log names the object. |
| `VolumeTypeNotFound` | Volume, VirtualMachine | The type does not exist. |
| `VolumeTypeNotReady` | Volume, VirtualMachine | The type is not ready or is being deleted. |
| `TypeMismatch` | Volume | `spec.type` differs from the type of the source snapshot. |
| `TooSmallForEncryptedCopy` | Volume, VirtualMachine | An encrypted disk that copies an image or a plain volume needs at least 1 GiB more than its source. |
| `QuotaExceeded` | Volume, VirtualMachine | The storage quota of the project refuses a claim of the disk. A disk that cannot grow keeps its size and stays ready. |

A type holds back only a disk that has no claim yet. A disk that exists keeps working.

A project and a tenant can limit the storage of each type, see [Volume type limits](tenancy.md#volume-type-limits).

## Disk limits

A type can limit how fast a disk of the type is read and written.

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VolumeType
metadata:
  name: block
spec:
  limits:
    readIOPS: 5000
    writeIOPS: 2000
    readBytesPerSecond: 200Mi
    writeBytesPerSecond: 100Mi
```

A field that is not set is not limited.
The IOPS fields take 100 or more, the byte fields 1Mi or more.
The limits can be added, changed and removed at any time.
The type `block` takes limits too.

The agent of each host sets them with `io.max` of cgroup v2, on the cgroup of the VM or pod, for the device of the disk.
The device of an encrypted disk is its LUKS mapping.
KubeVirt has no setting for this, and the QoS of Ceph CSI needs a restart of the pod and does not reach the disks of a VM that are attached while it runs.

- The limits apply in the namespaces of projects and tenants: to the root disk and the attached disks of a VM, and to the pods that use a claim of the type, except Kata pods. The pods of the platform are not limited.
- Each limit is per disk and per VM or pod. Two disks of a VM each get the limit. A disk that two VMs share gives each of them the limit.
- A claim of the class `block` takes the limits of the type `block`, also when Bedrock or an operator made it: CD-ROM disks, the disks of managed databases and of cluster workers.
- The pods that copy data into a new disk in a project are limited too, so a limit makes such a copy slower.
- A change reaches running VMs and pods within seconds. No restart is needed.
- A VM or pod that starts, or a VM that migrates, is unlimited for a short moment. While the agent of a host does not run, new VMs and pods on it stay unlimited and the others keep their limits.
- Reads and writes through the page cache count too. The writes of the journal of a filesystem volume do not.
- A Kata pod is not limited: Kata does its disk I/O outside the cgroup of the pod. Containers with a volume are Kata pods by default, and so are the etcd pods of a highly available managed cluster, whose disks are of the type `block`.
- File shares and buckets have no limits.

A disk that the agent cannot limit stays unlimited. Nothing is stopped or refused.
The condition `IOLimitsApplied` of the Host says so:

| Reason | Status | Meaning |
| --- | --- | --- |
| `Applied` | `True` | Every limit of the host is set. |
| `KataNotLimited` | `True` | Every other limit is set. The message names the Kata pods that have a disk of a limited type. |
| `IOControllerUnavailable` | `False` | cgroup v2 of the host has no io controller. No disk of the host is limited. |
| `ApplyFailed` | `False` | The message names the pods whose disks are not limited, and why. |

```sh
kubectl get host <name> -o jsonpath='{.status.conditions[?(@.type=="IOLimitsApplied")]}'
cat /sys/fs/cgroup/kubepods*/<the slice of the pod>/io.max   # on the host
```

## Encrypted volume types

A type with `encryption` keeps its disks encrypted in Ceph with LUKS2.

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VolumeType
metadata:
  name: secure
spec:
  encryption:
    key: Platform
```

`Platform` is the only value: one key of the platform protects all encrypted volumes.
Each volume has its own random passphrase.
Ceph keeps it in the metadata of the RBD image, encrypted with the platform key.
The host of the VM opens the volume, so the guest sees plain data and the OSDs see only encrypted data.

Bedrock makes the platform key when the first encrypted type needs it.
A cluster that [adopts a Ceph cluster](runbooks/adopt-ceph.md) makes none: you create it.
Export it at once: without it, the data of every encrypted volume is lost.
See [The volume key](secrets-at-rest.md#the-volume-key).

The `encryption` of a type cannot be added, changed or removed.
The type `block` has no encryption.
`encryption` works with `deviceClass` and `erasureCoded`.

The LUKS header takes 16 MiB of each disk.
The guest sees that much less than the size of the volume.
So a disk that copies a plain source, an image or a volume, must be at least 1 GiB larger than the source.
Such a copy writes every byte, also the empty ones.
A clone or a snapshot restore inside one encrypted type needs no extra size and shares its blocks.
A copy from an encrypted volume to a plain type copies every byte too.
The source of a copy between plain and encrypted must be detached.

A disk of an encrypted type that starts from an image needs a source claim of the image.
While a type encrypts, Bedrock keeps one claim `<snapshot>-source` for the current golden snapshot of every image,
in the namespace of the image. It has the size of the golden copy and counts in the storage quota and the
metered storage of the project of the image.
When the quota refuses it, the image stays usable for plain disks, and encrypted disks report
`ImageNotReady` or `SourceNotReady` until there is room.
Bedrock removes the claim of an older snapshot when no copy reads it, and all claims when no type encrypts.

These are not encrypted:

- Images, their golden snapshots and their source claims.
- The memory of a VM, and the VM state that KubeVirt stores.
- CD-ROM disks.
- File shares and buckets.
- Managed databases, clusters and the registry.
- Claims that name no volume type.

An Image cannot be made from an encrypted volume. It reports `EncryptedSource`.
Expanding an encrypted disk works while its VM runs.

## Pools by device class and erasure coding

A type can keep its data on one kind of disk, and erasure coded.

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VolumeType
metadata:
  name: bulk
spec:
  deviceClass: hdd
  erasureCoded:
    dataChunks: 4
    codingChunks: 2
```

`deviceClass` is the CRUSH device class of the OSDs, such as `hdd`, `ssd` or `nvme`.
`ceph osd tree` shows the class of each OSD.
`dataChunks` is 2 to 8 and `codingChunks` is 2 to 4.
Neither field can be changed. The type `block` takes neither.

Each layout has its own pool, which all types of that layout share.

| Type | Image headers and metadata | Data |
| --- | --- | --- |
| Neither field | `bedrock-block` | `bedrock-block` |
| `deviceClass` | `bedrock-class-<class>` | `bedrock-class-<class>` |
| `erasureCoded` | `bedrock-block` | `bedrock-ec-<k>-<m>` |
| Both | `bedrock-class-<class>` | `bedrock-ec-<k>-<m>-<class>` |

The failure domain is the host.
An erasure coded type needs `storage.replicas` 3 or more, because its image headers and metadata are in a replicated pool.
A replicated pool needs `storage.replicas` hosts with the class.
An erasure coded pool needs `k+m` hosts with the class.
Bedrock makes no pool before the hosts are there.
With `k+m` hosts, writes go on while one host is off, but Ceph cannot rebuild the missing chunks on another host.
One more host lets it.

Bedrock makes and deletes pools only while `ceph status` shows `HEALTH_OK` and every placement group is `active+clean`.
It never takes over or deletes a pool that it did not make.
A pool never loses replicas. It gains replicas when its class has enough hosts.

Deleting the last type of a layout deletes its pool, when the pool is empty.
A deleted type that is still in use counts as a type of its layout.
Bedrock checks this itself: an erasure coded pool may hold only the objects that `rbd pool init` writes, and a replicated pool no image, snapshot or image in the trash.
Only the operator can delete a `CephBlockPool` of a volume type; everyone else is refused.
Rook looks for images in the pool itself, so it would take a full erasure coded pool for an empty one and delete the data.
Do not remove the label `bedrock.cloudyfolks.io/volume-pool` from such a pool: it is what protects it.

### Device class of the other pools

A pool on all devices and a pool on one class overlap.
Ceph then stops scaling the placement groups of both.
So before a type can name a class, every pool needs a class.
The Setting `storage.device-class` gives the pools of Bedrock one: `bedrock-block`, the pools of the file system and of the object store, and the pool `.mgr` of Ceph.

```sh
kubectl patch setting storage.device-class --type=merge -p '{"spec":{"value":"ssd"}}'
```

**Setting it moves data.** On a cluster with data this takes hours and slows the disks.
Bedrock applies it only when the cluster is healthy, the class has enough hosts for every pool, and these hosts can hold every copy of the data below 85 percent.
A small host limits what they hold, because each copy is on another host.
An erasure coded pool cannot move to a class later.
Set `storage.device-class` before you make the first erasure coded type, or delete such types first.
The condition `StorageDeviceClass` of the Cluster shows where this stands.

| Reason | Meaning |
| --- | --- |
| `NotSet` | The Setting is empty and the pools use all devices. |
| `Applying` | Rook and Ceph move the pools to the class. The message names what is missing. |
| `Applied` | The CRUSH rule of every pool of Bedrock takes the class and every placement group is `active+clean`. |
| `Kept` | The Setting is empty and the pools keep the class that they have. |
| `AdoptedCluster` | Bedrock does not move the pools of an adopted cluster. |
| `CephUnreadable`, `CephNotHealthy` | Bedrock waits and changes nothing. |
| `DeviceClassNotFound`, `NotEnoughHosts`, `NotEnoughCapacity` | The class cannot hold the pools. |
| `ErasureCodedPoolWithoutClass` | An erasure coded pool uses all devices. |

An empty value moves nothing back.
A pool with a device class keeps its replicas when you lower `storage.replicas`.
A new value moves the pools again, under the same rules.
Erasure coded pools keep the class that they got.

An adopted cluster keeps its CRUSH rules.
A type with a class works there only when every pool of the cluster already has a class.

Pools that somebody else made are not changed. Give them a class yourself.

### Disks across layouts

A disk that starts from an image shares the blocks that it never writes with the image, in `bedrock-block`.
So part of the data of a typed disk stays replicated on the class of `bedrock-block`.

A Volume with `source.volumeRef` and a type of another layout, or from plain to encrypted or back, copies every byte.
The source must be detached; until then the Volume reports `SourceInUse`.
An Image that you make from a Volume of a typed pool can keep blocks in that pool.
The pool then stays and the deletion of the type reports `PoolNotEmpty` until the Image is gone.

Buckets and file shares have no types.

### Usable space

Disks are thin: a volume takes space only for the blocks that were written, and a clone only for the blocks that differ.
Quotas count the requested size, so the sum of the quotas can be larger than the space.
Deleted blocks are free again when the guest trims them.

| Layout | Usable of the raw space of its class | Hosts | Host failures without data loss, with `storage.replicas` 3 |
| --- | --- | --- | --- |
| 1 replica | 100 % | 1 | 0 |
| 3 replicas | 33 % | 3 | 2 |
| Erasure coded 2+2 | 50 % | 4 | 2 |
| Erasure coded 4+2 | 67 % | 6 | 2 |
| Erasure coded 6+3 | 67 % | 9 | 2 |
| Erasure coded 8+4 | 67 % | 12 | 2 |

The image headers limit what an erasure coded layout survives: it survives the smaller of `codingChunks` and `storage.replicas` minus 1 host failures.
So 6+3 survives 3 failures with 4 replicas, and 8+4 survives 4 with 5.
Lowering `storage.replicas` also lowers the replicas of a `bedrock-block` without a device class, and with it what the erasure coded disks with headers there survive.

All pools of one class share its space.
Plan to stay below 85 percent of it, where Ceph warns, and keep free space for the data of one failed host.
Hosts of unequal size limit the space: every object needs as many hosts as the pool has copies or chunks.
An erasure coded pool stores small objects less efficiently, and writes to it are slower.

## File shares

A FileShare is shared file storage of a project. Containers and VirtualMachines read and write it at the same time.
See [Containers](containers.md#file-shares) and [File shares in virtual machines](#file-shares-in-virtual-machines).

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: FileShare
metadata:
  name: web-data
spec:
  sizeGi: 10
```

The name is a DNS label of at most 36 characters.
`sizeGi` can only grow.

Bedrock creates the claim `share-<name>` in the project: `ReadWriteMany`, mode `Filesystem`, class `filesystem`.
Ceph CSI makes a CephFS subvolume with a quota of that size.
The host mounts the subvolume, so the Subnet of a Container or a VM does not matter.
No workload needs a route to Ceph.
A share belongs to one project, and another project cannot mount it.

The share counts in the project quota `fileStorage` and in `storage`. See [Quota](tenancy.md#quota).

A share has no I/O limits, no encryption and no snapshots.
No backup holds its data.
Deleting the FileShare deletes the data.
The delete waits while a Container or a VirtualMachine names the share.
A stopped VM counts too.
It also waits while a running VM still mounts a share that its spec no longer names.
Remove the share from `spec.shares` of each such Container and VM, and restart such a running VM, to finish it.
While the delete waits, the data stays usable.
The claim has no owner reference to the share: the operator deletes it when the wait ends.
This is true for every propagation policy: `Foreground`, `Background` and `Orphan`.
So `kubectl delete --cascade=foreground` and Argo CD do not take the data of a used share.
`--cascade=orphan` does not keep the data after the wait.

Do not remove the finalizer of a FileShare by hand.
The claim and its data then stay until you delete the claim or its namespace.
A new FileShare with the same name in the project takes over that claim and its data.
Delete the claim first when the new share must be empty.

A Volume, or the disk of a VM, cannot take the name of the claim of a share.
Such a Volume or VM reports `NameConflict`.
A Volume cannot clone a claim that is not a block disk.

| `status.phase` | Meaning |
| --- | --- |
| `Pending` | The claim is not bound yet. |
| `Available` | The share is ready. |
| `Resizing` | The share is ready and grows to `sizeGi`. `status.actualSizeGi` shows the size now. |
| `Failed` | The claim lost its volume. |

| Reason of `Ready` | Meaning |
| --- | --- |
| `Bound` | The share is ready. |
| `Pending` | The claim is being created. |
| `NameTaken` | A claim or a DataVolume with the name `share-<name>` exists and does not belong to the share, or the claim is being deleted. Remove it, wait until it is gone, or use another name. |
| `QuotaExceeded` | The project quota refuses the claim or its growth. A share that is bound stays ready. |
| `InUse` | The share is being deleted and a Container or a VirtualMachine uses it. The message names them. |
| `ClaimLost` | The claim lost its volume. |
| `NotInProject` | The namespace is not a project namespace. |

## File shares in virtual machines

A VirtualMachine mounts FileShares of its namespace through virtiofs.

```yaml
spec:
  shares:
    - shareRef: web-data
```

A VM takes at most 8 shares, and each one once.
The operator turns on the KubeVirt feature gate `EnableVirtioFsStorageVolumes`, which is Alpha in KubeVirt 1.9.
The guest sees each share as a virtiofs device whose tag is the name of the share.

Adding or removing a share of a running VM applies at its next start.
Until then the VM shows `RestartRequired`.
KubeVirt cannot hot-plug a file system.

The VM waits while a share is missing (`ShareNotFound`) or not ready (`ShareNotReady`).
A share that the VM already mounts holds back no change.

The name of a share must not be the name of a device of the VM.
These names are refused with `InvalidSpec`: `rootdisk`, `cloudinit`, `cdrom-<n>` and `vol-<hash>` of the drives of the VM, the names of the volumes of the launcher pod (such as `private`, `public`, `sockets` and `vm-state`) and the directories of the launcher image (such as `usr` and `var`).

### Mount in the guest

A Linux guest needs a kernel with the `virtiofs` module (Linux 5.4 or later):

```sh
mkdir -p /mnt/web-data
mount -t virtiofs -o nosuid,nodev web-data /mnt/web-data
```

For every boot, add this line to `/etc/fstab`:

```
web-data /mnt/web-data virtiofs nosuid,nodev,nofail 0 0
```

Other workloads of the project write to the share, so `nosuid,nodev` keeps a setuid program or a device node that they put there from giving root in the guest.

Bedrock puts nothing into the guest.
With cloud-init, write the line with `runcmd`:

```yaml
#cloud-config
runcmd:
  - mkdir -p /mnt/web-data
  - echo 'web-data /mnt/web-data virtiofs nosuid,nodev,nofail 0 0' >>/etc/fstab
  - mount /mnt/web-data
```

cloud-init runs `runcmd` on the first boot only.

A Windows guest needs [WinFsp](https://github.com/winfsp/winfsp/releases) and the virtiofs driver and service of the [virtio-win](https://github.com/virtio-win/virtio-win-pkg-scripts) guest tools.
The `VirtioFsSvc` service mounts one share.
For several shares, the [virtio-win wiki](https://github.com/virtio-win/kvm-guest-drivers-windows/wiki/Virtiofs:-Shared-file-system) describes one instance for each tag.
Windows guests are not tested.

### Owners and modes

Every user of the guest creates files where its permissions in the guest allow it.
The share keeps the user, the group and the mode that the guest gives a file, and the guest checks them like on a local disk.
Containers see the same numbers.

The root of a share belongs to user 0 and group 107, with mode 2775.
So in the guest only root and the members of group 107 can create a file there.
For a program that runs as its own user, such as a web server, create a directory as root and give it to that user:

```sh
mkdir /mnt/web-data/www
chown www-data /mnt/web-data/www
```

`chown` with only a user keeps the group 107 and the setgid bit of the directory, so new files in it get the group 107.

Root in the guest has on the share what root in a container has: it reads, changes and gives away every file.
It cannot create device nodes, and extended attributes and ACLs do not work.

A container can change a file of another user only when the mode allows it.
Every container with the share is in group 107, so set a mode such as 0664 (`umask 002`) on files of group 107 that both sides change.

Do not change the group or the mode of the root of a share with `chown` or `chmod` on the mount.
The next pod that starts with the share then gives every file the group 107 again and adds read and write for the owner and the group. See [Containers](containers.md#file-shares).

A VM can do all this because its launcher pod runs `virtiofsd`, the program that serves a share to the guest, as root.
KubeVirt runs it as user 107, and Bedrock changes that with the `MutatingAdmissionPolicy` `bedrock-file-share-virtiofsd` when the pod is created.
It runs with the capabilities `CHOWN`, `DAC_OVERRIDE`, `FOWNER`, `FSETID`, `SETGID` and `SETUID`, and drops the `SETPCAP` that the pod also adds once it has started.
The policy changes only the container that KubeVirt 1.9 renders.
If a later KubeVirt renders another one, a VM that starts with it lets only users 0 and 107 of the guest create files.

A running VM must not move from `virtiofsd` as root to `virtiofsd` as user 107.
The guest then gets I/O errors on open files and loses access to the files of its users, although the migration reports success.
The `ValidatingAdmissionPolicy` `bedrock-file-share-migration-targets` refuses a migration target of a VM with a share unless `virtiofsd` runs as root in it.
The migration stays `Pending`, the VM keeps running on its node, and its `VirtualMachineInstance` has a `FailedCreate` event.
This also holds after a KubeVirt upgrade that renders another container: [host maintenance](maintenance.md#host-maintenance) cannot move such a VM until a version of Bedrock changes that container too.
Before you remove these policies, stop the VMs with a share, or restart each one after the removal and before it migrates.

A start of the VM does not change the files of the share: the launcher pod has the `fsGroupChangePolicy` `OnRootMismatch`, like a pod of a Container.

### Resources, migration and backups

Each share adds one container to the launcher pod of the VM.
It requests 10m CPU and 1M memory, is limited to 100m CPU and 80M memory, and counts in the compute quota of the project.
A VM with dedicated CPUs requests its limits of CPU and memory.

A VM with a share can live-migrate, so [host maintenance](maintenance.md#host-maintenance) moves it like any other VM.
A file that was deleted while the guest still held it open gives I/O errors after a migration.

A VM snapshot and a VM backup do not hold the data of a share.
A restored VM mounts the share that has that name at that time, and waits when there is none.
