# Tenancy

## Tenants and projects

A Tenant is a customer of the cluster.
A Tenant owns one virtual network and many projects.
A Project is one workspace of a tenant.
Each project has its own namespace.
A cluster administrator creates Tenants.
A tenant owner creates Projects for the own tenant.

## Create a tenant

Apply a Tenant object.

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: Tenant
metadata:
  name: acme
spec:
  displayName: Acme
  owners:
    - kind: User
      name: alice
    - kind: Group
      name: ops
  quota:
    cpu: "8"
    memory: 16Gi
    storage: 200Gi
    elasticIPs: 2
    projects: 2
  network:
    vpcCIDR: 10.100.0.0/16
```

The tenant name uses only lowercase letters and digits.
The name has at most 30 characters.
The name has no hyphen.

Check the result.

```
kubectl get tenant acme
```

The operator creates these objects for the tenant:

- A Network with the name of the tenant.
- A ClusterRole `tenant:acme:owner`.
- A ClusterRoleBinding `tenant:acme:owner`.

The field `status.vpc` shows the name of the virtual network.
The controller follows changes of the Setting `network.provider-networks`. If the Setting cannot be read, the condition `ProviderNetworksKnown` is false with the reason `SettingInvalid`, and the old list stays.
The field `status.providerNetworks` lists the names of the provider networks that the Networks of the tenant can use.
The optional field `spec.network.vrfId` sets the VRF id of the default Network. Only an administrator can set it, and only when the Tenant is created.
The field `status.usage` shows the measured use of the tenant.

## Owners and members

An owner or member refers to a `User` or a `Group`.
The operator adds the prefix `bedrock:` to each name.
The ref `User alice` becomes the Kubernetes user `bedrock:alice`.
The ref `Group ops` becomes the Kubernetes group `bedrock:ops`.
The prefix stops a name such as `system:masters` from binding a built-in group.
A user name does not start with `token:`, and a group name does not start with `scope:`.
These names belong to [API tokens with grants](authn.md#tokens-with-grants) and to [scope groups](#scope-groups).

A project has three built-in roles. A member can also have a [custom role](#custom-roles).

| Role | Can do |
|---|---|
| viewer | Read project objects (also KubernetesClusters), pods, logs, services and events. Read the logs of containers. Cannot read Secrets. |
| editor | All viewer rights. Create and change project objects (also KubernetesClusters), pods, Deployments and Secrets. Run `exec`. Start, stop, restart and snapshot VMs. Open VM consoles. Upload images. Run `exec` in a Container and restart it. |
| owner | All editor rights. Delete many objects at once, also KubernetesClusters. Write NetworkPolicies. |

No project role can migrate a VM.
Only a cluster administrator can migrate a VM.

Owners also write the [service accounts](#service-accounts) of the project; editors and viewers read them.
Every member also reads the resource quotas of the project, through the ClusterRole `bedrock-project-member`. A member with a custom role sees the project this way.

The owners of a tenant are owners of every project of the tenant.
The operator creates the RoleBindings only after the project quota is enforced.
When a project that is in use gets a new limit, its members keep their access, and changes of the members apply at once.
Without the quota component, the project has no member access.
If the quota object or its CRD disappears later, the operator removes the RoleBindings.
It creates them again when the quota is back.

## Custom roles

A Role of `iam.cloudyfolks.io` is a set of rights that members of a project can have.
It is cluster scoped. Its short name is `prole`.

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: Role
metadata:
  name: acme-vm-operator
spec:
  tenantRef: acme
  description: Starts and stops VMs.
  rules:
    - apiGroups: [compute.cloudyfolks.io]
      resources: [virtualmachines]
      verbs: [get, list, watch]
    - apiGroups: [compute.cloudyfolks.io]
      resources: [virtualmachines/start, virtualmachines/stop]
      verbs: [update]
```

Give a member the role by its name.

```yaml
  members:
    - ref: {kind: User, name: erin}
      role: acme-vm-operator
```

A role with `tenantRef` is for the projects of that tenant. Its name starts with the tenant name and a hyphen. A tenant owner creates, changes and deletes the roles of the tenant.
A role without `tenantRef` is for every tenant. Only a user who has the right `escalate` on `clusterroles`, such as a cluster administrator, writes it. Every tenant owner can read it.
The name is a DNS label and is not `owner`, `editor`, `viewer` or `member`. The field `tenantRef` cannot change.

The editor role is the limit. A role grants only rights that the ClusterRole `bedrock-project-editor` has. A wildcard is not such a right. For example, a role can grant `fileshares` and `virtualmachines/portforward`, and cannot grant the migration of a VM.
A right that a later version adds to the editor role is also open to custom roles.

For a role within the limit, the operator creates the ClusterRole `bedrock:role:<name>`.
For any other role there is no ClusterRole, and the condition `Ready` is False with the reason `RuleNotAllowed`. The message names rights that the editor role does not have.
A rule has at most 16 apiGroups, 64 resources, 16 verbs and 64 resourceNames.
The rules of a role name at most 4096 combinations of apiGroup, resource, verb and resourceName. A role above this has the reason `RuleNotAllowed` too.
The operator checks every role again when the editor role changes.

Kubernetes RBAC has a kind `Role` too, and the name `roles` in `kubectl` means that kind. Only a cluster administrator lists the custom roles, with `kubectl get prole`. A tenant owner reads one role by its name, with `kubectl get prole <name>`. See [Names in kubectl](proxy.md#names-in-kubectl).

A role can give more than it names. A member who can create Pods or Deployments, or another object that starts a pod, can mount every Secret of the project in that pod, with or without the right to read Secrets.

For rights above the editor role, a cluster administrator writes a ClusterRole and binds it with a RoleBinding in the namespace of the project. This is not a custom role.

## Scope groups

Each role in a project also binds a group:

```
bedrock:scope:<namespace>:<role>
```

The role is `owner`, `editor`, `viewer` or the name of a custom role. An identity in this group has that role in that project and no other. Its token names the group without the prefix `bedrock:`, for example `scope:acme-web:viewer`.

Only a [service account](#service-accounts) is in such a group. Bedrock drops a group of a user or of an identity provider when its name starts with `scope:`.

## Service accounts

A [service account](authn.md#service-accounts) is an identity for automation. In a project it has one role, `owner`, `editor`, `viewer` or a custom role, and it is in the scope group of that role. It is not a member of the project, so it is not in `spec.members`.

```sh
kubectl -n acme-web get bsa
```

Deleting the project deletes its namespace and the accounts in it.

## Suspend a tenant or a project

A suspended project takes no new request of its users, and its workloads stop. No data is deleted.

```sh
kubectl patch project.iam.cloudyfolks.io web --type=merge -p '{"spec":{"suspended":true}}'
kubectl patch tenant.iam.cloudyfolks.io acme --type=merge -p '{"spec":{"suspended":true}}'
```

A project is suspended when its own field or the field of its tenant is true. The operator sets the label `bedrock.cloudyfolks.io/suspended: "true"` on the namespace of the project. Set the field to false to resume. The operator removes the label, and every user has the same rights as before.

Setting or lifting the suspension of a Tenant or a Project needs the verb `suspend` on `projects.iam.cloudyfolks.io`. So does a change or a delete of a suspended Tenant or Project, also of a Project that only its tenant suspends. A cluster administrator has this verb. A tenant owner does not. Only a cluster administrator writes Tenants.

In a suspended project:

- Users read objects and logs, and list VM snapshots.
- The API server refuses every other request in the namespace: create, update, delete, `exec`, `attach`, `port-forward` and `proxy`. This holds for members, tenant owners, custom roles, service accounts and API tokens. The role bindings do not change.
- The proxy refuses the other [subresources](proxy.md#subresources), and ends open consoles, port forwards and `exec` sessions.
- The [registry](registry.md#suspended-projects) takes no robot login and no push. Its retention rules remove nothing.
- A service account still gets a token. It can only read.

A user who has the verb `suspend` is not refused. A request on behalf of a customer, with the impersonation extra `iam.cloudyfolks.io/on-behalf-of`, is refused even when the user has the verb. Such a request also creates, changes and deletes no Project, Network or custom role of a suspended tenant.

The owners of a suspended tenant keep only the right to read it, its Projects, its Networks and its custom roles.

Identities whose name does not start with `bedrock:` are not refused. So the controllers of Bedrock, the garbage collector and namespace deletion work as before. A service account of Kubernetes in the namespace, such as one that a workload uses, is not refused either.

### What stops

The controllers read the label of the namespace. They do not write the spec of an object, so a resume brings back what ran before. A change that an administrator makes to a spec during the suspension stays, and takes effect on the resume.

A resume starts a VM, a Container or a [Database](database.md#stop-a-database) that the suspension stopped, also one with a condition such as `InvalidSpec` or a missing SSH key. A VM that a restore holds starts when the restore releases it. A VM, a Container, a Build or a Database that waits for its deletion because of a finalizer is stopped too, and the keys of such a BucketUser are blocked.

| In the project | While suspended |
|---|---|
| VirtualMachine | The guest is shut down, and forced off after its grace period. `spec.running` stays. The stop also covers a VM with a condition such as `InvalidSpec`, and a VM that a restore holds. |
| Container | The Deployment has no replica and the autoscaler is gone. Exec and restart have no pod to reach. |
| KubernetesCluster | The worker VMs stop. The control plane runs. |
| Build | A running Build fails and its Job is deleted. A new Build fails. A BuildConfig starts no Build by itself. |
| BucketUser | The keys are blocked. |
| Database | The gate and the proxy have no pod, and no backup starts. The engine stops, a MySQL engine only when that is [safe](database.md#stop-a-database). `spec.suspended` stays. |
| Deployment without an owner | No replica. The annotation `bedrock.cloudyfolks.io/suspended-replicas` keeps the count. |
| ReplicaSet or KubeVirt VirtualMachine without an owner | The same. A delete with the orphan policy leaves such objects. |
| Pod without an owner | Deleted. It does not come back. |

The `Ready` condition of a VirtualMachine, a Container, a KubernetesCluster, a Build, a BucketUser and a Database gives the reason `ProjectSuspended`. A stop that fails is tried again and shown on the object. For a bare workload it is the message of the condition `Suspended` of the Project.

A user may not set or change the owner references of a pod or a deployment in a project, so a bare one cannot be hidden from the stop.

A start, restart or migration of a VM does not run while the VM is stopped. A start of an administrator sets `spec.running`, and takes effect on the resume.

### What keeps running

- Elastic IPs keep their addresses. Load balancers, gateways, DNS zones and networks stay.
- Volumes, file shares, snapshots, images, buckets and backups stay. A file share has no access of its own: VMs and containers mount it, and they are stopped.
- Backup schedules and [image refresh schedules](images.md) keep running. The backup schedules of databases are the exception.
- A bucket whose policy allows everyone still serves requests without a key.

A workload that pulls from the hosted registry with a [robot secret](registry.md#suspended-projects) of a suspended project cannot pull. A Container pulls at each start of a pod. So a new pod of it, for example after a crash, a node drain or a reboot, does not start until the project is resumed.

The operator applies the label. While it does not run, a new suspension waits and an applied one stays.

## Storage classes

A project uses only the StorageClasses that are open to projects.
A class is open when it has the label `storage.bedrock.cloudyfolks.io/open-to-tenants` with the value `true`.
Every other class is closed, also a class that an administrator adds.

Bedrock labels its own classes when it creates them.

| Class | Open | Reason |
|---|---|---|
| `block` | yes | The default class, and the class of the [volume type](storage.md#volume-types) `block`. |
| `vt-<type>` | yes | The class of another volume type. |
| `filesystem` | no | A project uses shared CephFS storage as a [FileShare](storage.md#file-shares). |
| `vm-state` | no | KubeVirt keeps the state of a VM with a persistent TPM or EFI in it. |
| `block-retain` | no | The image stays in Ceph after the claim is deleted, so it leaves the quota. |
| `bucket` | no | It is not a class for claims. |

Open or close a class with the label.

```
kubectl label storageclass <name> storage.bedrock.cloudyfolks.io/open-to-tenants=true --overwrite
kubectl label storageclass <name> storage.bedrock.cloudyfolks.io/open-to-tenants=false --overwrite
```

Bedrock keeps your value on its own classes.
To close a Bedrock class, set `false`. Bedrock adds a removed label again with its default.

The policy `bedrock-tenant-storage-classes` refuses a closed class in these places of a project:

- `spec.type` of a Volume and `spec.rootDisk.type` of a VirtualMachine. The type stands for the class `block` or `vt-<type>`.
- A generic ephemeral volume of a Pod or of a pod template.
- A PersistentVolumeClaim and a DataVolume, for a user who has the right to create them.

A claim of a project also cannot set `volumeName`, also not the claim of a DataVolume.
The annotation `volume.beta.kubernetes.io/storage-class` on a claim, a claim template or a DataVolume names a class too, and the same rule applies to it.

A request that names no class gets the default class of the cluster.
Keep the default class open.

The policy checks the users with the prefix `bedrock:`.
It does not check the group `bedrock:bedrock-admins` or the platform components.
So databases and Kubernetes clusters keep their class `block` when you close it.

A clone or a restore without a type gets the type of its source, also when that type is closed now.

A class that you close does not break an object that exists.
You can still change the object, and a restore creates it again.
Only a new use of the class is refused.

The operator writes the names of the open classes to the ConfigMap `bedrock-system/tenant-storage-rules`, the parameter of the policy.
While the ConfigMap is missing, the policy refuses the requests of project users to these kinds.

## Services in a project

Editors and owners can create and edit ordinary Kubernetes Services. A Service of type `LoadBalancer` can use the cluster's default Fabric address pool.

Fabric owns the Service names that start with `slr-` and `rlr-`. Only trusted controllers and cluster administrators can change generated frontend Services or set Fabric VPC, switch, VIP, health check, and address pool annotations. A tenant can change an ordinary Service while keeping the VPC annotation that Fabric sets.

Before an upgrade, check for existing Services that use a reserved name or these annotations. Confirm the owner and the purpose of each Service. Use a Bedrock LoadBalancer or a Service that an administrator configures when the workload needs a fixed address or an explicit pool. Verify that the upgrade preserves those addresses and connections.

## Create a project

Create a Project object as a tenant owner.

```yaml
apiVersion: iam.cloudyfolks.io/v1alpha1
kind: Project
metadata:
  name: web
spec:
  tenantRef: acme
  members:
    - ref: {kind: User, name: bob}
      role: editor
    - ref: {kind: User, name: carol}
      role: viewer
  quota:
    cpu: "4"
    memory: 8Gi
    storage: 100Gi
    vms: 5
```

A Project is cluster scoped.
The project name is unique in the whole cluster.
The namespace of the project is `<tenant>-<project>`.
In the example the namespace is `acme-web`.

The operator creates these objects:

- The Namespace.
- A Subnet `default`.
- An ApplicationAwareResourceQuota `project-quota`.
- A RoleBinding for each built-in role and for each custom role that the tenant may use, and one for `bedrock-project-member`.
- A NetworkPolicy `default`.

If the tenant limits `cpu`, `memory`, `storage`, `fileStorage` or `registryStorage`, the project must set that resource.
A project that leaves it out gets no namespace.
The condition `Admitted` then shows the reason `QuotaRequired`.

The operator never takes a namespace that it did not create.
If the namespace exists, the condition `NamespaceReady` shows the reason `NamespaceConflict`.
Rename the project to fix this.

## Quota

The quota of a project becomes one ApplicationAwareResourceQuota.

| Project field | Quota key |
|---|---|
| cpu | requests.cpu |
| memory | requests.memory |
| storage | requests.storage |
| fileStorage | filesystem.storageclass.storage.k8s.io/requests.storage |
| storageByType, for each type | `<class>.storageclass.storage.k8s.io/requests.storage`, see [Volume type limits](#volume-type-limits) |
| vms | count/virtualmachines.compute.cloudyfolks.io |
| containers | count/containers.compute.cloudyfolks.io |
| kubernetesClusters | count/kubernetesclusters.compute.cloudyfolks.io |
| registries | count/registries.registry.cloudyfolks.io |

`fileStorage` limits the claims of the class `filesystem`, which are the claims of the [file shares](storage.md#file-shares).
These claims also count in `storage`.
The images of a registry are not claims, so they do not count in `storage`.
`registryStorage` limits them. It is not a key of the quota object: the [registry](registry.md#storage-limits) enforces it at each push.
The state claim of a VM with a persistent TPM or EFI has the class `vm-state`, so it does not count in `fileStorage`.

A VM counts its CPU and memory under the same keys as a Pod.
A Container counts the requests of its pods under the same keys.
The worker VMs of a KubernetesCluster count as VMs, and the control plane pod counts its requests as a pod.
The pods of a Container run in Kata, so the quota also counts the overhead of the RuntimeClass `kata`, which is 512Mi memory and 250m CPU for each pod.

The quota of a tenant has three kinds of ceiling.

- `projects` is the maximum count of projects.
- `cpu`, `memory`, `storage`, `fileStorage`, `registryStorage` and each type of `storageByType` limit the sum of the project quotas.
- `elasticIPs` limits the public addresses. The network controller enforces it. An ElasticIP over the limit reports `QuotaExceeded`. A lowered limit does not remove an ElasticIP that already has an address.

The field `status.usage` shows measured use.
For a project the use comes from the quota object, and `registryStorage` from the status of its Registries.
For a tenant the use is the sum over its projects.

A project in `NamespaceConflict` does not use a project slot.
The operator provisions projects in creation order.
A project over a ceiling gets no namespace.
The operator never removes a project that already exists, when an administrator lowers a ceiling.

The quota system adds a scheduling gate to each Pod of a project.
A Pod with `spec.nodeName` fails in a project namespace.

### Volume type limits

`storageByType` limits the capacity that a project has of each [volume type](storage.md#volume-types).

```yaml
quota:
  storage: 500Gi
  storageByType:
    block: 400Gi
    fast: 100Gi
```

A key is the name of a VolumeType. The class of a type is `block` for the type `block` and `vt-<type>` for every other type.
The name of the class follows from the name of the type, so a limit stays when Bedrock makes the class anew.
A key without a VolumeType is allowed. The limit applies when a type of that name exists.
A deleted type leaves its key. A new type of the same name gets that limit.
A quota names at most 16 types.
A type without a key is limited only by `storage`.

The limit `0` gives the project no new disk of the type. Disks that exist stay.
A limit does not open a [closed class](#storage-classes).
The capacity of a type also counts in `storage`.

A tenant ceiling for a type works like the ceiling of `storage`: every project of the tenant must set a limit for that type.
A project that does not gets the condition `Admitted` or `QuotaReady` with the reason `QuotaRequired`, and its quota object keeps the old limits.
`status.usage.storageByType` shows the use of the types that have a limit.
The [metering series](addons.md#metering) show the bytes of every type.

### What counts

| Claim | Counts against |
|---|---|
| A Volume, also a restore of a snapshot and a clone | its type |
| The root disk of a VM, also of a worker of a KubernetesCluster | its type |
| A CD-ROM drive of a VM | `block`, the default class |
| The import of an Image of the project, until the golden copy exists | `block` |
| A temporary claim of CDI | the type of the disk that CDI fills |
| The claims of the control plane of a KubernetesCluster | `block` |
| A claim that a user makes with `kubectl` | the type of its class; a class of no type counts in `storage` only |
| A claim that a restore of a backup makes | the type of its class |
| A FileShare | `fileStorage` and `storage`, no type |
| The state claim of a VM with a persistent TPM or EFI | `storage`, no type |
| A Database | nothing: its claims are in a namespace of the platform |
| A Container, a build, a Registry, a VolumeSnapshot, a ClusterImage | nothing: they make no claim in the project. The images of a Registry count in `registryStorage` |

CDI fills a disk from a source through a temporary claim of the same size, and it can do the same for a blank disk.
While it does, the disk takes twice its size of the quota.
Leave room for that: a type limit of 10Gi can be too small for a disk of 10Gi.

A refused claim shows the reason `QuotaExceeded` on the Volume, the VirtualMachine or the Image, with a message such as:

```
the quota of the project for the volume type "fast" is too small: 10Gi more are requested and 5Gi of 12Gi are used
```

A KubernetesCluster shows it before it makes its control plane.
Once the control plane exists, a claim that k0smotron cannot make shows only in the events of its StatefulSet.

## Network

Each tenant has one Network with the name of the tenant.
The Network holds the field `vpcCIDR` of the tenant as the only entry of `spec.cidrs`.
A new default Network has `enableExternal: true`, so it is routed.
The operator does not change `enableExternal` of a default Network that already exists.
The Network defaults to `spec.internetAccess: Shared`. Tenants can set it to `Private` to opt out of shared egress.
See [Internet access of a Network](network.md#internet-access-of-a-network) for the active mode and the effect of an InternetGateway.
A Network from an older release has `spec.cidr` with the same range.
The operator keeps `spec.cidr` on that Network and does not change it.
When an administrator moves the Network to `spec.cidrs`, the operator keeps the ranges of the administrator.
The move needs a merge patch that sets `cidrs` and `cidr: null`, as docs/network.md shows.
The prefix of `vpcCIDR` is at most 24.
Only IPv4 is possible.

Each project gets a Subnet `default`.
The Subnet is the first free /24 block of the Network.
A Subnet of another size counts as used for each /24 block that it touches.
The field `status.subnet` of the project shows the block.
When no block is free, the condition `SubnetReady` shows the reason `CIDRExhausted`.

## Default network policy

The NetworkPolicy `default` selects all Pods except the KubeVirt launcher Pods.
It allows ingress from all namespaces of the same tenant.
It does not limit egress.
Traffic from outside the tenant stays blocked, with two exceptions for CDI:
the upload proxy, and the pod that copies a cluster image into an encrypted disk.
A project owner adds more NetworkPolicy objects to open more traffic.
VM interfaces use security groups, not this policy.

## Pod restrictions

A project user with the prefix `bedrock:` cannot create a Pod, or an object with a pod template, with these fields:

- `hostNetwork`, `hostPID` or `hostIPC`.
- A volume of another type than `configMap`, `secret`, `emptyDir`, `persistentVolumeClaim`, `ephemeral`, `projected` and `downwardAPI`. So `hostPath`, `nfs`, `iscsi`, `csi` and `image` volumes are refused.
- A privileged container or init container.
- Added capabilities other than `NET_BIND_SERVICE`.
- A `procMount` other than `Default`.
- Ephemeral containers with added capabilities or privileges.
- A `hostPort`.
- `spec.nodeName`.
- A generic ephemeral volume of a closed StorageClass. See [Storage classes](#storage-classes).

A project user also must set `runtimeClassName` to the RuntimeClass of the Setting `container.runtime-class`, `kata` by default.
With the value `none`, any RuntimeClass or none is allowed.
The operator copies the setting to the ConfigMap `bedrock-system/tenant-runtime-rules`, the parameter of the policies `bedrock-tenant-pod-runtime`, `bedrock-tenant-deployment-runtime` and `bedrock-tenant-cronjob-runtime`.
Until that ConfigMap exists, these policies do not check the RuntimeClass.

The rule applies only in namespaces with the label `bedrock.cloudyfolks.io/tenant`.
It covers Pods and the pod templates of Deployments, ReplicaSets, StatefulSets, DaemonSets, Jobs and CronJobs.
A project user also cannot set network selection annotations on a Pod or in a pod template.
Only the platform can.
See `docs/network.md`.
Only the operator can set or change the labels `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project` on a namespace.

## Pod network admission

The setting `tenancy.pod-network-admission` controls the admission of the network shape of a tenant pod.
It is `off` by default.

| Value | Effect |
|---|---|
| `off` | Bedrock removes the bindings. The policies do nothing. |
| `audit` | A pod that breaks a rule is admitted. The API server counts the failure. Audit records are available only when API audit logging is enabled. |
| `deny` | A pod that breaks a rule is rejected. |

The policies are `bedrock-tenant-pod-network`, `bedrock-tenant-pod-network-subnet` and `bedrock-tenant-pod-network-groups`.
The operator makes and removes their bindings from the setting.
A change of the setting acts at once.
Use `audit` first.
Before moving to `deny`, verify representative pod creation, builds, VM hot-plug and database operations. Check their pod templates and the admission metrics. A quiet `TenantPodNetworkAudit` alert alone does not prove that an unused path works.

The policies work only in a namespace that has the label `bedrock.cloudyfolks.io/tenant`.
They check a Pod when it is created, and the subresource `pods/ephemeralcontainers` when it is updated.
They do not check other updates of a Pod, so a label change of a running Pod passes.
The shape rules apply at creation only.

A Pod must have these fields, which `docs/network.md` explains:

- The label `network.cloudyfolks.com/class` with the value `workload` or `managed`.
- The annotation `k8s.v1.cni.cncf.io/networks` with the value `kube-system/vpc`.
- The annotation `fabric.cloudyfolks.io/logical_switch` with the value `tenant-workload` for `workload` and `tenant-managed` for `managed`.
- The annotations `fabric.cloudyfolks.io/port_security` and `vpc.kube-system.fabric.cloudyfolks.io/port_security` with the value `true`.
- The annotation `vpc.kube-system.fabric.cloudyfolks.io/logical_switch` with the name of a Fabric Subnet of the project of the Pod.
- The annotation `vpc.kube-system.fabric.cloudyfolks.io/security_groups` with only Fabric security groups of the project, or empty.

A Pod of the class `workload` must also have `automountServiceAccountToken: false`.
It must not add the capability `NET_BIND_SERVICE`.
The policy `bedrock-tenant-pods` already denies every other added capability, so the two policies never deny the same capability.

Fabric names are hashed, so Bedrock does not check a name prefix.
The two parameter policies read the Fabric `Subnet` and `SecurityGroup` objects.
An object belongs to the project when its annotation `bedrock.cloudyfolks.io/owner-namespace` is the namespace of the Pod.
The default security group `default-<namespace>` belongs to the project through its labels.
The policies check only the objects that exist.
A name that no object has fails later, when the Pod starts.

These identities are exempt: the groups `system:masters` and `system:nodes`, the service accounts of `kubevirt`, `cdi`, `aaq`, `rook-ceph` and `velero`, the other service accounts of `kube-system`, `system:kube-scheduler` and `system:kube-controller-manager`.
The workload controllers of `kube-system` (ReplicaSet, StatefulSet, DaemonSet and Job) and the service accounts of `bedrock-system` are not exempt.
They create the Pods of the pod builders, and the policy must check those Pods.

The alerts `TenantPodNetworkAudit`, `TenantPodNetworkDenied` and `TenantPodNetworkError` use the metric `apiserver_validating_admission_policy_check_total`.
Turn the setting on only after `network.tenant-management.enabled` is `true` and a pod builder makes the new shape.
Before that, every tenant Pod breaks the rules.

## Deletion

Delete a Project to remove its namespace and all objects in it.
Delete a Tenant to remove its Projects, its Network, its custom roles and its owner role.
The Tenant has a finalizer.
The operator first deletes the Projects and waits until they and their namespaces are gone.
Then it deletes the Networks and waits until they are gone.
Then it deletes the owner role, and after it the custom roles of the tenant. When no custom role of the tenant remains, it releases the finalizer.
While it waits, the Tenant condition `Ready` is False with the reason `WaitingForProjects`, `WaitingForNamespaces`, `WaitingForNetwork` or `WaitingForRoles`.
The message gives the count of objects that remain.

## Conditions

The Tenant has these conditions.

| Condition | Reason | Action |
|---|---|---|
| NetworkReady | WaitingForNetwork | Wait for the network controller. |
| NetworkReady | ApplyFailed | Read the message and fix the cause. |
| OwnersBound | ApplyFailed | Read the message and fix the cause. |
| WithinQuota | ProjectsOverQuota | Raise `quota.projects` or delete projects. |
| WithinQuota | AllocationOverQuota | Raise the ceiling or lower a project quota. |
| Ready | Ready | None. |
| Suspended | TenantSuspended | The tenant is [suspended](#suspend-a-tenant-or-a-project). |
| Suspended | NotSuspended | None. |

The Project has these conditions.

| Condition | Reason | Action |
|---|---|---|
| Admitted | TenantNotFound | Create the tenant. |
| Admitted | ProjectQuotaExceeded | Raise `quota.projects` of the tenant. |
| Admitted | TenantQuotaExceeded | Lower a project quota or raise the tenant ceiling. |
| Admitted | QuotaRequired | Set the resource that the tenant limits in the project quota. |
| NamespaceReady | NamespaceConflict | Rename the project. |
| NamespaceReady | NamespaceTerminating | Wait until the old namespace is gone. |
| NamespaceReady | ApplyFailed | Read the message and fix the cause. |
| SubnetReady | WaitingForSubnet | Wait for the network controller. |
| SubnetReady | CIDRExhausted | Use a larger `vpcCIDR` for new tenants. |
| QuotaReady | QuotaUnavailable | Check that the quota component runs. |
| AccessReady | QuotaUnavailable | Wait until the project quota is enforced. A new project gives its members no access before that, and no quota is enforced before the [addon `kubevirt`](addons.md#kubevirt) is installed. |
| QuotaReady | TenantQuotaExceeded | Lower the project quota or raise the tenant ceiling. |
| AccessReady | ApplyFailed | Read the message and fix the cause. |
| AccessReady | RoleNotFound | A member names a role that does not exist, is not Ready or belongs to another tenant. That member gets no access from it. Fix the role or the member. |
| Ready | Ready | None. |
| Suspended | ProjectSuspended | The project is [suspended](#suspend-a-tenant-or-a-project). |
| Suspended | TenantSuspended | Its tenant is suspended. |
| Suspended | NotSuspended | None. |

A Role has these conditions.

| Condition | Reason | Action |
|---|---|---|
| Ready | Applied | None. |
| Ready | RuleNotAllowed | Remove the rights that the message names, or make the lists of the rules shorter. |
| Ready | ApplyFailed | Read the message and fix the cause. |

The conditions `Progressing` and `Degraded` show a wait or a fault.

## Limits

- An owner cannot list all projects. Use the panel to list them.
- An owner creates a project with `kubectl create`. The command `kubectl apply` reads the object first, and the owner role reads only existing projects.
- Project names are unique in the cluster.
- A network of a tenant is named like the tenant or starts with the tenant name and a hyphen.
- The quota component must run in the cluster.
- Only IPv4 is possible.
- The prefix of `vpcCIDR` is at most 24.
