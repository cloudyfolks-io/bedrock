# Upgrade

This page describes how the agent keeps images on a host, what an upgrade changes in cluster DNS, and what `bedrock upgrade abort` leaves behind.
The steps of an upgrade to this release are in the section "Cluster DNS" of `docs/network.md`.

Bedrock upgrades the cluster components, k0s and the Bedrock agent. It does not update or reboot the host OS.
The administrator handles OS updates and reboots separately. Drain each host first with [Host maintenance](maintenance.md#host-maintenance).

`bedrock bundle pull` and automatic upgrade downloads require Cosign v3.0.0 or newer to verify the release signature.
For an offline upgrade, verify the downloaded bundle on a connected host, then pass the verified file with `--bundle`.

### Copying the bundle onto a controller

A bundle is several GB. Writing it onto a controller in one burst fills the page cache, and its writeback delays the fsyncs of etcd on the same disk: on the simulated fabric a 7.7 GB copy stalled etcd for more than 10 s and moved the API VIP.
Bedrock syncs its own writes of a bundle (the staging by `bedrock upgrade` and the download of each agent from the depot) every 64 MiB, so their writeback stays small.
For the copy you do by hand, put the file on a disk other than the etcd disk when the host has one, and cap the rate, for example:

```sh
rsync --bwlimit=100M --progress bedrock-<version>-bundle-<arch>.tar.zst root@<controller>:/var/tmp/
```

`ionice -c3` helps only on a disk with the BFQ scheduler; most NVMe and virtio disks use `none`, so the rate cap is what counts.

## Upgrade to the next release

An upgrade from release N to release N+1 runs code of both releases.
The code of N cannot change after N is tagged, so release N+1 must keep the contract of this section.
The tests `upgrade_future_test.go` of the operator and `future_release_test.go` of the agent give the code of this release a Release and a `bundle.yaml` of a later release.

### What each side runs

| Side | Runs |
| --- | --- |
| Operator of N | The phases `Preflight`, `Backup` and `Preload`, and the switch of the operator Deployment to the image of N+1 at the end of `Preload`. An abort before the switch: the step `Cleanup` on every host and the switch back. The wait for a restore that the operator of N+1 started. |
| Agent of N | The steps `Preload`, `Backup`, `K0sUpdate` of the `ControlPlane` phase, `AgentUpdate`, `Cleanup` and `Restore`. `AgentUpdate` installs the agent of N+1. The agent of N+1 runs every later step. |
| CRDs of N | Every Bedrock CRD except `Release`, until the group `crds` of the `Components` phase applies the CRDs of N+1. |
| `bedrock upgrade` of N+1 | Stages the bundle in the depot, applies the Release CRD of N+1, and creates the Release object of N+1. |
| Operator of N+1 | The phases `ControlPlane`, `Components`, `Workers` and `Verify`, and an abort after the switch. |

### Rules for release N+1

- **CRDs.** The Bedrock API stays `v1alpha1`, with no conversion. A change of a CRD only adds optional fields. It does not remove or rename a field, change its type, add a required field, add a default to a field, or add a validation that an existing object fails. Until the `Components` phase, the API server removes every field that the CRDs of N do not know, so the operator of N+1 does not rely on a new field of a Bedrock object other than `Release` before it applies its CRDs.
- **Release.** The operator of N reads `spec.version`, `spec.image`, `spec.upgradeFrom` and the condition `Ready` of the Release of N+1. The agent of N reads `spec.k0sVersion`, `spec.k0sChecksums`, `spec.bedrockChecksums`, `spec.k0sAirgapChecksums`, `spec.image` and `spec.images`. These fields keep their meaning.
- **Bundle and depot.** The format of the bundle only adds fields. The depot keeps the layout `<version>/<arch>/` with `bundle.yaml`, `k0s/k0s`, `bedrock/bedrock`, `fabric/kubectl-ko`, `images/k0s-airgap.tar` and `images/<file>`. `<file>` is the name that Bedrock derives from the image reference. In `bundle.yaml`, the fields `version`, `arch`, `images[].ref`, `images[].file`, `kubectlKo.image` and `kubectlKo.sha256` keep their meaning. Every image of `bundle.yaml` is in `spec.images` or `spec.image` of the Release.
- **Steps.** Until `AgentUpdate` has run on a host, the operator of N+1 gives that host only the steps that the agent of N knows: `Preload`, `Backup`, `K0sUpdate`, `K0sReconfigure`, `AgentUpdate`, `Prune`, `Cleanup` and `Restore`. The agent of N fails any other step.
- **Operator and agent.** The switch changes only the image of the container `operator` of the Deployment `bedrock-system/bedrock-operator`. The operator of N+1 starts with the arguments, environment and RBAC of N. The agent of N+1 starts with the systemd unit and configuration of N. Release N+1 changes these itself, after it starts.
- **k0s.** The agent of N replaces the k0s binary and restarts k0s. It does not check the version skew. Release N+1 names a k0s version that k0s supports as an upgrade from the k0s of every release in its `upgradeFrom`.

### Supported upgrades

An upgrade goes from the previous minor release only. The `upgradeFrom` list of release N+1 names every released patch of release N, and nothing older. To skip a release, upgrade twice.
The `upgradeFrom` list of this release is empty: it is a fresh install only (see [Releases that remove managed databases or Harbor](#releases-that-remove-managed-databases-or-harbor)).
The operator of N refuses the upgrade in `Preflight` when the Release of N+1 does not list the running version, and when N+1 is older than N.

If a bug in the code of N that runs in an upgrade is found after N is tagged, the fix ships as the patch release N.1. The `upgradeFrom` list of N+1 can then leave out N.0, so that N.1 is the required source: a cluster on N.0 upgrades to N.1 first.

### Before the upgrade starts

`Preflight` refuses to start the upgrade while another planned outage runs, because the upgrade drains every host and then uncordons it:

- A Node is cordoned. Finish the work that cordoned it, then run `kubectl uncordon <node>`.
- A Host is in maintenance, or enters or leaves it. End the maintenance first (`spec.maintenance: false`), and wait until `status.maintenance` is gone.

The upgrade then has the condition `UpgradeBlocked` with a message that names each problem. Fix them, then run `bedrock upgrade resume`.

### What clients of the API see

The `K0sUpdate` step restarts k0s on one control plane node at a time, and `K0sReconfigure` can restart it again in the Workers phase. kube-vip on the node that holds the API VIP (the kube-vip lease `kube-system/plndr-cp-lock`) renews the lease through the API server of its own node, so a k0s restart there would take the VIP away until the lease expires (15 s). Before such a step on the holder, the upgrade names another control plane node with a Ready kube-vip as the holder of the lease. That kube-vip takes the VIP within about 2 s and sends gratuitous ARP; the old holder drops it at its renew deadline (10 s). Both answer for the API in between, so clients lose nothing. The step starts one lease duration after the move, with the message `moving the API VIP from <node> to <node>` and then `waiting for <node> to release the API VIP to <node>`. When no other kube-vip is Ready, the step runs without the move.

The etcd member of the restarted node leaves and rejoins. When that member leads etcd, the agent first hands the leadership to a healthy voting member (`etcd leader moved to member <id> before the k0s restart` in the agent log; a transfer takes about 0.1 s), so the restart costs no election. It does the same before every k0s restart of a controller (certificate renewal, encryption, authn flags). Without it, the S1-C lab saw an election stall etcd writes and reads for several seconds on its slow nested disks (WAL fsync p99 16 ms, applies up to 1 s); the kube-vip that had just taken the VIP missed its renewal and the VIP was away for 18.8 s. The remaining effect of the restart can delay API requests for 1 to 2 s. Clients that retry, as `kubectl` and the controllers do, see only the delay. Elastic IPs and VM traffic do not depend on the API VIP. Before this move, the simulated fabric measured the API VIP away for 8.4 s once per upgrade, at the restart of the node that held it.

## Releases that remove managed databases or Harbor

The first lean release supports fresh installs and a separately qualified
adoption from the legacy Ansible deployment. Its `upgradeFrom` list is empty.
It does not support in-place upgrades from older Go Bedrock releases.

Before upgrading an existing deployment, migrate these services and verify that
the replacement can restore their data and serve their clients. Keep the source
and its backups until the migration is accepted. Do not delete database
resources, volume claims, or Harbor projects to make the upgrade check pass.

The first release that removes these components must list only source releases
with the retirement check in `upgradeFrom`. Fence changes to the retired
products during the final inventory and upgrade. The check stops an upgrade
when it finds enabled add-ons, an applied inventory, or remaining service
resources. It does not verify that a migration or restore succeeded.

## Image archive

A bundle holds one tarball for each image and one tarball of the k0s images (airgap).
The agent keeps these tarballs in the archive `/var/lib/bedrock/images/<version>/<arch>/`.
k0s does not read the archive.

k0s imports each tarball of `/var/lib/k0s/images` again at every start, before the kubelet starts.
A host with many tarballs then has no kubelet for minutes after each k0s restart.
So in steady state `/var/lib/k0s/images` is empty, and the kubelet starts at once.

| Event | What the agent does |
| --- | --- |
| Upgrade, step Preload | It downloads the tarballs that containerd does not hold. It imports them with `ctr`. It keeps them in the archive of the target version. |
| Agent start and each agent loop | It links into `/var/lib/k0s/images` each archived tarball that containerd does not hold, and records the link in `/var/lib/bedrock/image-links`. In a later loop it pins the images and removes the link. It never waits in the loop. |
| After an import | It sets the label `io.cri-containerd.pinned=pinned` on each image. It removes the label `io.k0sproject.ocibundle-paths`. The garbage collection of the kubelet then keeps these images. |
| A tarball of an older release in `/var/lib/k0s/images` | It hard links the tarball into the archive of each version whose release image list names it. It removes the original only when the archived file has the same content. A tarball that no list names stays where it is. |
| Upgrade, step Prune | It keeps the files that the release image list of the target version names, and its airgap tarball. It links the shared tarballs of the old version into it. It removes the other versions. It removes the pin of images that only a removed tarball named. |
| Upgrade, step Cleanup (abort) | It keeps the archive of the old version. It removes the archive of the target version. |
| Abort or restore on a host with no containerd store | It links the tarballs of the old version into `/var/lib/k0s/images` before k0s starts. |

An image is done when it is pinned and has no k0s source label. The agent removes a link only when the image is done, or when the archive of the link is gone.
If k0s does not import a link within the k0s timeout, the agent removes the link and tries again later, with a backoff from one minute to one hour. The host then reports the condition `ImagesImported` with the status `False`.
Every `k0s ctr` call has a time limit of 30 seconds.

The agent never removes the last copy of a tarball.
If the archive of the version to keep does not exist, it removes nothing.

The depot serves the bundle over plain HTTP, so the agent checks what it downloads in the step Preload against the Release object of the target version.
The agent stops the step if `bundle.yaml` names another version, or an image that is not in the release image list.
It also stops the step if the file of an image is not the name that Bedrock derives from the image reference.
Before the import, it reads the `index.json` and `manifest.json` of each image tarball, and stops the step if the tarball names another image than the image of the file.
The release records the SHA-256 of the k0s airgap tarball for each architecture in `spec.k0sAirgapChecksums`.
The agent checks the airgap tarball against it before the import, and stops the step if the release has no checksum for the architecture of the host.
An image reference with a digest is checked after the import. An image reference with only a tag is not checked.

On an upgrade from a release that has no `spec.k0sAirgapChecksums`, the agent of the old release runs the step Preload, and does not check the airgap tarball.
`bedrock upgrade` applies the Release CRD of the target release, and waits until it is established, before it creates the Release object.
The API server then keeps every field of the new release.
After it creates the Release object, `bedrock upgrade` reads it back. If a field is missing, it deletes the object and stops with an error that names the field.
If a Release object of the target version exists with another spec, `bedrock upgrade` stops with an error that names the fields that differ.

An earlier `bedrock upgrade` created the Release object before the CRD, so the API server removed `spec.k0sAirgapChecksums`.
Such a Release object has the condition `Ready` with the status `False` and the reason `SpecMismatch`, and `bedrock upgrade` stops with the error `release <version> exists with a different spec (k0sAirgapChecksums)`.
The object cannot change. To recover when the upgrade is blocked, aborted, or not started, delete the object, and then run `bedrock upgrade` again.
The operator of a running version creates its own Release object again if it is missing.

```sh
kubectl delete release <version>
bedrock upgrade --to <version>
```

The restore scripts of [Backup](backup.md#etcd-snapshots) do the same link step on a host with no containerd store.
The link names have the form `<version>-<file>`.

## Cleanup failure during `bedrock upgrade abort`

The abort runs the `Cleanup` step on each host. The abort is finished only when `Cleanup` succeeded on every host. The operator then deletes the NodeUpgrades and sets the phase `Idle` with the reason `Aborted`.
The agent retries `k0s ctr` calls of `Cleanup` while containerd is down or restarts, with a backoff, for up to 6 attempts.
If the step still fails on a host, the operator runs it again on every host that failed. The cluster stays in its phase, and the message of the upgrade names the host and the error, for example `abort: cleanup failed on node-b: <error>, attempt 2`.
The operator makes at most 5 attempts. After that it sets the phase `Failed` with the reason `PhaseFailed`. The message names the host, the error, and the number of attempts. The abort action stays set.
To run the cleanup again after you fix the host, delete the NodeUpgrade of the host: `kubectl delete nodeupgrade <version>-<node>`. The operator creates it again and the step runs.

## CoreDNS after `bedrock upgrade abort`

An upgrade moves cluster DNS from the CoreDNS of k0s to the CoreDNS of the release.
The `K0sUpdate` step of the new agent disables the k0s CoreDNS in the k0s unit of each control plane node.
On an upgrade from a release whose agent does not do this, the old agent runs `K0sUpdate` in the ControlPlane phase and the unit keeps the k0s CoreDNS. The Workers phase then runs the step `K0sReconfigure` on each control plane node after `AgentUpdate`. The new agent changes the unit and restarts k0s only when the unit changed. So k0s restarts twice per control plane node on such an upgrade, one node at a time, and each restart waits for `/readyz`. The k0s CoreDNS runs until the second restart.
The Components phase then takes over the objects of k0s, and the `Prune` step removes the old k0s manifest directory.
`bedrock upgrade abort` does not change the unit file. The flag `--disable-components` keeps `coredns`.
Cluster DNS keeps working in every case below, because an object is never deleted and the Service keeps its address.

| Phase of the abort | State after the abort |
|---|---|
| `ControlPlane` | The control plane is restored from the backup of the upgrade. The restored cluster holds the CoreDNS objects of k0s with the stack label. The restore also puts back the k0s manifest directory. The k0s unit still disables the k0s CoreDNS, so nobody updates these objects. They keep running. |
| `Components` or later | The abort is refused. Finish the upgrade or restore from the backup. |

Check the state with these commands:

```
kubectl -n kube-system get deployment,service,configmap,poddisruptionbudget -l k8s-app=kube-dns
kubectl get cluster cluster -o jsonpath='{.metadata.annotations}'
grep disable-components /etc/systemd/system/k0scontroller.service
```

The annotation `bedrock.cloudyfolks.io/k0s-coredns-takeover` shows that the take over ran.
Run the upgrade again to give the CoreDNS to the operator of the release. The take over is safe to repeat.

To let k0s manage CoreDNS again, do these steps on each control plane node:

1. Remove `coredns` from the list of `--disable-components` in `/etc/systemd/system/k0scontroller.service`.
2. Run `systemctl daemon-reload` and `systemctl restart k0scontroller`.

k0s then writes its own CoreDNS objects over the existing ones. Do this only on a cluster that runs the old release.

## The Prune step finds the k0s stack label again

The `Prune` step keeps the old k0s manifest directory `/var/lib/k0s/manifests/coredns` while an object of the old k0s stack has the label `k0s.k0sproject.io/stack=coredns`.
k0s puts the label back when a new leader applies a stack file that differs from the live objects.
With the directory removed, k0s would delete every labelled object, and cluster DNS would stop.
The step then fails and its message names the object and the command to repair it, for example:

```
kubectl -n kube-system label deployment coredns k0s.k0sproject.io/stack-
```

Find every labelled object, remove the label from each one, and run the `Prune` step again:

```
kubectl get deployments,services,configmaps,serviceaccounts,poddisruptionbudgets -n kube-system -l k0s.k0sproject.io/stack=coredns
kubectl get clusterroles,clusterrolebindings -l k0s.k0sproject.io/stack=coredns
```

## Kubelet reservations and eviction

Each host runs tenant VMs and Ceph together. The kubelet keeps memory and CPU for the operating system and the k0s processes, and it evicts pods before the host is out of memory or disk.
These settings control the values. Change them with `kubectl edit setting <key>`.

| Setting | Default | Use |
|---|---|---|
| `kubelet.system-reserved-memory` | `2Gi` | Operating system and host daemons. |
| `kubelet.kube-reserved-memory` | `4Gi` | etcd, kube-apiserver, kube-controller-manager, kube-scheduler, kubelet and containerd. |
| `kubelet.system-reserved-cpu` | `500m` | Operating system and host daemons. |
| `kubelet.kube-reserved-cpu` | `1` | k0s processes. |
| `kubelet.eviction-memory-available` | `1Gi` | Hard eviction threshold of `memory.available`. |
| `kubelet.eviction-nodefs-available` | `10%` | Hard eviction threshold of `nodefs.available`. |
| `kubelet.eviction-imagefs-available` | `15%` | Hard eviction threshold of `imagefs.available`. |
| `kubelet.max-pods` | empty | Maximum Pods per node. Empty keeps the existing host flag or the k0s default. |
| `kubelet.resolv-conf` | empty | Absolute path to the resolver file for Pods that use node DNS. Empty keeps the existing host flag or k0s resolver selection. |

The defaults fit a 3-host hyperconverged cluster with 2 OSDs on each host and 128 GiB of memory. Bedrock also sets `nodefs.inodesFree<5%`.
A memory value is never larger than one eighth of the memory of the node. This keeps small lab nodes usable.
The OSD, mon, mgr, mds and rgw pods are not part of the reservation. They have their own requests, see `docs/storage.md`.

The agent writes the values as `--system-reserved`, `--kube-reserved`, `--eviction-hard` and, when set, `--max-pods` and `--resolv-conf` in `--kubelet-extra-args` of the k0s unit. `bedrock init` and `bedrock join` write them on a new host. Use `--kubelet-setting` to pass the supported Settings as `key=value` pairs during installation. Bedrock checks that a configured resolver file exists before it writes the flag.
An existing host gets them in the `K0sReconfigure` step of the Workers phase. The step reads the settings of the cluster, changes the unit, runs `systemctl daemon-reload` and restarts k0s one node at a time, after the drain. Flags that an administrator added to `--kubelet-extra-args` stay.
`bedrock init --kubelet-setting` creates cluster Settings. `bedrock join --kubelet-setting` is for one host only: the join records the values in `/etc/bedrock/kubelet-settings.json` on that host, and the agent lays them over the cluster Settings each time it writes the flags (`K0sUpdate` and `K0sReconfigure`). An upgrade keeps the reservations a host was joined with. To give such a host the cluster values again, remove the key from the file (or the file); the next `K0sReconfigure` applies the change. A file with an unknown key or a bad value stops the step with an error instead of dropping the host's values. `bedrock reset` removes the file.

## Release image pin

The release workflow pushes the Bedrock image, then runs `bedrock release pin-image` with the digest of the image. The files `release.yaml`, `images.txt` and the manifests in the bundle then name the image as `<tag>@sha256:<digest>`. The release directory inside the image keeps the tag, because the digest of an image cannot be part of the image.
