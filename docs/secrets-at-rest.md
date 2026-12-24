# Secrets at rest

Bedrock encrypts Kubernetes Secrets in etcd. The API server encrypts each
Secret before it writes the Secret to etcd. Other objects are not encrypted.
A new cluster encrypts from its first start. The default provider is AES-GCM
with a local key. You can choose KMS v2 at install.

## Where the key is

The key is in this file on each control-plane node:

```
/etc/bedrock/encryption/encryption.yaml
```

The file has mode `0600`. The directory has mode `0700`. The owner of both
is `kube-apiserver`. The file is an `EncryptionConfiguration` with one
`aesgcm` key, named `key1`. A [rotation](#rotate-the-key) names each new key
`key2`, `key3` and so on. With KMS v2, it has one `kms` provider, named
`bedrock-kms`, and no key.

`bedrock init` also stores a copy of the file in the Secret
`kube-system/bedrock-secrets-encryption`. The API server encrypts this
Secret too. Etcd data alone does not give the key.

`bedrock init` makes a key only on a fresh node. A fresh node has no running
k0s and no `<data-dir>/etcd`. A key that is already on a fresh node stays
the key of the new cluster: `bedrock init` prints a `WARNING` when no
`/etc/bedrock/cluster-identity.json` says that this init made it, and stops
when that record names another cluster. `bedrock reset` copies the key to
`/var/lib/bedrock/reset-backup` and removes it (see
[What reset does](storage.md#what-reset-does-with-etcbedrock-and-varlibbedrock)). On an installed node, `bedrock init` never
changes the encryption. The API server argument `encryption-provider-config`
in `/etc/k0s/k0s.yaml` shows if the cluster is encrypted. It must name
`/etc/bedrock/encryption/encryption.yaml`. On an installed node,
`bedrock init` stops in these cases:

- `k0s.yaml` names another path than `encryption.yaml`.
- `k0s.yaml` names `encryption.yaml`, and `encryption.yaml` is missing.
- `encryption.yaml` exists, but `k0s.yaml` does not name it.

If the node ever ran encrypted, add `encryption-provider-config` back to
the API server `extraArgs` in `k0s.yaml`. Remove `encryption.yaml` only if
the node never ran encrypted. A removed key makes every encrypted Secret
unreadable.

To restore a missing `encryption.yaml`, copy it from another control-plane
node or from your separate key copy. On a cluster with more control-plane
nodes, you can also read the Secret through another control-plane node. On a
one-node cluster, the API server cannot start without the file, so nobody
can read the Secret.

After you restore the file by hand, set the mode to `0600` and the owner to
`kube-apiserver`. Set the directory to mode `0700` and the same owner. Or run
`bedrock init` again on that node. It sets them.

## Backups do not hold the key

The etcd snapshots do not hold the key.
This is on purpose. `k0s backup` archives `/var/lib/k0s/pki`, and Bedrock
keeps the key outside of that directory. A backup alone does not show the
Secrets.

Each archive is also sealed. Only the host key and the admin recipients open
it. See [Sealed archives](backup.md#sealed-archives).

Keep a copy of the key apart from the backups, for example in a secrets
vault. Replace the copy after each [key rotation](#rotate-the-key). Without
a current copy, you cannot read the Secrets of a restored cluster.

Keep the admin identity apart from the backups too. The host key is lost
with the host. Without the admin identity, you cannot open an archive after
the loss of all control-plane nodes.

To restore after the loss of all control-plane nodes:

1. Put the key at `/etc/bedrock/encryption/encryption.yaml`. Set the file to
   mode `0600` and the directory to mode `0700`. The owner of both is
   `kube-apiserver`. The user exists after `k0s install controller`. If the
   archive is older than a key rotation, use the key of that time. See
   [Restore an older snapshot](#restore-an-older-snapshot).
2. Open the backup archive with the admin identity:

   ```sh
   bedrock backup decrypt --identity admin.key \
     --in <archive> --out backup.tar.gz
   ```

   Unpack `backup.tar.gz`. It holds the file `k0s_backup_*.tar.gz`.
3. Put the images back. A scheduled etcd snapshot holds no images. On a
   rebuilt host, extract the images of the bundle before you restore. The
   section [Etcd snapshots](backup.md#etcd-snapshots) gives the command and
   the restore script.
4. Run `k0s restore` with the file `k0s_backup_*.tar.gz`.
5. Start k0s.

With KMS v2, the KMS service holds the key. The file holds only the
endpoint. Back up the keys of the KMS service separately. A restore cannot
decrypt the Secrets without them.

## Join a control-plane node

The key never goes in the join token. `bedrock join` gets the key in these
steps before it starts k0s:

1. It calls `GET https://<vip>:9443/v1beta1/ca` on the k0s join API. The join
   token gives it access. The answer holds the cluster CA.
2. It signs a client certificate with the CA. The certificate is valid for 10
   minutes. Its name is `bedrock-join` and its group is `system:masters`.
3. It reads the Secret through `https://<vip>:6443` and writes the file.

An expired or deleted token gets nothing, and the join stops. A worker join
does not get the key. A token from a cluster without encryption joins as
before.

## Rotate the key

Rotate the AES-GCM key when a person who knew it leaves, or after 200,000
writes. Rotation works only with the default AES-GCM key. With KMS v2, rotate
the key in your KMS service.

Start a rotation:

```sh
kubectl patch cluster.platform.cloudyfolks.io cluster --type merge \
  -p '{"spec":{"encryption":{"action":"rotate"}}}'
```

The operator clears `spec.encryption.action` when it takes the action. Read
the progress in `status.encryption`:

```sh
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.encryption}{"\n"}'
```

The rotation has four phases. In each phase, every control-plane node must
have the same file before the next phase starts. The first key writes. The
other keys only read.

| Phase | Keys in the file | Work |
|---|---|---|
| `AddingKey` | old, new | Each node adds the new key as the second key and restarts its API server. |
| `PromotingKey` | new, old | Each node makes the new key first and restarts its API server. |
| `RewritingSecrets` | new, old | The operator writes every Secret again, so that etcd holds each Secret under the new key. |
| `RemovingKey` | new | Each node removes the old key and restarts its API server. |

When the last phase ends, `status.encryption.phase` is empty and
`status.encryption.lastRotatedAt` shows the time.

The operator changes one control-plane node at a time. It never gives a
second grant while a node has not reported a result for its grant, and it
waits for that node before it takes a `revert`. It starts the next
node only when all of these are true:

- The earlier nodes have the new file and a running API server.
- Etcd is healthy on every control-plane node.

During a restart, a cluster with one control-plane node has no API for a short
time. A cluster with three control-plane nodes keeps its API.

Do not join a control-plane node during a rotation. `bedrock join` stops
with an error while `status.encryption.phase` is not empty. Do not start a
rotation while a node joins.

The operator gives a node its turn with the annotation
`bedrock.cloudyfolks.io/encryption-apply` on the Host. The agent reads the
new content with the admin kubeconfig of the node, writes the file, restarts
`k0scontroller` and waits for `/readyz`. A rotation does not start, and it
does not go on, while a node upgrade restarts k0s.

### If a rotation stops

`status.encryption.message` tells the reason. The rotation goes on by itself
when the reason is gone, also after a restart of the operator or of an agent.

If a node cannot start its API server with the new file, the agent puts the
old file back and restarts again. It writes the failed hash in
`/etc/bedrock/encryption/.apply-failed` and does not try that content again.
The operator waits and gives no other node its turn. The condition
`EncryptionRotationStalled` of the Cluster is `True` with the reason
`HostFailed`, and the message names the node.
The operator also waits, with the reason `WaitingForEtcd`. Before each grant
it checks, for every control-plane node:

- The Host has a report that is not older than 3 minutes.
- The Node exists, and its node lease was renewed in the last 30 seconds.
  The lease is the proof that the node lives. The Ready heartbeat of the Node
  is not used, because it renews only every 5 minutes when nothing changes.
- The Node is Ready.
- Etcd reports as many members as there are control-plane nodes (any mismatch
  stops the grant), and etcd is healthy.

These checks lower the risk that a grant restarts a node while another node
is down. Obey these limits:

- Every node needs NTP. The operator compares its clock with the times that
  the agents and kubelets write. It refuses a grant when a report time or a
  lease time is more than 30 seconds in the future.
- An etcd member can die while its kubelet and its agent run. The operator
  sees this only with the next agent report, within 60 seconds.
- Do not start a rotation while a control-plane node is down or in
  maintenance.

To go on, do these steps:

1. Read `journalctl -u bedrock-agent` on the node and fix the reason.
2. Delete `/etc/bedrock/encryption/.apply-failed` on the node. The operator
   keeps the grant, so the agent runs it again on its next round.
   The agent clears its own mark of the handled grant when the apply starts,
   so the operator waits for the new result and accepts no `revert` before.

A node that boots into a lost etcd quorum fails the readiness check for the
whole wait time (10 minutes). The agent then rolls back a good config and
marks it failed, and the condition shows `HostFailed`. To recover, restore
the quorum first. Then delete `/etc/bedrock/encryption/.apply-failed` on that
node, and the agent applies the config again.

This is the only way in the phase `RemovingKey`, because a revert is refused
in that phase. In the earlier phases you can also revert the rotation.

If the operator cannot write a Secret, for example because a webhook refuses
the update, the condition `EncryptionRotationStalled` has the reason
`SecretsFailed`. The message lists the first names (`namespace/name`). The
operator runs the rewrite again in each round and never skips a Secret that
failed. Fix the Secret or the webhook, or revert the rotation. The operator
does not remove the old key until all Secrets are written.

A rewrite that needs more than a few minutes can lose its place in the list
of Secrets (the continue token expires). The operator then starts the list
again and skips the Secrets that it already wrote.

To undo a rotation, set the action `revert`:

```sh
kubectl patch cluster.platform.cloudyfolks.io cluster --type merge \
  -p '{"spec":{"encryption":{"action":"revert"}}}'
```

- In `AddingKey`, the operator removes the new key. No Secret used it.
- In `PromotingKey` or `RewritingSecrets`, the roles of the keys swap. The
  rotation goes on to the end with the old key as the new key, and it
  rewrites all Secrets.
- In `RemovingKey`, the revert is refused. Some nodes already lost the old
  key.

### After a rotation

1. Replace your copy of the key (see [Backups do not hold the
   key](#backups-do-not-hold-the-key)). Replace the copy in a vault, in
   OpenBao and in your offline storage.
2. Keep the retired files. See the next section.

### Retired files

When a node removes a key, the agent first keeps the old file in:

```
/etc/bedrock/encryption/retired/<UTC stamp>.yaml
```

The file has mode `0600`, and the directory has mode `0700`. The stamp is the
time of the removal.

The agent deletes a retired file when no archive in
`/var/lib/bedrock/backups` has a stamp at or before the stamp of the retired
file, and the file is older than one day. If you copied archives off the host, keep the retired files for as
long as you keep those copies.

### Restore an older snapshot

A snapshot holds Secrets that are encrypted with the keys of its time. After
a rotation, the live file does not hold the old key. To restore a snapshot:

1. Find the stamp of the archive in its name.
2. On each control-plane node, find the retired file with the first stamp at
   or after the stamp of the archive. If no retired file has such a stamp,
   use the live file.
3. Copy that file to `/etc/bedrock/encryption/encryption.yaml`. Set the file
   to mode `0600` and the directory to mode `0700`. The owner of both is
   `kube-apiserver`.
4. Restore the archive as in the steps above.

## Choose KMS v2

Add this to your cluster configuration before `bedrock init`:

```yaml
spec:
  encryption:
    kms:
      endpoint: unix:///var/run/kms/kms.sock
```

Obey these rules:

- The endpoint has the form `unix://` and the absolute path of the socket.
  Example: `unix:///var/run/kms/kms.sock`.
- Bedrock does not run the KMS plugin. Run the plugin on every control-plane
  node before `bedrock init` and `bedrock join`.
- The socket must accept connections from the user `kube-apiserver`.
- `bedrock init` and a control-plane `bedrock join` stop when the socket is
  missing.

Bedrock copies the endpoint to `Cluster.spec.encryption.kms`. This field
cannot change after install.

## Limits

- A cluster installed before 0.5 is not encrypted. The operator does not
  enable encryption on it. `bedrock init` on such a node does not enable it.
- You cannot switch between AES-GCM and KMS v2 after install.
- Rotation works only with AES-GCM. A KMS v2 cluster rotates the key in its
  KMS service.
- Bedrock does not read etcd to prove that no Secret uses the old key. It
  writes every Secret again, and it shows the number of Secrets that changed
  in `status.encryption.rewrittenSecrets`. With the key at its first place, a
  Secret that is already under the new key does not change.
- A node that joins during a rotation is refused. Do not start a rotation
  while a node joins.
- `rotate` is refused when the file has more than one key.
- A rotation in the phase `RemovingKey` cannot revert.

## The volume key

One key protects the disks of all
[encrypted volume types](storage.md#encrypted-volume-types). It is the field
`encryptionPassphrase` of the Secret `rook-ceph/bedrock-volume-key`. The
operator makes it from 32 random bytes when the first encrypted type needs it.
A cluster with `spec.storage.adopt` is the exception. Its Ceph disks can need
the key of an older cluster, so the operator makes no key. The encrypted types
report `KeyMissing` until you [bring the key back](#bring-the-key-back) or
[create the first key](#create-the-key-of-an-adopted-cluster).

Without this key, the data of every encrypted volume is lost. Nobody can make
it again. Bedrock never replaces it, never rotates it and never deletes it:

- The Secret is immutable and has a finalizer.
- An admission policy refuses to delete it or to remove the finalizer.
- The ConfigMap `bedrock-system/bedrock-volume-key` records the SHA-256 of the
  key. It does not hold the key.
- When the Secret is gone, or holds another key, the encrypted types report
  `KeyMissing`. The operator makes no new key.

The etcd snapshots hold the Secret, encrypted with the
[etcd key](#where-the-key-is). A restore of the control plane brings it back.
That does not help when you lose all snapshots and keep only Ceph. Keep an
export too.

### Export the key

Do this as soon as the first encrypted type is `Ready`.

1. Write the key to a file that only you can read:

   ```sh
   umask 077
   kubectl get secret -n rook-ceph bedrock-volume-key \
     -o jsonpath='{.data.encryptionPassphrase}' | base64 -d > volume-key.txt
   ```

2. Check the file against the record. The two values must be equal:

   ```sh
   sha256sum volume-key.txt
   kubectl get configmap -n bedrock-system bedrock-volume-key \
     -o jsonpath='{.data.sha256}{"\n"}'
   ```

3. Copy the file to a secrets vault outside of this cluster. Store the output
   of `sha256sum volume-key.txt` with it. Then delete the file. Do not add a
   line break to the value.

### Bring the key back

Do this on a new cluster, for example one that
[adopts the Ceph cluster](runbooks/adopt-ceph.md) of a lost one. Do it before
you create the first encrypted volume type, and before you bring back a
PersistentVolume of an encrypted volume. A new cluster that has no Secret and
no encrypted volume makes a new key, and the new key does not open old disks.
Only a cluster that adopts Ceph waits for you.

A new cluster has no record of the key, so it accepts any value. Check the
value before you create the Secret.

1. Get `volume-key.txt` and its SHA-256 from your vault.
2. Compare. The output must equal the stored SHA-256. If it does not, stop and
   find the right file.

   ```sh
   sha256sum volume-key.txt
   ```

3. Create the Secret:

   ```sh
   kubectl create secret generic bedrock-volume-key -n rook-ceph \
     --from-file=encryptionPassphrase=volume-key.txt
   ```

4. Delete the file.
5. Create the encrypted volume types with the same names as before. The type
   reports `Ready`, and the operator protects the Secret.
6. Check that the record has the stored SHA-256:

   ```sh
   kubectl get configmap -n bedrock-system bedrock-volume-key \
     -o jsonpath='{.data.sha256}{"\n"}'
   ```

### Create the key of an adopted cluster

Do this only when the old cluster had no volume key, so that no disk of the
adopted Ceph is encrypted with one. If it had one,
[bring it back](#bring-the-key-back).

```sh
umask 077
head -c 32 /dev/urandom | base64 -w0 > volume-key.txt
kubectl create secret generic bedrock-volume-key -n rook-ceph \
  --from-file=encryptionPassphrase=volume-key.txt
rm volume-key.txt
```

The operator protects and records the Secret when an encrypted type exists.
Then [export the key](#export-the-key).

The passphrase of each volume is bound to its CSI volume handle. A
PersistentVolume that you write for an old RBD image must keep the old
`spec.csi.volumeHandle` and `spec.csi.volumeAttributes`.

When the cluster has a wrong key and no volume uses it yet, remove it and
then do the steps above. A wrong key is a new key of the operator, or a wrong
value that you brought back. Never do this when a volume was made with the key
that you remove. Check both:

- No PersistentVolume has the volume attribute `encrypted: "true"`. This
  command prints nothing:

  ```sh
  kubectl get pv -o jsonpath='{range .items[?(@.spec.csi.volumeAttributes.encrypted=="true")]}{.metadata.name}{"\n"}{end}'
  ```

- No RBD image was made with it. An encrypted image has the metadata
  `rbd.csi.ceph.com/dek`. Define the `rbd` function of
  [Run Ceph commands in the new cluster](runbooks/adopt-ceph.md#run-ceph-commands-in-the-new-cluster),
  and run this for every RBD pool. It prints each encrypted image with its
  creation time:

  ```sh
  pool=bedrock-block
  for image in $(rbd ls "$pool"); do
    rbd image-meta get "$pool/$image" rbd.csi.ceph.com/dek >/dev/null 2>&1 &&
      echo "$image $(rbd info "$pool/$image" | grep create_timestamp)"
  done
  ```

  Every printed image must be older than the Secret
  (`kubectl get secret -n rook-ceph bedrock-volume-key -o jsonpath='{.metadata.creationTimestamp}'`).
  Such an image was made with the key of an older cluster. If an image is
  newer, do not remove the key.

1. Delete the encrypted volume types.
2. Let the policy `bedrock-volume-key` only record, and wait some seconds:

   ```sh
   kubectl patch validatingadmissionpolicybinding bedrock-volume-key \
     --type=merge -p '{"spec":{"validationActions":["Audit"]}}'
   ```

3. Remove the finalizer, the Secret and the record:

   ```sh
   kubectl patch secret -n rook-ceph bedrock-volume-key --type=merge \
     -p '{"metadata":{"finalizers":null}}'
   kubectl delete secret -n rook-ceph bedrock-volume-key
   kubectl delete configmap -n bedrock-system bedrock-volume-key
   ```

4. Turn the policy on again:

   ```sh
   kubectl patch validatingadmissionpolicybinding bedrock-volume-key \
     --type=merge -p '{"spec":{"validationActions":["Deny"]}}'
   ```
