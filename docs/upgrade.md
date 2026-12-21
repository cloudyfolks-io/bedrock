# Upgrade

Bedrock does not upgrade itself. No command, controller or agent step moves a running cluster from one release to the next. The administrator upgrades each node by hand, one at a time. The procedure for this is being written; until it is published, follow no other order than the one the maintenance guide gives for taking a host out of service: [Host maintenance](maintenance.md#host-maintenance).

Bedrock does not update or reboot the host OS either. The administrator handles OS updates and reboots separately.

`bedrock bundle pull` requires Cosign v3.0.0 or newer to verify the release signature. For an offline copy, verify the downloaded bundle on a connected host, then pass the verified file with `--bundle`.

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

This rule starts with the first release that has no managed upgrade. That release removes kinds and status fields, so it does not take over a cluster installed with an earlier pre-release: install the cluster again.

The Bedrock API stays `v1alpha1`, with no conversion. A change of a CRD only adds optional fields. It does not remove or rename a field, change its type, add a required field, add a default to a field, or add a validation that an existing object fails.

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
