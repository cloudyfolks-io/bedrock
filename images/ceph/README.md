# Ceph image

`ghcr.io/cloudyfolks-io/ceph` is the official image `quay.io/ceph/ceph` with one change to `ceph-volume`.

## Why

Before an OSD starts, Rook runs `ceph-volume raw activate`. In Ceph 20.2 this command reads the first bytes of every block device of the host, to look for encrypted OSDs. That includes `/dev/rbd*`, the volumes that Ceph itself serves on this host.

When the missing OSD has data of such a volume that no other OSD can serve, the read waits for the OSD, and the OSD waits for the read. The OSD never starts, and every volume that needs it stops until the host reboots. A cluster with one host gets there with any restart of an OSD, for example after a change of `storage.osd-memory`. A cluster with replicas gets there when too many OSDs are down at the same time.

The patch leaves out `rbd` and `nbd` devices. It is the change of [ceph/ceph#74135](https://github.com/ceph/ceph/pull/74135), which no Ceph release has yet.

## Change the image

1. Change `CEPH` in `Containerfile`, or the patch.
2. Change `VERSION`: the tag of Ceph, then `-bedrock.` and a number. A published tag never changes.
3. The workflow `ceph-image` builds and checks the image for the pull request. After the merge it publishes the image and prints its digest.
4. Put the new tag and digest in `release/components.yaml`.

When a Ceph release has the change, use the official image again and delete this directory and the workflow.
