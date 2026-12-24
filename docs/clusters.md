# Kubernetes clusters

A `KubernetesCluster` is a Kubernetes cluster that a project owns.
The control plane runs as pods on the Subnet of the project: one pod, or three pods with etcd for a highly available control plane (see [Highly available control plane](#highly-available-control-plane)).
The workers are `VirtualMachine` objects on the same Subnet.
The workers spread over the hosts (see [Spread of the workers](#spread-of-the-workers)).

The `KubernetesCluster` kind needs the addon `clusters`.
The addon runs the k0smotron operator.
It is off by default.
An administrator turns it on with `kubectl patch addon clusters --type merge -p '{"spec":{"enabled":true}}'`.
See `docs/addons.md`.
Without the addon, a `KubernetesCluster` shows `Ready=False` with the reason `AddonDisabled`, and Bedrock creates nothing.

## Example

```yaml
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: KubernetesCluster
metadata:
  name: prod
spec:
  version: v1.36.8+k0s.0
  controlPlane:
    securityGroups: [k8s]
  workers:
    - name: a
      image:
        name: ubuntu-24.04
      securityGroups: [k8s]
    - name: b
      compute:
        cores: 4
        memoryMiB: 8192
      rootDisk:
        sizeGi: 80
      image:
        name: ubuntu-24.04
      securityGroups: [k8s]
```

The name of the cluster has at most 40 characters.
The name of the cluster, a dash and the name of a worker have at most 52 characters.
The VM of a worker has the name `<cluster>-<worker>`.

Each worker has these objects in the project namespace:

| Object | Name | Owner |
|---|---|---|
| `VirtualMachine` | `<cluster>-<worker>` | The cluster. |
| k0smotron `JoinTokenRequest` and its token Secret | `<cluster>-<worker>` | The cluster and k0smotron. |
| Join Secret with the cloud-init data | `<cluster>-<worker>-join` | The cluster. |
| Cloud-init Secret of the VM | `<cluster>-<worker>-cloudinit` | The VM. See `docs/compute.md`. |

The worker names `ca`, `sa`, `proxy`, `etcd`, `kubeconfig`, `apiserver-etcd-client`, `etcd-peer` and `etcd-server` are refused, because their token Secret would be a Secret of the control plane.
A worker `<name>-join` next to a worker `<name>` is refused for the same reason.

## Fields

| Field | Rule |
|---|---|
| `version` | A k0s version such as `v1.36.8+k0s.0`. It is immutable. |
| `network.subnetRef` | The Subnet of the project. The default is `default`. It is immutable. |
| `network.podCIDR` | The pod range inside the child cluster. The default is `100.64.0.0/16`. It is immutable. |
| `network.serviceCIDR` | The service range inside the child cluster. The default is `100.65.0.0/16`. It is immutable. |
| `controlPlane.replicas` | `1` or `3`. When it is empty, Bedrock writes the Setting `clusters.default-control-plane-replicas` into it before it makes anything. It is immutable. |
| `controlPlane.address` | An optional address on the Subnet, with 1 replica only. It is immutable. |
| `controlPlane.securityGroups` | At least one SecurityGroup. |
| `workers` | A list that is keyed by `name`. At most 50 entries. |
| `workers[].compute` | 1 to 16 cores, 1024 to 65536 MiB. The default is 2 cores and 4096 MiB. |
| `workers[].rootDisk.sizeGi` | 20 to 500 GiB. The default is 40. |
| `workers[].image` | The image of the VM. The scope is `cluster` or `project`. |
| `workers[].securityGroups` | At least one SecurityGroup. |
| `workers[].address` | An optional address on the Subnet. It is immutable. |
| `workers[].sshKeys` | At most 10 SSH keys. |
| `workerSpread` | `Preferred` (the default) or `Required`. See [Spread of the workers](#spread-of-the-workers). |
| `suspended` | `true` stops every worker. |

## Control plane address

The control plane pod has a fixed address.
This section is about a control plane with one replica.
A control plane with three replicas has an API address in the load balancer plane (see [Highly available control plane](#highly-available-control-plane)).

When `network.tenant-management.enabled` is true, the control plane uses
`tenant-managed` on eth0 and its project subnet on net1. The fixed address
and the API endpoint stay on net1. The child API server advertises the net1
address so workers can reach the child `kubernetes` Service. The management
routes use the current Cluster ranges. The runtime comes from
`container.runtime-class`. A missing RuntimeClass or the value `none` gives
`RuntimeUnavailable`. When management
networking is disabled, the existing single-interface pod shape stays in use.
The address is the `externalAddress` of the cluster and a name in the certificate of the API server.
A changed address would break every join token, so the address cannot change.

- With `controlPlane.address`, Bedrock uses this address. The address must be inside the Subnet and must not be the gateway, the network address, the broadcast address or an `excludeIPs` entry. Another pod, another cluster, or an older cluster that pins the same address gives `AddressInUse`.
- Without `controlPlane.address`, Bedrock picks the first free address from offset 10 of the Subnet up to the broadcast address. It skips the gateway, the `excludeIPs` ranges, every address that Fabric holds, and the addresses of other clusters. A full Subnet gives `AddressExhausted`.

Bedrock writes the address to `status.controlPlane.address` before it creates anything.
A restart of the operator keeps the address.

## Security groups

The default SecurityGroup of a project denies ingress, so a cluster needs rules.
Open these ports.

| Direction | Port | Between |
|---|---|---|
| Workers to control plane | 6443 TCP | The API server. |
| Workers to control plane | 8132 TCP | Konnectivity. `kubectl logs` and `kubectl exec` in the child need it. |
| Workers to control plane | 9443 TCP | The controller join API. |
| Worker to worker | all | The pod network of kube-router. Allow the SecurityGroup itself. |
| Worker to internet | all | The install of k0s. |

## Internet access

A worker installs k0s with `curl -sSLf https://get.k0s.sh | K0S_VERSION=<version> sh`.
The worker needs internet access for this.
The Network of the Subnet needs an external connection (`enableExternal`).
Without it, the cluster shows `NoExternalPath`.
An offline cluster needs a mirror of the install script. Bedrock does not build it.

## Workers

Add an entry to `workers` to add a worker.
Remove an entry to delete that worker.
Bedrock deletes only the VM of the entry and its root disk.
When the VM is gone, Bedrock deletes the token request, so k0smotron invalidates the token, and then the join Secret.
The other workers do not change.

Bedrock makes the workers one at a time.
For each worker, Bedrock makes a k0smotron `JoinTokenRequest` with an expiry of 24 hours, waits for the token, and writes the token into the join Secret `<cluster>-<worker>-join`.
Then it makes the VM with `cloudInit.secretRef: <cluster>-<worker>-join`.
The VM copies the data into its own Secret `<cluster>-<worker>-cloudinit`.
An older Bedrock wrote the join Secret under the name `<cluster>-<worker>-cloudinit`, the name of the Secret of the VM, so the VM stayed `Starting` with `NameConflict`.
On such a worker, Bedrock copies the data into the join Secret, deletes the old Secret when the cluster and not the VM owns it, and points the VM at the join Secret.
The token is never in the VM spec.
Bedrock deletes the token request when the VM has been running for 15 minutes.
A deleted request invalidates the token, so Bedrock does not delete it earlier.

A worker can edit its size.
A running VM then needs a restart. See `docs/compute.md`.

## Spread of the workers

Each worker VM has a pod anti-affinity on the host (`kubernetes.io/hostname`) against the other workers of its cluster.
The pods of the workers carry the label `bedrock.cloudyfolks.io/cluster: <cluster>`, and the anti-affinity selects this label.
A new or a removed worker does not change the other workers.

| `workerSpread` | Placement |
|---|---|
| `Preferred` | The scheduler puts the workers on different hosts while the hosts have room. With more workers than hosts, some workers share a host. |
| `Required` | Two workers of the cluster never run on one host. A worker without a free host stays `Pending`. |

Use `Required` for a cluster that must survive the loss of a host, and keep the count of workers at or below the count of hosts that run VMs.
With `Required` and as many workers as hosts, a drain cannot live-migrate a worker: no other host is free for it. Keep one host spare, or let the drain restart the worker.

A change of `workerSpread`, and the first reconcile of a cluster from an older release, changes the spec of the worker VMs.
A running worker takes the new placement at its next start; until then its VM can show `RestartRequired`.

With a highly available control plane, use `workerSpread: Required` too, so the loss of a host takes at most one worker.

## Highly available control plane

Set `controlPlane.replicas: 3` for a control plane that survives the loss of a host.
An administrator can set the Setting `clusters.default-control-plane-replicas` to `3`, so every new cluster without the field gets three replicas.
Bedrock writes the value into the spec once, before it makes anything.
A later change of the Setting does not touch a cluster.
A cluster from an older release keeps one replica.
The field is immutable: the storage of the control plane cannot change.
To move a cluster to three replicas, make a new cluster.

```yaml
spec:
  controlPlane:
    replicas: 3
    securityGroups: [k8s]
  workerSpread: Required
```

| | One replica | Three replicas |
|---|---|---|
| Control plane pods | `kmc-<cluster>-0` | `kmc-<cluster>-0`, `-1`, `-2` |
| Storage | kine on SQLite, on a volume of 10Gi of the class `block` | etcd: the StatefulSet `kmc-<cluster>-etcd` with three members and a volume of 5Gi of the class `block` each |
| Control plane volume | `kmc-<cluster>-kmc-<cluster>-0` | None. The state is in etcd, so a pod moves to another host without a volume. |
| API address | The address of the pod on the Subnet | A Fabric `Vip` in the load balancer plane of the Network |
| Spread | None | No two control plane pods and no two etcd members on one host (`kubernetes.io/hostname`, `maxSkew: 1`, `DoNotSchedule`) |
| Disruption budget | None | `kmc-<cluster>` and `kmc-<cluster>-etcd`, each with `minAvailable: 2` |

A cluster with three replicas needs:

- 3 hosts with the role `workload`. With fewer, the cluster shows `NotEnoughHosts` and Bedrock makes nothing.
- The Setting `network.tenant-management.enabled`. The control plane pods reach etcd and the cluster DNS on eth0. Without it, the cluster shows `TenantManagementRequired`.

Bedrock checks both before it makes the API address. A cluster that has its API address keeps running when a host goes.

### API address

Bedrock picks three addresses on the Subnet, one for each control plane pod, the same way as for one pod (from offset 10, skipping every taken address).
It writes them to `status.controlPlane.podAddresses`.
The pods get them through the Fabric `ip_pool` of the StatefulSet.
Then Bedrock makes a Fabric `Vip` named `<namespace>-kmc-<cluster>-vip` in the load balancer plane of the Network (`network.load-balancer.cidr`), and one `SwitchLBRule` for each of the ports 6443, 8132 and 9443.
The endpoints of the rules are the three pod addresses.
Fabric checks each endpoint, but it runs the check on the host of the pod, so the check of a pod on a lost host never fails.
Bedrock therefore keeps only the addresses of the ready pods in the rules: the pod of a lost host leaves the rotation when Kubernetes marks it not ready.
Until any pod is ready, the rules keep all three addresses.
Bedrock waits for Fabric to give the `Vip` an address, and shows `APIAddressPending` meanwhile.
It writes the address to `status.controlPlane.address` before it makes the control plane.
The address is the `externalAddress` of the k0smotron `Cluster`, a name in the certificate of the API server, the server of the kubeconfig and of every join token.
k0s publishes it as the endpoint of the `kubernetes` Service of the child cluster.
The workers reach the load balancer plane through the router of the VPC, like an internal `LoadBalancer`.
The security groups of the control plane apply to the traffic through the `Vip`, so keep the ports of [Security groups](#security-groups) open.

The etcd pods have eth0 on `tenant-managed` and net1 on the Subnet, like the control plane pods, and the same RuntimeClass.
Fabric picks their address on the Subnet.
The ports of etcd (2379 and 2380) are not in the security groups, so the workers cannot reach etcd.

### Certificates

The etcd certificates of k0smotron and the k0s certificates in the control plane pods last one year.
60 days before they expire, Bedrock has k0smotron sign the etcd Secrets again and replaces the etcd pods, then the control plane pods, one at a time, while two of three are ready.
Each pod restarts once. To make k0smotron sign, Bedrock annotates the etcd StatefulSet, not the k0smotron `Cluster`: k0smotron copies the annotations of its `Cluster` into the pod template of the control plane, so a change there rolls the control plane.
A cluster with one replica only gets its control plane pod replaced: its API is away for about a minute.
The condition `CertificatesRenewing` shows a renewal that runs or waits.
An administrator turns it off with the Setting `clusters.certificate-auto-renew`.
See [Child clusters](runbooks/renew-certificates.md#child-clusters).

### Loss of a host

When a host goes, one control plane pod and at most one etcd member go with it.
The other two control plane pods serve the API through the same address, and etcd keeps its quorum.
`status.controlPlane.ready` stays `true` while at least 2 control plane pods and 2 etcd members are ready; `status.controlPlane.readyReplicas` shows how many control plane pods are ready.
The pods of a lost host stay until the host is fenced or comes back, because they belong to StatefulSets.
A replacement pod waits for a free host: the spread never puts two control plane pods or two etcd members on one host.
The disruption budgets stop a drain of another host meanwhile.

## Versions

| Setting | Default | Meaning |
|---|---|---|
| `clusters.enabled` | `false` | First state of the `Addon` object `clusters`. |
| `clusters.versions` | `v1.36.8+k0s.0` | The allowed k0s versions. The value `any` allows every version that matches `v<major>.<minor>.<patch>+k0s.<n>`. |
| `clusters.default-control-plane-replicas` | `1` | The replicas of a new cluster without `controlPlane.replicas`: `1` or `3`. Set `3` on a production site with at least 3 workload hosts and tenant management networking. |

The offline bundle holds the k0s image of the default version only, and the etcd image `quay.io/k0sproject/etcd:v3.7.1` of a highly available control plane.
Other versions need the registry mirror.
Bedrock has no upgrade of a running cluster.

## Suspend

`spec.suspended: true` stops every worker VM.
The control plane keeps running.
The phase is `Suspended` when every worker is stopped.
Set `suspended` to `false` to start the workers again.

## Kubeconfig

k0smotron makes the Secret `<cluster>-kubeconfig` in the project namespace.
The key is `value`.
The field `status.kubeconfigSecret` names it.
A project viewer cannot read Secrets.
An editor and an owner can.

```
kubectl -n acme-web get secret prod-kubeconfig -o jsonpath='{.data.value}' | base64 -d > prod.kubeconfig
```

The server of the kubeconfig is `https://<control plane address>:6443`: the address of the pod with one replica, the API address with three.
The address is inside the VPC, and the cluster has no public API address.
To reach the API from the internet, make a bastion VM on the same Subnet and give it an ElasticIP.
Run `kubectl` on the bastion, or forward the port with SSH.

## Delete

A delete goes in this order.
Each step shows the phase `Deleting` and the step in the message of `Ready`.

1. Bedrock deletes the worker VMs and waits until they are gone.
2. Bedrock deletes the k0smotron `Cluster` and waits until the StatefulSet and the volume claim are gone. With three replicas, it also waits until the etcd StatefulSet and the claims of its members are gone.
3. With three replicas, Bedrock deletes the Fabric `Vip` and the `SwitchLBRule` objects of the API address.
4. Bedrock deletes the token requests and the join Secrets. The control plane is gone, so Bedrock removes the finalizer of each token request.
5. Bedrock releases the finalizer `bedrock.cloudyfolks.io/kubernetescluster`.

A worker VM that does not stop blocks step 2.
Bedrock cannot see the nodes of the child cluster, because the platform has no route into a tenant VPC.
After you remove a worker, delete its stale Node with `kubectl delete node <cluster>-<worker>` in the child cluster.

## Quota and roles

The quota key `kubernetesClusters` of a project sets the count `count/kubernetesclusters.compute.cloudyfolks.io`.
The worker VMs count as VMs in the quota `vms`.
The control plane pods count their requests as pods, and their volumes count in `requests.storage`:

| Replicas | Pods | CPU | Memory | Storage |
|---|---|---|---|---|
| 1 | 1 control plane pod (500m, 1Gi) | 500m | 1Gi | 10Gi |
| 3 | 3 control plane pods (500m, 1Gi each) and 3 etcd pods (250m, 512Mi each) | 2250m | 4.5Gi | 15Gi |

The init containers of k0smotron set no requests. A project with a CPU or memory quota and no `LimitRange` can refuse them.

| Role | Access |
|---|---|
| viewer | Read a cluster. |
| editor | Create, change and delete a cluster. |
| owner | All editor rights, and delete many clusters at once. |

## Status

| Field | Meaning |
|---|---|
| `status.phase` | `Pending`, `Provisioning`, `Ready`, `Suspended`, `Failed` or `Deleting`. |
| `status.controlPlane.address` | The address of the control plane pod, or the API address with three replicas. |
| `status.controlPlane.podAddresses` | The addresses of the three control plane pods on the Subnet. Empty with one replica. |
| `status.controlPlane.ready` | `true` when a quorum of the control plane pods (1 of 1, 2 of 3) and of the etcd members is Ready and the kubeconfig exists. |
| `status.controlPlane.readyReplicas` | The count of ready control plane pods. |
| `status.endpoint` | `https://<address>:6443`. |
| `status.kubeconfigSecret` | The Secret with the kubeconfig. |
| `status.workers` | One entry for each worker with the phase of its VM. |
| `status.certificates` | The end dates of the control plane certificates that k0smotron does not renew: the etcd and CA Secrets, and for each control plane pod the start of k0s plus one year. |
| `status.certificateRenewal` | The renewal of these certificates that runs: `phase` (`RenewSecrets`, `RollEtcd`, `RollControlPlane`), `startedAt`, and the pods that the phase replaces. |
| `status.certificatesRenewedAt` | The end of the last renewal. |

The phase of a worker follows the VM only.
Bedrock does not see if the Node joined the child cluster.
When a worker VM does not run, the message of `Ready` names the worker, the phase of the VM and the reason and message of the VM condition `Ready`, for example `0 of 1 workers are running: worker a: VM Starting: NameConflict: ...`.
The message names at most 3 workers.

## Reasons

The condition `Ready` has one of these reasons.

| Reason | Cause | Action |
|---|---|---|
| `NotInProject` | The namespace is not a project namespace. | Make the cluster in a project namespace. |
| `InvalidSpec` | The version or a CIDR has a wrong form, `controlPlane.address` is set with 3 replicas, or a worker name is refused (see the names of the worker objects). | Read the message and fix the field. |
| `AddonDisabled` | The addon `clusters` is off or its kinds are not served. | Ask an administrator to turn the addon on. |
| `SubnetNotFound` | The Subnet does not exist. | Make the Subnet or change `network.subnetRef`. |
| `SubnetNotReady` | The Subnet or its Network is not ready. | Wait, or read the Subnet conditions. |
| `NoExternalPath` | The Network has no external connection. | Set `enableExternal` on the Network. |
| `SecurityGroupNotReady` | A SecurityGroup does not exist or is not ready. | Make the group or wait. |
| `CIDROverlap` | A cluster CIDR overlaps the other CIDR, a Subnet of the Network or a platform range. | Choose other CIDRs. They are immutable, so make a new cluster. |
| `VersionNotAllowed` | The version is not in the Setting `clusters.versions`. | Use an allowed version, or ask an administrator to change the Setting. |
| `RuntimeUnavailable` | Tenant management networking needs the configured control-plane RuntimeClass, and it is absent or disabled. | Install the RuntimeClass selected by `container.runtime-class`. |
| `TenantManagementRequired` | A control plane with 3 replicas needs `network.tenant-management.enabled`. | Ask an administrator to turn it on, or make a cluster with `controlPlane.replicas: 1`. |
| `NotEnoughHosts` | A control plane with 3 replicas needs 3 hosts with the role `workload`. | Add hosts, or make a cluster with `controlPlane.replicas: 1`. |
| `APIAddressPending` | The load balancer plane of the Network does not exist yet, or Fabric has not given the API `Vip` an address. | Wait. Check the Fabric `Vip` `<namespace>-kmc-<cluster>-vip`. |
| `AddressOutsideSubnet` | `controlPlane.address` is not inside the Subnet. | Use an address of the Subnet. |
| `AddressReserved` | `controlPlane.address` is the gateway, the network or broadcast address, or an excluded address. | Use another address. |
| `AddressInUse` | Another pod or cluster holds `controlPlane.address`. | Use another address or leave the field empty. |
| `AddressExhausted` | The Subnet has no free address for the control plane. | Free an address or use a bigger Subnet. |
| `ExcludeIPsInvalid` | An `excludeIPs` entry of the Subnet is wrong. | Fix the Subnet. |
| `ApplyFailed` | The API server refused an object of the cluster. | Read the operator log and fix the spec. |
| `QuotaExceeded` | The storage quota of the project has no room for the claims of a new control plane, 10Gi of the volume type `block`, or 15Gi with 3 replicas. The message names the limit. No control plane exists yet. | Delete disks or ask for a larger quota: the cluster continues by itself. See [Volume type limits](tenancy.md#volume-type-limits). |
| `NameConflict` | An object with the name of a cluster object exists and the cluster does not own it. | Rename the object or the cluster. |
| `ControlPlaneNotReady` | The control plane pod is not ready, or the kubeconfig does not exist. With three replicas: fewer than 2 control plane pods or 2 etcd members are ready. | Wait. Check the pods `kmc-<cluster>-<n>` and `kmc-<cluster>-etcd-<n>` and the security groups. |
| `WorkersNotReady` | A worker has no VM yet or its VM does not run. The message names the reason of the VM. | Wait. Check the VM named in the message. |
| `WorkerFailed` | A worker VM has the phase `Failed`. | Check the VM and recreate the worker. |
| `WorkerCleanupPending` | The token request of a removed worker has been deleting for more than 5 minutes. | Check that the k0smotron operator runs. |
| `Suspending` | The workers are still stopping. | Wait. |
| `Suspended` | Every worker is stopped. | Set `suspended` to `false` to start them. |
| `ProjectSuspended` | The project is [suspended](tenancy.md#suspend-a-tenant-or-a-project). The workers stop and the control plane runs. | Ask an administrator. |
| `Ready` | The control plane is ready and every worker VM runs. | None. |
| `Deleting` | Bedrock deletes the cluster. The message names the step. | Wait. |
