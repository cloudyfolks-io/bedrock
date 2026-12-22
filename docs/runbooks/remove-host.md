# Remove a host

Use this runbook to take a host out of the cluster for good: a host that
returns to the vendor, a host with a failed mainboard, or a host that you
shrink away. To replace only a broken etcd member and keep the host, use
[Replace an etcd member](replace-etcd-member.md).

`bedrock node remove` does the work. It runs on a controller that stays in the
cluster, with the admin kubeconfig of that controller.

## What the command does

The command first checks that the removal is safe. It refuses, and changes
nothing, when:

- The host is the only controller.
- Another controller is not `Ready`, or reports etcd as unhealthy.
- A Ceph pool would have fewer OSD hosts than its `min_size`. I/O would stop.
- Some Ceph PGs are not `active+clean`. For a host whose OSDs are all down
  already (a dead host), the command only needs every PG to be `active`.

Two more problems leave the cluster degraded, not broken. The command
refuses them too, unless you remove a dead host with `--dead` (see
[Replace a dead host in a 3-host cluster](#replace-a-dead-host-in-a-3-host-cluster)):

- The cluster has 3 or more controllers and the removal leaves fewer than 3.
  Two etcd members tolerate no failure at all.
- A Ceph pool would have fewer OSD hosts than its `size`. The failure domain
  is the host, so Ceph cannot place all the copies. The command names all
  such pools on one line: `ceph: pools bedrock-block, .mgr, ... have size 3,
  only 2 OSD hosts would remain; 3 copies do not fit on 2 hosts`.

For a host that runs, the refusal says to join the replacement first. For a
host that is down (its Node is not `Ready` and its OSDs are down), it says
why that does not work and names `--dead`.

When the checks pass, the command marks the Host with the annotation
`bedrock.cloudyfolks.io/removing` and runs these steps in order:

1. Cordons the Node.
2. Waits until the operator drops the host from the CephCluster, so Rook does
   not start its OSDs again, then sets the CRUSH weight of the OSDs of the
   host to 0 and marks them `out`. With only `out`, the host bucket keeps its
   weight and CRUSH can fail to find another host for some PGs: in a lab with
   one small OSD host, 6 PGs stayed `active+clean+remapped` with two copies.
3. Waits until `ceph osd safe-to-destroy` passes for those OSDs and all PGs are
   `active+clean` with no misplaced objects. Ceph copies the data to the other
   hosts first. This takes as long as the data needs. When fewer OSD hosts
   remain than the `size` of a pool (only after `--dead`), the PGs cannot be
   clean before the replacement joins: the command waits only until every PG
   is `active`, so none is below `min_size`. The step decides from the live
   state, so a run that continues without `--dead` does the same.
4. Scales the OSD Deployments to 0, purges the OSDs (`ceph osd purge`), and
   deletes the OSD Deployments and the OSD prepare Job.
5. Drains the Node. VMs with the `LiveMigrate` eviction strategy migrate. A
   `NotReady` Node is not drained: its pods go when the Node is deleted, and
   KubeVirt starts the VMs again on other hosts. DaemonSet pods and pods
   that tolerate the cordon (ovn-central and the fabric controller tolerate
   every `NoSchedule` taint) stay: an eviction would put them straight
   back. The command names them (`<host> drained; ... tolerate the cordon
   and go with the Node`). They stop with k0s in step 8, and Kubernetes
   deletes them with the Node; no step waits for them.
6. Removes the Ceph monitor of the host the way Rook documents it: scales it
   to 0, removes it from the monmap (`ceph mon remove`), pauses the Rook
   operator, deletes the monitor's Deployment, Service and entry in
   `rook-ceph-mon-endpoints`, and starts the operator again. Then it waits
   until the monitors left are in quorum and, when enough hosts remain,
   Rook has started a replacement monitor on another host. That took 12
   minutes in the lab: Rook first tries to restart the two monitors left,
   Ceph refuses that while only two are in quorum (`not enough monitors
   would be available`), and Rook goes on to the new monitor after 10
   minutes.
   Bedrock does not wait for Rook's own failover: in the lab Rook re-created
   the stopped monitor and never failed it over.
7. Removes the empty CRUSH host bucket.
8. Waits until the Node is `NotReady`. **You stop the host in this step**: the
   command prints `Stop it now: run sudo k0s stop on <host>`. A dead host is
   `NotReady` already and the step passes at once. With `--dead`, a Node that
   is `Ready` again fails the step: the host was not powered off.
9. Removes the etcd member (`k0s etcd leave --peer-address`), and the k0s
   `EtcdMember` object, and its `ControlNode` object if there is one.
10. Kicks the host from the OVN Northbound and Southbound raft clusters
    (`ovn-appctl cluster/kick`) when it was a Fabric master. The operator then
    shrinks `ovn-central` to the remaining masters.
11. Deletes the Node, then the Host of the host.

A refusal prints `refusing to remove <host>:` and one line per problem, each
with what to do about it, then `Nothing was changed.` There is nothing to
continue: fix the problems (for example join a replacement controller, or add
an OSD host for a size-3 pool) and only then remove the host. For a dead host
the refusal ends with what `--dead` does.

Each step reads the live state first. When the command stops after the checks
passed (a timeout, a lost SSH session, Ctrl-C), it prints `The removal of
<host> has started. Run bedrock node remove <host> again to continue.` Run it
again with the same name: it continues where it stopped and does not run the
safety checks a second time.

## Before you start

- Read the cluster state from a controller that stays:

  ```
  kubectl get host,nodes
  sudo k0s etcd member-list
  kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph -s --conf=/var/lib/rook/rook-ceph/rook-ceph.config
  ```

- Make sure that the other hosts have the free space for the data of the host.
  Ceph stops the copy at the backfillfull ratio (90 percent), and the command
  then waits.
- For a 3-host cluster with `storage.replicas` 3: join the new host first (see
  the [datacenter install guide](../install-datacenter.md)), wait for
  `HEALTH_OK`, then remove the old host. When the old host is dead, see
  [Replace a dead host in a 3-host cluster](#replace-a-dead-host-in-a-3-host-cluster).
- Take an etcd snapshot. See [Etcd snapshots](../backup.md#etcd-snapshots).

## Remove the host

On a controller that stays, as root:

```
bedrock node remove <host>
```

Type the host name to confirm, or pass `--yes`. The default timeout is 6 hours;
use `--timeout` for a bigger data set.

When the output says `Stop it now`, stop k0s on the host that you remove:

```
ssh <host> sudo k0s stop
```

A dead host is `NotReady` already, and the command goes on by itself.

The command ends with `<host> removed`.

## After the removal

On the removed host, when it still runs:

```
sudo bedrock reset --yes
sudo reboot
```

`bedrock reset` stops `bedrock-agent.service`, unmaps the RBD devices of guest
volumes while Ceph is reachable, and then runs `k0s reset`. See
`docs/storage.md#reset-a-host-with-guest-volumes`.

Wipe its OSD disks before you use them in another cluster or join the host
again. Name them on the reset, which wipes them after `k0s reset`:

```
sudo bedrock reset --yes --wipe-disk /dev/disk/by-id/<disk> [--wipe-disk ...]
```

It runs `wipefs -a`, `sgdisk --zap-all` and `blkdiscard` where the device
supports it, and zeroes the first MiB at 0, 1, 10, 100 and 1000 GiB, where
BlueStore (Ceph 19 and later) keeps copies of its label; it refuses a mounted
disk. `wipefs` and `sgdisk` alone leave the label copies: in the lab the new
OSD on such a disk aborted in `expand-bluefs` (`not all labels read
properly`). `bedrock init` and `bedrock join` refuse disks with an old Ceph
signature or label copy that they are given; devices added to the Host later
are not checked, so wipe first.

Check the cluster:

```
kubectl get nodes,host
sudo k0s etcd member-list
kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph -s --conf=/var/lib/rook/rook-ceph/rook-ceph.config
kubectl -n kube-system get deploy ovn-central
```

Expect: no Node or Host for the removed host, one etcd member less, Ceph
`HEALTH_OK` with one monitor per remaining host (up to 3), and `ovn-central`
with one replica per remaining master.

## Replace a dead host in a 3-host cluster

A 3-host cluster with 3 controllers and `storage.replicas` 3 cannot join the
replacement first when one host is dead. `k0s join` adds a voting etcd
member, and etcd refuses a new member while one of its 3 members is down
(`etcdserver: unhealthy cluster`). The normal removal refuses too, because
it would leave 2 controllers and pools of size 3 on 2 hosts. `--dead`
removes the dead host first and accepts that degraded state until the
replacement joins.

`--dead` does not lift the other checks. It is refused when the Node of the
host is `Ready`: for a host that runs, join the replacement first.

1. Make sure that the host is powered off, or cut from every network. It
   must stay so: if it still runs, its VMs run twice once Bedrock starts
   them on other hosts, and their disks get corrupted.

2. On a controller that stays, as root:

   ```
   bedrock node remove <host> --dead --confirm-powered-off
   ```

   Type the host name to confirm, or pass `--yes`. The command prints the
   degraded problems as `warning:` lines and runs the steps above. It removes
   the etcd member (2 of 3 members are healthy, so etcd allows it), the Ceph
   monitor, the OSDs (it waits only until every PG is `active`), the CRUSH
   host, the OVN Northbound and Southbound raft members, and the Node and
   Host objects. It does not ask you to stop the host.

3. The command ends with `<host> removed` and `The cluster is degraded: 2
   controllers, which tolerate no further failure; 2 OSD hosts for pools of
   size 3, ...`. Degraded means:
   - etcd has 2 members. It keeps working, but the loss of one more
     controller stops the control plane.
   - The pools keep 2 copies, not 3 (`active+undersized+degraded`, Ceph
     `HEALTH_WARN`). I/O goes on. The loss of one more OSD host stops I/O.
   - Ceph runs 2 monitors, or 3 with 2 on one host.
   - `ovn-central` runs with the 2 masters left.

   Join the replacement now.

4. Prepare the replacement. Use either a new or reinstalled machine with the
   same name and address, or the same machine after a reset:

   ```
   sudo bedrock reset --yes --wipe-disk /dev/disk/by-id/<OSD disk> [--wipe-disk ...]
   ```

5. On a controller, create a token with the roles of the old host, and join
   the replacement with it (see the
   [datacenter install guide](../install-datacenter.md#step-4-join-the-other-hosts)):

   ```
   sudo bedrock token create --roles control-plane,ceph-osd,fabric-gateway,workload
   sudo bedrock join --token <token>
   ```

6. Set the OSD disks of the new Host:

   ```
   kubectl patch host <host> --type merge \
     -p '{"spec":{"storage":{"devices":["/dev/disk/by-id/<OSD disk>"]}}}'
   ```

7. Wait until the cluster is whole again:

   ```
   kubectl get nodes,host
   sudo k0s etcd member-list
   kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph -s --conf=/var/lib/rook/rook-ceph/rook-ceph.config
   kubectl -n kube-system get deploy ovn-central
   ```

   Expect 3 `Ready` Nodes, 3 etcd members, 3 monitors in quorum, 3 OSDs `up`
   and `in`, `HEALTH_OK`, and `ovn-central` 3/3.

When the command stops on the way, run the same command again. It continues
where it stopped, with or without `--dead`.

## When the command waits

| Output | Meaning | What to do |
|---|---|---|
| `waiting for the operator to drop <host> from the CephCluster` | The operator has not rendered the storage yet. | Check that `bedrock-operator` runs: `kubectl -n bedrock-system get pods`. |
| `waiting for Ceph to move the data off OSDs ...` | The backfill runs. | Watch `ceph -s`. If it does not progress, check for full OSDs (`ceph osd df`). |
| `draining <host>: ...` | Pods still run. A VM that cannot migrate blocks the drain. | See [Compute](../compute.md) for the eviction strategies. Stop the VM, or change its strategy. |
| `waiting for the Rook operator to stop` or `to start` | Bedrock paused the operator to remove a monitor. | Wait. Run the command again after an interruption: it starts the operator first. |
| `waiting for N Ceph monitors in quorum` | Rook has not started the replacement monitor yet. | Check the operator log and the `rook-ceph-mon-*` pods. |
| `... Stop it now ...` | The command needs the host stopped. | Run `sudo k0s stop` on it, or power it off. |

A host in maintenance (`spec.maintenance: true`) can be removed. While the
annotation `bedrock.cloudyfolks.io/removing` is on the Host, the maintenance
does nothing on it: it neither uncordons the Node nor touches its OSDs. The
purge of the OSDs drops their `noout` flags.

## Undo before step 2

Before the OSDs are out, you can stop and keep the host:

```
kubectl annotate host <host> bedrock.cloudyfolks.io/removing-
kubectl uncordon <host>
```

After the OSDs are out, add the host back as a new host: reset it and join it
again.
