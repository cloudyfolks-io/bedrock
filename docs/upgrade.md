# Upgrade

Bedrock does not upgrade itself. No command, controller or agent step moves a running cluster from one release to the next. The administrator upgrades each node by hand, one at a time. The procedure for this is being written; until it is published, follow no other order than the one the maintenance guide gives for taking a host out of service: [Host maintenance](maintenance.md#host-maintenance).

Bedrock does not update or reboot the host OS either. The administrator handles OS updates and reboots separately.

`bedrock bundle pull` requires Cosign v3.0.0 or newer to verify the release signature. For an offline copy, verify the downloaded bundle on a connected host, then pass the verified file with `--bundle`.

## The two node commands

Each command acts only on the host where it runs, as root. They are pieces of the procedure above, not the procedure: they do not enter or leave maintenance and they choose no order.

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

The images and tarballs of an older release stay on every host, and so do the release directories in `/var/lib/bedrock/release`. Do not remove them by hand: a host cannot tell whether a pod on another host, a stopped workload or a tenant cluster of an older Kubernetes version still needs an image, and an offline cluster cannot pull it again.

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

Nothing else waits. Automatic fencing and the restarts that an agent does for its own host are not held back by an apply. A group that fails is applied again with the error backoff of the controller, and the Cluster shows the condition `Degraded` with the reason `GroupFailed`.

There is no rollback. Putting the older operator back after a failed apply does not remove what the newer release already applied, and the Cluster stays `Degraded`. The older operator does not apply its component groups again, except the Fabric group when a controller joins or leaves. Run the newer operator again, or [restore the control plane](runbooks/restore-control-plane.md).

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
| After an import | It sets the label `io.cri-containerd.pinned=pinned` on each image. It removes the label `io.k0sproject.ocibundle-paths`. The garbage collection of the kubelet then keeps these images. |
| A tarball of an older release in `/var/lib/k0s/images` | It hard links the tarball into the archive of each version whose `bundle.yaml` names it. It removes the original only when the archived file has the same content. A tarball that no `bundle.yaml` names stays where it is. |

An image is done when it is pinned and has no k0s source label. The agent removes a link only when the image is done, or when the archive of the link is gone. If k0s does not import a link within the k0s timeout, the agent removes the link and tries again later, with a backoff from one minute to one hour. The host then reports the condition `ImagesImported` with the status `False`. Every `k0s ctr` call has a time limit of 30 seconds.

The agent never removes the last copy of a tarball.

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

`bedrock init` and `bedrock join` write the values as `--system-reserved`, `--kube-reserved`, `--eviction-hard` and, when set, `--max-pods` and `--resolv-conf` in `--kubelet-extra-args` of the k0s unit of the new host. Use `--kubelet-setting` to pass the supported Settings as `key=value` pairs during installation. Bedrock checks that a configured resolver file exists before it writes the flag.
`bedrock init --kubelet-setting` creates cluster Settings. `bedrock join --kubelet-setting` applies to the joining host only and is not recorded anywhere else.
A change of a Setting does not reach a host that is already installed, and no agent rewrites the unit. To apply it there, edit the kubelet arguments in the k0s unit by hand, run `systemctl daemon-reload`, and restart k0s under host maintenance, one host at a time. A plain restart of k0s does not read the edited unit: `systemctl daemon-reload` comes first. Flags that an administrator added to `--kubelet-extra-args` stay.

## Release image pin

The release workflow pushes the Bedrock image, then runs `bedrock release pin-image` with the digest of the image. The files `release.yaml`, `images.txt` and the manifests in the bundle then name the image as `<tag>@sha256:<digest>`. The release directory inside the image keeps the tag, because the digest of an image cannot be part of the image.
