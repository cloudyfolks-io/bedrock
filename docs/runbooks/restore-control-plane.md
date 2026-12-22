# Restore the control plane from a backup

Use this runbook when the control plane lost its etcd data and the API does
not come back, for example after a failed disk on a single-node cluster, or
after a change that damaged the cluster state. It restores the cluster from a
sealed etcd snapshot (`etcd-*.tar.gz.age`) that the agent writes on the
controllers. See [Etcd snapshots](../backup.md#etcd-snapshots).

Every change to the cluster after the snapshot is lost. The restore also
brings back the Nodes and Hosts that you removed after the snapshot. Delete
them again with `kubectl delete node <name>` and
`kubectl delete host <name>`.

## Before you start

- Get root access on every node.
- Get the bundle of the version that took the snapshot, for each node
  architecture.
- Find the snapshot. On the controller that you restore (the backup node),
  take the newest `etcd-*` archive under `/var/lib/bedrock/backups`. To go
  back after an upgrade, take the one that you copied elsewhere before the
  upgrade: a newer one holds what the new release wrote, and only the newest 7
  are kept.
  `<path>` below is its path. It ends in `.tar.gz.age`. An archive of an older
  release is not sealed, and `<path>` ends in `.tar.gz`.
- If you rotated the Secrets key after the time of the archive, the restored
  etcd holds Secrets that are encrypted with the old key. Before step 2, on
  each controller, put the key of that time at
  `/etc/bedrock/encryption/encryption.yaml`. See [Restore an older
  snapshot](../secrets-at-rest.md#restore-an-older-snapshot).
- The k0s binary on the host must be the version that took the snapshot. After
  an upgrade, `bundle install` does not go back: see
  [When something fails](../upgrade.md#when-something-fails) for how to put the
  old `k0s` and `bedrock` back after step 1. The same commands put back the
  [old images](../upgrade.md#old-images), which the hosts can have removed.

## 1. Stop k0s on every controller

On each controller node:

```sh
systemctl stop k0scontroller
```

## 2. Restore the backup node

On the backup node, run this script in a child shell, with `<path>` set to
the backup archive path. A step failure then stops the script and leaves
your root shell open.

Use the script that fits the archive. A sealed archive ends in
`.tar.gz.age`. A plain archive of an older release ends in `.tar.gz`.

For a sealed archive, use this script. It opens the archive with the host key
`/etc/bedrock/backup/host.key` and the retired host keys. If the host key is
missing, copy the admin
identity to the node. Then add `--identity <key file>` to the `bedrock backup
decrypt` line.

```sh
BACKUP=<path> sh -eu <<'EOF'
mkdir -p /root/restore
bedrock backup decrypt --in "$BACKUP" --out /root/restore/backup.tar.gz
tar -xzf /root/restore/backup.tar.gz -C /root/restore
set -- /root/restore/k0s_backup_*.tar.gz
[ "$#" -eq 1 ] && [ -e "$1" ] || { echo "error: one k0s archive must be in /root/restore" >&2; exit 1; }
ENTRIES=$(tar -tzf "$1")
DIRS="etcd pki manifests helmhome"
if printf '%s\n' "$ENTRIES" | grep -Eq '^(\./)?images(/|$)'; then DIRS="$DIRS images"; fi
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

For a plain archive, use this script. It has no decrypt line.

```sh
BACKUP=<path> sh -eu <<'EOF'
mkdir -p /root/restore
tar -xzf "$BACKUP" -C /root/restore
set -- /root/restore/k0s_backup_*.tar.gz
[ "$#" -eq 1 ] && [ -e "$1" ] || { echo "error: one k0s archive must be in /root/restore" >&2; exit 1; }
ENTRIES=$(tar -tzf "$1")
DIRS="etcd pki manifests helmhome"
if printf '%s\n' "$ENTRIES" | grep -Eq '^(\./)?images(/|$)'; then DIRS="$DIRS images"; fi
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

When the cluster works, delete the directories `/var/lib/k0s/.pre-restore-*`
that the script made.

The archive also contains the OVN databases `ovnnb_db.db` and `ovnsb_db.db`.
This procedure does not use them.

An etcd snapshot (`etcd-*`) holds no image tarballs. The script
keeps the image archive `/var/lib/bedrock/images` on the host. On a rebuilt host,
put the images of the bundle back before you run the script. See
[Etcd snapshots](../backup.md#etcd-snapshots).

## 3. Join the other controllers again

Do this step only when the cluster has more than one controller.

Ceph keeps one replica on each host, and a pool needs two replicas to
serve IO. Do this step for one controller at a time. A reset of two
controllers at once makes the placement groups of Ceph inactive, and
`k0s reset` then waits for ever on a mapped RBD device.

Before the first controller, tell Ceph not to mark the OSDs out:

```sh
kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config osd set noout
```

On the backup node, make a join token:

```sh
bedrock token create --roles control-plane
```

Then, on one other controller, remove its state. Stop the workloads that
use RBD volumes on the node first. `bedrock reset` unmaps the RBD devices
that are still mapped before `k0s reset` stops Ceph, so that the reset does
not wait for IO (see `docs/storage.md#reset-a-host-with-guest-volumes`):

```sh
bedrock reset --yes
reboot
```

`bedrock reset` also removes the Ceph monitor store (`/var/lib/rook`) and the
OVN databases of the controller. When it joins again, its monitor gets a new
store from the two others, and `ovn-central` rejoins the raft clusters under
its old server ID (the raft headers stay).

On that controller, join with the token and the bundle of the
version of the snapshot:

```sh
bedrock join --token <token> --bundle <bundle of the snapshot version>
```

Wait until the node is `Ready` and all placement groups are active. Then
do the next controller:

```sh
kubectl get node <name>
kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config status
```

After the last controller, remove the flag:

```sh
kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config osd unset noout
```

## 4. Restart the kubelet on every worker

The kubelet on a worker kept its cache while etcd returned to the backup.
It does not see the pods that the restore brought back. On each node that
is not a controller:

```sh
systemctl restart k0sworker
```

The pods on the node continue to run.

## 5. Restart the platform workloads

The pods kept their caches while etcd returned to the backup. For example,
the CNI does not see a restored pod, so that pod gets no network. On the
backup node:

```sh
bedrock restart-workloads
```

The command waits for the API. Then it restarts the Deployments,
DaemonSets and StatefulSets in the platform namespaces. The platform
namespaces are `kube-system` and the namespaces with the label
`bedrock.cloudyfolks.io/component`. The command does not restart:

- the workloads in other namespaces, for example tenant workloads,
- the `OnDelete` sets, for example the OVS data plane,
- the Ceph daemons (label `ceph_daemon_type`),
- `ovs-ovn`, `ovs-ovn-dpdk`, `ovn-central` and `kube-vip`.

The restarts cause short effects:

- Traefik closes long connections.
- A VM migration that runs at this time fails. Running VMs continue.

When the command shows a failure, run it again.

## 6. Check the result

```sh
kubectl get nodes
kubectl get cluster.platform.cloudyfolks.io cluster
```

All nodes are `Ready`, and `status.version` of the Cluster is the version of
the snapshot. Start the operator of that version again if a newer one runs.

Then delete the plain files. The directory `/root/restore` holds the keys of
the cluster in plain text. If you copied an admin identity to a node, delete
that copy too.

```sh
rm -rf /root/restore
```
