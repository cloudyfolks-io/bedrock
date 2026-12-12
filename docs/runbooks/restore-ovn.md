# Restore the OVN databases

Use this runbook when the OVN Northbound or Southbound raft cluster is lost:
no quorum that comes back, or a database that is corrupted on every master.
If one master is lost and the others have quorum, do not restore. Remove the
member with `bedrock node remove` or let the lost master rejoin.

A restore sets the logical network back to the time of the backup. Ports,
switches and routers that Bedrock or Fabric created after the backup are
missing until the Fabric controller writes them again.

## What you need

- An etcd snapshot archive from a Fabric master
  (`/var/lib/bedrock/backups/etcd-<stamp>.tar.gz.age`, or the off-cluster
  copy). See [Backup](../backup.md#etcd-snapshots).
- Its folder `ovn/` holds `ovnnb_db.backup` and `ovnsb_db.backup`. These are
  `ovsdb-client backup` files in the standalone format. Do not restore from
  `ovnnb_db.db` or `ovnsb_db.db`: they are the raft log of one member.
- If the archive holds `ovn/ovn-backup-error.txt` instead, use an older
  archive.

## Steps

1. Open the archive on a controller and take the two files out:

   ```
   bedrock backup decrypt --in etcd-<stamp>.tar.gz.age --out /root/etcd.tar.gz
   mkdir /root/ovn-restore
   tar -xzf /root/etcd.tar.gz -C /root/ovn-restore ovn/ovnnb_db.backup ovn/ovnsb_db.backup
   head -c 11 /root/ovn-restore/ovn/ovnnb_db.backup   # prints: OVSDB JSON
   ```

2. Stop the Bedrock operator, so it does not change `ovn-central` during the
   restore. Note the replica count of both Deployments:

   ```
   kubectl -n bedrock-system get deploy bedrock-operator -o jsonpath='{.spec.replicas}{"\n"}'
   kubectl -n kube-system get deploy ovn-central -o jsonpath='{.spec.replicas}{"\n"}'
   kubectl -n bedrock-system scale deploy bedrock-operator --replicas=0
   kubectl -n kube-system scale deploy ovn-central --replicas=0
   kubectl -n kube-system wait --for=delete pod -l app=ovn-central --timeout=5m
   ```

3. Find the first master. `ovn-central` starts a new cluster only on the
   first address of `NODE_IPS`:

   ```
   kubectl -n kube-system get deploy ovn-central \
     -o jsonpath='{.spec.template.spec.containers[0].env[?(@.name=="NODE_IPS")].value}{"\n"}'
   ```

4. On every master, move the old files aside. Move the `.hdr` files too: with
   a raft header and no database, `ovn-central` rejoins the old cluster.

   ```
   sudo mkdir -p /var/lib/bedrock/ovn-before-restore
   sudo sh -c 'mv /etc/origin/ovn/ovn[ns]b_db.db /etc/origin/ovn/ovn[ns]b_db.hdr /var/lib/bedrock/ovn-before-restore/ 2>/dev/null; ls /etc/origin/ovn'
   ```

5. On the first master only, put the backups in place as the database
   files:

   ```
   sudo install -m 0600 /root/ovn-restore/ovn/ovnnb_db.backup /etc/origin/ovn/ovnnb_db.db
   sudo install -m 0600 /root/ovn-restore/ovn/ovnsb_db.backup /etc/origin/ovn/ovnsb_db.db
   ```

   When `ovn-central` starts there, `ovn-ctl` sees a standalone database and
   turns it into a new one-member cluster (`ovsdb-tool create-cluster`). The
   other masters have no files, so they join that cluster.

6. Start `ovn-central`, then the operator, each with its count from step 2:

   ```
   kubectl -n kube-system scale deploy ovn-central --replicas=<ovn-central count>
   kubectl -n kube-system rollout status deploy ovn-central --timeout=10m
   kubectl -n bedrock-system scale deploy bedrock-operator --replicas=<operator count>
   ```

7. Check the cluster on each `ovn-central` pod. Every pod must show
   `Status: cluster member` and the same number of servers as masters:

   ```
   for pod in $(kubectl -n kube-system get pods -l app=ovn-central -o name); do
     kubectl -n kube-system exec $pod -c ovn-central -- ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound | grep -E 'Status|Role'
     kubectl -n kube-system exec $pod -c ovn-central -- ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/status OVN_Southbound | grep -E 'Status|Role'
   done
   kubectl -n kube-system exec deploy/ovn-central -c ovn-central -- ovn-nbctl --no-leader-only ls-list | head
   ```

8. Restart the Fabric controller, so it writes the objects that changed after
   the backup, and check that the chassis come back:

   ```
   kubectl -n kube-system rollout restart deploy fabric-controller
   kubectl -n kube-system exec deploy/ovn-central -c ovn-central -- ovn-sbctl --no-leader-only show | grep -c Chassis
   ```

   The count must be the number of hosts. Then check a VM of each tenant
   network. The alerts `OVNDatabaseDown` and `OVNRaftServerNotClusterMember`
   must resolve.

9. Delete `/root/etcd.tar.gz` and `/root/ovn-restore`: they hold cluster
   keys. Keep `/var/lib/bedrock/ovn-before-restore` until the network works,
   then delete it.

## Tested

The conversion in step 5 was run with the `ovsdb-tool`, `ovsdb-server` and
`ovs-lib` of the Fabric v1.2.7 image: an `ovsdb-client backup` of a
clustered Northbound database becomes a new cluster with `create-cluster`, a
second server joins it with `join-cluster` and serves the same logical
switches. Drill the whole runbook on a test cluster before you need it.
