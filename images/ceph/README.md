# Ceph image

`ghcr.io/cloudyfolks-io/ceph` is the official image `quay.io/ceph/ceph` with a fix for the start of an OSD.

## Why

Before an OSD starts, Rook runs `ceph-volume raw activate`. In Ceph 20.2 this command reads the first bytes of every block device of the host, to look for encrypted OSDs, and it calls LVM, which reads them too. Some of these devices are volumes that Ceph itself serves: `/dev/rbd*`, the loop device that a kubelet puts on every raw block volume (the disks of virtual machines), and the device of an encrypted volume.

When only the missing OSD can serve such a read, the read waits for the OSD, and the OSD waits for the read. The OSD does not start, and every volume that needs it stops until the host reboots. In a cluster with one host, a restart of an OSD can be enough, for example after a change of `storage.osd-memory`. In a cluster with replicas it takes as many missing OSDs as stop the I/O of the pool.

| File | What it does |
|---|---|
| `0001-dont-probe-rbd-and-nbd-devices.patch` | `ceph-volume` leaves out `rbd` and `nbd` devices. This is [ceph/ceph#74135](https://github.com/ceph/ceph/pull/74135), which no Ceph release has yet. |
| `0002-dont-probe-devices-on-top-of-them.patch` | It also leaves out partitions, loop devices and device mapper devices that stand on them. This is ours. |
| `lvmlocal.conf` | LVM leaves out devices by name: `rbd`, `nbd`, every loop device, and the encrypted volumes of ceph-csi (`luks-rbd-*`). So an OSD on a loop device cannot use LVM. |

Still read: other device mapper devices on a volume (by LVM), and a loop device on a file in CephFS or in btrfs.

## Change the image

1. Change `CEPH` in `Containerfile`, a patch or `lvmlocal.conf`.
2. Change `VERSION`: the tag of Ceph, then `-bedrock.` and a number. A published tag never changes.
3. The workflow `ceph-image` builds and checks the image for the pull request. After the merge it publishes the image and prints its digest.
4. Put the new tag in `release/components.yaml`.

When a Ceph release leaves out all these devices, use the official image again and delete this directory and the workflow.
