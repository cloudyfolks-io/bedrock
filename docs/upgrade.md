# Upgrade

The administrator upgrades Bedrock node by node: controllers first, one at a time, then workers. The API definitions (CRDs) of the new release go in with the first upgraded controller. The components follow once every controller and more than half of all hosts run it: the agent of a controller puts the new operator into the cluster, and that operator applies the rest of the release. No command does the whole upgrade, and Bedrock does not update or reboot the host OS.

## Before you start

- Read the release notes.
- Move the VMs that run on an old launcher. See [Before the next KubeVirt version](compute.md#before-the-next-kubevirt-version).
- Get the bundle with `bedrock bundle pull vX.Y.Z`. It verifies the release signature and needs Cosign v3.0.0 or newer. For an offline copy, verify the bundle on a connected host and copy the verified file; `--bundle` of `bedrock init` and `bedrock join` takes it too (see [Copying the bundle onto a controller](#copying-the-bundle-onto-a-controller)). A prerelease of `bundle.yml` is checked by hand (see [Release bundle](ci.md#release-bundle)).
- Check that the cluster is healthy, on a controller:

  ```sh
  kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.version}{"\n"}{range .status.conditions[*]}{.type}={.status} {end}{"\n"}'
  kubectl get nodes
  kubectl get hosts
  kubectl -n rook-ceph exec deploy/rook-ceph-operator -- ceph --conf=/var/lib/rook/rook-ceph/rook-ceph.config status
  ```

  `Available` is `True`, `Progressing` and `Degraded` are `False`. Every Node is `Ready` and not cordoned. No Host shows `Fencing` or `Maintenance`. Every Host shows the same `Version` and `K0s`. Ceph is `HEALTH_OK`.

  `kubectl get addons rook-ceph kubevirt monitoring` shows the Rook, KubeVirt and monitoring versions that run. The new release must list them (see [Versions](addons.md#versions)).
- Take a control plane snapshot and copy it out of `/var/lib/bedrock/backups`. It is the only way back, and the controllers keep only the newest 7 [etcd snapshots](backup.md#etcd-snapshots), in that directory and in `backup.target`, so later snapshots push it out. No command takes one at once. To get a fresh one, note the Setting `backup.etcd-schedule`, set it to a time a few minutes ahead (cron, UTC), wait for the new file in `/var/lib/bedrock/backups` of each controller, and set the old value again:

  ```sh
  kubectl get setting backup.etcd-schedule -o jsonpath='{.spec.value}{"\n"}'
  kubectl patch setting backup.etcd-schedule --type merge -p '{"spec":{"value":"30 14 * * *"}}'
  ```

  A [sealed archive](backup.md#sealed-archives) opens with the host key or with an admin recipient, so set `backup.archive-recipients` before you take the snapshot. With `backup.target` and the recipients set, the controllers also upload the file (see [Off-cluster copy](backup.md#off-cluster-copy)). With `backup.target` and no recipient, nothing is uploaded. In every case keep your own copy off the hosts, and a copy of the encryption key of the Secrets.
- Install the `zstd` program on the controllers and workers and keep the bundle of the old release: the way back unpacks it with `tar --zstd`.
- On an offline cluster, run `sudo bedrock bundle install <file> --images-only` on every host first. The operator and the components of the new release can run on a host that is not upgraded yet.

## Upgrade each host

k0s does not update itself and asks no update server: `bedrock init` and `bedrock join` disable its components `autopilot` and `update-prober`.
An upgrade does not change the flags of `k0scontroller.service`.
If `--disable-components` in `/etc/systemd/system/k0scontroller.service` of a controller lacks one of the two names, add it and run `sudo systemctl daemon-reload` before you restart k0s.

Take the controllers one at a time, then the workers. Do not start a host before the one before it is back.

```sh
sudo bedrock node maintenance on <host> --wait    # on a controller
sudo bedrock bundle install <file>                # on the host
sudo bedrock restart-k0s                          # on the host
sudo bedrock node maintenance off <host> --wait   # on a controller
```

Before the next host:

- `restart-k0s` ended without an error;
- `kubectl get host <host>` shows the new `Version` and `K0s`;
- `maintenance off --wait` ended: the host is out of maintenance and Ceph has recovered. See [Host maintenance](maintenance.md#host-maintenance) when the operator refuses or waits.

One host completes "every controller and more than half of all hosts". After that host, stop and wait until the Cluster records the new version, before you start the next one:

```sh
kubectl wait --for=jsonpath='{.status.version}'=<version> cluster.platform.cloudyfolks.io/cluster --timeout=30m
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
```

Then upgrade the remaining workers.

With one or two controllers the operator refuses the maintenance of a controller, and with one host every maintenance. On such a host leave out both `maintenance` commands and run `sudo bedrock restart-k0s --without-maintenance`. VMs on the host can stop, and the API is down while k0s restarts, also with two controllers, because one etcd member alone has no majority. Workers are upgraded with maintenance as above.

## When the new release takes over

The agent of a controller takes its release from the release directory of its own version, which `bundle install` keeps. It acts while the Cluster records an older version, in two steps:

1. At once, it applies the CRDs. An upgraded agent may report status fields that the old CRDs reject, so the hosts could not show their new version without this. It applies them again if something else changes them, and stops when another controller reports a newer release.
2. It applies the `bedrock` group (the access rules and the operator Deployment) when both of these hold:
   - every controller, and more than half of all Hosts, report the new `status.agentVersion` and the k0s version of the release. A host that is down counts by what it last reported;
   - no Host is in maintenance, upgraded or not.

A broken host that cannot leave maintenance blocks step 2 until you repair it and end its maintenance, or [remove it](runbooks/remove-host.md): `sudo bedrock node remove <host>` on a controller. That is refused when too few hosts would remain, or when Ceph is not clean. Then power the host off and run `sudo bedrock node remove <host> --dead --confirm-powered-off`, which still needs every placement group to be active.

Maintenance does not block step 2 while an older release is being applied, or when the operator has been down for 3 minutes. No maintenance can end then, and a failing release would block the one that replaces it.

Step 2 does not wait for an older apply that has not finished. The agent does not prune, and it applies nothing again once the operator Deployment names the new image. Its journal says what it waits for:

```sh
sudo journalctl -u bedrock-agent | grep release
```

The new operator then applies every component group of the release ([below](#what-the-operator-does-when-its-release-changes)). The addons get the release after it is recorded, in their patch rolls: KubeVirt, CDI and AAQ in the one of `kubevirt`, metrics-server and Prometheus in the one of `monitoring`. A new KubeVirt release live-migrates the VMs into new launcher pods, and the roll does not wait for that (see [KubeVirt upgrades](compute.md#kubevirt-upgrades)). The Cluster shows `Progressing` with the reason `ApplyingRelease`. Until the release is recorded, a request for maintenance is refused with "a release is being applied". `restart-k0s --without-maintenance` is not refused: do not run it during an apply that is healthy (for one that keeps failing, see [below](#when-something-fails)). Do not use a new field of the API before the version is recorded: the components that act on it are not all there.

## Version rules

- Controllers before workers: a kubelet may not be newer than the API server.
- k0s moves one minor version at a time. `bundle install` refuses a larger step.
- An installed add-on needs a way to go on in the new release: its version, or one that it may move to. Each release has the newest add-on versions of the release before it, or versions that these may move to, and those newest versions also run on the k0s of the next release. So before the upgrade, set `spec.version` of an older add-on to the newest of its `status.availableVersions` and wait until `status.version` shows it, until no newer one is left. When the new release has only a version that the add-on may move to, the add-on stays as it is after the upgrade until you set `spec.version` to that one.
- Finish the upgrade of every host before the next one starts. Bedrock does not check this.
- A host that joins during the upgrade uses the bundle and the `bedrock` binary of `status.release` of the Cluster, which is the old release until the new one is recorded. Upgrade it like the others. A controller that joins with the old release counts as not upgraded.

## When something fails

- `bundle install` can be repeated: a second run changes nothing, also after a run that was cut off.
- `restart-k0s` can be repeated; it restarts k0s once more. When it says that `bedrock-agent` was not restarted, wait until k0s is ready and run `systemctl restart bedrock-agent`.
- `maintenance on` and `off` can be repeated.
- A failed apply by an agent is tried again in its next loop. A group that fails in the operator is applied again, and the Cluster is `Degraded`.
- The new operator Pod needs its image on the host that runs it: `kubectl -n bedrock-system get pods` shows a Pod that cannot pull it.
- A release that keeps failing is replaced by a newer one, see below.

Maintenance is refused while the failing release is being applied, so the hosts get the newer one without it. On an offline cluster, run `sudo bedrock bundle install <file> --images-only` on the other hosts first. Then, on every controller and on enough workers:

- If the newer release has the same k0s version, run `bundle install` and then `systemctl restart bedrock-agent`. k0s and the VMs keep running.
- With another k0s version, run `bundle install` and then `sudo bedrock restart-k0s --without-maintenance`, one host at a time. VMs on that host can stop: migrate them to another host or stop them first.

There is no rollback. The way back is to [restore the control plane](runbooks/restore-control-plane.md) from the snapshot. Use the snapshot that you took before the upgrade, not the newest one: later snapshots hold what the new release wrote. `bundle install` refuses an older release, so on each controller put the `k0s` and `bedrock` of the old bundle back by hand, after you stop k0s and before you restore, and restart the agent:

```sh
mkdir -p /root/old-release
tar --zstd --no-same-owner -xf <old bundle> -C /root/old-release k0s/k0s bedrock/bedrock
install -m 0755 /root/old-release/k0s/k0s /usr/local/bin/k0s
install -m 0755 /root/old-release/bedrock/bedrock /usr/local/bin/bedrock
bedrock bundle install <old bundle> --images-only
systemctl restart bedrock-agent
```

After an upgrade of every host, the [old images](#old-images) can be gone. `bundle install --images-only` puts them back into the image archive.

Do the same on every upgraded worker before you restart its kubelet, with `systemctl restart k0sworker` in place of the restore. Put the old binaries on every controller: one that still runs the new agent applies the new CRDs to the restored cluster within a minute, and the whole new release when the conditions [above](#when-the-new-release-takes-over) hold.

## The two node commands

Each command acts only on the host where it runs, as root. They do not enter or leave maintenance and they choose no order.

### Install a bundle

```sh
sudo bedrock bundle install <file> [--images-only]
```

The command reads the bundle before it changes anything, and refuses:

- a bundle of another architecture, or whose `bundle.yaml` and `release.yaml` differ;
- a host that `bedrock init` or `bedrock join` did not install;
- an operating system that the release does not list;
- a release older than the installed `bedrock`, or an installed version that it cannot compare;
- a k0s more than one minor version newer than the k0s that runs. When k0s is stopped, it compares with the installed k0s binary;
- on a controller, a release that has neither the version of an installed add-on nor one that this version may move to (see [Version rules](#version-rules)). It only warns with `--images-only`, when it cannot read the add-ons from the API server, and when a host or the Cluster is already at another release: the add-ons then wait for the end of the upgrade and cannot be moved;
- a bundle that lacks an image file that its `bundle.yaml` names;
- a file system without room. It needs room to unpack the bundle in `/var/lib/bedrock`, for new images twice their size there and in `/var/lib/k0s`, and for the binaries in `/usr/local/bin`. 15% of each file system that it writes to must stay free, also when the images are already on the host;
- a second run while the first one still runs.

Then it unpacks the bundle, verifies the checksums of k0s, `bedrock`, `kubectl-ko` and the k0s images, and puts the images into the [image archive](#image-archive). The agent imports and pins them, also while the old release runs. With `--images-only` it stops here, so an offline cluster can be prepared on every host first.

Without the flag it then installs `k0s`, `kubectl-ko` and `bedrock` in `/usr/local/bin`, and on a controller keeps the release directory of the bundle as `/var/lib/bedrock/release/<version>`. It restarts nothing, but from then on any restart of k0s or of the host starts the new k0s, and any restart of the agent the new agent. So install in maintenance, and restart as soon as the images are imported. A second run of the same bundle changes nothing, and a run that was cut off can be repeated.

The command checks the bundle against itself only. Get the bundle with `bedrock bundle pull`, which verifies its signature.

### Restart k0s

```sh
sudo bedrock restart-k0s [--timeout 10m] [--without-maintenance]
```

The command refuses while the agent still imports images of the [image archive](#image-archive), with either form: k0s would import them before it starts the kubelet, and an offline host needs them to start pods. An import that keeps failing shows in the condition `ImagesImported` of the Host. If an import cannot end, `systemctl restart` of the k0s service restarts without any check. When k0s does not run, the command cannot check the images and goes on.

It also refuses a host that is not in [maintenance](maintenance.md#host-maintenance) and drained, or on which a VM pod still runs. `--without-maintenance` skips this check: VMs on the host can stop. A host that the operator refuses to take into maintenance, such as the only host of a cluster or a controller of two, needs it.

On a controller of a cluster with more than one controller it also refuses, with either form, when another controller is not `Ready`, another etcd member is not healthy, or the controller holds the API VIP and no other controller has a `Ready` kube-vip. It then moves the API VIP and the etcd leadership away from the host, and stops if the other kube-vip does not take the VIP. It reads the cluster through the API server of its own node, so it cannot restart a controller whose API is down: use `systemctl` there.

It restarts the k0s service and waits until the installed k0s version runs, the kubelet has reported again, the Node is `Ready` and, on a controller, the API and etcd answer. Only then it restarts `bedrock-agent`, so `status.agentVersion` of the Host changes after k0s runs. If the wait ends first, the message names what is missing and the agent is not restarted. When k0s is ready later, restart the agent with `systemctl restart bedrock-agent`; the command would restart k0s once more. It does not leave maintenance: it prints the command that does.

## Old images

After an upgrade, each agent removes from its host the images and tarballs of the older releases that nothing in the cluster needs. The operator decides for the whole cluster, because one host cannot tell what a pod on another host, a stopped workload or a tenant cluster needs. An offline cluster cannot pull a removed image again.

1. Each agent reports in `status.olderImages` of its Host the images that only older releases in its [image archive](#image-archive) name. `status.olderImagesInUse` lists those that a container on the host uses, with up to 5 pods of each.
2. Every 5 minutes the operator of the recorded release reads the cluster and answers in `status.oldImages` of the Cluster: `removable` lists the images that nothing needs, `kept` lists each other image with up to 5 objects that need it, and `message` says why nothing is removable.
3. Each agent removes images that `removable` names. It does so only while `status.version` of the Cluster is its own release, the answer is from that release and at most 15 minutes old, every Host runs that release and no Host is in maintenance.

To see what stays, and why:

```sh
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.oldImages.message}{"\n"}{range .status.oldImages.kept[*]}{.image}{" "}{.usedBy}{"\n"}{end}'
```

A host also keeps the images that its own containers use, for example the pause image of a pod that started before the restart. `kept` does not list them, the Hosts do:

```sh
kubectl get hosts -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.olderImagesInUse}{"\n"}{end}'
```

To let a kept image go, change or delete the objects that need it, or restart the pods.

An object needs an image when a string in it names the image, also as separate `repository` and `tag` fields. The operator reads:

- Pods that can still run, and the templates of Deployments, StatefulSets, DaemonSets, ReplicaSets, ReplicationControllers, CronJobs, unfinished Jobs and PodTemplates, also at zero replicas or suspended;
- the ControllerRevisions and old ReplicaSets of the workloads of projects. Those of the components of Bedrock do not count, as Bedrock does not roll its components back. What runs in a project for Bedrock, such as the control plane and etcd of a KubernetesCluster, counts like any workload of that project, so an old image of it stays while such a revision exists;
- every ConfigMap;
- every custom resource, for example virtual machines and their snapshots, KubeVirt, CDI, Rook, database and catalog objects, Containers, Builds, Addons and Settings.

Some controllers make an image from a version. A k0s version, such as that of a KubernetesCluster or each one in the Setting `clusters.versions`, keeps `quay.io/k0sproject/k0s` of that version, also while the tenant cluster is suspended. While that Setting is `any`, every `quay.io/k0sproject/k0s` image stays. A version in KubeVirt, CDI, AAQ, Prometheus, Alertmanager or ThanosRuler keeps the images of that version from their repositories.

The operator removes nothing while a Host does not run its release and k0s, or is in maintenance, or while a kind cannot be read. It reads the custom resources of the components that Bedrock installs and of the database engines. A CustomResourceDefinition of no component of the running release, one that you added or one that an earlier release left behind, is a kind that it does not know. As long as one exists, every old image stays and `message` names the kind. For a definition that you added, give the ServiceAccount `bedrock-operator` in `bedrock-system` the right to `list` its objects, with a ClusterRole and a ClusterRoleBinding of your own: the operator then reads them too. You can delete a definition that an earlier release left behind once it has no objects: deleting a definition deletes its objects. Definitions of k0s autopilot are the exception: they name no image.

The operator does not read Secrets or the contents of a Velero backup. An image that only a Secret names, or only a workload inside a backup that you made yourself, does not count.

The agent also keeps:

- its own release and every newer staged one, and every image that they name;
- a whole tarball while the cluster needs one of its images, or a container on the host uses one, for example the pause image of a pod that started before the restart;
- every image that no release in the archive brought;
- everything, while the archive of its own release is not complete or it cannot tell which image a container uses. The agent logs why.

The release directories in `/var/lib/bedrock/release` stay.

To go back to an older release, get its images from its bundle again, see [When something fails](#when-something-fails).

## What the operator does when its release changes

The operator embeds one release. It compares the version of that release with `status.version` of the Cluster:

| `status.version` | What the operator does |
| --- | --- |
| Empty | It installs: it applies every component group of its release, then records its version in `status.version` and in `status.release`. |
| The version of the operator | It reconciles the cluster as usual. |
| Another version, older than the operator | It applies the component groups of its release exactly as the install does, with the same hooks. The Cluster reconciler does nothing else until the groups are applied. Then it records its version and goes on. The condition `Progressing` has the reason `ApplyingRelease` while this runs, and the work resumes after an operator restart. |
| Another version, newer than the operator | It applies no component group and no addon. The condition `Progressing` is `False` with the reason `OlderOperator`. The Cluster reconciler does nothing else: for example, it does not add a new controller to the Fabric masters, and an encryption rotation does not advance. The other controllers go on, such as host maintenance and fencing. |

From the start of a newer operator until its release is recorded, these wait:

- Addon reconciliation and the operator's addon work.
- The renewal of the OVN TLS certificates.
- The automatic grant of a k0s certificate renewal.
- A Host that asks for maintenance: the request is refused with the message "a release is being applied" and is checked again.
- An encryption-at-rest rotation: one that is requested starts after the release is recorded, and one that already runs does not advance until then.

Rook, KubeVirt and monitoring are such addons. A release does not change their version: that is the act of an administrator, with `spec.version` (see [Rook Ceph](addons.md#rook-ceph), [KubeVirt](addons.md#kubevirt) and [Monitoring](addons.md#monitoring)). A patch release of Rook, Ceph, KubeVirt, CDI, AAQ, metrics-server or the Prometheus stack arrives in the patch roll. The CephCluster keeps its Ceph image until Rook has rolled. The patch roll of `kubevirt` starts after the one of `rook-ceph`.

After the release is recorded, each installed addon gets it in a patch roll. The roll of an addon waits until every Host runs the new release and its k0s version, and no Host is in maintenance. Until then the addon keeps running as it is, and `kubectl get addon <name> -o yaml` shows the reason in the condition `VersionCurrent` (see [Rolls](addons.md#rolls)).

Nothing else waits. Automatic fencing and the restarts that an agent does for its own host are not held back by an apply. A group that fails is applied again with the error backoff of the controller, and the Cluster shows the condition `Degraded` with the reason `GroupFailed`.

There is no rollback. Putting the older operator back after a failed apply does not remove what the newer release already applied, and the Cluster stays `Degraded`. While the hosts still run the newer release, the agent of a controller puts the newer operator back (see [When the new release takes over](#when-the-new-release-takes-over)). Otherwise run the newer operator again, or [restore the control plane](runbooks/restore-control-plane.md).

The operator does not restart k0s, replace the agent, or touch a host. `status.release` holds the version, the k0s version, the k0s checksums and the supported operating systems of the release that the operator last applied. `bedrock token create` and `bedrock join` read it.

## Compatibility of the API

The Bedrock API stays `v1alpha1`, with no conversion. A change of a CRD only adds optional fields. It does not remove or rename a field, change its type, add a required field, add a default to a field, or add a validation that an existing object fails.

This rule starts with the first release that has no managed upgrade. That release removes kinds and status fields, so it does not take over a cluster installed with an earlier pre-release: install the cluster again.

## Copying the bundle onto a controller

A bundle is several GB. Writing it onto a controller in one burst fills the page cache, and its writeback delays the fsyncs of etcd on the same disk. Put the file on a disk other than the etcd disk when the host has one, and cap the rate, for example:

```sh
rsync --bwlimit=100M --progress bedrock-<version>-bundle-<arch>.tar.zst root@<controller>:/var/tmp/
```

`ionice -c3` helps only on a disk with the BFQ scheduler; most NVMe and virtio disks use `none`, so the rate cap is what counts.

## Image archive

A bundle holds one tarball for each image and one tarball of the k0s images (airgap). The agent keeps these tarballs in the archive `/var/lib/bedrock/images/<version>/<arch>/`. k0s does not read the archive.

k0s imports each tarball of `/var/lib/k0s/images` again at every start, before the kubelet starts. A host with many tarballs then has no kubelet for minutes after each k0s restart. So in steady state `/var/lib/k0s/images` is empty, and the kubelet starts at once.

| Event | What the agent does |
| --- | --- |
| Agent start and each agent loop | It links into `/var/lib/k0s/images` each archived tarball that containerd does not hold, and records the link in `/var/lib/bedrock/image-links`. In a later loop it pins the images and removes the link. It never waits in the loop. |
| The operator names images of older releases as removable | It removes them and their tarballs, see [Old images](#old-images). |
| After an import | It sets the label `io.cri-containerd.pinned=pinned` on each image. It removes the label `io.k0sproject.ocibundle-paths`. The garbage collection of the kubelet then keeps these images. |
| A tarball of an older release in `/var/lib/k0s/images` | It hard links the tarball into the archive of each version whose `bundle.yaml` names it. It removes the original only when the archived file has the same content. A tarball that no `bundle.yaml` names stays where it is. |

An image is done when it is pinned and has no k0s source label. The agent removes a link only when the image is done, or when the archive of the link is gone. If k0s does not import a link within the k0s timeout, the agent removes the link and tries again later, with a backoff from one minute to one hour. The host then reports the condition `ImagesImported` with the status `False`. Every `k0s ctr` call has a time limit of 30 seconds.

The agent removes the last copy of a tarball only as [Old images](#old-images) describes.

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
| `kubelet.cpu-manager-policy` | empty | `none` or `static`. `static` lets the host run VMs with dedicated CPUs. It counts per host, see `docs/compute.md`. Empty keeps the existing host flag or the k0s default. |

The defaults fit a 3-host hyperconverged cluster with 2 OSDs on each host and 128 GiB of memory. Bedrock also sets `nodefs.inodesFree<5%`.
A memory value is never larger than one eighth of the memory of the node. This keeps small lab nodes usable.
The OSD, mon, mgr, mds and rgw pods are not part of the reservation. They have their own requests, see `docs/storage.md`.

`bedrock init` and `bedrock join` write the values as `--system-reserved`, `--kube-reserved`, `--eviction-hard` and, when set, `--max-pods`, `--resolv-conf` and `--cpu-manager-policy` in `--kubelet-extra-args` of the k0s unit of the new host. Use `--kubelet-setting` to pass the supported Settings as `key=value` pairs during installation. Bedrock checks that a configured resolver file exists before it writes the flag.
`bedrock init --kubelet-setting` creates cluster Settings. `bedrock join --kubelet-setting` applies to the joining host only and is not recorded anywhere else.
A change of a Setting does not reach a host that is already installed, and no agent rewrites the unit. To apply it there, edit the kubelet arguments in the k0s unit by hand, run `systemctl daemon-reload`, and restart k0s under host maintenance, one host at a time. A plain restart of k0s does not read the edited unit: `systemctl daemon-reload` comes first. Flags that an administrator added to `--kubelet-extra-args` stay.

## Release image pin

The release workflow pushes the Bedrock image, then runs `bedrock release pin-image` with the digest of the image. The files `release.yaml`, `images.txt` and the manifests in the bundle then name the image as `<tag>@sha256:<digest>`. The release directory inside the image keeps the tag, because the digest of an image cannot be part of the image.
