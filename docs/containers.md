# Containers

## What the container area does

The container area runs customer containers for projects.
A user creates a Container in a project namespace.
The operator turns the Container into a Deployment and, with `autoscale`, a HorizontalPodAutoscaler.
The operator writes the result to the `status` field of the Container.
The proxy gives the logs, the exec stream and the restart.

The project namespace must have the labels `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project`.
Without these labels the operator creates nothing.
The condition `Ready` shows the reason `NotInProject`.

## Kinds

### Container

| Field | Meaning |
|---|---|
| `image` | The image reference. Required. |
| `command`, `args` | Replace the entry point and the arguments of the image. |
| `env` | A list of variables. Each variable has a `value` or a `valueFrom.secretKeyRef`. Set exactly one. An empty string is a valid `value`. A variable with no `value` and no `valueFrom` is refused. |
| `ports` | At most 8 ports with a `port`, an optional `name` and a `protocol` (`TCP`, `UDP` or `SCTP`). The default is `TCP`. |
| `resources` | `requests` and `limits` for `cpu` and `memory`. The defaults are 100m, 500m, 128Mi and 512Mi. A request cannot be above its limit. A limit cannot be above 32 CPUs or 256Gi. |
| `replicas` | From 0 to 20. Without `replicas` and without `autoscale` the container has one replica. |
| `strategy` | `Recreate` or `RollingUpdate`. |
| `fsGroup` | An additional group of the processes of the container. It cannot be set together with `shares`. |
| `probes` | `liveness` and `readiness`. Each has one `exec`, `httpGet`, `tcpSocket` or `grpc` handler. Network handlers need tenant management networking. |
| `autoscale` | `min`, `max`, `cpuPercent` and `memoryPercent`. |
| `shares` | At most 8 FileShares with a `shareRef` and a `mountPath`. See [File shares](#file-shares). |
| `imagePullSecrets` | Names of Secrets of the type `kubernetes.io/dockerconfigjson` in the namespace. The node pulls the image at each start of a pod, so the registry checks these credentials each time. An image of an upstream with a [registry mirror](registry.md#hosts-pull-through-the-mirrors) comes from the mirror first, which does not see these credentials. The node trusts the [hosted registry](registry.md#hosts-builds-and-images-trust-the-registry) and must resolve its name. |
| `network` | `subnetRef` (the default is `default`), an optional `address` or `addresses`, and `securityGroups`. |

The name of a Container has at most 52 characters and is a DNS label.
The `subnetRef` and the `address` cannot change after the create.
An entry of `addresses` cannot change. You can add entries to the list.
A reference must not hold `/`, `,`, `{`, a space or an upper-case letter.

These rules are checked by the API server.

- `replicas` and `autoscale` exclude each other.
- An `address` needs `replicas` of at most 1 and no `autoscale`.
- `addresses` and `address` exclude each other.
- `addresses` need `replicas` of at most the number of entries and no `autoscale`.
- An `address` and `addresses` need the strategy `Recreate`.
- `fsGroup` cannot be set together with `shares`.
- A probe needs exactly one handler. An `exec` handler needs a command. A network handler needs a numeric port from 1 to 65535.

The operator checks these rules after the API server.
It reports the reason `InvalidSpec`.

- The image has no space.
- A port name is used once.
- A resource value is above zero.
- A liveness probe has `successThreshold` 1.
- A mount path is a clean absolute path and not inside `/proc`, `/sys` or `/dev`.

## Objects the operator creates

Each object has the same name as the Container.
Each object carries the labels `bedrock.cloudyfolks.io/kind`, `bedrock.cloudyfolks.io/name`, `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project`.
The Container owns each object. Delete the Container to delete them all.
The operator applies the objects with server-side apply under the field manager `bedrock-container`.
If an object of the same name exists and the Container does not own it, the reason is `NameConflict` and the operator does not touch the object.

| Object | When |
|---|---|
| Deployment | Always. The pod has one container named `app`. The selector is `kind=Container` and `name=<name>`. |
| HorizontalPodAutoscaler | When the Container has `autoscale`. |

Kata isolates the workloads of a project from the host.
The operator sets the RuntimeClass of the Setting `container.runtime-class` on the pods of a Container. A Build always runs with `kata`.

A project user cannot choose another runtime.
A Pod, or a pod template of a Deployment, ReplicaSet, StatefulSet, DaemonSet, Job or CronJob, must set `runtimeClassName` to the RuntimeClass of the Setting.
The API server refuses another value and a missing value with `runtimeClassName must be kata in a project`.
This rule covers every requester in a project namespace except the platform components.
With the Setting at `none`, a project user can set any RuntimeClass or none.
The policies are `bedrock-tenant-pod-runtime`, `bedrock-tenant-deployment-runtime` and `bedrock-tenant-cronjob-runtime`, see [Pod restrictions](tenancy.md#pod-restrictions).

The operator never sets `hostNetwork`, `hostPID`, `hostIPC`, a `hostPath` volume, a privileged container, `nodeName`, a `hostPort`, added capabilities or `procMount`.
The pod does not mount a service account token and has no service links.

## Networks

A pod has one interface. It is on the Subnet of the Container.
The pod uses the Multus default network override, as a VM does.
The pod has no cluster network, no ClusterIP and no cluster DNS.
When the Subnet or the Setting `network.dns-servers` has DNS servers, the pod gets them with `dnsPolicy: None`.
Without DNS servers the pod keeps the default DNS settings.

On this one-interface path, the node cannot reach the pod network. The operator refuses `httpGet`, `tcpSocket` and `grpc` probes. An `exec` probe runs inside the container and still works.

When `network.tenant-management.enabled` is true, the pod instead gets eth0
on `tenant-workload` and net1 on its project subnet through `kube-system/vpc`.
The default route uses net1. Return routes through eth0 use the actual
management, join and pod networks of the Cluster and the configured workload
subnet gateway. The management subnet ACL allows kubelet probe replies and
blocks new workload connections to the platform networks. The operator
refuses this path when the Cluster management range is missing.

This path supports HTTP, TCP and gRPC probes from the kubelet through eth0.
An HTTP handler has `httpGet.port` and an optional `httpGet.path`. A TCP
handler has `tcpSocket.port`. A gRPC handler has `grpc.port` and an optional
`grpc.service`. Container status reports the VPC address of net1; it does not
report the management address as the workload address.

The operator gives the pod the same annotations as a VM pod.
They are in `docs/network.md`.
Only the operator can set these annotations, and a user cannot set them on a Deployment (see the admission policy `bedrock-network-attachments-workloads`).

### Security groups

`network.securityGroups` names SecurityGroups of the project.
Without a name, the default group of the project applies.
A pod is not reachable until a group allows the traffic.
The reason `SecurityGroupNotReady` shows a group that is not ready.

### Fixed address

Set `network.address` to give the pod one address of the Subnet.
The Container then has one replica and the strategy `Recreate`, so two pods never use the address at the same time.
The reasons are `AddressOutsideSubnet`, `AddressReserved` and `AddressInUse`.
The address is also `AddressInUse` when another Container pins it, or when another pod holds it.
The older Container keeps the address.

### Address list

Set `network.addresses` to give each replica one address from a list of the Subnet.
Each entry must be an IPv4 address inside the Subnet, and entries are unique.
The list has at most 20 entries.
`replicas` must not be more than the number of entries, and the strategy is `Recreate`.
The operator writes the list to the pod annotation `<provider>.cloudyfolks.io/ip_pool`.
Fabric gives each pod the first address of the list that no other pod holds (`pkg/controller/pod.go:2577-2599` and the annotation `fabric.cloudyfolks.io/ip_pool` in `pkg/util/const.go:34` of Fabric v1.2.1).
The same rules as for `address` apply to every entry: `AddressOutsideSubnet`, `AddressReserved` and `AddressInUse`.
An older Container that pins an entry, as `address` or in `addresses`, keeps it.

## File shares

A Container mounts FileShares of its namespace. See [File shares](storage.md#file-shares).
A Container cannot mount a Volume. A Volume is a block disk for a virtual machine.

```yaml
spec:
  image: docker.io/library/nginx:1
  replicas: 3
  shares:
    - shareRef: web-data
      mountPath: /data
```

Many Containers and many replicas use one share at the same time.
VirtualMachines can mount the same share. See [File shares in virtual machines](storage.md#file-shares-in-virtual-machines).
The share does not limit `replicas`, `autoscale` or the strategy.

The Container waits while a share is missing.
It also waits while a share that its pods do not mount yet is not ready.
The reasons are `ShareNotFound` and `ShareNotReady`.
A share cannot be deleted while a Container or a VirtualMachine uses it.
That Container still takes changes to its spec, so it can stop.
The delete ends when no Container and no VirtualMachine uses the share.

A pod with a share has the `fsGroup` 107 and the `fsGroupChangePolicy` `OnRootMismatch`.
The first mount gives the empty root of the share to the group 107 and sets the setgid bit.
So every container can create files there, and new files and directories get the group 107.
Later mounts change nothing while the root of the share keeps the group 107, the setgid bit, and read, write and execute for its owner and the group.
A container can remove one of these with `chown` or `chmod` on its mount path, for example in the entrypoint of an image. So can root in a VirtualMachine that mounts the share.
Then the next pod that starts with the share gives every file of the share the group 107 again and adds read and write for the owner and the group.
This changes the files for all Containers that use the share.
A file has the user and the mode that its writer gave it. With the common mode 0644 a container of another user can read the file but cannot change it.

## Autoscale

`autoscale` sets the HorizontalPodAutoscaler.
It targets the Deployment.
`cpuPercent` and `memoryPercent` are the target use of the requests.
Without a target the autoscaler uses 80 percent of the CPU requests.
The controller leaves `replicas` of the Deployment to the autoscaler.
To stop an autoscaled container, remove `autoscale` and set `replicas: 0`.

## Run state

| Phase | Meaning |
|---|---|
| `Pending` | The container starts, or a dependency is missing. |
| `Running` | All wanted replicas are ready. |
| `Stopped` | `replicas` is 0. The condition `Ready` is true. |
| `Failed` | The Deployment cannot make progress. |

`status.addresses` lists the addresses of the ready pods in sorted order.
`status.replicas` and `status.readyReplicas` count the pods.
`status.pods` lists the pods that the Container owns, sorted by name, at most 50.
Each entry has `name`, `phase`, `ready`, `node` and `startedAt`.
Use a `name` as the `pod` query of logs and exec.
Only pods that the Container owns count. The owner chain is the Container, its Deployment, a ReplicaSet and the pod.
A pod with the same labels that someone made directly is never a load balancer target, a log source or an exec target.
When the quota of the project refuses a replica, the condition `Ready` shows `QuotaExceeded` at once. A pod that the quota gate holds for more than 30 seconds gives the same reason.

## Logs, exec and restart

The proxy gives three subresources of `containers`.
The rights are `containers/logs` (`get`), `containers/exec` (`get`) and `containers/restart` (`update`).
A viewer reads the logs. An editor and an owner also use exec and restart.

| Path | Method | Meaning |
|---|---|---|
| `containers/<name>/logs` | GET | Streams the logs of the container `app`. |
| `containers/<name>/exec` | GET with a WebSocket upgrade | Opens a shell or runs a command in a ready pod. |
| `containers/<name>/restart` | POST | Sets the annotation `bedrock.cloudyfolks.io/restarted-at`. The operator rolls the pods. |

The logs take these query values.

| Query | Meaning |
|---|---|
| `pod` | One pod of the container. A pod of another container gives 404. |
| `tail` | From 1 to 10000 lines. The default is 200. |
| `follow`, `previous`, `timestamps` | `true` or `false`. |

With one pod the stream is raw.
With several pods and no `pod` the proxy merges the streams and starts each line with `[<pod>] `.

Exec takes `pod` (the default is the first ready pod), `command` (repeat it for each word, the default is `/bin/sh`) and `tty`.
The proxy checks the `Origin` header and refuses a pod of another container.
The WebSocket uses the sub-protocols of the Kubernetes API server, for example `v5.channel.k8s.io`.

An open exec or followed log ends when the caller loses the right (see [Open connections](proxy.md#open-connections)).

## Settings

| Setting | Default | Meaning |
|---|---|---|
| `container.runtime-class` | `kata` | The RuntimeClass of the pods of a Container, and the one that a project user must set on a Pod. The value `none` sets and requires no RuntimeClass. |

Use `none` only on a cluster with no KVM. A pod then shares the kernel of the node.
When the RuntimeClass does not exist, the reason is `RuntimeUnavailable` and the operator creates no Deployment.
The addon `kata` creates the RuntimeClass `kata`. See `docs/addons.md`.

## Limits

- At most 20 replicas, 8 ports, 8 file shares and 8 security groups.
- One container in a pod. The container is named `app`.
- Network probes require tenant management networking; the one-interface path supports `exec` only.
- A Container with an `address` has at most one replica. A Container with `addresses` has at most as many replicas as entries.
- The quota key `count/containers.compute.cloudyfolks.io` limits the number of Containers of a project. The quota of memory and CPU counts the requests of the pods and the overhead of Kata.
- The cluster setting selects the interface model. Custom domains, ingress, container plans and revisions are not part of the Container kind.

## Troubleshooting

Run `kubectl describe container <name>` and read the condition `Ready`.

| Reason | Cause | Action |
|---|---|---|
| `NotInProject` | The namespace has no project labels. | Create the Container in a project namespace. |
| `InvalidSpec` | A field is wrong. | Read the message and correct the field. |
| `SubnetNotFound` | The Subnet does not exist. | Check `network.subnetRef`. |
| `SubnetNotReady` | The Subnet or its Network is not ready. | Check the Subnet condition. |
| `AddressOutsideSubnet` | The `address` is not in the CIDR of the Subnet. | Use an address in the CIDR. |
| `AddressReserved` | The `address` is the gateway, the network address, the broadcast address or an excluded address. | Use another address. |
| `AddressInUse` | Another Container or pod holds the `address`. | Use another address or delete the other object. |
| `SecurityGroupNotReady` | A named SecurityGroup is missing or not ready. | Create the group or check its condition. |
| `WaitingForDefaultSecurityGroup` | The default group of the project does not exist yet. | Wait. The operator creates it. |
| `ShareNotFound` | A FileShare does not exist. | Check `shares[].shareRef`. |
| `ShareNotReady` | A FileShare is not ready, or it is being deleted. | Check the FileShare condition. |
| `RuntimeUnavailable` | The RuntimeClass of the Setting does not exist. | Turn on the addon `kata` on a host with KVM, or set the Setting to `none` on a cluster with no KVM. |
| `PullSecretNotFound` | A pull Secret does not exist. | Create the Secret or correct `imagePullSecrets`. |
| `SecretTypeInvalid` | A pull Secret is not of the type `kubernetes.io/dockerconfigjson` or `kubernetes.io/dockercfg`. | Correct the Secret. |
| `ApplyFailed` | The cluster refused the Deployment or the autoscaler. | Read the operator log. |
| `NameConflict` | An object of the same name exists and another owner has it. | Rename the Container or delete the other object. |
| `QuotaExceeded` | The quota of the project refuses a pod of the Container. The message is the text of the quota. | Free quota, lower `replicas` or the requests, or ask for a larger quota. |
| `Deploying` | The replicas are not all ready. | Wait, or look at the pods. |
| `Running` | All wanted replicas are ready. | None. |
| `Stopped` | `replicas` is 0. | Set `replicas` to start. |
| `Failed` | The Deployment did not make progress in time. | Read the message and the pod events. |
| `ImagePullFailed` | A pod cannot pull the image. | Check the image name, the registry and the pull Secret. The message is the text of the kubelet. |
| `ContainerConfigError` | A pod cannot be configured, for example a Secret of `env` is missing. | Read the message and create the missing object. |
| `ProjectSuspended` | The project is [suspended](tenancy.md#suspend-a-tenant-or-a-project). The Deployment has no replica. | Ask an administrator. |
