# Addons, audit and monitoring

An addon is a part of Bedrock that an `Addon` object controls. An admin
turns an optional addon on or off with that object. The addons
[`rook-ceph`](#rook-ceph), [`kubevirt`](#kubevirt) and
[`monitoring`](#monitoring) are part of the platform and are always on. This page describes these and the core addons `kata`, `loki`,
`clusters`, `descheduler`, `registry` and `saxess`, the API server audit log and metering.
Core releases exclude managed databases. The sections for `cnpg` and
`percona-ps` apply only to legacy releases.

## Addons

The `Addon` kind has no namespace. The name of the object is the name of
the addon. The core release provides `kata`, `loki`, `clusters`, `descheduler`, `registry`,
`saxess`, `rook-ceph`, `kubevirt` and `monitoring`.

List the addons:

```
kubectl get addons
```

Turn an addon on:

```
kubectl patch addon loki --type merge -p '{"spec":{"enabled":true}}'
```

Turn an addon off:

```
kubectl patch addon loki --type merge -p '{"spec":{"enabled":false}}'
```

The Settings `kata.enabled`, `loki.enabled`, `clusters.enabled`, `descheduler.enabled`,
`registry.enabled` and `saxess.enabled` set the first state of the
`Addon` objects when Bedrock creates them. After that, only the `Addon`
object counts. A change of the Setting does not change a live addon.
Bedrock never changes `spec.enabled` by itself.
`rook-ceph`, `kubevirt` and `monitoring` have no Setting and cannot be turned off.

Bedrock applies the addon objects in a namespace. `kata` and `descheduler` use
`kube-system`. `loki` uses `monitoring`. `clusters` uses `k0smotron`. `registry` uses `bedrock-registry`. `saxess` uses `saxess`. `rook-ceph` uses `rook-ceph`. `kubevirt` uses `kubevirt`, `cdi` and `aaq`. `monitoring` uses `monitoring` and `kube-system`. Bedrock records the objects of
each addon in the ConfigMap `bedrock-system/bedrock-addon-<name>-inventory`.
Do not edit this ConfigMap. Bedrock uses it to remove the objects.

### Versions

The addons `kata`, `loki`, `clusters`, `descheduler`, `rook-ceph`,
`kubevirt` and `monitoring` have versions. A
version is the minor line of the upstream release, for example `3.7` for
Loki 3.7. The version of `monitoring` is the line of the
`kube-prometheus-stack` chart. Patch releases arrive with the Bedrock release. The addons
`registry` and `saxess` and the legacy addons have no versions.

A release carries one version of each of these addons:

| Addon | Version |
|---|---|
| `kata` | `4.2` |
| `loki` | `3.7` |
| `clusters` | `2.1` |
| `descheduler` | `0.35` |
| `rook-ceph` | `1.21` |
| `kubevirt` | `1.9` |
| `monitoring` | `92.1` |

`status.version` is the installed version. A version counts as installed only
after all its workloads were ready. `status.targetVersion` is the version that
is rolling out. `status.availableVersions` lists what `spec.version` can be now.
`kubectl get addons` shows the installed version. Bedrock clears the fields
when it has removed the objects of an addon that is off. A failed preflight
keeps them.

Choose a version with `spec.version`:

```
kubectl patch addon loki --type merge -p '{"spec":{"version":"3.7"}}'
```

An empty `spec.version` keeps the installed version. If none is installed,
Bedrock installs the newest version of the release.

A release lists for each version the older versions that can move to it
(`from`). A version moves only along this list. Bedrock refuses a downgrade and
a skip, and keeps the installed version.

`bedrock bundle install` refuses a release that leaves an installed version
without a way to go on (see [Version rules](upgrade.md#version-rules)).

### Rolls

A roll is the first install of an addon, a change of its version, or the apply
of a new Bedrock release to it (a patch roll). Bedrock records a roll in
`status.targetVersion`, `status.releaseVersion` and `status.rollStartedAt`
before it applies the first object. It applies the CustomResourceDefinitions
first and waits until they are established. The roll ends when all workloads
are ready. An operator that restarts goes on with the recorded roll.

While a roll runs, Bedrock applies its target, whatever `spec.version` says.
A roll cannot be stopped. A newer Bedrock release repairs a broken target.
A stalled patch roll of the installed version is the one exception, see below.
Turning the addon off removes it, also during a roll.

The first install starts at once. Every other roll waits until:

- no Host has `spec.maintenance` or `status.maintenance`, also when the
  maintenance was refused;
- every Host runs the Bedrock release of the operator and its k0s version.
  Then every host has the images. Remove a dead host with `bedrock node remove`;
- for a change of the version, the health check of the addon passes, if it has
  one. A patch roll has no health check, so a new release can repair a broken
  addon;
- for an addon that is part of the platform and blocks host maintenance, no
  other such addon is rolling;
- for `kubevirt`, the new release is also applied to `rook-ceph`. A roll of
  `kubevirt` that an older release started does not hold `rook-ceph`.

While a change of the version waits, Bedrock goes on applying the installed
version. While a patch roll waits, Bedrock applies nothing of the addon. A new
release is applied to the installed version before a change of the version
starts. If that patch roll stalls, a change that `spec.version` asks for takes
its place. It waits for the gates of a change, also the health check.

A roll that runs for more than one hour is stalled. A stalled roll does not
block host maintenance or another addon.

Bedrock reads the Hosts again after it records a roll other than a first install.
If a maintenance was asked for in between, it removes the record and waits.

In this release [`rook-ceph`](#rook-ceph) and [`kubevirt`](#kubevirt) have a
health check and block host maintenance. [`monitoring`](#monitoring) has
neither: it holds back no other addon and no maintenance.

### Version condition

The condition `VersionCurrent` shows whether the installed version is the
wanted one. An addon without versions has it only while a patch roll waits.

| Reason of `VersionCurrent` | Status | Meaning |
|---|---|---|
| `Current` | `True` | The wanted version is installed. |
| `Upgrading` | `False` | A roll runs. |
| `Stalled` | `False` | A roll runs for more than one hour. |
| `HostInMaintenance` | `False` | A roll waits for a host maintenance. |
| `WaitingForHosts` | `False` | A roll waits for hosts to run the release. |
| `WaitingForAddon` | `False` | A roll waits for the roll of another addon. |
| `WaitingForHealth` | `False` | A change of the version waits for the health of the addon. |
| `Downgrade` | `False` | `spec.version` is older than the installed version. |
| `SkippedVersion` | `False` | The installed version cannot move to `spec.version` directly. |
| `ChangeInProgress` | `False` | `spec.version` changed while a roll runs. |
| `UnknownVersion` | `False` | The release has no version `spec.version`. Bedrock keeps the installed version. With none installed, it installs nothing. An addon without versions ignores `spec.version` and is applied. |
| `VersionNotInRelease` | `False` | The release does not have the installed version. Bedrock changes and removes nothing. Set `spec.version` to a value of `status.availableVersions`. If there is none, turn the addon off and on again to install the version of the release. `rook-ceph`, `kubevirt` and `monitoring` cannot be turned off: install a Bedrock release that lists the installed version. |

The file `release/components.yaml` lists the versions, one to three for each
addon. Each version has parts, and each part says what it installs.
`bedrock release build` writes the objects to
`manifests/addons/<name>/<version>/` and lists the versions in `release.yaml`.
A second version needs its own chart directory, values file, manifest
directories and test CRDs.

### Values

An addon can have values. Put them in `spec.values` as flat keys.

| Addon | Key | Default | Rule |
|---|---|---|---|
| `kata` | none | | |
| `loki` | `persistence.size` | `20Gi` | A positive Kubernetes quantity. |
| `loki` | `persistence.storage-class` | `block` | A DNS-1123 subdomain. |
| `clusters` | none | | |
| `descheduler` | none | | |
| `saxess` | none | | |
| `rook-ceph` | none | | |
| `kubevirt` | none | | |
| `monitoring` | none | | |

An unknown key is an error. The condition `Ready` then shows the reason
`InvalidValues`. Bedrock changes nothing until you fix the values.

Example:

```
kubectl patch addon loki --type merge \
  -p '{"spec":{"enabled":true,"values":{"persistence.size":"50Gi"}}}'
```

A running StatefulSet does not accept a new volume size. The condition
`Ready` shows the reason `ApplyFailed` in this case.

### Delete

`kubectl delete addon loki` removes the addon objects first. Then the
`Addon` object goes away. Bedrock creates the known `Addon` objects again
when the operator starts, with the first state from the Settings.

`rook-ceph`, `kubevirt` and `monitoring` cannot be deleted. The API server
refuses the request.

## Rook Ceph

The addon `rook-ceph` installs the Rook operator, the Ceph CSI operator and
the CSI drivers. Its version is the Rook minor line. Each version names one
Ceph image. The CephCluster, its pools and the StorageClasses belong to the
Cluster, not to the addon (see [Storage](storage.md)).

It is part of the platform. Bedrock creates it enabled, refuses to disable or
delete it. When a release does not have it, its objects stay. A roll removes the
objects that the new version no longer has, but never a Namespace or a
CustomResourceDefinition.

See the installed version:

```
kubectl get addons rook-ceph
```

On a new cluster Bedrock installs the addon after the core release. Then it
creates the CephCluster. Until then the condition `StorageReady` of the Cluster
has the reason `WaitingForAddon`. `bedrock init` waits at most 30 minutes for
the addon and then, up to its `--timeout`, until `StorageReady` is `True`. It
does not wait for storage that it cannot bring further: no disk is listed or
accepted, or an adoption waits for another host.

A change of the version has two steps:

1. Rook and the CSI drivers roll. `status.appliedVersion` records the version
   when every Rook daemon Deployment carries the new `rook-version` label.
2. The CephCluster gets the Ceph image of that version. Ceph never moves before
   Rook, also not right after a Bedrock upgrade: the CephCluster keeps its image
   until the patch roll of the new release has recorded `status.appliedVersion`.

The change starts only when `StorageReady` is `True` and all Ceph daemons run
one Ceph version. It ends when the CephCluster is `Ready` with `HEALTH_OK` and
every daemon runs the new Ceph image. While it runs, and for less than one
hour, host maintenance is refused. Without a CephCluster, on a cluster with no
devices, these checks pass.

While Ceph moves, its daemons restart one after another. Expect short pauses of
storage, and a pause of CephFS while the metadata servers change.

### An OSD that Rook left behind

When a Host loses the role `ceph-osd` or all its devices without
`bedrock node remove`, Rook keeps its OSD Deployments and never updates them.
`status.appliedVersion` then stays empty, after a change of the version and
after every patch roll. The CephCluster keeps its Ceph image, and each roll
stalls after one hour. The condition of the addon names these OSDs.

If the Host lost only the role, give it the role again. A disk that was taken
out of `spec.storage.devices` is refused when you give it again, because it has
a Ceph label. Remove its OSD instead. Run the `ceph` commands in the Rook
operator, with `--conf=/var/lib/rook/rook-ceph/rook-ceph.config`:

1. `ceph osd out <id>`
2. Wait until `ceph osd safe-to-destroy <id>` allows it. It does not while
   Ceph has too few other hosts for the replicas of its pools.
3. `kubectl -n rook-ceph scale deploy rook-ceph-osd-<id> --replicas=0`
4. `ceph osd purge <id> --yes-i-really-mean-it`
5. `kubectl -n rook-ceph delete deploy rook-ceph-osd-<id>`

### Conditions

The `Addon` has the condition `Ready`. The addons `kata`, `descheduler`, `registry` and `saxess` also
have `Preflight`. An
addon with versions also has [`VersionCurrent`](#versions). The
field `status.observedGeneration` shows the last generation that Bedrock
read.

| Reason of `Ready` | Meaning |
|---|---|
| `Ready` | All workloads of the addon are ready. This is the only reason with status `True`. |
| `Progressing` | Bedrock applied the objects. A workload is not ready yet. |
| `Disabled` | The addon is off. Bedrock removed its objects. |
| `PreflightFailed` | A check failed. Bedrock removed the objects. |
| `PreflightPending` | A host did not report yet. Bedrock changes nothing. |
| `InvalidValues` | `spec.values` has an error. Bedrock changes nothing. |
| `UnknownAddon` | This release has no addon with this name. |
| `UnknownVersion` | The release has no version `spec.version`, and none is installed. |
| `VersionNotInRelease` | The release does not have the installed version. Bedrock changes nothing. |
| `WaitingForCluster` | The cluster has no settled version, or the operator applies a release. |
| `ApplyFailed` | The API server refused an object. The message names it. |
| `MissingCRD` | A kind that the addon needs does not exist. |
| `RenderFailed` | Bedrock could not render the manifests. |
| `Pruning` | Bedrock waits for pods to end before it removes the rest. |

| Reason of `Preflight` | Status | Meaning |
|---|---|---|
| `Passed` | `True` | A workload host has `/dev/kvm`. |
| `NoKVM` | `False` | No workload host has `/dev/kvm`. |
| `WaitingForHosts` | `Unknown` | A workload host did not report yet. |
| `EvictionStrategyNotLiveMigrate` | `False` | The `descheduler` addon needs the Setting `virt.eviction-strategy` set to `LiveMigrate`. |
| `HostNotSet` | `Unknown` | The `registry` addon waits for `registry.host`, the `saxess` addon for `platform.host`. |
| `CertManagerNotReady` | `Unknown` | The `registry` and `saxess` addons wait for cert-manager. |
| `HostNotAllowed` | `Unknown` | The address of the `saxess` addon is not a DNS name, is taken or is too long. See [sAxess](#saxess). |

## KubeVirt

The addon `kubevirt` installs the KubeVirt operator, the CDI operator, the AAQ
operator and the AAQ object. Its version is the KubeVirt minor line. CDI and
AAQ are tested with KubeVirt, so they share it. The KubeVirt and CDI objects
belong to the Cluster, not to the addon: the operator writes them from the
Settings (condition `VirtualizationReady`).

It is part of the platform. Bedrock creates it enabled, refuses to disable or
delete it. When a release does not have it, its objects stay. A roll removes the
objects that the new version no longer has, but never a Namespace, a
CustomResourceDefinition or the object that holds the quotas.
The CustomResourceDefinitions of the three operators come with the core
release.

See the installed version:

```
kubectl get addons kubevirt
```

On a new cluster Bedrock installs the addon after the core release. Until then
`VirtualizationReady` is `False`, no VM or disk can be created, and no member
gets access to a project (see [tenancy](tenancy.md)). `bedrock init` waits at
most 30 minutes for the addon.

A change of the version starts only when `VirtualizationReady` is `True` and no
VM runs on an old launcher (see [KubeVirt upgrades](compute.md#kubevirt-upgrades)).
A patch roll does not wait for either. A roll ends when KubeVirt, CDI and AAQ
report the versions of their operators. A VM on an old launcher does not hold
the end. A roll never stops a VM. While it runs, and for less than one hour,
host maintenance is refused.

## Kata

Kata runs a pod in its own light virtual machine. Use it for workloads
that need a stronger wall than a normal container.

Kata needs KVM. The agent on each host reports the fact in
`Host.status.checks.kvm`. The file `/dev/kvm` exists on bare metal and with
nested virtualization. Bedrock puts the label `bedrock.cloudyfolks.io/kvm`
with the value `true` on each node that has KVM. The kata DaemonSet runs
only on these nodes.

The preflight looks at the hosts with the role `workload`:

- One host with KVM: the preflight passes.
- No host with KVM and one host that did not report: the preflight waits.
- No host with KVM: the preflight fails. Bedrock removes the kata objects
  and shows the reason `PreflightFailed`.

`spec.enabled` stays `true` when the preflight fails. When a host with KVM
joins later, Bedrock applies kata again. You do not edit anything.

Bedrock creates the RuntimeClass `kata`. Use it in a pod:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: kata-example
spec:
  runtimeClassName: kata
  containers:
    - name: shell
      image: docker.io/library/busybox:1.37
      command: ["sleep", "3600"]
```

The RuntimeClass adds an overhead of 512Mi memory and 250m CPU to each pod.
The quota of a project counts this overhead.
The chart default is 320Mi.
The values file `release/values/kata.yaml` sets the larger value through the chart value `shims.qemu.runtimeClass.overhead`.

The same values file sets two options of the QEMU shim.
The chart value `shims.qemu.dropIn` holds a Kata TOML drop-in.
The chart puts it in the ConfigMap `kata-deploy-custom-configs`, and kata-deploy applies it to the `qemu` configuration as `50-user-overrides.toml`.

| Option | Value | Reason |
| --- | --- | --- |
| `default_memory` | 512 | The guest starts with 512 MiB. The shipped default is 2048. |
| `virtio_fs_extra_args` | `["--thread-pool-size=1", "--announce-submounts", "--xattr"]` | The drop-in replaces the list, so it repeats the two stock values. `--xattr` makes extended attributes work in a volume that the guest shares with the host, for example an `emptyDir`. Tools that set an attribute, such as an image builder, need this. |

The Setting `container.runtime-class` has the default `kata`.
The controller of the `Container` kind uses its value as the `runtimeClassName` of each pod.
An empty value keeps the default.
The value `none` sets no runtime class.
Use `none` only on a cluster with no KVM, for example the e2e cluster.
A customer pod then shares the kernel of the node.

When you turn kata off, Bedrock first deletes the DaemonSet. The kata pods
clean the node when they stop. This can take 10 minutes. Bedrock removes
the RBAC objects and the RuntimeClasses only after the last kata pod ends.
The condition `Ready` shows the reason `Pruning` during this time.

## CloudNativePG

**Legacy releases only.** The core release does not provide `cnpg` or its database engine images.

The addon `cnpg` installs the CloudNativePG operator and the Barman Cloud
plugin in the namespace `cnpg`. The managed PostgreSQL databases of the
`Database` kind need it. The addon is off by default. The Setting
`cnpg.enabled` sets the first state of the `Addon` object.

- The chart `cloudnative-pg` version 0.29.1 installs the operator.
- The Barman Cloud plugin v0.13.0 stores backups and write-ahead logs in
  the object store. It needs cert-manager for its certificates. Bedrock
  always installs cert-manager. If the CRDs of cert-manager are missing,
  the condition `Ready` shows the reason `MissingCRD`.
- The CRDs of both parts are part of the base install. They stay when you
  turn the addon off, so no database is lost.
- The release holds the seed `DatabaseVersion` objects `postgresql-16`,
  `postgresql-17` and `postgresql-18`. The images are pinned by digest.

Turn the addon on:

```
kubectl patch addon cnpg --type merge -p '{"spec":{"enabled":true}}'
```

## Registry

The addon `registry` installs CNCF Distribution with the Bedrock object store
as its storage, and a gate that issues tokens and takes the writes, in the
namespace `bedrock-registry`. It serves the kinds `Registry`,
`RegistryCredential` and `RegistryMirror`, a pull-through cache of one
upstream registry. The addon is off by default. The Setting
`registry.enabled` sets the first state.

The preflight waits for the Setting `registry.host` (`HostNotSet`) and for
cert-manager (`CertManagerNotReady`).

See [Registry](registry.md) for the Settings, the logins, the seed command,
the cache and the key rotation.

## sAxess

The addon `saxess` lets users approve a sign-in with the sAxess Pro app on a
phone. It runs `bedrock saxess serve` from the Bedrock image, two replicas, in
the namespace `saxess`. The addon is off by default. The Setting
`saxess.enabled` sets the first state.

The app reaches the addon at `saxess.<platform.host>`. The Setting
`saxess.host` gives it another DNS name. Bedrock refuses a value that is not a
DNS name in lower case without a trailing dot, scheme, path or port. It also
refuses a name that it serves itself, such as `sso.<platform.host>` or a name
of the registry or of the object store, and a name whose URL is longer than 128
characters. The preflight then shows `HostNotAllowed`, and the addon goes on as
before.

Turn it on:

1. Publish the DNS record of the address. It points at the same address as the
   platform.
2. `kubectl patch addon saxess --type merge -p '{"spec":{"enabled":true}}'`
3. Apply a `FactorProvider`, as in
   [Sign-in with an outside method](authn.md#sign-in-with-an-outside-method).
   Without it, nothing changes at sign-in.

The certificate of the address follows `platform.tls-mode`. `LetsEncrypt` asks
Let's Encrypt for it. `SelfSigned` signs it with `bedrock-ca`, so the phone
must trust that CA. With `Custom` the platform certificate serves the address
and must cover it.

Only four paths of the app are public: `/api/employees/devices/register`,
`/api/employees/get-details`, `/api/employees/get-requests` and
`/api/auth/send_consent`. The factor API stays inside the cluster.

The addon keeps its devices in the Secret `saxess/saxess-state`, which it
creates itself. It reads no other Secret.

A user adds a device on the account page. An administrator then checks the card
address with the user and approves the device:

```
kubectl -n saxess exec deploy/saxess -- /bedrock saxess devices
kubectl -n saxess exec deploy/saxess -- /bedrock saxess approve <device-id> --public-key <address>
```

The user then confirms on the account page. To remove a lost device:

```
kubectl -n saxess exec deploy/saxess -- /bedrock saxess revoke <device-id>
```

**Warning: turning the addon off locks out every user who has sAxess as the
only second factor.** Such a user signs in with a recovery code or not at all.
Disable keeps the namespace, the Secret `saxess/saxess-state` and the
`FactorProvider`, so enabling it again brings the devices back.
For up to 30 seconds after that, a sign-in with sAxess can still be refused,
because the cluster DNS remembers that the address of the addon was missing.

The [sAxess runbook](runbooks/saxess.md) says what to do when a phone or a card
is lost, or the addon is compromised.

## Egress proxy

Some upstream services are reachable only through an HTTP proxy.
Bedrock does not run this proxy. It points cert-manager and CDI at the proxy that you give.
The value is an `http` or `https` URL with a host.

| Setting | Default | Meaning |
|---|---|---|
| `egress.http-proxy` | empty | Proxy URL. Empty means no proxy. |
| `egress.no-proxy` | empty | Comma list of hosts, domains and networks that bypass the proxy. |
| `letsencrypt.dns01-nameservers` | empty | Comma list of `host:port` servers or `https` DNS-over-HTTPS URLs for the DNS-01 self check. |

With `egress.http-proxy` set, the [registry mirrors](registry.md#registry-mirrors) and the cert-manager controller get the variables `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`.
The CDI object gets `spec.config.importProxy` with `HTTPProxy`, `HTTPSProxy` and `noProxy`.
Bedrock always adds the pod network, the service network, the API address, `localhost`, `127.0.0.1`, `cluster.local` and `.svc` to the no-proxy list.
`egress.no-proxy` adds more entries, for example your own domains.

With `letsencrypt.dns01-nameservers` set, cert-manager asks only these servers for the DNS-01 self check.
An empty value keeps the resolver of the node.
A DNS-over-HTTPS URL goes through the proxy when `egress.http-proxy` is set.

The addon `egress` applies the cert-manager Deployment with the values and shows the condition `EgressReady` on the Cluster.
A change of a Setting restarts the cert-manager controller.
The CDI change needs no restart of a VM.

The cluster configuration of `bedrock init` has the same values.
The first cert-manager and CDI use them.

```yaml
spec:
  egress:
    httpProxy: http://proxy.kube-system:10808
    noProxy: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, cluster.local, .svc]
    dns01Nameservers: [https://one.one.one.one/dns-query]
```

Example:

```
kubectl patch setting egress.http-proxy --type merge -p '{"spec":{"value":"http://proxy.kube-system:10808"}}'
kubectl patch setting egress.no-proxy --type merge -p '{"spec":{"value":"10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,cluster.local,.svc"}}'
kubectl patch setting letsencrypt.dns01-nameservers --type merge -p '{"spec":{"value":"https://one.one.one.one/dns-query"}}'
```

## Percona Server for MySQL

**Legacy releases only.** The core release does not provide `percona-ps` or the MySQL and Valkey runtime images.

The addon `percona-ps` installs the Percona Operator for MySQL in the
namespace `ps-operator`. The managed MySQL databases of the `Database` kind
need it. The addon is off by default. The Setting `percona-ps.enabled` sets
the first state of the `Addon` object.

- The chart `ps-operator` version 1.2.0 installs the operator. The operator
  image is pinned by digest. The operator watches only the namespace
  `bedrock-dbaas`.
- The CRDs are part of the base install. They stay when you turn the addon
  off, so no database is lost.
- The release holds the seed `DatabaseVersion` objects `mysql-8.4` and
  `mysql-9.7`. The server image and the companion images `backup`,
  `haproxy`, `init` and `toolkit` are pinned by digest.
- Valkey needs no addon. It works when the Setting `database.enabled` is
  true.

Turn the addon on:

```
kubectl patch addon percona-ps --type merge -p '{"spec":{"enabled":true}}'
```

## Descheduler

The addon `descheduler` moves VMs from a busy host to a quiet host. It installs
the Kubernetes descheduler in the namespace `kube-system`. The addon is off by
default. The Setting `descheduler.enabled` sets the first state of the `Addon`
object. The `ClusterConfig` of an adopted cluster turns it on with
`spec.addons.descheduler: true`.

- The chart `descheduler` version 0.35.1 installs a CronJob. The CronJob runs
  every 15 minutes on a managed host.
- The policy evicts only the pods that have the label `kubevirt.io=virt-launcher`.
  It does not evict a pod with local storage or a system critical pod. It
  evicts a pod only when another host can take it.
- The plugin `LowNodeUtilization` looks at memory only. A host is quiet when it
  uses less than 60 percent of its memory. A host is busy when it uses more than
  75 percent.
- The policy evicts at most one pod for each host in each run.

An eviction of a `virt-launcher` pod is a live migration only when the
KubeVirt eviction strategy is `LiveMigrate`. With `LiveMigrateIfPossible`, the
eviction shuts down a VM that cannot migrate. With `None`, it shuts down every
VM. So the addon needs the Setting `virt.eviction-strategy` set to
`LiveMigrate`. The default of the Setting is `LiveMigrateIfPossible`. See Node
drains in `compute.md`.

When the Setting has another value, Bedrock does not deploy the CronJob. It
removes the CronJob if it exists. The condition `Ready` is `False` with the
reason `PreflightFailed`, and the message tells you to set
`virt.eviction-strategy` to `LiveMigrate`. The condition `Preflight` shows the
reason `EvictionStrategyNotLiveMigrate`. Bedrock deploys the CronJob again when
you set the Setting. A VM that cannot migrate stays on its host.

Turn the addon on:

```
kubectl patch addon descheduler --type merge -p '{"spec":{"enabled":true}}'
```

Show the last runs:

```
kubectl -n kube-system get jobs -l app.kubernetes.io/name=descheduler
```

## Loki

Loki and Alloy keep logs. Loki is off by default.

Turn Loki on with its storage values:

```
kubectl patch addon loki --type merge \
  -p '{"spec":{"enabled":true,"values":{"persistence.size":"50Gi","persistence.storage-class":"block"}}}'
```

Alloy runs on every node. It sends four sources to Loki:

| Source | Labels | Example query |
|---|---|---|
| Container logs | `log_source="container"`, `namespace`, `pod`, `container`, and for project namespaces `tenant`, `project` | `{tenant="acme", project="web"}` |
| Journald | `job="journald"`, `unit`, `node` | `{job="journald", unit="k0scontroller.service"}` |
| VM serial consoles | `log_source="vm-serial-console"`, `vm`, and for project namespaces `tenant`, `project` | `{tenant="acme", project="web", vm="web-1", log_source="vm-serial-console"}` |
| API server audit | `job="kube-apiserver-audit"`, `node` | `{job="kube-apiserver-audit"} \|= "objectRef"` |

Alloy copies the namespace labels `bedrock.cloudyfolks.io/tenant` and
`bedrock.cloudyfolks.io/project` to the stream labels `tenant` and
`project`. Only the operator can set these labels on a namespace. A
namespace that is not a project has neither label, so no query with
`tenant` and `project` reaches the logs of `kube-system`, the journal or the
audit log.

Serial console logs need the flag `logSerialConsole` on the VM instance.
The compute controller sets it.

Alloy runs as root with only the capability `DAC_READ_SEARCH`. The API
server writes its audit file with mode `0600`. Alloy needs this capability
to read it. Alloy keeps its read positions in a temporary volume. After a restart of
an Alloy pod, it reads the audit file again. Loki drops the duplicate lines.
Neither Loki nor Alloy sends usage data outside the cluster.

The Setting `loki.retention-days` sets how long Loki keeps logs. The
default is `14`. A change of the Setting rolls the Loki pod.

Loki has no address outside the cluster. A platform service reads it
through the API service proxy, as the section Metering shows.

When Loki is on, Prometheus scrapes it through the ServiceMonitor `loki`.
The PrometheusRule `loki` holds the alert `LokiDiscardsLogs` with the
severity `warning`. It fires when `loki_discarded_samples_total` rises in 10
minutes. Loki drops lines when a stream is over a limit, and without this
alert the loss is silent. The label `reason` names the limit. The addon
applies these two objects with the others. When the monitoring CRDs are
missing, the condition `Ready` shows `MissingCRD`.

When you turn Loki off, Bedrock keeps the volume claim `storage-loki-0`.
The logs stay. To delete the logs, delete the claim:

```
kubectl -n monitoring delete pvc storage-loki-0
```

When Loki is on, the Grafana of the monitoring stack gets the data source
`Loki` from the ConfigMap `loki-datasource`.

## Clusters

The addon `clusters` runs the k0smotron operator, version `v2.1.0`.
k0smotron makes the control plane of a `KubernetesCluster` as a pod.
The addon is off by default. The installer for a region turns it on.

The operator runs in the namespace `k0smotron`. Its webhooks use a
certificate of cert-manager, which Bedrock always installs.

The CustomResourceDefinitions of k0smotron are part of the CRD group of
the release, not of the addon. They stay when you turn the addon off, so
no cluster object is lost. Without the addon, no operator reads them.
A `KubernetesCluster` then shows the reason `AddonDisabled`.

The operator account `system:serviceaccount:k0smotron:k0smotron-controller-manager`
may make StatefulSets with network annotations. A tenant user may not.
The control plane pod of a cluster has a fixed address, and the annotations
carry it.

Two Settings belong to the addon:

| Setting | Default | Meaning |
|---|---|---|
| `clusters.enabled` | `false` | First state of the `Addon` object. |
| `clusters.versions` | `v1.36.8+k0s.0` | Allowed k0s versions, separated by spaces or new lines. The value `any` allows every version of the form `v<major>.<minor>.<patch>+k0s.<n>`. |
| `clusters.default-control-plane-replicas` | `1` | Control plane replicas of a new KubernetesCluster without `spec.controlPlane.replicas`: `1`, or `3` for a highly available control plane with etcd. See `docs/clusters.md`. |

The k0s image of the default version is in the offline bundle. Another
version needs the registry mirror.

## Audit

The API server writes an audit log on each control plane host. Bedrock
sets the policy from the Setting `audit.level`.

| Request | Level |
|---|---|
| Health URLs, `events`, `leases` | Not logged |
| Reads by nodes | Not logged |
| Secrets, ConfigMaps, TokenReviews | `Metadata` |
| The kinds `apitokens`, `authcodes`, `authrequests`, `credentials`, `devicerequests`, `refreshtokens`, `sessions`, `signingkeys` and all `*/status` of the Bedrock API groups | `Metadata` |
| All requests on Settings | `Metadata`, because a Setting can hold a webhook URL with a token |
| Writes on other Bedrock kinds | `RequestResponse` |
| Other reads | The Setting `audit.level` |
| Everything else | `Metadata` |

The first rule that matches wins. `audit.level` accepts `Metadata` and
`RequestResponse`. The default is `Metadata`.

The files:

| Path | Content |
|---|---|
| `/etc/bedrock/audit/policy.yaml` | The policy. The agent writes it from the ConfigMap `bedrock-system/bedrock-audit-policy`. |
| `/var/log/bedrock/audit/audit.log` | The audit log. |

The API server rotates the log at 100 MB and keeps 10 old files.

`bedrock init` writes the policy and the log directory before k0s starts.
A new cluster does not restart its API server. On other clusters the agent
adds the flags to `/etc/k0s/k0s.yaml` only when the policy file and the log
directory exist. The agent never changes a flag that you set.

The API server reads the policy only when it starts. After a change of
`audit.level`, the agent writes the new file and sets
`Host.status.authn.webhookRestartPending`. The restart then waits for the
restart grant of the operator, as for the authn files. The API server is
down for about one minute during the restart.

A `RequestResponse` body can hold cloud-init data and other secrets. Writes
on Bedrock kinds have this level at both values of `audit.level`. Keep the
audit file, the access to Loki and the audit receiver under control.

### Export of the audit log

The files stay the record. The export sends a copy of them to a receiver
outside the cluster, so the log survives the loss of a host. Set
`audit.export-url` to an `https` URL to turn it on. Empty the Setting to turn
it off. kube-apiserver and k0s are not changed and do not restart.

| Setting or object | Content |
|---|---|
| `audit.export-url` | The receiver. It is an `https` URL without user information. |
| `audit.export-ca` | PEM certificates of the CA of the receiver. The system CAs and `platform.additional-ca` are trusted too. |
| `audit.export-objects` | `true` also exports the contents of the objects. The default is `false`. |
| Secret `bedrock-system/bedrock-audit-export`, key `token` | Optional. Sent as `Authorization: Bearer <token>`. |

```
kubectl -n bedrock-system create secret generic bedrock-audit-export --from-file=token=./token
kubectl patch setting.platform.cloudyfolks.io audit.export-url --type merge -p '{"spec":{"value":"https://siem.example.com/audit"}}'
```

A change of the URL or the CA replaces the pods. A change of the token needs
no restart. A value that the Setting refuses changes nothing: the export runs
on with what it has.

The receiver gets `POST` requests with an `audit.k8s.io/v1` `EventList` in
JSON, with up to 1000 events. A batch holds up to 4 MiB of the log, so its
body is just over 4 MiB at most. With `audit.export-objects` a single event can
be larger: its two objects can make it several MiB, and it travels alone. Let
the receiver accept bodies of 8 MiB. With a smaller limit the export sends smaller batches. Only a
2xx answer counts. A redirect is not followed. After another answer the
export tries again, first after 1 second and then at most once a minute,
without an end. Delivery is at least once: the receiver drops duplicates by
`auditID` and `stage`.

After a 413 answer, or when a request takes longer than 30 seconds, the export
sends half as many events. After a success the batches grow again. When the
receiver answers 413 to a single event, the export sends this event without
`requestObject` and `responseObject` and counts it in
`bedrock_audit_forward_trimmed_events_total`. The log file keeps the whole
event. When the receiver refuses it also then, the export waits and drops
nothing.

The URL is visible in the Setting and in the pods. Do not put a key into it.
Use the token Secret.

The first start sends the log files that are on the host, also the events from
before the export was on. Each host keeps its position in
`/var/lib/bedrock/audit-forward`, also while the export is off. When the files
of that position are removed in the meantime, the export starts at the oldest
file and the alert `BedrockAuditEventsLost` fires.

What leaves the cluster is, for each request of the log: the user, groups,
source addresses, user agent, time, verb, object name and result, and the
request URL. The URL of an `exec` holds the command and its arguments, so a
password on a command line leaves the cluster.

The contents of the objects stay in the cluster. The log files on the hosts
hold them. To export them too, set `audit.export-objects` to `true`. They can
hold secrets of users:

- A write on a Bedrock kind that has the level `RequestResponse` holds the
  object as sent and as stored. A VirtualMachine holds `cloudInit.userData`,
  which can set passwords. A Container holds the values of its environment
  variables. A DatabaseUser holds a digest of its password.
- With `audit.level` set to `RequestResponse`, reads of all other kinds hold
  the answers too, for example Pods with their environment variables and
  KubeVirt VirtualMachines with their cloud-init data.
- Never the body of a Secret, a ConfigMap, a service account token, a
  TokenReview, a Setting or one of the kinds with the level `Metadata` above.

The pods `bedrock-audit-forward` run the Bedrock image on the control plane
hosts. They have no right in the cluster and no service account token. They
mount the log directory read-only and write only their position. kube-apiserver
writes the log as its own user with mode 0600, so a pod runs as user 0 with
the one capability `DAC_READ_SEARCH`. This capability reads any file that the
pod can reach, so treat the pods as privileged. A pod uses at most half a CPU
and 256 MiB.

The pods serve the metrics `bedrock_audit_forward_pending_bytes`,
`_events_total`, `_batches_total`, `_failures_total`, `_skipped_lines_total`,
`_trimmed_events_total`,
`_last_success_timestamp_seconds` and `_last_loss_timestamp_seconds` on port
8080. The [alerts](alerts.md#audit-export) fire before unsent files are
removed. A line of the log that is not JSON is not sent and is counted in
`_skipped_lines_total`.

## Monitoring

The addon `monitoring` installs metrics-server in `kube-system` and
`kube-prometheus-stack` in the namespace `monitoring`. Autoscaling reads
metrics-server. Metering reads Prometheus. The version of the addon is the line
of the `kube-prometheus-stack` chart.

It is part of the platform. Bedrock creates it enabled and refuses to disable or
delete it. When a release does not have it, its objects stay. A roll to another
version removes the objects that the version no longer has, but never a
Namespace, a CustomResourceDefinition, a Prometheus or an Alertmanager. A
version that renders no Prometheus or no Alertmanager is not applied, and
`Ready` says `RenderFailed`.

A roll keeps the stored series: each Prometheus replica keeps its volume claim,
which the addon does not apply. The CustomResourceDefinitions of the Prometheus
operator come with the core release, because core components ship
ServiceMonitors.

See the installed version:

```
kubectl get addons monitoring
```

On a new cluster Bedrock installs the addon after the core release. Nothing in
the core waits for it, and `bedrock init` does not wait for it either. The
version is installed when all workloads are ready and the StatefulSets of
Prometheus and Alertmanager run the images of the release. On a cluster with no
disks Prometheus has no volume, so the version stays empty.


- Prometheus keeps data for 15 days on a volume claim of `50Gi` with the
  class `block`.
- Alertmanager reads its configuration from the Secret
  `monitoring/bedrock-alertmanager-config`.
- Grafana is not exposed outside the cluster.

Read the Grafana admin password:

```
kubectl -n monitoring get secret bedrock-grafana-admin \
  -o jsonpath='{.data.admin-password}' | base64 -d
```

Bedrock creates this Secret once with a random password, before the addon
installs Grafana. It never changes the password afterwards. No roll removes the
Secret. Open Grafana:

```
kubectl -n monitoring port-forward svc/kube-prometheus-stack-grafana 3000:80
```

Then open `http://127.0.0.1:3000` and sign in as `admin`.

### Who can read Prometheus and Loki

The NetworkPolicy `monitoring/bedrock-metrics-readers` selects the pods with
the label `app.kubernetes.io/name` set to `prometheus` or `loki`. It
allows ingress from these sources only:

- Pods in the namespaces `monitoring` and `bedrock-system`. Grafana,
  Alertmanager, the Prometheus operator, Alloy and the Bedrock proxy use
  this path.
- The join subnet of the cluster (`spec.joinCIDR` of the `Cluster`, default
  `100.64.0.0/16`). A host that calls a Service address reaches the pod
  from the address of its node in this subnet.
- The InternalIP of each node, through the companion policy
  `monitoring/bedrock-metrics-readers-hosts` that the operator keeps with
  the same pod selector. Fabric sends host traffic to a pod address from
  the InternalIP of the node, so the API service proxy reaches Prometheus
  or Loki on another node from that address. The pods on the calling node
  admit their own node through a rule of Fabric. The policies of
  `bedrock-authn` and `bedrock-proxy` admit the same two kinds of
  sources.

Egress stays open. A pod of a project cannot connect to Prometheus or Loki,
because a project namespace is in neither source. Loki has no
authentication, and the series name every tenant, so this policy is the
only access control for both. When Loki is off, the second name selects no
pod.

Two dashboards come with Bedrock:

- `Bedrock / Virtual machines` (`bedrock-vms`): VM state, CPU, memory,
  network and storage. Select the project with the `project` variable.
- `Bedrock / Tenants and projects` (`bedrock-tenants`): totals and a table
  for each project, from the metering series.

The stack gives the host dashboards.

### Alertmanager webhook

Set the Setting `alertmanager.webhook-url` to send notifications to a
webhook:

```
kubectl patch setting alertmanager.webhook-url --type merge \
  -p '{"spec":{"value":"https://hooks.example.test/alert"}}'
```

The URL must use `http` or `https` and must have a host. An empty value
sends all alerts to the receiver `null`, and the Cluster condition
`AlertReceiverConfigured` stays `False`. To mail alerts instead of, or as
well as, a webhook, set `alertmanager.email-to` and the SMTP Settings; see
[Alert receivers](alerts.md#alert-receivers). The alerts `Watchdog` and
`InfoInhibitor` always go to `null`. A `critical` alert mutes a `warning`
alert with the same `alertname` and `namespace`.

### Alert routing by severity and the heartbeat

Three more Settings change the routing. Each takes an `http` or `https` URL.

| Setting | Effect |
|---|---|
| `alertmanager.critical-webhook-url` | Alerts with `severity="critical"` go to this URL. |
| `alertmanager.warning-webhook-url` | Alerts with `severity="warning"` go to this URL. |
| `alertmanager.heartbeat-url` | Alertmanager posts the always-firing alert `Watchdog` to this URL every minute. |

When a severity Setting is empty, those alerts go to `alertmanager.webhook-url`.
When all Settings are empty, all alerts go to the receiver `null`.

Use the heartbeat URL with a dead-man switch service, for example a
healthchecks.io ping URL. The service alerts you when the pings stop. Then you
know that Prometheus, Alertmanager or the network to the service is down.
Without a heartbeat, `Watchdog` goes to `null`. `InfoInhibitor` always goes to
`null`. An invalid optional URL is ignored.

A webhook URL can hold a token. Bedrock puts it in a Secret, but the
Setting stays readable for everyone who can read Settings. Do not put
secrets in the Setting when other people can read it.

### Legacy Alertmanager routing

The default `alertmanager.routing-profile` value is `bedrock`. Select
`legacy` only when recovering Alertmanager state from the legacy routing
rules. This profile uses the original `warning`, `critical`, `info`, and
`heartbeat` receiver names and groups by `environment`, `alertname`, and
`namespace`.

Clear `alertmanager.webhook-url` before selecting `legacy`. Set
`alertmanager.warning-webhook-url`, `alertmanager.critical-webhook-url`,
`alertmanager.info-webhook-url`, and `alertmanager.heartbeat-url` to the
approved destinations. Set `alertmanager.heartbeat-proxy-url` if the
legacy Watchdog needs an HTTP or HTTPS proxy. The other receivers do not
use this proxy. An incomplete or invalid legacy profile routes all alerts
to `null` until its settings are valid. Fence notification egress until
the restored silence and notification history checks pass.

## Metering

Bedrock records eleven series for each project. Each series has the labels
`tenant` and `project`. The rules join every source series with the
labels of the project namespaces. They never match a namespace name.

| Series | Meaning | Source |
|---|---|---|
| `bedrock:project_vm_running:count` | VMs in phase running | `kubevirt_vmi_info` |
| `bedrock:project_vm_vcpu:sum` | vCPUs of the running VMs | `kubevirt_vmi_vcpu_seconds_total` |
| `bedrock:project_vm_memory_bytes:sum` | Guest memory of the running VMs | `kubevirt_vmi_memory_domain_bytes` |
| `bedrock:project_volume_requested_bytes:sum` | Requested bytes of all volume claims | `kube_persistentvolumeclaim_resource_requests_storage_bytes` |
| `bedrock:project_volume_type_requested_bytes:sum` | Requested bytes of the claims of each volume type, with the label `volume_type`. Claims of other classes, such as file shares and VM state, have no type and are not in it | `kube_persistentvolumeclaim_resource_requests_storage_bytes`, `kube_persistentvolumeclaim_info` |
| `bedrock:project_vm_cpu_usage_cores:rate5m` | Used CPU cores, 5 minute rate | `kubevirt_vmi_cpu_usage_seconds_total` |
| `bedrock:project_vm_network_receive_bytes:rate5m` | Received bytes per second, 5 minute rate | `kubevirt_vmi_network_receive_bytes_total` |
| `bedrock:project_vm_network_transmit_bytes:rate5m` | Sent bytes per second, 5 minute rate | `kubevirt_vmi_network_transmit_bytes_total` |
| `bedrock:project_vm_network_receive_bytes:increase1h` | Received bytes in the last hour, summed after the increase of each VM series | `kubevirt_vmi_network_receive_bytes_total` |
| `bedrock:project_vm_network_transmit_bytes:increase1h` | Sent bytes in the last hour, summed after the increase of each VM series | `kubevirt_vmi_network_transmit_bytes_total` |
| `bedrock:project_pod_network_transmit_bytes:increase1h` | Bytes that all pods of the project sent in the last hour, summed after the increase of each pod interface | `kube_ovn_interface_rx_bytes` |
| `bedrock:project_pod_network_receive_bytes:increase1h` | Bytes that all pods of the project received in the last hour, summed after the increase of each pod interface | `kube_ovn_interface_tx_bytes` |

### Labels

Each series has the labels `tenant` and `project`. They come from the
namespace labels `bedrock.cloudyfolks.io/tenant` and
`bedrock.cloudyfolks.io/project`. Only the operator can set these labels.
The name of the namespace is `<tenant>-<project>`. A namespace with no
`project` label has no series. Series also exist for platform projects, like
for all other projects. The consumer must drop the pairs that it does not
know.

Loki streams of project namespaces have the same two labels, as the
section Loki shows. A reader always selects `{tenant="<t>", project="<p>"}`.

### Hourly queries

A reader runs these queries as instant queries, one for each closed hour.
The parameter `time` is the end of the hour.
Run the query at least 2 minutes after the end of the hour. The last
rule sample of the hour is written a short time after its timestamp, and
an earlier query can miss it.

| Unit | Query |
|---|---|
| CPU-hours | `sum_over_time(bedrock:project_vm_vcpu:sum[1h]) / 60` |
| Memory GB-hours | `sum_over_time(bedrock:project_vm_memory_bytes:sum[1h]) / 60 / 1073741824` |
| Network GB, in | `bedrock:project_vm_network_receive_bytes:increase1h / 1073741824` |
| Network GB, out | `bedrock:project_vm_network_transmit_bytes:increase1h / 1073741824` |
| Pod network GB, out | `bedrock:project_pod_network_transmit_bytes:increase1h / 1073741824` |
| Pod network GB, in | `bedrock:project_pod_network_receive_bytes:increase1h / 1073741824` |

The series `bedrock:project_pod_network_transmit_bytes:increase1h` comes from the
Fabric pinger. The pinger exports the counters of every OVS port with the labels
`pod_name` and `pod_namespace`, and Fabric v1.2.1 has no other per-pod or per-port
byte counter. The ServiceMonitor `bedrock-fabric-pinger` scrapes it. OVS counts
from the side of the switch, so the bytes that a pod sends are `rx_bytes` of its port
and the bytes that a pod receives are `tx_bytes` of its port. The series
`bedrock:project_pod_network_receive_bytes:increase1h` has the same labels and the
same limits as the egress series.
The series covers VMs and containers, and counts the virt-launcher pod of a VM like any other pod. A VM is a launcher pod, so the VM series and
this series count the same VM traffic: use one of them for a VM, never the sum.
A pod that was deleted inside the hour loses the last part of its increase.
The series counts all bytes that leave the pod interface, inside the VPC and to the
internet. No Fabric v1.2.1 metric separates the bytes that leave through the gateway,
the SNAT rule or an elastic IP. To bill internet egress only, Fabric must export a
byte counter of the external gateway port or of the NAT rules, per project. Until then
the series is an upper bound of the egress.

The rule interval is 1 minute. This value is part of the contract. The
vCPU and memory series have one sample each minute while a VM runs, and no
sample while no VM runs. The division by 60 turns the samples into hours,
so a VM that runs 6 minutes of an hour counts 6 minutes. Do not use
`avg_over_time` for these two units: it counts a full hour for a VM that
runs 6 minutes.

The network series take the increase of each VM series first and add the
results second. A VM that ends in the middle of the hour keeps its bytes,
and a live migration counts the bytes of both series. The error is up to
one and a half scrape intervals of traffic for each series and hour. The test
`TestMeteringQueriesPassPromtool` runs these queries with `promtool`.

### Read path

Prometheus and Loki have no address outside the cluster. A service of the
platform reads them through the API service proxy:

```
/api/v1/namespaces/monitoring/services/kube-prometheus-stack-prometheus:9090/proxy/api/v1/query
/api/v1/namespaces/monitoring/services/loki:3100/proxy/loki/api/v1/query_range
```

The names `kube-prometheus-stack-prometheus:9090` and `loki:3100` are part
of the contract. The reader needs the verb `get` on `services/proxy` for
these two names. Bedrock does not ship this role. The IaC of the consumer
writes it:

```
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: metering-reader
rules:
  - apiGroups: [""]
    resources: [services/proxy]
    verbs: [get]
    resourceNames: [kube-prometheus-stack-prometheus:9090, loki:3100]
```

Bind the role with a RoleBinding in the namespace `monitoring`. This role
reads the series and the logs of every tenant. Give it to platform
services only.

The NetworkPolicy of the section "Who can read Prometheus and Loki" keeps
the pods of the projects away from both services. The API service proxy
still works.

### Gaps

Prometheus keeps series for 15 days, so a reader can fill a missed hour
for 15 days. The rules run each minute while Prometheus runs. When
Prometheus is down for part of an hour, the CPU-hours and the memory
GB-hours lose the minutes of the outage, and no more. The counters keep
the traffic of the outage, so the network total of the hour stays complete
when Prometheus runs at the end of the hour. When Prometheus is down at the
end of the hour, the query answers with a sample of the last 5 minutes or
with no value. The reader treats a missing value as a gap.

Loki keeps logs for the number of days in the Setting
`loki.retention-days`.

## Troubleshooting

- `kubectl get addon <name> -o yaml` shows the conditions and the message.
- `VersionCurrent` is `False` with `UnknownVersion`, `Downgrade` or
  `SkippedVersion`: set `spec.version` to a value of
  `status.availableVersions`, or remove it.
- `VersionCurrent` is `False` with `WaitingForHosts`: the message names the
  hosts. Upgrade them, or remove a dead host with `bedrock node remove`.
- `Ready` is `False` with `ApplyFailed`: read the message. It names the
  object. A new `persistence.size` on a running StatefulSet gives this
  error.
- `Ready` is `False` with `MissingCRD`: the kind of the addon is not in the
  cluster. Check that the release has installed all groups.
- `Preflight` is `False` with `NoKVM`: check `kubectl get hosts -o
  custom-columns=NAME:.metadata.name,KVM:.status.checks.kvm`.
- `Ready` stays at `Pruning`: a pod of the addon does not end. List the
  pods with `kubectl get pods -A`.
- The audit log has no new lines after a change of `audit.level`: check
  `kubectl get host <name> -o jsonpath='{.status.authn.webhookRestartPending}'`.
  The value `true` means the API server waits for the restart grant.
- `Host.status.authn.message` starts with `audit: `: the agent did not find
  the ConfigMap `bedrock-audit-policy`, or it could not write a file.
