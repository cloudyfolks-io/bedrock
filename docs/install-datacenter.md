# Install Bedrock in a datacenter

This page installs Bedrock on three or more physical hosts. The first host runs
`bedrock init`. Every other host runs `bedrock join`. The first release is a
fresh install only: it has no upgrade path from an older release. Later releases are
installed node by node: see [Upgrade](upgrade.md).

Read the whole page before you start. The preflight of `bedrock init` and
`bedrock join` checks the host and stops at the first fatal problem. A
`[warn]` line does not stop the install, but read it.

## Hardware

| Item | Rule | Where Bedrock checks it |
|---|---|---|
| Hosts | 3 or more. Three hosts with the `control-plane` role give an etcd quorum that survives one lost host. | Not checked. |
| CPU | `amd64` or `arm64`, with hardware virtualization on in the firmware (Intel VT-x or AMD-V). | `arch` is fatal. `kvm` warns when `/dev/kvm` is missing: VMs do not start on that host. |
| IOMMU | Not required. Turn it on only for device passthrough. | `iommu` warns. |
| Memory | Size each host for Ceph and the kubelet reservations. Two OSDs, one mon, one mgr, one mds and one rgw request 16 GiB on a host (see `docs/storage.md`). The kubelet keeps 6 GiB plus 1 GiB for eviction (see `docs/upgrade.md#kubelet-reservations-and-eviction`). The defaults fit hosts with 128 GiB. | Not checked. |
| System disk | At least 20 GiB free on `/var/lib`, 100 GiB when you adopt a Ceph cluster. | `disk` warns. |
| etcd disk | `/var/lib/k0s/etcd` of each controller on a low-latency disk: fsync p99 below 10 ms (NVMe, or a dedicated SSD). A slow disk delays the lease renewals of the API VIP and the controllers, and a bundle copy writes several GB onto each host. Check it with `fio --name=etcd --directory=/var/lib/k0s --rw=write --ioengine=sync --fdatasync=1 --size=22m --bs=2300`: the 99th percentile of `fsync/fdatasync/sync_file_range` `sync` must be below 10000 usec. | Not checked. The alert of frequent etcd leader changes names slow fdatasync (`docs/alerts.md`). |
| OSD disks | Whole, empty disks. Name them by `/dev/disk/by-id/...`, because `/dev/sdX` names can change after a reboot. | `bedrock init` refuses a device of the first host that is not a block device or that has a signature (a file system, a partition table, LVM). The agent of each host probes the devices of its Host the same way, and the operator leaves such a device out of Ceph: see Step 5. |
| Swap | Off. | `swap` is fatal. |
| OS | A release in `supportedOS` of `release/components.yaml`, with systemd and cgroup v2. | `os`, `systemd` and `cgroup-v2` are fatal. |
| Clock | Synchronized with NTP on every host, from a time source the host reaches without the cluster network. Ceph monitors refuse a large clock skew. | `ntp` refuses. |

## Network plan

Plan these before you write `cluster.yaml`.

- **Management network.** One L2 network that every host reaches. Name its
  interface in `spec.network.managementInterface`. The interface must have
  the same name on every control-plane host: kube-vip uses that name on every
  controller, and `bedrock join` of a controller refuses a host without it.
  Put the default route of each host on this interface. The API server and
  etcd advertise the address of the host on this interface (in
  `managementCIDR` when it is set), and so does the kubelet as the node
  address: Fabric tunnels the overlay and `ovn-central` listens on it. A host
  with other addressed interfaces (an out-of-band or provisioning NIC) keeps
  that traffic on the management network. The preflight check
  `management-route` warns when the default route is on another interface.
  A worker that does not have the interface keeps the address its kubelet
  picks (the address its host name resolves to), and `bedrock join` warns. The management interface must not be a provider
  interface, a member or VLAN parent of one, or a VLAN interface of one
  (except in the one-bond layout): Fabric puts provider interfaces into OVS,
  and every OVS restart would cut the host off. Config validation and the
  preflight check `management-provider` refuse it; see
  [Management and provider interfaces](network-reference.md#management-and-provider-interfaces).
- **Bulk traffic off the management network.** etcd and the API ride on the
  management network, and etcd stops writing when its peers cannot reach
  each other for a few seconds. Give bulk transfers (the bundle copy of an
  install or a node upgrade, image pulls from an outside registry, other
  copies of several GB) a separate link, or a QoS class below the
  management VLAN, so that they cannot fill the links that etcd uses. In
  the lab, a 7.7 GB bundle download to one controller over the shared links
  made the in-cluster API fail for about 28 s, and the etcd peers lost each
  other during an image preload. Check it on the site with
  the go-live checklist of
  [the network reference](network-reference.md#go-live-checklist) (step 13).
- **API VIP.** A free IPv4 address in the management network, in
  `spec.api.vip`. kube-vip announces it with ARP, so it must be in the subnet
  of the management interface. `bedrock init` refuses a VIP outside that
  subnet, and a VIP that already answers ping. `spec.api.vipMode` must be
  `arp`. BGP is not implemented. kube-vip holds the VIP with a lease of
  15 s (renew deadline 10 s, retry 2 s). When the holder is lost hard, the
  VIP moves after the lease runs out: about 15 to 20 s without the API
  through the VIP (19 to 20 s measured on the simulated fabric). In-cluster
  clients do not use the VIP: the `kubernetes` Service lists the management
  address of each controller. See
  [kube-vip leases](network.md#kube-vip-leases).
- **Management CIDR.** `bedrock init` reads it from the management
  interface. It stops when the interface has more than one IPv4 network: set
  `spec.network.managementCIDR` then. Bedrock limits NodePorts to this network.
- **Platform domain.** `spec.platform.host`, for example `cloud.example.com`.
  Point the domain and its `sso.`, `api.`, `console.` and `upload.` names at
  the VIP, in DNS for clients and on every control-plane host (each
  kube-apiserver reaches `sso.<domain>`). See `docs/authn.md`.
- **Provider networks.** The external networks of tenants, in
  `spec.network.fabric.providerNetworks`. Each entry names a host interface
  and an optional VLAN. See `docs/network.md`. Bedrock renders one interface
  name per provider network for all gateway hosts: give the provider NIC or
  bond the same name on every host with the `fabric-gateway` role. Two host
  layouts are supported: two bonds (management on `bond0`, provider networks
  on `bond1`), or one bond with the management network as a VLAN interface
  of it (`bond0.10`) named in `vlanInterfaces` of the provider networks. See
  the [network reference design](network-reference.md).
- **Cluster networks.** The pod network (default `10.16.0.0/16`), the
  service network (default `10.96.0.0/12`) and the Fabric join network
  (default `100.64.0.0/16`) are chosen at install in
  `spec.network.fabric.podCIDR`, `serviceCIDR` and `joinCIDR`. Pick ranges
  that no host, BMC, storage or other site network uses. They cannot change
  after the install: the Cluster records them (`spec.podCIDR`,
  `spec.serviceCIDR`, `spec.joinCIDR`, immutable), a second `bedrock init`
  with other values stops, and joins take them from the join token.
  - Each must be an IPv4 network without host bits. The pod network is /8
    to /22, the service network /12 to /28 and the join network /8 to /24.
  - The three must not overlap each other, the loopback, link-local or
    multicast ranges, or the defaults of the Settings
    `network.load-balancer.cidr` (`100.69.0.0/24`),
    `network.tenant-management.workload-cidr` (`100.72.0.0/13`) and
    `network.tenant-management.managed-cidr` (`100.80.0.0/13`).
  - No host address, management network or provider network may overlap
    them. Config validation, `bedrock init` and the preflight check
    `cluster-networks` (on init and on every join) refuse an overlap.
  - The cluster DNS Service takes the tenth address of the service network
    (`10.96.0.10` with the default), and the Kubernetes API Service the
    first.
- **No storage or migration VLAN.** Ceph and live migration use the pod
  network on the management network. `spec.network.storageVlan` is not
  supported in this release and config validation refuses it; size the
  management bonds and MTU for Ceph (see
  [Storage network](network-reference.md#storage-network)).

### Firewall

Bedrock does not open ports. The preflight check `firewall` warns when ufw
(`ENABLED=yes` in `/etc/ufw/ufw.conf`) or firewalld is active. Allow all
traffic between the hosts on the management network. The hosts use these
ports among others: 6443 (Kubernetes API), 9443 (k0s controller join), 2380
(etcd peers), 10250 (kubelet), UDP 6081 (Geneve between hosts), 6641 and 6642
(OVN databases), 3300 and 6789 (Ceph monitors), 6800 to 7300 (Ceph OSDs), and
the live-migration ports of KubeVirt. Clients need only 443 and 80 on the VIP,
for the panel, sign-in, the API and `kubectl`. A firewall
in front of the cluster can keep 6443 away from users. A user who reaches 6443
passes the [proxy](proxy.md#open-connections) by, and an open `exec` or
`logs -f` there does not end when the user loses the right.

### Host names

Each host needs a unique host name that is a valid Kubernetes Node name:
lowercase letters, digits, `-` and `.`. The kubelet registers the lowercase
host name. The preflight check `hostname` refuses `localhost` and invalid
names. It cannot see the other hosts: give hosts cloned from one image their
own name with `hostnamectl set-hostname` before the install.

## Step 1: Prepare every host

On each host:

1. Install a supported OS. Turn swap off and remove it from `/etc/fstab`.
2. Set a unique host name, NTP, the management interface with the default
   route, and the provider network interfaces.
   The NTP source must be reachable over the management network or another
   host route, not only through the cluster (Fabric) network: after a power
   loss the host needs the time before the cluster runs, and a host that
   starts with a wrong clock gives Ceph `MON_CLOCK_SKEW`. Check it:
   `timedatectl show -p NTPSynchronized --value` prints `yes`. The preflight
   check `ntp` of `bedrock init` and `bedrock join` refuses the host until
   it does: configure chrony or systemd-timesyncd, wait for the
   synchronization and run the command again. There is no flag to skip it.
3. Wipe the OSD disks that held data: `wipefs -a` and `sgdisk --zap-all` on
   each disk. A disk that was a Ceph OSD (Ceph 19 or later) also keeps
   copies of its BlueStore label at 1, 10, 100 and 1000 GiB, which these
   tools do not remove; Rook would skip the disk as an OSD of another Ceph
   cluster and the storage never gets ready. Zero the first MiB at each
   offset too:

   ```sh
   disk=/dev/disk/by-id/<disk>
   size=$(blockdev --getsize64 "$disk")
   for gib in 0 1 10 100 1000; do
     [ $((gib * 1073741824 + 1048576)) -le "$size" ] &&
       dd if=/dev/zero of="$disk" bs=1M seek=$((gib * 1024)) count=1 oflag=direct
   done
   ```

   On a host that was in a Bedrock cluster, `sudo bedrock reset --yes
   --wipe-disk <disk>` does all of this in one step.

   Check the disk name twice. Bedrock wipes a disk only when you name it to
   `bedrock reset --wipe-disk`. The preflight of
   `bedrock init` refuses a disk with a signature or a label copy.
4. Install the packages that the host needs. Bedrock does not install OS
   packages. Most server installs have the packages of the last five rows.

   | Ubuntu, Debian | Fedora, RHEL family | SLES, openSUSE | Needed for |
   |---|---|---|---|
   | `nftables` | `nftables` | `nftables` | The tenant leg guard (`nft`). Required when `spec.network.tenantLegs` is set: the preflight check `nftables` is fatal without it. |
   | `pciutils` | `pciutils` | `pciutils` | The hardware inventory of the agent (`lspci`). |
   | `libglib2.0-bin` | `glib2` | `glib2-tools` | The agent sees a shutdown of the host (`gdbus`). |
   | `gdisk` | `gdisk` | `gptfdisk` | `bedrock reset --wipe-disk` (`sgdisk`). |
   | `lvm2` | `lvm2` | `lvm2` | Only on a host that uses LVM, or to adopt OSDs on LVM (`lvs`, `pvs`). |
   | `iproute2` | `iproute` | `iproute2` | Addresses and ports (`ip`, `ss`). |
   | `iputils-ping` | `iputils` | `iputils` | The VIP and path MTU checks (`ping`). |
   | `util-linux` | `util-linux` | `util-linux` | Disks (`lsblk`, `lscpu`, `blkid`, `blockdev`, `wipefs`, `blkdiscard`). |
   | `kmod` | `kmod` | `kmod` | Kernel modules (`modprobe`). |
   | `procps` | `procps-ng` | `procps` | Sysctls (`sysctl`). |

   A host with AppArmor enabled also needs `apparmor_parser` (`apparmor` on
   Ubuntu and Debian, `apparmor-parser` on SLES and openSUSE).
5. Set up the network of the host with the tools of the OS: bonds, VLAN
   interfaces, tenant legs and addresses. Bedrock does not change them.
6. Copy the `bedrock` binary and, for an install without internet access,
   the release bundle (`--bundle`).

`kubectl` is not installed by Bedrock (the Fabric plugin `kubectl-ko` is,
from the bundle; see [kubectl ko](network.md#kubectl-ko)). Use `k0s kubectl`
on a controller, or install a wrapper:

```sh
printf '#!/bin/sh\nexec /usr/local/bin/k0s kubectl "$@"\n' >/usr/local/bin/kubectl
chmod 0755 /usr/local/bin/kubectl
export KUBECONFIG=/var/lib/k0s/pki/admin.conf
```

## Step 2: Write cluster.yaml

```yaml
apiVersion: platform.cloudyfolks.io/v1alpha1
kind: ClusterConfig
metadata:
  name: dc1
spec:
  version: <release version>
  api:
    vip: 10.0.10.10
  platform:
    host: cloud.example.com
  network:
    managementInterface: bond0
    fabric:
      # Optional, the defaults are shown. Set at install, immutable later.
      podCIDR: 10.16.0.0/16
      serviceCIDR: 10.96.0.0/12
      joinCIDR: 100.64.0.0/16
      providerNetworks:
        - name: public
          interface: bond1
          vlan: 100
          cidr: 203.0.113.0/24
          gateway: 203.0.113.1
  storage:
    devices:
      - /dev/disk/by-id/wwn-0x5000c500a1b2c3d4
      - /dev/disk/by-id/wwn-0x5000c500a1b2c3d5
  roles: [control-plane, ceph-osd, fabric-gateway, workload]
```

The first host must carry `control-plane` and `ceph-osd`. `spec.storage.devices`
are the OSD disks of the first host only. `spec.version` must equal the
version of the release (`bedrock init` stops otherwise). Leave
`spec.storage.replicas` empty: see Step 6.

## Step 3: Run bedrock init on the first host

```sh
sudo bedrock init -f cluster.yaml            # with internet access
sudo bedrock init -f cluster.yaml --bundle bedrock-<version>-bundle-<arch>.tar.zst
```

`bedrock init` prints each preflight result, installs k0s as a controller
with a kubelet, puts the VIP on the management interface, installs the
release and waits until the Cluster reports the version, the addon
[`rook-ceph`](addons.md#rook-ceph) is installed and the storage is ready (Step
6). The default timeout is 30 minutes (`--timeout`). It prints the password of the user `admin` once:
store it. The admin kubeconfig is `/var/lib/k0s/pki/admin.conf`. It goes to
the API server of its host and does not pass the
[proxy](proxy.md#kubectl-and-scripts), so it works when the proxy is down.

A new cluster encrypts the OVN database connections of Fabric with TLS.
Set `spec.network.fabric.ovnTLS: false` to keep plain TCP. See
`docs/network.md#ovn-database-tls`.

`bedrock init` and `bedrock join` also keep the LVM of the host off the RBD
and NBD devices of guest volumes: they write a `global_filter` to
`/etc/lvm/lvmlocal.conf`. A host with a `global_filter` of its own keeps it,
and the step prints what to add. See `docs/storage.md#lvm-on-the-hosts`.

`bedrock init` writes `bedrock-vip.service`. At boot it adds the VIP to the
management interface when no host answers on it. kube-vip then moves it to the
leader.

The operator refuses to start when its image is not the image of the
embedded release, or that image pinned by digest
(`internal/release/pinimage.go`). Do not change the operator image with
`kubectl set image`; install the release that contains the image.

`bedrock init` and `bedrock join` can run again after a run that failed.
When k0s runs on the host, they keep it: they do not install or restart it.
They stop before they change the host when k0s runs and one of these is true:

- `bedrock init` or `bedrock join` did not start it: the host has no
  `/etc/bedrock/cluster-identity.json`.
- It runs with another data directory than `--data-dir`.
- It has another role: `init` needs a controller, `join` needs the role of
  its token.
- It belongs to another cluster.

A stopped k0s does not count as running: the command installs it again.

A cluster is installed when its `Cluster` object records a version. On an
installed cluster, `bedrock init` does not apply the release again. It keeps
the Settings, the `Cluster` and the `Host` objects, so changes in the config
file have no effect on them. Change these objects with `kubectl`. It writes
the files of the host again and creates what is missing: the `Host` of this
node, the Secret `rook-ceph/rook-ceph-mon` of an adopted cluster and the
password of the user `admin`. Before the cluster records a version,
`bedrock init` writes the objects from the config file.

When k0s runs, `bedrock init` does not check the disks of
`spec.storage.devices`: they can already hold the OSDs of this cluster. Do not
wipe them. The operator checks the disks of every `Host` (see Step 5).

## Step 4: Join the other hosts

Create a token on a controller. It is valid for one hour by default
(`--expiry`).

```sh
sudo bedrock token create --roles control-plane,ceph-osd,fabric-gateway,workload
```

Run the join on the new host:

```sh
sudo bedrock join --token <token>
sudo bedrock join --token <token> --bundle bedrock-<version>-bundle-<arch>.tar.zst
```

With `--bundle`, k0s imports the images of the bundle after it starts, one
by one, and that takes some minutes. Until the import ends, the node has the
taint `bedrock.cloudyfolks.io/images-importing=true:NoSchedule`, so no
workload lands on it and waits in `ImagePullBackOff`. The Host shows the
condition `ImagesImported=False` with the reason `Importing` and the count of
missing images. The operator removes the taint when the agent reports that
containerd has every image, or after one hour when the agent does not report.
DaemonSet pods that tolerate every taint (Fabric, Ceph CSI, kube-vip) still
start at once; on a host without a way to the registry their first pulls fail
and kubelet waits up to 5 minutes before it tries again. When the operator
removes the taint, it deletes the pods of the node that wait in `ErrImagePull`
or `ImagePullBackOff`, and their controllers start them again with the
imported images. A pod whose image k0s imports earlier still waits for the
back-off of kubelet; on the simulated fabric a joined host was `Ready` 5 to 9
minutes after `bedrock join` ended.

```sh
kubectl get node <name> -o jsonpath='{.spec.taints}'
kubectl get host <name> -o jsonpath='{.status.conditions[?(@.type=="ImagesImported")]}'
```

Join the controllers one at a time. Wait until `kubectl get nodes` shows the
new node `Ready` before the next join. With two controllers, etcd has no
spare member, so do not stop a host until the third controller has joined.

A host with only the `workload` role, or other roles without
`control-plane`, joins as a k0s worker. Use one token per role set.

## Step 5: Give the joined hosts their OSD disks

`bedrock join` creates a `Host` for the node with no devices. Set the OSD
disks of each joined host on its Host:

```sh
kubectl patch host <node> --type merge \
  -p '{"spec":{"storage":{"devices":["/dev/disk/by-id/wwn-...","/dev/disk/by-id/wwn-..."]}}}'
```

The agent of the host probes each disk with the checks of `bedrock init`.
The operator gives a disk to Rook only when the probe is clean. It leaves
out a disk that is not a block device, that has a signature (a file system,
a partition table, LVM, an old BlueStore OSD) or that keeps a copy of a
BlueStore label. Rook would skip such a disk without an OSD, or start an old
OSD from it. The same applies to a disk that you add to a Host later.

The condition `StorageDevicesAccepted` of the Host says which disks are left
out, and why:

```sh
kubectl get host <node> -o jsonpath='{.status.conditions[?(@.type=="StorageDevicesAccepted")]}{"\n"}'
kubectl get host <node> -o jsonpath='{.status.storage.devices}{"\n"}'
```

The reasons are `DeviceNotClean` (wipe the disk), `DeviceProbeFailed` (the
agent cannot probe it, the message says why) and `DeviceNotProbed` (the
agent has not reported yet, usually for a few seconds). `StorageReady` of
the Cluster is `False` while a disk is left out, with the reason
`DevicesNotAccepted` once the other OSDs are up.

To give a refused disk to Rook, wipe it with the loop of Step 1, or with
`sudo bedrock reset --yes --wipe-disk <disk>` on a host that you reset. The
agent probes a refused disk again at each report, about once a minute. Check
the disk name twice before you wipe it.

A disk that the CephCluster has already stays there: the agent probes a
clean disk once, and Rook writes on it afterwards. The disks of a cluster
installed from a release without this probe also stay.

## Step 6: Wait for the storage

Bedrock renders one CephCluster with the failure domain `host` for every
pool. When three hosts with the `ceph-osd` role list devices, Bedrock raises
the Setting `storage.replicas` from 1 to 3 once, and the monitor count from
1 to 3. Rook then manages the PodDisruptionBudgets of the OSDs and monitors.

```sh
kubectl get setting storage.replicas -o jsonpath='{.spec.value}'   # 3
kubectl -n rook-ceph get cephcluster rook-ceph \
  -o jsonpath='{.status.ceph.health} {.status.phase}{"\n"}'        # HEALTH_OK Ready
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} {end}{"\n"}'
```

## Step 7: Check the install

- `kubectl get nodes` lists every host `Ready`.
- `kubectl -n kube-system get ds kube-vip` runs on each control-plane host.
- `kubectl get host` lists every host with its roles.
- Sign in at `https://console.<platform.host>` as `admin`.

## After the install

- Configure the off-cluster etcd backup and the archive recipients. Without a
  recipient, only the key on the host opens its snapshots. See
  `docs/backup.md`.
- Configure an Alertmanager receiver (a webhook or mail). With none, every
  alert goes to the `null` receiver, `bedrock init` prints a warning and the
  Cluster condition `AlertReceiverConfigured` is `False`. See
  `docs/alerts.md#alert-receivers`.
- Choose the VM eviction strategy for drains: `docs/compute.md#node-drains`.
- Host maintenance and runbooks: `docs/maintenance.md`. Remove a host with
  `bedrock node remove`: `docs/runbooks/remove-host.md`.
- To take k0s off a host, run `sudo bedrock reset --yes`, not `k0s reset`
  alone. See `docs/storage.md#reset-a-host-with-guest-volumes`.

## Registry configuration on the hosts

containerd on a host reads its registry configuration from
`/etc/k0s/containerd.d/certs.d/<registry>/hosts.toml` (`_default` is for
every registry without its own directory). You can write your own
directories there, for example an air-gap block that keeps the host off the
internet (`_default/hosts.toml` with `server = "https://127.0.0.1:1"`) or a
private CA for one registry. Bedrock never changes or removes them.

containerd reads no registry configuration from another directory:
`bedrock init` and `bedrock join` write
`/etc/k0s/containerd.d/cri-registry.toml`, which points containerd at
`certs.d`.

Bedrock writes these directories at most:

- `_default`, for `spec.registry.mirror` of the Cluster: `bedrock init` and
  `bedrock join` write it, and the agent of a Host with
  `spec.management.enabled: true` writes it, changes it when the mirror
  changes and removes it when the mirror is unset.
- `<registry.host>`, with the CA of the
  [hosted registry](registry.md#hosts-builds-and-images-trust-the-registry):
  the agent of every Host writes and removes it, with and without management.
- `<upstream>`, for each
  [registry mirror](registry.md#hosts-pull-through-the-mirrors) that is open
  to all: the agent of every Host writes and removes it, with and without
  management. Only root reads its `hosts.toml`.

Each directory Bedrock writes holds a file `.bedrock-managed` (containerd
does not read it); Bedrock changes and removes only directories with this
file.

- **A directory of yours where Bedrock would write.** If
  `certs.d/_default` or `certs.d/<registry.host>` exists without `.bedrock-managed` and differs from
  what Bedrock would write, Bedrock leaves it alone: it does not overwrite
  registry configuration it did not write. For `<registry.host>`, the Host
  only reports it. For `_default`, `bedrock init` and `bedrock join`
  stop with an error that names the directory. On a managed Host the step
  `containerdMirrors` fails and the condition `ManagementApplied` is
  `False` with the reason `StepFailed` and the same message; the agent
  tries again each interval. Remove the directory to let Bedrock write it.
  To keep your mirror configuration, unset `spec.registry.mirror`.
- **A `_default` of yours.** containerd reads it only for a registry without
  its own directory. So while `certs.d/_default` is yours, Bedrock writes no
  directory for a registry mirror, and the Host says so.
- **A directory Bedrock wrote before the marker existed.** A `_default`
  directory that holds only the `hosts.toml` Bedrock writes for the current
  mirror is Bedrock's: Bedrock adds `.bedrock-managed` to it.
- **To take over a directory of Bedrock**, delete `.bedrock-managed` and
  change `hosts.toml`. If the mirror is still set, the agent then reports
  the directory as in the first case.

## Not covered yet

- Bedrock renews the k0s control-plane certificates (1 year) by itself: it
  restarts k0s on one controller at a time 60 days before they expire
  (Setting `certificates.auto-renew`). The k0s CAs, `bedrock-ca` and
  `fabric-tls` (10 years) need a person: `bedrock cert renew-ca` and
  `docs/runbooks/renew-certificates.md`. The alerts
  `BedrockCertificateExpiringSoon` (30 days) and
  `BedrockCertificateExpiresInSevenDays` warn.
