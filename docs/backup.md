# Backup and restore

Bedrock backs up VMs with Velero. An admin sets one backup target. A tenant
backs up a VM with `VirtualMachineBackup`. A tenant restores a VM with
`VirtualMachineRestore`. The controller hosts also take etcd snapshots.

## What is backed up

The claim of a [file share](storage.md#file-shares) has the label `velero.io/exclude-from-backup: "true"`.
No backup holds it.
The Velero plugin for KubeVirt refuses a VM with a claim that a backup excludes.
So the backups of a VM with a file share carry the label `velero.kubevirt.io/metadataBackup`, which skips that check.
The data of the disks is backed up as for any other VM.
A restored VM mounts the share that has that name at that time.

A backup of a VM contains these objects:

- The Bedrock `Volume` objects that the VM uses.
- The KubeVirt VM and its related objects.
- The Secret `<vm>-cloudinit`. Bedrock creates it from the cloud-init data of
  the VM.
- The data of all disks.

A backup also holds a copy of the Bedrock `VirtualMachine` spec. Velero cannot
back up the Bedrock `VirtualMachine` object. The Velero plugin for KubeVirt
changes every object named `VirtualMachine` and removes the fields that it
does not know. So Bedrock excludes the object from the backup. Bedrock writes
the copy to the annotation `bedrock.cloudyfolks.io/virtual-machine` of the
Velero backup. Velero stores the Velero backup in the backup target. The copy
stays with the backup.

Bedrock also writes the [volume types](storage.md#volume-types) of the disks
to the annotation `bedrock.cloudyfolks.io/volume-types` of the Velero backup.
A backup does not hold a type back from being deleted.

The copy holds these fields:

- The name and the namespace of the VM.
- The `spec` of the VM.
- Two labels that Bedrock owns: `bedrock.cloudyfolks.io/backup-vm` and
  `velero.io/exclude-from-backup`.

The copy does not hold any other label or annotation. It does not hold the
status, the `managedFields`, the uid, the resource version, the owner
references or the annotation `restore-hold`.

The copy can be at most 200 KiB. If it is larger, Bedrock does not write it.
The backups go on without the copy. The `VirtualMachineBackup` gets the
condition `SpecCopied` with the status `False` and the reason
`VirtualMachineSpecTooLarge`. A backup without the copy cannot restore a
deleted VM. The condition goes away when the spec is small enough again.

The Secret that `spec.cloudInit.secretRef` names is not part of the backup.
Keep that Secret. If it is missing after a restore, the VM reports
`InvalidUserData` until you create it again.

Velero copies the disk data with CSI snapshots. The node agent of Velero
moves the data to the backup target.

A backup does not contain network objects. It does not contain objects that
have no namespace.

A snapshot of a running VM disk is crash-consistent. Bedrock does not freeze
the guest file system.

## Set the backup target

Velero writes backups to S3-compatible object storage. Set the target in the
Setting `backup.target`. Use this form:

```
s3://<endpoint>[:<port>]/<bucket>[/<prefix>][?region=<region>][&insecure=true]
```

These examples are valid:

```
s3://s3.eu-west-1.amazonaws.com/my-bucket/bedrock/prod?region=eu-west-1
s3://storage.example.com/bucket-1
s3://seaweedfs.backup-e2e.svc:8333/bedrock-backups?insecure=true
```

The connection uses HTTPS. Add `insecure=true` to use plain HTTP. The default
region is `us-east-1`. Do not put credentials in the URL. Bedrock refuses
a URL with credentials.

A bucket name has 3 to 63 characters. It uses lowercase letters, digits,
dots and hyphens.

NFS targets are not supported. Velero has no NFS store. To use an NFS
export, put an S3 gateway in front of it. Then use the `s3://` address of the
gateway.

Put the credentials in a Secret in the namespace `bedrock-system`. The Secret
has these keys:

| Key | Required | Meaning |
|---|---|---|
| `access-key-id` | yes | S3 access key |
| `secret-access-key` | yes | S3 secret key |
| `repository-password` | yes | Password of the backup repository |
| `ca.crt` | no | PEM certificate of a private CA |

Keep the value of `repository-password`. A restore on a new cluster needs
it. Without the password, nobody can read the backups.

Create the Secret and set the two Settings:

```
kubectl -n bedrock-system create secret generic backup-credentials \
  --from-literal=access-key-id=<key> \
  --from-literal=secret-access-key=<secret> \
  --from-literal=repository-password=<password>
kubectl patch setting backup.credentials-secret --type merge \
  -p '{"spec":{"value":"backup-credentials"}}'
kubectl patch setting backup.target --type merge \
  -p '{"spec":{"value":"s3://storage.example.com/bucket-1"}}'
```

The controller creates the Velero backup location `default`. Read the result:

```
kubectl get setting backup.target -o jsonpath='{.status.conditions}'
kubectl get events -A --field-selector involvedObject.name=backup.target
kubectl -n velero get backupstoragelocation default
```

If the URL or the Secret is not valid, the controller changes nothing. It
raises a warning event on the Setting. The event never shows secret values.

If you empty `backup.target`, the controller removes the backup location and
the credential Secrets that it created.

Velero keeps one `BackupRepository` per project namespace and location
(for example `acme-prod-default-kopia`). When the location is deleted, Velero
marks them `NotReady` ("re-establish on BSL change, create or delete") and does
not notice a new location with the same name, so the first backups after you
empty `backup.target` and set it again would fail. The controller therefore
deletes the repositories of the location `default` when it removes the
location, and the repositories that are older than the location when it sets
it up. It raises the event `StaleRepositoriesRemoved` on the Setting. A
`BackupRepository` holds no data: the next backup makes a new one, which
connects to the repository in the bucket or creates it.

## Back up a VM

Create a `VirtualMachineBackup` in the project namespace. This example makes
one backup:

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineBackup
metadata:
  name: web-once
  namespace: acme-prod
spec:
  vmRef: web
  target: default
```

This example makes a backup every day at 02:00 UTC. It keeps the newest 7:

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineBackup
metadata:
  name: web-daily
  namespace: acme-prod
spec:
  vmRef: web
  target: default
  schedule: "0 2 * * *"
  keep: 7
```

The rules are:

- `target` is `default`. Only the target in the Settings exists.
- `schedule` has five cron fields in UTC. Descriptors such as `@daily` are
  not allowed.
- A schedule fires at most once per hour. `* * * * *` and `*/5 * * * *` give
  `Ready=False` with the reason `ScheduleTooFrequent`.
- `keep` is a count. The default is 7. The maximum is 365.
- A one-shot backup is created once. If it fails, Bedrock does not retry it.
  Delete the object and create it again.
- A one-shot backup is kept for 30 days.

Read the status:

```
kubectl -n acme-prod get virtualmachinebackup web-daily -o yaml
```

The field `status.phase` is `Pending`, `InProgress`, `Completed` or
`Failed`. The field `status.lastBackup` is the time of the newest completed
backup. The field `status.backups` lists the newest completed backups, up to
365, the most that `keep` allows. Each
entry has an `id`, a `time` and `sizeBytes`.

When you delete a `VirtualMachineBackup`, Bedrock deletes its schedule and
its stored backups.

- Velero deletes a backup through the backup target. While a deletion fails,
  Bedrock asks again and raises the warning event `BackupDeletionFailed` with
  Velero's error. After 10 minutes it lets the object go with the warning
  event `BackupsLeftBehind`; the backups left stay in the target.
- When the backup target no longer exists (`backup.target` is empty, or the
  Velero location `default` is gone), Velero cannot delete anything. Bedrock
  then lets the object go at once and raises the warning event
  `BackupTargetGone` with the names of the backups. The operator does not
  delete Velero backups itself, so their objects stay in the `velero`
  namespace and their data in the old bucket. If you set the same target
  again, Velero deletes them, with their data, when they expire (30 days for
  a one-shot backup, a year for a scheduled one). Otherwise delete them by
  hand: `kubectl -n velero delete backup <name>` and the objects in the old
  bucket.
- A `VirtualMachineBackup` owns only its own Velero backups. Bedrock labels
  each Velero Backup and Schedule with the UID of the object
  (`bedrock.cloudyfolks.io/backup-uid`), and the Velero Backup of a one-shot
  backup has a name made from that UID. A new `VirtualMachineBackup` with the
  name of a deleted one takes a new backup; it does not count, show or delete
  the backups left by the old one. A Velero backup made by an older release
  has no UID label: it belongs to the object of its name only if it was
  created after that object.

A backup of an [encrypted disk](storage.md#encrypted-volume-types) reads the
decrypted data. The backup repository keeps it under the repository password,
not under the volume key. A restore writes the data into a new disk of the same
type, under the volume key of the cluster that restores.

## Backups stay when the VM is deleted

A backup outlives its VM. If you delete the Bedrock `VirtualMachine`, Bedrock
keeps its `VirtualMachineBackup` objects and its Velero backups. Bedrock
deletes a `VirtualMachineBackup` in only two cases:

- You delete the `VirtualMachineBackup`.
- You delete the project namespace.

While the VM does not exist, these rules apply:

- Bedrock pauses the Velero schedule. No new backup starts. `Ready` is
  `False` with the reason `Paused`. The message says that the VM does not
  exist.
- A one-shot backup has no schedule. Its `Ready` is `False` with the reason
  `VirtualMachineNotFound`.
- Bedrock does not remove old backups.
- The list `status.backups` keeps its entries. Bedrock does not refresh the
  list while the VM does not exist.

Bedrock also pauses the schedule and does not remove backups while a restore
holds the VM. `Ready` is `False` with the reason `Paused`. The message names
the restore. A one-shot backup that you create while a restore holds the VM
waits. It has the reason `Paused`. It does not back up a half-restored VM.

Bedrock pauses the schedule even when the backup target is not available.

Bedrock starts the schedule again when the VM exists and the hold is gone. A
schedule that starts again does not run the backup that it missed. It waits
for the next time in the cron expression.

Velero removes a backup when its time to live ends. A one-shot backup lives 30
days. A backup that a schedule makes lives one year. This is also true when
the VM does not exist. A backup that Velero removed gives `BackupNotFound`
when you restore it.

Retention keeps the newest backups, as many as `keep`. A
`VirtualMachineRestore` pins the backup that it names. While the restore
object exists and its phase is not `Completed`, retention does not delete that
backup. A restore in the phase `Failed` keeps its pin until you delete the
restore object. To keep an old backup, keep a `VirtualMachineRestore` that
names it. After a failed restore, the next backups of the schedule are
backups of the new VM. They remove the older backups after `keep` periods. A
restore object that names a good backup stops this.

A schedule keeps the copy of the VM spec current. When the VM changes,
Bedrock writes the new copy to the schedule. Each backup that the schedule
makes gets the copy that was current at that time.

## Restore a VM

A `VirtualMachineRestore` names a `VirtualMachineBackup` in the same project
and one backup `id` from its status.

This example replaces a VM with a backup:

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineRestore
metadata:
  name: web-again
  namespace: acme-prod
spec:
  backupRef: web-daily
  backupID: <id from status.backups>
  replace: true
```

Bedrock deletes the KubeVirt VM, the data volumes and the claims of the VM.
Then Velero restores them from the backup. The Bedrock `VirtualMachine`
object stays as it is.

A restore needs the volume types of the disks in the backup. While one of them
does not exist or is not ready, the restore has the phase `Pending` and the
reason `VolumeTypeMissing`, and Bedrock changes nothing. The message names the
type. An administrator creates a VolumeType with that name again, and the
restore goes on.

A restore with `replace: true` also needs room in the storage quota for the
disks of the VM. While the project is over a limit without them, the restore
has the phase `Pending` and the reason `QuotaExceeded`, and Bedrock changes
nothing. The message names the limit. This is so for a type that has the limit
`0`, see [Volume type limits](tenancy.md#volume-type-limits). Raise the limit
or delete other disks, and the restore goes on.

This example restores a VM after you deleted it:

```yaml
apiVersion: storage.cloudyfolks.io/v1alpha1
kind: VirtualMachineRestore
metadata:
  name: web-recover
  namespace: acme-prod
spec:
  backupRef: web-daily
  backupID: <id from status.backups>
  targetName: web
```

When the Bedrock `VirtualMachine` does not exist, Bedrock does these steps:

1. It reads the copy of the VM spec from the Velero backup. If the copy is
   missing, the restore gets the phase `Failed` and the reason
   `VirtualMachineSpecMissing`. Backups from older releases have no copy.
   Bedrock creates nothing in this case. Create the VM again by hand. Then
   restore with `replace: true`.
2. It creates the Bedrock `VirtualMachine` from the copy. The new object has
   the annotation `bedrock.cloudyfolks.io/restore-hold`. The compute
   controllers do not change the underlying objects while the annotation is
   present.
3. It waits until the old KubeVirt VM, data volumes and claims of the VM are
   gone. The reason is `Preparing`. The message names the objects that
   remain. It shows five names at most. Bedrock does not delete them. The
   garbage collector removes them after you delete the VM. Bedrock checks
   again after 10 seconds. The time grows to 2 minutes. Bedrock has no time
   limit. It keeps the hold and keeps waiting, because a release lets the
   compute controllers make empty disks. To stop the wait, delete the
   objects that the message names, or delete the restore.
4. It asks Velero to restore the KubeVirt VM, the data volumes, the claims
   and the Secret `<vm>-cloudinit`.
5. When the restore is complete, it removes the annotation. The compute
   controllers adopt the restored objects.

If the copy is not valid, the restore gets the phase `Failed` and the reason
`VirtualMachineSpecInvalid`. Bedrock creates nothing in this case. The copy
must name the same VM and the same namespace as the restore. A copy for
another VM or namespace also gives `VirtualMachineSpecInvalid`. This is true
for `replace` too.

A data disk that still exists keeps its data. Velero does not overwrite an
object that exists. Bedrock waits only for data-disk objects that are being
deleted. The restore does not bring back the data of a data disk that still
exists. To bring it back, use `replace: true`.

If the backup stops to exist before Velero starts to restore, the restore
gets the phase `Failed` and the reason `BackupNotFound`. This happens when you
delete the `VirtualMachineBackup`, when the backup `id` leaves
`status.backups`, or when the Velero backup is gone. Bedrock removes the hold.
If the Velero restore already exists, Bedrock lets it finish and keeps the
hold until it ends. A short problem, such as an unavailable backup target,
keeps the restore in `Pending`. Bedrock keeps the hold in that case.

If you leave `backupID` empty, Bedrock picks the newest completed backup when
it first reads the restore. Bedrock writes the `id` to `status.backupID` and
uses that `id` from then on. Retention pins that backup in the same way.

A restore creates the Bedrock `VirtualMachine` only one time. If the
controller restarts in the middle of a restore, it continues with the object
that exists.

The restored VM starts at once when the restored spec says `running: true`.
The spec is the spec that the VM had at the time of the backup. To stop the
VM, use the normal stop action after the restore.

If the restore fails, Bedrock keeps the Bedrock `VirtualMachine` that it
created and removes the annotation. The compute controllers then make
the missing objects from the spec. These objects are new and empty. To try
again, create a restore with `replace: true`.

While a restore runs, the VM and its volumes carry the annotation
`bedrock.cloudyfolks.io/restore-hold`. Bedrock removes the annotation when
the restore ends, fails or is deleted. If you delete a restore before it
ends, Bedrock keeps the Bedrock `VirtualMachine` that it created.

A restore with `replace: true` does not take a VM that another restore holds.
It stays in `Pending` with the reason `TargetBusy`. If the restore that is
named in the hold does not exist any more, the hold is old. Bedrock takes it
over. The condition message says that Bedrock took the hold over.

Remember these limits:

- A restore with `replace` does not revert the Bedrock `VirtualMachine` spec.
- A restore of a deleted VM needs a backup that has the copy of the VM spec.
- `targetName` must be the name of the VM that you backed up. A different name
  gives the phase `Failed` and the reason `RenameNotSupported`.
- `backupID` must be in the list `status.backups` of the named backup.
  Otherwise the reason is `BackupNotFound` and Velero gets no request.

## Etcd snapshots

Every control-plane host takes etcd snapshots. The Setting
`backup.etcd-schedule` sets the time. The default is `0 2 * * *`. The format
is the same as the schedule of a VM backup, but a short interval is allowed.

Each snapshot is a sealed file on the host:

```
/var/lib/bedrock/backups/etcd-<stamp>.tar.gz.age
```

The file contains the k0s backup and the OVN databases. It does not contain
the encryption key of the Secrets. See [Secrets at rest](secrets-at-rest.md).
The host keeps the newest 7 snapshots.

On a Fabric master the `ovn/` folder of the archive holds two kinds of copy:

- `ovnnb_db.db` and `ovnsb_db.db`: the raw raft files of the host. They hold
  the raft state of this member and are not a clean restore source.
- `ovnnb_db.backup` and `ovnsb_db.backup`: a consistent copy that the agent
  takes with `ovsdb-client backup` in the local `ovn-central` pod. Restore
  from these. See [Restore the OVN databases](runbooks/restore-ovn.md).

If the OVN backup fails, the snapshot is still written. The archive then
holds `ovn/ovn-backup-error.txt`, and the alert `BedrockOVNBackupFailing`
fires.

### Without a backup target

With an empty `backup.target`, the snapshots stay on the controller hosts. A
lost host loses its snapshots, and a lost cluster loses all of them. Bedrock
warns in three places, but the install goes on:

- `bedrock init` prints a `WARNING` line at the end.
- The Cluster condition `BackupTargetConfigured` is `False` with the reason
  `NoTarget`.
- The alert `BedrockBackupTargetUnset` fires.

Set the target before the cluster holds data you need. See
[Set the backup target](#set-the-backup-target).

### Backup target health

When `backup.target` is set, the operator copies the phase of the Velero
BackupStorageLocation `velero/default` to the Cluster condition
`BackupTargetAvailable`:

| Status | Reason | Meaning |
|---|---|---|
| `True` | `Available` | Velero reached the bucket. |
| `Unknown` | `Validating` | Velero has not checked the location yet. |
| `False` | `Unavailable` | Velero cannot use the bucket. The message holds the error of Velero, for example `NoSuchBucket`. |
| `False` | `BackupCredentialsInvalid`, `BackupTargetInvalid` | The Secret or the URL is wrong; the location is not changed. |
| `False` | `LocationMissing` | The location does not exist. |

The operator reads the location every minute while it is not `Available`,
and every 5 minutes after. With an empty `backup.target` the condition is
removed. The alert `BedrockBackupTargetUnavailable` fires after 15 minutes
of `False`.

```
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.conditions[?(@.type=="BackupTargetAvailable")]}'
```

### Off-cluster copy

When `backup.target` is set, every control-plane host also uploads its
sealed snapshots to the bucket of the target. The key is:

```
<prefix>/etcd/<host>/etcd-<stamp>.tar.gz.age
```

`<prefix>` is the prefix of `backup.target`. The operator copies
`access-key-id`, `secret-access-key` and, if present, `ca.crt` from the
Secret of `backup.credentials-secret` to the Secret
`bedrock-agent-backup-s3` in `bedrock-system`. It keeps the copy in sync
and deletes it when `backup.target` is empty. The agent reads only this
copy and the setting `backup.target`. It never reads the Secret of
`backup.credentials-secret`. The agent uploads the file as it is. It never
uploads a plain archive.

- The agent keeps the newest 7 snapshots of each host in the bucket. It
  deletes older ones.
- A failed request is tried again 4 times with a pause of 1, 2 and 4
  seconds. After that, the agent tries again at the next cycle.
- When `backup.archive-recipients` is empty or not valid, the agent uploads
  nothing. The Host condition `EtcdOffClusterCopy` is `False` with the
  reason `ArchiveRecipientsMissing`. A failed upload gives the reason
  `UploadFailed`. A wrong target or Secret gives `BackupTargetInvalid` or
  `BackupCredentialsInvalid`.
- The agent writes the time of the last upload to
  `/var/lib/node_exporter/textfile_collector/bedrock_backup.prom`:
  `bedrock_backup_last_upload_timestamp_seconds{kind="etcd"}`. The node
  exporter must read this directory. Alert when the value is older than
  two snapshot intervals.

Without `backup.target`, snapshots stay on the host. Copy them with your own
tools. Read [Sealed archives](#sealed-archives) before you rely on a copy.

#### Restore after you lose all hosts

1. Build new control-plane hosts with the same Bedrock release. Install
   the `bedrock` binary and the bundle.
2. Get the admin identity (`admin.key`) and a copy of
   `/etc/bedrock/encryption/encryption.yaml` from your off-cluster vault.
   With encrypted volumes, get your export of the
   [volume key](secrets-at-rest.md#the-volume-key) too.
3. List the bucket and pick the newest archive of the host you want:
   `<prefix>/etcd/<host>/etcd-<stamp>.tar.gz.age`. Use any S3 client with
   the keys of the target.
4. Download the file to `/var/lib/bedrock/backups/` on the new host.
5. Put `encryption.yaml` back to `/etc/bedrock/encryption/encryption.yaml`.
6. Run the restore script with the admin identity, as described below and
   in [Secrets at rest](secrets-at-rest.md). Then follow
   [the runbook](runbooks/restore-control-plane.md) to join the other
   control-plane hosts.

To restore a snapshot, use the script on the host. Use the k0s version that
took the snapshot. The script opens and unpacks the archive before it stops
k0s. If the identity is wrong or the archive is damaged, the script stops and
k0s keeps running. A step failure stops the script and leaves your root shell
open.

The script restores one control-plane node. On a cluster with more than one
control-plane node, stop k0s on the other control-plane nodes before you run
the script (section 1 of the
[runbook](runbooks/restore-control-plane.md)). Join them again after the
script (section 3 of the runbook).

A sealed snapshot ends in `.tar.gz.age`. A snapshot of an older release is
not sealed and ends in `.tar.gz`. Use the script that fits the file.

For a sealed snapshot, use this script. The host key opens the archive. To
use an admin identity, add `--identity <key file>` to the `bedrock backup
decrypt` line.

```sh
SNAPSHOT=/var/lib/bedrock/backups/etcd-<stamp>.tar.gz.age sh -eu <<'EOF'
mkdir -p /root/restore
bedrock backup decrypt --in "$SNAPSHOT" --out /root/restore/snapshot.tar.gz
tar -xzf /root/restore/snapshot.tar.gz -C /root/restore
set -- /root/restore/k0s_backup_*.tar.gz
[ "$#" -eq 1 ] && [ -e "$1" ] || { echo "error: one k0s archive must be in /root/restore" >&2; exit 1; }
ENTRIES=$(tar -tzf "$1")
DIRS="etcd pki manifests helmhome"
if printf '%s\n' "$ENTRIES" | grep -Eq '^(\./)?images(/|$)'; then DIRS="$DIRS images"; fi
systemctl stop k0scontroller
HOLD=/var/lib/k0s/.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$HOLD"
for dir in $DIRS; do
  if [ -e "/var/lib/k0s/$dir" ]; then mv "/var/lib/k0s/$dir" "$HOLD/"; fi
done
k0s restore --config-out /root/restore/k0s.yaml "$1"
if [ ! -e /var/lib/k0s/containerd ]; then
  mkdir -p /var/lib/k0s/images /var/lib/bedrock
  for FILE in /var/lib/bedrock/images/*/*/*.tar; do
    [ -e "$FILE" ] || continue
    VERSION=$(basename "$(dirname "$(dirname "$FILE")")")
    echo "$VERSION-$(basename "$FILE")" >> /var/lib/bedrock/image-links
    ln -f "$FILE" "/var/lib/k0s/images/$VERSION-$(basename "$FILE")" || cp "$FILE" "/var/lib/k0s/images/$VERSION-$(basename "$FILE")"
  done
fi
systemctl start k0scontroller
EOF
```

For a plain snapshot, use this script. It has no decrypt line.

```sh
SNAPSHOT=/var/lib/bedrock/backups/etcd-<stamp>.tar.gz sh -eu <<'EOF'
mkdir -p /root/restore
tar -xzf "$SNAPSHOT" -C /root/restore
set -- /root/restore/k0s_backup_*.tar.gz
[ "$#" -eq 1 ] && [ -e "$1" ] || { echo "error: one k0s archive must be in /root/restore" >&2; exit 1; }
ENTRIES=$(tar -tzf "$1")
DIRS="etcd pki manifests helmhome"
if printf '%s\n' "$ENTRIES" | grep -Eq '^(\./)?images(/|$)'; then DIRS="$DIRS images"; fi
systemctl stop k0scontroller
HOLD=/var/lib/k0s/.pre-restore-$(date -u +%Y%m%dT%H%M%SZ)
mkdir -p "$HOLD"
for dir in $DIRS; do
  if [ -e "/var/lib/k0s/$dir" ]; then mv "/var/lib/k0s/$dir" "$HOLD/"; fi
done
k0s restore --config-out /root/restore/k0s.yaml "$1"
if [ ! -e /var/lib/k0s/containerd ]; then
  mkdir -p /var/lib/k0s/images /var/lib/bedrock
  for FILE in /var/lib/bedrock/images/*/*/*.tar; do
    [ -e "$FILE" ] || continue
    VERSION=$(basename "$(dirname "$(dirname "$FILE")")")
    echo "$VERSION-$(basename "$FILE")" >> /var/lib/bedrock/image-links
    ln -f "$FILE" "/var/lib/k0s/images/$VERSION-$(basename "$FILE")" || cp "$FILE" "/var/lib/k0s/images/$VERSION-$(basename "$FILE")"
  done
fi
systemctl start k0scontroller
EOF
```

After a restore, Kubernetes can delete and start again some pods on the
node, also VM pods. The restored Node object has the state of the snapshot
time, and the taint manager can evict the pods that do not tolerate a
`NoExecute` taint. Pods of a Deployment or a StatefulSet start again. A VM
that cannot migrate restarts. A bare pod with no controller is gone. Plan a
restore as an outage of the workloads on the node.

The snapshot does not hold the encryption key of the Secrets. On a host that
lost its disk, put the key at `/etc/bedrock/encryption/encryption.yaml`
before you run the script. See [Secrets at rest](secrets-at-rest.md).

A scheduled etcd snapshot holds no image tarballs. The host keeps the
tarballs in the image archive `/var/lib/bedrock/images`, and the directory
`/var/lib/k0s/images` stays empty. A snapshot of an
older release holds the directory `images`. For
these archives, the script moves the directory aside and restores it from the
archive. The agent then moves these tarballs into the image archive. When
the host has no containerd store, the script links the tarballs of the image
archive into `/var/lib/k0s/images` before it starts k0s.

On a rebuilt host, put the images back before you run the script. Use the
bundle of the version that took the snapshot, for the architecture of the
host. The option `--zstd` of `tar` needs the program `zstd`. Install `zstd`
on the host first. The option `--no-same-owner` makes root the owner of the
files:

```sh
BUNDLE=<bundle path> sh -eu <<'EOF'
mkdir -p /var/lib/k0s
tar --zstd --no-same-owner -xf "$BUNDLE" -C /var/lib/k0s images
EOF
```

After the script, do sections 4 and 5 of the
[runbook](runbooks/restore-control-plane.md). They restart the kubelet on
each worker and run `bedrock restart-workloads`.

Delete the plain files. They hold the keys of the cluster:

```sh
rm -rf /root/restore
```

When the cluster works, delete the directory `/var/lib/k0s/.pre-restore-<time>`
that the script made.

## Off-cluster copy of the database backups

The backups of the databases are in the bucket `database.backup.bucket` of
the object store in the cluster. When `database.enabled` is `true` and
`backup.target` is set, the operator makes the CronJob `database-offsite` in
the namespace `bedrock-dbaas`. It runs `rclone copy` from that bucket to:

```
<bucket of backup.target>/<prefix>/databases/
```

The copy never deletes. A backup that the retention of the database removes
stays in the copy. Set a lifecycle rule on the bucket of the target to
remove old objects under `<prefix>/databases/`. A copy that never deletes
cannot be emptied by a sync from an empty bucket after a total loss.

- `database.backup.offsite-schedule` sets the time. The default is
  `0 * * * *` (each hour, UTC).
- The source uses the Secret `database-backups-s3`. The destination uses
  the keys of `backup.credentials-secret`. The operator copies the keys to
  the Secret `database-offsite-s3` in `bedrock-dbaas`. No key is in a
  manifest.
- The image of rclone is in the release (`docker.io/rclone/rclone`, pinned
  by version and digest) and in the bundle.
- When `database.enabled` is `false` or `backup.target` is empty, the
  operator deletes the CronJob and the Secret.
- The CronJob has no metric of its own. Use the metric of
  kube-state-metrics `kube_cronjob_status_last_successful_time{namespace="bedrock-dbaas",cronjob="database-offsite"}`.
  Alert when it is older than two schedule intervals.

### Restore the database backups after you lose the cluster

1. Build the new cluster. Set `backup.target`, `backup.credentials-secret`
   and enable `database.enabled`.
2. The operator makes the empty bucket `database.backup.bucket` in the new
   object store.
3. Copy the objects back with the keys of `backup.target` as the source and
   the keys of the Secret `database-backups-s3` in `bedrock-dbaas` as the
   destination:
   `rclone copy SRC:<bucket>/<prefix>/databases/ DST:<database.backup.bucket>/`
   (rclone remotes of type `s3`, the in-cluster endpoint
   `http://<object store service>:80`).
4. Create the `Database` objects again with the same names and uids as the
   restore of a database requires (see [Database](database.md)), and
   restore from the copied backups.

## Sealed archives

Every archive that a host writes is sealed. The names end in `.tar.gz.age`:

```
/var/lib/bedrock/backups/etcd-<stamp>.tar.gz.age
```

An archive holds the keys of the cluster, for example `ca.key`, `sa.key` and
`etcd/ca.key`. So Bedrock seals each archive. A sealed archive is an
[age](https://age-encryption.org) file. Two kinds of key open it:

- The host key of the host that wrote the archive.
- The admin recipients that you set in the Setting
  `backup.archive-recipients`.

### The host key

The host key is this file:

```
/etc/bedrock/backup/host.key
```

The file has mode `0600`. The directory has mode `0700`. The owner of both
is root. The agent makes the key the first time that it needs it. The key is
never in an archive. Each control-plane host has its own key.

The host key lets the agent restore an archive while the API server is down.

### Rotate the host key

Rotate the host key of one host as root:

```
bedrock backup rotate-key
```

The command prints the new public key. It does these steps:

1. It makes a new key.
2. It keeps the old key in `/etc/bedrock/backup/retired/<UTC stamp>.key`.
3. It replaces `host.key` in one step, so `host.key` is never missing.

The admin recipients do not change. The agent seals new archives to the new
host key and to the admin recipients. Old archives stay sealed to the old
key. The next archive uses the new key, also when the agent runs.

Run the command on each control-plane host. The hosts do not depend on each
other, so the order does not matter. `bedrock backup decrypt` and the
automatic restore try the host key first, and then the retired keys.

The agent deletes a retired key when no archive in
`/var/lib/bedrock/backups` has a stamp at or before the stamp of the retired
key, and the key is older than one day. The wait of one day covers an archive
that the agent is making when you rotate. If you copied archives off the host, keep the retired key for as long as
you keep those copies.

### Set the admin recipients

The host key is on the host. If you lose the host, you lose the host key.
Set at least one admin recipient. Do these steps:

1. Make an admin key on a machine that is not part of the cluster:

   ```
   (umask 077; bedrock backup keygen > admin.key)
   ```

   This machine needs the `bedrock` binary.

   The file holds two lines. The first line is a comment with the public
   key. The second line is the identity:

   ```
   # public key: age1...
   AGE-SECRET-KEY-...
   ```

2. Keep `admin.key` offline, for example in a secrets vault. Do not put it
   on the cluster. Do not put it in a Setting.
3. Set the Setting to the public key:

   ```
   kubectl patch setting backup.archive-recipients --type merge \
     -p '{"spec":{"value":"age1..."}}'
   ```

You can set more than one recipient. Separate them with spaces or new lines.
The default is empty. With an empty value, only the host key opens an
archive.

A new value applies to the next archive. An archive that exists keeps its
old recipients.

### A value that is not valid

Every field of the value must be an age recipient (`age1...`). Read the
condition of the Setting:

```
kubectl get setting backup.archive-recipients -o jsonpath='{.status.conditions}'
```

These rules apply:

- If the value is not valid, the agent seals the archive to the host key
  only. The agent writes this line to its log, one time for each archive:

  ```
  backup.archive-recipients is invalid, sealing <name> to the host key only: <error>
  ```

  Read the log with `journalctl -u bedrock-agent`. The Setting shows
  `Ready=False`. Correct the value. The next archive uses the correct value.
- If you paste a secret key (`AGE-SECRET-KEY-...`), the value is not valid.
  Bedrock does not use it. Bedrock does not print it in the condition, in an
  event or in a log. The Setting still holds the text. Remove it from the
  Setting. Make a new admin key, because the pasted key is not secret now.
- If the agent cannot read the Setting, because of an API error, the backup
  fails. The agent tries again later. An API error never makes the agent seal
  to the host key only.

### Open an archive

Use `bedrock backup decrypt`:

```
bedrock backup decrypt --in <archive> --out <file|-> [--identity <key file>]
```

The default identities are the host key and the retired host keys. To use an
admin key, add `--identity`. The command then uses only that file:

```
bedrock backup decrypt --identity admin.key \
  --in etcd-<stamp>.tar.gz.age --out etcd.tar.gz
```

The command does not use the cluster. It runs on any machine that has the
`bedrock` binary and the archive. An output file has mode `0600`. If the
command fails, it leaves no output file.

The command replaces an `--out` file that is a regular file. It refuses an
`--out` that is the input archive. It also refuses an `--out` that exists and
is not a regular file, for example a link, a pipe, a device or a directory.

`--out -` writes the plain archive to standard output. With `--out -`, a
failed decrypt can leave partial output on standard output. Check the exit
code of the command.

The output is the plain `tar.gz` archive. It holds the keys of the cluster.
Keep it only as long as you need it. Then delete it.

### Copies of an archive

A copy off the host is safe, because the file is sealed. But without an admin
recipient, only the host that wrote the archive can open it. If that host is
lost, nobody can open the copy. Set an admin recipient before you copy
archives off the host.

If you lose all control-plane hosts, open the archive with the admin
identity. Then follow [Secrets at rest](secrets-at-rest.md).

### Archives of older releases

Bedrock 0.5 and older wrote plain archives (`*.tar.gz`). When the agent
starts, it seals each of them. It writes `<name>.age`, and then it removes
the plain file.

The agent also removes leftover `.work-*` and `.restore-*` directories from
the backup directory. It removes all of them when it starts. Later, it
removes only the directories that are older than one hour.

The retention counts plain archives and sealed archives together. A plain
archive and its sealed copy count as one archive.

## Limits

- The only backup engine for VMs is Velero.
- Only S3-compatible targets work.
- Only one target exists. Its name is `default`.
- A backup is crash-consistent.
- A restore cannot rename a VM.
- A schedule fires at most once per hour.
- Etcd snapshots stay on the host unless `backup.target` is set.
- Without an admin recipient, only the host that wrote an archive can open
  it.
- A change of the admin recipients does not change archives that exist.
  There is no rotation of the host key.

## Troubleshooting

Look at the Velero objects:

```
kubectl -n velero get backupstoragelocation,backups,restores,datauploads
```

Look at the node agent pods and the Velero log:

```
kubectl -n velero get pods
kubectl -n velero logs deployment/velero
```

If a condition says `VeleroNotInstalled`, the Velero component is not in the
release yet. Wait for the operator to finish applying the release.
