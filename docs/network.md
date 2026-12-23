# Network

This document describes the network area of Bedrock.
The network area turns Bedrock network objects into Fabric objects.
Fabric is the network layer of the cluster.
Tenants never touch Fabric objects.

## What the network area does

A project member creates a `Subnet`, an `ElasticIP`, a `LoadBalancer`, an `InternetGateway`, a `DNSZone` or a `SecurityGroup`.
The operator creates the Fabric objects that make them work.
The operator also creates the Fabric underlay from Settings.
The underlay is the `ProviderNetwork`, the `Vlan`, the external `Subnet` and the `BgpConf`.

Every Bedrock object of this area has a `Ready` condition.
A `Network` in external mode also has an `ExternalReady` condition.
A provisioned Network or Subnet that breaks a range Setting also has a `RangePolicy` condition.
Read the reason of the condition to find the problem.
The section "How to read conditions" lists every reason.

## Cluster networks

The cluster has three networks of its own.
They are chosen once, at install, in `spec.network.fabric` of the `bedrock init` config.

| Network | Init config field | Default | Use |
|---|---|---|---|
| Pod | `podCIDR` | `10.16.0.0/16` | The Fabric Subnet `ovn-default`. Its gateway is the first host address. |
| Service | `serviceCIDR` | `10.96.0.0/12` | Service addresses. The `kubernetes` Service takes the first address, the cluster DNS the tenth. |
| Join | `joinCIDR` | `100.64.0.0/16` | The Fabric Subnet `join`. Each node gets one address on `ovn0`. A host that calls a Service address reaches the pod from it. A host that calls a pod address directly, such as the service proxy of the API server, reaches it from the InternalIP of its node (see below). |

`bedrock init` writes them into the k0s config, the Fabric values and the `Cluster` (`spec.podCIDR`, `spec.serviceCIDR`, `spec.joinCIDR`).
The operator, the NetworkPolicies of authn, the proxy and the metrics readers, the proxy exceptions of the egress proxy and the platform ranges below read them from the `Cluster`.
The join token carries them, so the preflight of `bedrock join` checks a new host against them.

Fabric routes the pod network over `ovn0` with the InternalIP of the node as the source address, and the cluster router does not translate it.
A pod sees host traffic from its own node through an allow rule of Fabric for that node, whatever the NetworkPolicies say.
Host traffic from another node arrives with the InternalIP of that node, which can be outside both the join network and `spec.managementCIDR` (the kubelet takes the address of the default route).
The policies of authn and the proxy therefore admit the join network and the InternalIP of each node (`/32`), and the operator adds the companion policy `monitoring/bedrock-metrics-readers-hosts` with the node addresses next to `bedrock-metrics-readers`.
The operator updates them when a node joins, leaves or changes its InternalIP.

The `ValidatingAdmissionPolicy` `bedrock-fabric-subnets` keeps the `cidrBlock` of the Fabric Subnets that Bedrock owns: `ovn-default` and `join`, which hold the pod and join networks of the `Cluster`, and every Fabric Subnet with the label `network.bedrock.cloudyfolks.io/managed: "true"` (the Subnets of the Networks, the provider networks and the planes).
An update that changes the `cidrBlock` to another network is refused for every user, also with `--dry-run=server`; a change to the canonical form of the same network passes.
The label `network.bedrock.cloudyfolks.io/managed` cannot be taken off, so a Subnet cannot leave the policy first.
Other updates pass, and the status, which the Fabric controllers write, is not checked.
The Bedrock operator still writes its managed Subnets, but not `ovn-default` and `join`.

The networks cannot change after the install.
The API server refuses a change of the three `Cluster` fields.
A second `bedrock init` with other values stops before it writes anything.
`bedrock init` refuses networks that overlap each other, the management network, a provider network or the address of the host.
The install guide lists the allowed prefix lengths.

## Kinds and Fabric objects

| Bedrock object | Fabric or Kubernetes object | Name |
|---|---|---|
| each interface of the provider networks | `ProviderNetwork` | the name of the `ProviderNetwork` that already exists for the interface, or else the lowest provider network name on the interface |
| each interface and VLAN id of the provider networks | `Vlan` | the name of the `Vlan` that already exists for the pair, or else the lowest provider network name of the pair |
| each provider network | `Subnet` | `provider-<name>` |
| bgp mode | `BgpConf` | `bedrock` |
| `Network` | `Vpc` | the Network name, or `v-<name>` when the name starts with a digit |
| `Network` | `Subnet` for the load balancer plane | `<vpc>-lb` |
| `Network` with the services plane | `OvnEip` | `<vpc>-provider-<pool>` for the router port, and `<vpc>-services-snat` for the identity address |
| `Network` with the services plane | `OvnSnatRule` | `<vpc>-services-snat-0` to `<vpc>-services-snat-2` |
| `NetworkPeering` | `Vpc` | `vpcPeerings` and `staticRoutes` of both Networks |
| `Network` | `Subnet` for the load balancer plane | `<network>-lb` |
| `Subnet` | `Subnet` | a short name made from namespace and name |
| `Subnet` | `NetworkAttachmentDefinition` | the Subnet name, in the project namespace |
| `ElasticIP` | `OvnEip` | a short name made from namespace and name |
| `ElasticIP` with a VM target | `OvnFip` | the same short name |
| `LoadBalancer` listener | `RouterLBRule` | one rule for each listener |
| `InternetGateway` | `OvnSnatRule` | `<network>-igw-<hash>`, one rule for each range of the Network, or one rule for the Subnet |
| `DNSZone` | `DNSZone` | one for each Network of the Subnets that name the zone |
| `SecurityGroup` | `SecurityGroup` | a short name made from namespace and name |
| `LoadBalancer` without an ElasticIP | `Vip` and `SwitchLBRule` | one `Vip` in the load balancer plane, and one rule for each listener |
| `SecurityGroup` | `NetworkPolicy` | `bedrock-sg-<name>` |
| project namespace | `SecurityGroup` | `default-<namespace>` |

Fabric objects have no namespace.
The short name has at most 63 characters.
It ends with 12 hex characters of a hash, so two projects can use the same name.
Every Fabric object has the labels `bedrock.cloudyfolks.io/kind` and `bedrock.cloudyfolks.io/name`.
It also has the label `network.bedrock.cloudyfolks.io/managed` and three owner annotations.
The `NetworkAttachmentDefinition` and the `NetworkPolicy` have no owner reference.
The operator deletes them when the delete of their Subnet or SecurityGroup ends.
So a delete that waits (`InUse`) keeps them, with every propagation policy.
A sweeper deletes Fabric objects, `NetworkAttachmentDefinition`s and `NetworkPolicy`s whose owner is gone.
The sweeper runs every 10 minutes and ignores objects that are younger than one minute.

## How a VM attaches

The compute area builds the VM pod.
It uses the strings in this section.
The function `PodNetworkMetadata` returns the same strings.

For a VM in namespace `N` with network entry `i`, the Subnet is `S` and the provider is `S.N.fabric`.
Follow these rules.

1. Do not use the `pod` network in the VM.
2. Add one `multus` network for each entry.
   The `networkName` is `N/S`.
   Set `multus.default: true` on entry 0.
   Use the `bridge` binding.
3. Do not start the VM before the Subnet has `Ready=True`.
4. Add these annotations to the pod template for each entry.
   The example uses the provider `default.t1-prod.fabric`.
   - `default.t1-prod.fabric.cloudyfolks.io/port_security: "true"`
   - `default.t1-prod.fabric.cloudyfolks.io/security_groups: "<fabric names, sorted, comma separated>"`.
     When the entry names no security group, the value is `default-<namespace>`.
   - `default.t1-prod.fabric.cloudyfolks.io/mac_address: "<mac>"`.
     Add it only when the entry has a MAC address.
   - `default.t1-prod.fabric.cloudyfolks.io/ip_address: "<address>"`.
     Add it only when the entry has a pinned address.
     Fabric writes the address that it allocated into the same key.
   - `default.t1-prod.fabric.cloudyfolks.io/default_route: "false"`.
     Add it for every entry except the first.
5. Add the label `sg.bedrock.cloudyfolks.io/<group>: "true"` for each security group of the VM.
6. When the security groups of a running VM change, patch the same annotations and labels on the running pod.
   Fabric applies the change at once.
   Never patch `ip_address` on a pod that exists. A pinned address applies only when the pod starts.
7. Check a pinned address before the VM starts.
   The address must be inside the Subnet CIDR.
   It must not be the gateway, the network address, the broadcast address or an excluded address.
   No other VM and no other Fabric IP of the Subnet may hold it.
   The VM does not start when a check fails.
   The condition `NetworkReady` names the reason: `AddressOutsideSubnet`, `AddressReserved` or `AddressInUse`.
   The operator checks `AddressInUse` again after 30 seconds.
   An address counts as held by the VM only when Fabric has written `allocated: "true"` for the NIC.
   While a pinned address is not allocated, the operator checks the VM again every 30 seconds.
8. After the pod runs, Fabric writes `ip_address`, `mac_address`, `cidr`, `gateway` and `allocated` on the pod.
   The key prefix is the provider.

Example fragment of the pod template of a VM:

```yaml
metadata:
  annotations:
    default.t1-prod.fabric.cloudyfolks.io/port_security: "true"
    default.t1-prod.fabric.cloudyfolks.io/security_groups: "t1-prod-web-0123456789ab"
  labels:
    sg.bedrock.cloudyfolks.io/web: "true"
```

A VM with no security group uses the group `default-<namespace>`.
`PodNetworkMetadata` puts the group into the `security_groups` annotation of every NIC that names no group.
The pod gets no `sg.bedrock.cloudyfolks.io` label for this group, because it has no Bedrock object.
The network area creates this group for every project namespace.
It allows all egress and denies all ingress.

The operator writes `excludeIPs` of a Subnet in the form that Fabric stores.
It adds the gateway when no entry covers it, writes a range `a..a` as `a`, and sorts the entries as text.
It merges overlapping entries like Fabric, and it keeps adjacent entries apart, so Fabric does not rewrite the list.

DHCP in the guest comes from the Fabric Subnet.
The operator writes the DHCP options `mtu` and `dns_server`.
Fabric sets the `router` option to the gateway of the Subnet.
The `mtu` option and the `mtu` of the Fabric Subnet are `spec.mtu` of the Subnet.
When the Subnet has no `spec.mtu`, they are the Setting `network.mtu`.
When both are empty, the operator writes neither, and Fabric chooses the MTU.
The `dns_server` option is `spec.dnsServers` of the Subnet.
When the Subnet has no `spec.dnsServers`, it is the Setting `network.dns-servers`.
When no DNS server is set, the operator does not write the `dns_server` option.
When the operator writes no option at all, the Fabric Subnet has no `dhcpV4Options`.
Fabric joins the DNS servers with `;`.
`spec.mtu` is from 576 to 9000, and `spec.dnsServers` has at most 4 IPv4 addresses.

A change of `network.mtu` or `network.dns-servers` updates every Subnet that does not set the field.
A new MTU or DNS server list reaches a running guest at its next DHCP lease, which is 3600 seconds long.

A VM does not use the DHCP lease for DNS.
The KubeVirt DHCP server gives the guest the resolv.conf of the launcher pod.
So the operator sets `dnsPolicy: None` and `dnsConfig.nameservers` on the KubeVirt VM.
The nameservers are the DNS servers of the Subnet of the first network of the VM, with the same order of choice as the DHCP option.
When no DNS server is set, the operator does not write `dnsPolicy`, and the guest gets the cluster DNS.
A change of the DNS servers changes the KubeVirt VM, so a running VM shows `RestartRequired` until its next restart.
The pod interface of a VM keeps its MTU until the VM pod is created again, which is a VM restart.
The operator does not restart a VM.
Raise the MTU only with a planned VM restart.

When no MTU is set, Fabric gives the pod interface of the guest the MTU of the node NIC minus 100 (the pod MTU of the node, or `podMTU`).
Fabric (v1.2.9 and later) gives the guest the same value in the DHCP option `mtu` (and in the IPv6 router advertisement): the smallest pod MTU of the nodes, which each Fabric agent writes to the Node annotation `fabric.cloudyfolks.io/pod_mtu`.
Fabric v1.2.7, which earlier Bedrock releases pinned, gave the DHCP MTU 1400 while the interface had the larger pod MTU, so `network.mtu` had to be set to make the two agree; with v1.2.9 they agree without it.
Geneve adds 100 bytes to every packet between nodes.
Keep `network.mtu` and `spec.mtu` at or below the MTU of the node NICs minus 100.
A larger value drops or fragments the packets between nodes.
The operator enforces this rule when it knows the underlay MTU.
The underlay MTU is the MTU of the interface that holds the internal IP address of the node, because Geneve uses this interface.
The interface can be a VLAN interface, such as `bond0.10`, and the operator uses its own MTU.
The operator takes the smallest value of all nodes.
Other NICs do not change the value.
When one node has no Host inventory or no such interface, the underlay MTU is unknown.
When the MTU of a Subnet, from `spec.mtu` or from `network.mtu`, is more than the underlay MTU minus 100, the Subnet is not ready.
Its condition `Ready` is `False` with the reason `MTUExceedsUnderlay`, and the operator writes nothing to Fabric.
For example, 1500 is refused on an underlay of 1500, and 1400 is accepted.
Also, 9000 is refused on an underlay of 9000, and 8900 is accepted.
When the underlay MTU is unknown, the operator accepts every value.
A cluster whose node NICs have an MTU of 1500 must leave `network.mtu` empty, or set 1400 or less.
Set `network.mtu` to 1500 only when the node NICs have an MTU of 1600 or more.

The pod MTU is a separate value.
It is `spec.network.podMTU` of the cluster configuration, from 576 to 9000.
When it is empty, Fabric detects the pod MTU from the node NIC and subtracts 100.
When it is set, the installer adds `--mtu=<value>` to the `cni-server` container of the Fabric agent.
This is the `networking.pods.mtu` key of the Fabric chart.
The release render does not change, so an empty value gives the same manifests as before.
The value is part of the `Cluster` object (`spec.podMTU`).
The operator applies a changed value when it applies its component set: at the install, and when an operator of another release starts.
A running pod keeps its MTU until the pod is created again.
Set `podMTU` to 1500 on a cluster whose guests use `network.mtu` 1500, such as ir-central-1, and use node NICs with an MTU of 1600 or more.

To set the pod MTU on a cluster that runs already, patch the `Cluster` object:

```
kubectl patch cluster.platform.cloudyfolks.io cluster --type merge -p '{"spec":{"podMTU":1500}}'
```

The operator renders the value into the Fabric agent the next time it applies its component set.
To apply it at once, run `bedrock release apply --dir <release dir> --pod-mtu 1500`.
The Fabric agent restarts on each node.
Create the pods again, and restart the VMs, so that they take the new MTU.
The flag accepts 576 to 9000 only.

Only the platform may add, change or remove network selection annotations on a pod.
The annotations are all keys with the prefix `k8s.v1.cni.cncf.io/`, `v1.multus-cni.io/` or `ovn.kubernetes.io/`, and all keys with the text `cloudyfolks.io/`.
The admission policy `bedrock-network-attachments` refuses every other identity in a project namespace.
The allowed identities are the service accounts `kubevirt-controller` (namespace `kubevirt`), `ovn`, `fabric-cni`, `multus`, `replicaset-controller`, `statefulset-controller` and `job-controller` (namespace `kube-system`) and `bedrock-operator` and `bedrock-proxy` (namespace `bedrock-system`).
The proxy makes only the relay pods of port forwards (`docs/compute.md`).
The controllers of Kubernetes create the pods of a workload.
They copy the annotations from the pod template of the workload.

The admission policy `bedrock-network-attachments-workloads` closes this path.
It refuses the same annotations in the pod template of a Deployment, ReplicaSet, StatefulSet, DaemonSet, Job or CronJob in a project namespace.
For a CronJob it reads `spec.jobTemplate.spec.template`.
Only `bedrock-operator` and the Kubernetes controllers `deployment-controller` and `cronjob-controller` can create such a template with the annotations.
The two controllers copy a template that `bedrock-operator` made.
A user cannot attach a pod to a network, directly or through a workload.
Only the platform can.
A workload of a user without these annotations works as before.

## How a container attaches

The container area builds the pod template of a Container.
The function `PodAttachment` returns its annotations and labels.
A Container has one interface, on one Subnet `S` of the namespace `N`.
The pod follows rules 4 to 7 of the section above for this one entry, with these changes.

1. Add the annotation `v1.multus-cni.io/default-network: "N/S"`.
   This is the override of the default network that KubeVirt sets for a VM.
2. Never add `default_route`.
3. A Container with a pinned address has one replica and the strategy `Recreate`.
   The address check ignores the pods of the Container itself.
4. A change of the security groups of a Container changes the pod template, so the pods roll.

The Container kind is in `docs/containers.md`.

## Networks and external access

A `Network` becomes a Fabric `Vpc`.
Set `enableExternal` on the Network to give it an external connection.
The default Network of a new tenant has `enableExternal: true`.
The operator does not change the value of a Network that already exists.
The external connection is a router port on each provider network.
It also adds a default route to the first provider network.

A Network holds one or more IPv4 ranges in `spec.cidrs`.
A Network can have at most 8 ranges.
Each range must be a network address, and the ranges must not overlap each other.
An older Network has `spec.cidr` with one range instead.
The operator reads `cidr` as a list with one entry, and it does not change the object.
Set exactly one of `cidr` and `cidrs`.
To move an older Network to `cidrs`, replace `cidr` with a `cidrs` list that holds the old range, in one update.
Use a merge patch:

```
kubectl patch network <name> --type merge -p '{"spec":{"cidr":null,"cidrs":["<old cidr>","<new range>"]}}'
```

`kubectl apply` cannot do this move.
The tenancy controller owns the field `cidr` of the default Network of a tenant, so an apply from another manager cannot remove it.
Both fields stay set, and the API server refuses the object.
You can add a range to `cidrs`.
You cannot remove a range, and you cannot go back to `cidr`.

Two Settings limit the ranges.
`network.reserved-cidrs` holds the ranges that the platform keeps for its own planes.
No range of a Network and no Subnet can overlap them.
A Network with a range that overlaps a reserved range gets `Ready=False` with the reason `CIDRReserved`, and the operator does not make its Fabric Vpc.
`network.subnet-allowed-ranges` holds the ranges where Subnets can be.
The Subnet reconciler refuses a Subnet outside them with the reason `CIDROutsideAllowedRanges`.
The admission policy does not read Settings, so only the reconciler makes these two checks.

These checks never stop an object that is already provisioned.
A Subnet whose Fabric Subnet exists stays `Ready`, and a Network whose Fabric Vpc exists stays `Ready`.
The object gets the extra condition `RangePolicy=False` with the same reason and message as the refusal.
The condition goes when the ranges and the Settings agree again.
A new Subnet or Network is refused as described above.

Before you upgrade, list the ranges that exist and compare them with the two Settings:

```
kubectl get subnets.network.cloudyfolks.io -A -o custom-columns=NAMESPACE:.metadata.namespace,NAME:.metadata.name,CIDR:.spec.cidr
kubectl get networks -o custom-columns=NAME:.metadata.name,CIDR:.spec.cidr,CIDRS:.spec.cidrs
```

After the upgrade, find the objects that the Settings do not allow with `kubectl get subnets.network.cloudyfolks.io,networks -A -o yaml` and look for the condition `RangePolicy`.
To remove a mismatch, widen a Setting.
For example, set `network.subnet-allowed-ranges` to `0.0.0.0/0`, or set `network.reserved-cidrs` to a range that no Network uses, such as `192.0.2.0/24`.

A Subnet admission policy checks each new Subnet.
The CIDR of a Subnet must be inside one of the ranges of its Network.
The CIDR must not overlap another Subnet of the same Network.
The Subnet must name a Network of its own tenant.
The Subnet reconciler makes the same checks, and it also checks the reserved ranges and the allowed ranges.
When two Subnets overlap, the older Subnet wins.

A VM without an ElasticIP can reach the internet through [shared egress](#internet-access-of-a-network) or an InternetGateway that covers its Subnet.

## Peering and static routes

A `NetworkPeering` joins two Networks.
It is cluster scoped, and only an administrator can create, change or delete it.
`spec.networkRefs` names the two Networks, and it cannot change.
A Network cannot peer with itself, and two peerings cannot join the same two Networks.
If a second peering names the same pair, the older one stays and the other one gets the reason `PeeringExists`.
The ranges of the two Networks must not overlap.
A range of one Network also must not be identical to a range of a Network that the other Network already peers with.
Only a peering that has a connect network counts.
Fabric keeps one route for each CIDR, so an identical range would lose its route.
A nested range is allowed, because the longest prefix wins.
Otherwise a new peering gets the reason `CIDROverlap`, and the operator writes no routes for it.
A peering that already has a connect network stays, and it shows the same text in the condition `RangePolicy`.

Each peering has a connect network, which is a /30.
Set `spec.connectCIDR` to choose it.
Without `spec.connectCIDR`, the operator takes the lowest free /30 from the Setting `network.peering.range`.
The operator writes the connect network to `status.connectCIDR`, and it keeps it.
No two peerings share a connect network.
If an older peering holds the connect network that you chose, the new peering gets the reason `ConnectCIDRInUse`.
The same reason shows when the range has no free /30.
The first address of the connect network belongs to the first Network in `networkRefs`.
The second address belongs to the second Network.

The Network controller is the only writer of a Fabric `Vpc`.
For each Network, it reads every peering that names the Network.
It writes `vpcPeerings` with the connect address of its own side.
It also writes one static route for each range of the other Network.
The route goes to the connect address of the other side.
When you delete a peering, the next reconcile removes the peering and its routes from both Vpcs.
A peering shows `Ready` when both Vpcs list each other.
The condition has the reason `Pending` until Fabric programs both sides.

`spec.staticRoutes` of a Network adds more routes to its Vpc.
Each route has a `cidr` and a `nextHop`.
The `cidr` must be an IPv4 network address, and it cannot be the default route.
Only an administrator can set or change `spec.staticRoutes`.
A route of `spec.staticRoutes` wins over a route that a peering writes for the same `cidr`.

## Services plane

The services plane is a shared provider network that every external Network attaches to.
It gives guests a way to reach the services of the region, for example a resolver or an image cache.
Bedrock does not run these services.
Add them as add-ons.

Three Settings turn it on:

- `network.services.provider-network` names a provider network with the role `services`.
- `network.services.identity-range` is an IPv4 network inside the CIDR of that provider network.
  The usable addresses of the range must be inside one `excludeIPs` entry of the provider network, so Fabric does not give them to router ports.
  If not, the Network gets the reason `ServicesNotConfigured`.
- `network.services.resolver` is the address of the resolver.
  DHCP gives it to guests when `network.dns-servers` is empty.

The first /24 of the services provider network is for the addresses of the services.
Put the resolver there.

Bedrock enables Fabric's `ovn-lb-svc` controller and creates the non-default
`LoadBalancerPool` named `services-plane` on `provider-<services provider name>`.
The pool announces addresses through OVN in L2 mode. The operator enables
external access on Fabric's existing `ovn-cluster` Vpc and adds this subnet to
its `extraExternalSubnets`. Other Vpc settings and external subnets stay unchanged.
Fabric must create the default Vpc and make its services router port Ready
before a Service can claim an address.

A platform Service uses the class `fabric.cloudyfolks.io/loadbalancer`, the
annotation `lb.fabric.cloudyfolks.io/address-pool: services-plane` and, for a
fixed address, the annotation `lb.fabric.cloudyfolks.io/ips`. The pool is not
a default pool, so a label does not select it: without the annotation the
Service gets the event `PoolSelectionFailed` and no address. Bedrock does not change existing
Services or their addresses. The API ingress and database gate Services keep
their kube-vip configuration.

The operator refuses an existing pool that it does not own or whose settings
differ. It never changes a pool's subnet because Fabric would replace its
allocated addresses. Disabling the services setting keeps the pool and default
Vpc attachment. The underlay subnet cannot be pruned while a pool references it.
Before removing or replacing the pool, move or drain its Services, detach the
default Vpc from the old subnet and remove the pool through the cluster's
infrastructure configuration.

This path requires a Fabric release with the claimed-Service controller fix.
Fabric `v1.2.2` can process a claimed Service through both its pool controller
and its legacy Service controller; do not migrate platform Service VIPs with
that version.

For each Network with `enableExternal`, the Network controller does these steps:

1. It adds the provider network to `extraExternalSubnets` of the Vpc, after the other entries.
   An existing Vpc keeps every entry that it has.
2. It writes the router port as an `OvnEip` of type `lrp`, named `<vpc>-provider-<pool>`.
3. It takes one address from `network.services.identity-range` and writes it to `status.servicesIdentity`.
   The lowest free address is taken.
   The controller reads the other Networks and the `OvnEip` objects of the provider network from the API before it writes.
   So two Networks never get the same address, also after a restart.
4. It writes the `OvnEip` `<vpc>-services-snat` with this address.
5. It writes three `OvnSnatRule` objects, one for each of `10.0.0.0/8`, `172.16.0.0/12` and `192.168.0.0/16`.

A Network keeps its identity address until you delete the Network.
The controller deletes the `OvnEip` `<vpc>-services-snat` and the rules only when the Network is no longer external, or when you delete the Network.
An empty or wrong Setting never deletes them.
In that case a Network with an identity gets `ExternalReady=False` with the reason `ServicesNotConfigured`.
The address stays in `status.servicesIdentity`.
The router port and the entry in `extraExternalSubnets` stay.
When you delete a Network, the controller deletes these objects before it deletes the Vpc.

Each provider network with the role `services` has an ACL with the direction `to-lport` and the priority 2000.
It drops traffic when the source and the destination are both in the provider network and both outside the first /24, and outside `database.vip-range`.
The range is exempt only when it is inside the provider network.
The database proxy of a tenant reaches its gate address in `database.vip-range` from the identity address, so the ACL must not drop this traffic.
Set `database.vip-interface` to the host interface on the services plane, so that kube-vip announces the gate addresses there and not on the management interface.
The identity range is not exempt: traffic between two identity addresses stays dropped, so Networks stay isolated.
If `database.vip-range` is set and is not inside the provider network with the role `services`, the services plane is not configured and the reason is `ServicesNotConfigured`.
So guests of different Networks cannot reach each other on the plane, but they can reach the services, and the services can reach them.
This isolation is a security boundary.
The operator always renders the ACL for a provider network with the role `services`, and no Setting turns it off.
For the CIDR `100.66.0.0/15` with no other range inside it, the match is `ip4.src == 100.66.0.0/15 && ip4.src != 100.66.0.0/24 && ip4.dst == 100.66.0.0/15 && ip4.dst != 100.66.0.0/24`.
With `database.vip-range` `100.66.16.0/21`, each side also has `!= 100.66.16.0/21`.
In bgp mode a provider network with the role `services` has a `Vlan`, as the transit network has.
The ACL, the `ProviderNetwork` and the `Vlan` depend on the role only, so a wrong Setting never removes them.

Provider networks can share an interface, and they can share a VLAN id.
The operator makes one `ProviderNetwork` for each interface and one `Vlan` for each pair of interface and VLAN id.
Each provider network keeps its own `Subnet`, so two networks with different CIDRs on the same untagged interface (VLAN id 0) work together.
The names are stable.
An existing `ProviderNetwork` or `Vlan` keeps its name and its `spec.provider`.
Changing the order of the list, removing a provider network, or changing between `l2` and `bgp` never renames them.
The operator deletes a `Vlan` only when no `Subnet` names it, and a `ProviderNetwork` only when no `Vlan` names it.
Until then the underlay reports `InUse` and the operator tries again.
If the CIDR of a services provider network is not valid, the operator renders no underlay object and reports `InvalidSettings`.

If a Setting is wrong, the Network gets `ExternalReady=False` with the reason `ServicesNotConfigured`.
The Vpc keeps its other entries, and the controller does not delete the identity objects.
If the identity range has no free address, the Network gets `Ready=False` with the reason `NoPoolCapacity`.

### kube-vip leases

The kube-vip DaemonSet uses the upstream values: a lease time of 15 seconds, a renew deadline of 10 seconds and a retry period of 2 seconds.
A slow lease write must not move an address, because each move resets every flow on it: a holder keeps the lease while each write takes less than 10 seconds.
The S1-C round on the simulated fabric ran 10, 7 and 1 seconds and saw etcd stall lease writes for 7 to 13 seconds on its slow disks; the holder missed its renewal six times in 2.5 hours, and one move failed a Velero restore. The earlier values of 5, 3 and 1 seconds moved the addresses on a 3-second write.
A node that stops loses its addresses to another node after the lease time, plus up to one retry period and the gratuitous ARP: about 19 to 20 seconds (11 to 12 seconds with 10, 7 and 1).
The DaemonSet sets these values itself, so they win over the ConfigMap `kube-vip` of an older release.

In-cluster clients do not use the API VIP. The `kubernetes` Service in `default` lists the management address of each controller (port 6443): Bedrock disables the k0s component `endpoint-reconciler`, which would write the VIP there, so each kube-apiserver adds its own `--advertise-address` and removes it when it stops (the kube-apiserver lease reconciler). Pods, operators and Velero keep the API while the VIP moves. A controller that stops stays in the list until its lease ends (about 15 seconds), and a client that picks it retries on another one. `bedrock init` and `bedrock join` write this flag on a controller. An upgrade does not change the flags of `k0scontroller.service`.
In the S1-C round, the API VIP was unreachable for 20 seconds while the `kubernetes` Service (10.201.0.1) answered every request.

## Shared egress

Shared egress is off until you set `network.egress.addresses`.
It requires `network.eip-mode` set to `bgp` and a configured [services plane](#services-plane).
Use a separate transit provider network for `network.bgp.transit-network`.
Set `network.egress.vrf-id` to an unused routing table ID.
While shared egress is enabled, automatic Network VRF allocation skips this ID even before the router exists.
Choose a provider network with the `tenant` role for `network.egress.provider-network`.
Reserve each shared address and the optional `network.egress.managed-address` in its `excludeIPs`.
The managed address must be distinct from every shared address.
Choose an unused `network.egress.router-address` in the first /24 of the services provider network, distinct from the gateway and resolver.

The underlay controller creates one Fabric `Vpc` named `bedrock-egress`.
Before applying the Vpc, it pins the services router port to `network.egress.router-address` with the `lrp` OvnEip `bedrock-egress-provider-<services>`, where `<services>` is the services provider network name.
The router attaches only to `provider-<services>` and `provider-<transit>`.
It routes `0.0.0.0/0` to the transit gateway and redistributes local NAT addresses over BGP on transit.
Bedrock enables BFD on the Vpc. Fabric follows its default external switch for BFD, regardless of the dynamic routing subnet.
Because of this Fabric limitation, BFD on the transit leg is not established.
The tenant provider network supplies the addresses and stays unattached so Fabric uses the transit port for NAT.

Each shared address has a NAT OvnEip named `bedrock-egress-<a-b-c-d>`, with hyphens in place of dots.
Bedrock splits `network.services.identity-range` into at most 4096 equal blocks in ascending address order, starting at block zero.
Block `n` uses address `n % len(addresses)` in round-robin order.
The OvnSnatRule name includes the source CIDR and the address, with hyphens in place of dots and the slash.
For example, the rule for `100.67.0.0/26` and `192.0.2.240` is `bedrock-egress-snat-100-67-0-0-26-192-0-2-240`.
When the range, block prefix or address list changes, Bedrock creates the new mappings before removing obsolete rules and addresses.
For an identity range of `100.67.0.0/17`, the default `network.egress.block-prefix` of `26` gives 512 blocks of 64 addresses.
With two addresses, `100.67.0.65` falls in block 1 and uses the second address.
The mapping stays stable across reconciles and restarts while the range, block prefix and ordered address list stay the same.

The Vpc always owns the Fabric Subnet `bedrock-egress-managed` because Fabric needs an internal subnet for BGP redistribution.
Bedrock reserves `network.egress.managed-cidr` while shared egress is enabled, even if `network.reserved-cidrs` does not cover it.
The first host is the gateway. The workload ACLs block traffic between workloads and new connections to platform ranges.
A higher-priority ACL allows new connections from the managed CIDR to the first /24 of the services provider network and to `network.services.resolver`.
This lets managed workloads reach the resolver, image cache and SNI proxy.
The OvnSnatRule `bedrock-egress-managed-services-snat` translates the managed CIDR to the services router port address on that leg.

[Builds without a Subnet reference](builds.md#network) use this Subnet for their default route.
With `network.tenant-management.enabled` set to `true`, the pod uses `tenant-workload` on `eth0` for management routes and the NetworkAttachmentDefinition `kube-system/vpc` on `net1` for the default route through `bedrock-egress-managed`.
With tenant management disabled, the pod has a single interface. It selects `kube-system/egress-managed` with `v1.multus-cni.io/default-network` and uses the provider `egress-managed.kube-system.fabric`.
Both modes enable port security without project security groups.

For internet traffic the OvnSnatRule `bedrock-egress-managed-snat-<a-b-c-d>` uses the OvnEip `bedrock-egress-managed-<a-b-c-d>` when you set `network.egress.managed-address`.
Otherwise the rule uses the first shared OvnEip and takes its address as the suffix.

Before source NAT, a priority 31000 drop rule in the router's `spec.policyRoutes` blocks the TCP destination ports in `network.egress.blocked-ports` for both the services identity range and the managed subnet.
The default blocks TCP port 25. Set the value to `none` to remove the rule.

Only clearing `network.egress.addresses` removes the router and its egress objects.
The underlay controller waits for each group to disappear before deleting the next. It removes SNAT rules, NAT addresses, the managed attachment and Subnet, then the Vpc.
Fabric disconnects the external ports when it deletes the Vpc. Bedrock removes any remaining services port OvnEip only after the Vpc is gone.
Bedrock records the teardown on the services port OvnEip with the annotation `network.bedrock.cloudyfolks.io/egress-teardown=true`.
If you re-enable shared egress during teardown, Bedrock finishes deleting the old objects before provisioning the router again.
To change `network.egress.router-address`, disable shared egress, wait for the router and its port addresses to disappear, set the new address and restore `network.egress.addresses`.
Fabric cannot change an allocated OvnEip address in place.

If settings are incomplete or the controller refuses a change, it keeps the existing router, rules, addresses, managed Subnet and attachment and retries after a minute.
If the egress configuration fails the router checks, the controller reports `InvalidSettings` on `network.egress.addresses` and lists the affected keys.
An attempt to change the pinned address produces an `InvalidSettings` warning on `network.egress.router-address`.
If a Network or another Fabric Vpc holds the VRF ID, the controller reports `VRFInUse` on `network.egress.vrf-id`.
It refuses to create a router with a conflicting ID. If the underlay already owns `bedrock-egress` with that ID, the controller keeps the router running and reports the conflict.
If an object Bedrock needs to manage already exists without the underlay component label, the controller reports `FabricConflict` and leaves the object alone.
The transit port OvnEip `bedrock-egress-provider-<transit>` also causes a conflict if it exists before the Vpc. Once Bedrock owns the Vpc, Fabric creates and manages that port.

### Internet access of a Network

Tenants can set `spec.internetAccess` to `Shared` (the default) or `Private`.
The `Egress` column of the Network shows `status.egress`.

| `status.egress` | When it applies |
|---|---|
| `None` | The Network has `enableExternal: false`, or shared egress was requested but is unavailable. Check the BGP and shared egress settings and the Network's services identity. |
| `Dedicated` | The oldest InternetGateway of the tenant for this external Network has `Ready=True`. Its ElasticIP takes precedence over either value of `spec.internetAccess`. |
| `Private` | The external Network opts out of shared egress and has no serving InternetGateway. Individual ElasticIPs and public LoadBalancers still work. |
| `Shared` | The external Network requests shared egress, has a services identity and at least one eligible IPv4 range, and has no serving InternetGateway. BGP and shared egress must both be configured and the egress router must be ready. |

For an eligible Network, `status.egress` stays `None` until Fabric reports `status.standby: true` on the underlay's `bedrock-egress` Vpc.
The services port OvnEip must also be ready with `status.v4Ip` equal to `network.egress.router-address`, and every egress OvnSnatRule must be present and ready.
If any of these checks fails, Bedrock removes the shared policies and returns the Network to `None`.

Only `Shared` sets `status.egressAddress`. It gives the public address for the block containing `status.servicesIdentity`.
When an InternetGateway becomes ready, Bedrock removes the shared policies for the **whole Network**, even if the gateway names a `subnetRef`.
In that case only the named Subnet gets the gateway's source address. Other Subnets have no shared fallback.
Deleting the gateway restores the Network's configured choice. Clearing `network.egress.addresses` removes the shared policies and address without changing Network readiness.

The services identity SNAT covers only `10.0.0.0/8`, `172.16.0.0/12` and `192.168.0.0/16`.
Only Network ranges entirely within one of these three ranges qualify for shared egress. If none qualify, Bedrock installs no reroute policy and reports `None` for a Network requesting shared egress without a serving gateway.
The default route stays on transit. In shared mode a router policy sends traffic from eligible ranges to the shared router only when it would leave through the transit port and its destination is outside the private IPv4 ranges and `100.64.0.0/10`.
OVN evaluates this policy before it restores public source addresses on replies.
Higher-priority rules keep the original route for logical IPv4 addresses on Fabric OvnFips in this Vpc.
For a public LoadBalancer, Bedrock reads the Vpc's Fabric RouterLBRule endpoints and ports. The same exception applies when the source is a backend address, the protocol matches the listener and the source port is the target port.
These exceptions also cover new connections with matching sources. Verify reply traffic for both ElasticIPs and public LoadBalancers end to end before production use.

## Elastic IPs

An `ElasticIP` reserves an address from a provider network.
The address stays reserved until you delete the ElasticIP.
`spec.providerNetwork` is optional.
Without it, the operator takes the `tenant` provider network with the lowest used share, which is `v4usingIPs` divided by the sum of `v4usingIPs` and `v4availableIPs` of its Fabric `Subnet`.
A tie goes to the lower name.
A full provider network is not a candidate.
The choice is written to `status.providerNetwork`, and the ElasticIP keeps that network until you delete it.
When every `tenant` provider network is full, or none exists, the ElasticIP reports `NoPoolCapacity` and the operator creates no Fabric object.
The tenant field `quota.elasticIPs` limits the ElasticIPs of all projects of the tenant.
An ElasticIP over the limit reports `QuotaExceeded`, takes no provider network and has no Fabric object.
The older ElasticIPs go first.
An ElasticIP that holds an address or a provider network keeps it when the quota is lowered.
Without `quota.elasticIPs`, the number is not limited.
Set `spec.target` to attach the address to a VM, to a LoadBalancer or to an InternetGateway.
Remove `spec.target` to detach it.
Detach keeps the address.

The target of a VM names the VM.
Set `subnetRef` to choose a VM interface.
Without `subnetRef` the first interface is used.
The field `elasticIPRef` of a VM interface is a back reference.
The operator never writes it.
When it names another ElasticIP, the ElasticIP reports `TargetMismatch`.

### One bond with VLANs

A host can carry the management network and the provider networks on one bond.
The management network is then a host VLAN interface of the bond, for example `bond0.10`, and the provider networks are VLANs of `bond0`.
Name the management VLAN interface in `vlanInterfaces` of the provider networks on `bond0`:

```yaml
spec:
  network:
    managementInterface: bond0.10
    fabric:
      providerNetworks:
        - {name: public, interface: bond0, vlan: 100, cidr: 192.0.2.0/24, gateway: 192.0.2.1, vlanInterfaces: [bond0.10]}
        - {name: services, interface: bond0, vlan: 200, cidr: 203.0.112.0/22, gateway: 203.0.112.1, role: services, vlanInterfaces: [bond0.10]}
```

Provider networks on one interface share the list.
`bond0.10` stays a kernel VLAN device with the management address when Fabric puts `bond0` into the OVS bridge on a gateway host: Linux delivers VLAN 10 to `bond0.10` before OVS sees it, so the management network does not pass through OVS.
A restart of `ovs-ovn` (a Fabric upgrade restarts it) and a reboot leave it alone, and kube-vip keeps the API VIP on `bond0.10`.
The operator does not write the list to the Fabric `ProviderNetwork`: Fabric v1.2.7 moves the addresses of a listed interface to an OVS internal port that gets no frame while `bond0.10` exists, and the host loses its management network.
Fabric v1.2.9, which Bedrock pins, keeps a listed interface as a kernel device and puts back the addresses that an earlier version moved to an internal port.
Each entry is `<interface>.<vlan id>` on the interface of the provider network, at most 15 characters, with a VLAN id from 1 to 4094 that no provider network on the same interface uses: the kernel would take that VLAN before OVS.
Without the entry, `bedrock init` refuses a management interface that is a VLAN interface of a provider interface (see [Management and provider interfaces](network-reference.md#management-and-provider-interfaces)).
An upgrade takes the list off a Fabric `ProviderNetwork` that an earlier Bedrock wrote; Fabric then removes the internal port and puts the addresses back on the VLAN interface.
In this layout management, storage and the provider networks share the links of one bond.
The layout with two bonds (`bond0` for management, `bond1` for the provider networks) keeps them on separate links.
See [the network reference design](network-reference.md) for both layouts and the switch configuration.

### Provider network roles

Each provider network has a `role` in the cluster configuration: `tenant` (the default), `platform`, `transit` or `services`.
The operator writes the role to the label `usability` of the Fabric `Subnet` `provider-<name>`: `public` for `tenant`, `private` for `platform`, `transit` for `transit` and `services` for `services`.
A provider network without a role is a `tenant` network.

The Tenant field `status.providerNetworks` lists the names of the `tenant` provider networks, sorted.
These are the provider networks that a Network of the Tenant can use.
The owners of a Tenant can read it, so a tenant service identity does not need a role on the Fabric `ProviderNetwork` kind.
The list has names only. It does not show the interface, the range or the other roles.
Only a member of `bedrock:bedrock-admins` can create an ElasticIP that names a provider network whose `usability` is not `public`.
The policy `bedrock-elasticip-pool` reads the label `usability` of the Fabric `Subnet` objects.

### L2 mode

Set `network.eip-mode` to `l2`.
OVN answers ARP for the address on the provider network.
Every Network with `enableExternal` takes one address on each provider network of the role `tenant` for its router port.
Provider networks of the roles `platform`, `services` and `transit` are not attached to a Network.
The default route of a new Network goes to the first `tenant` provider network by name.
A Network that has no `tenant` provider network gets `ExternalReady=False` with the reason `NoProviderNetwork`.
A Vpc that already has external subnets keeps them and keeps its default route.
A new `tenant` provider network is added to it, and a role change does not detach a subnet from it.
With many tenants this uses many public addresses.
Use bgp mode to avoid this cost.
The `fabric-frr` DaemonSet runs on the gateway nodes in L2 mode too, but the operator does not check it, and it does not change `ExternalReady` or the ElasticIP status.
In L2 mode the agent has no work and stays idle.

### BGP mode

Set `network.eip-mode` to `bgp`.
Set the Settings `network.bgp.local-asn`, `network.bgp.peers` and `network.bgp.transit-network`.
The transit network carries the router ports.
The other provider networks hold the elastic IPs.
The FRR agent advertises the addresses.
Every Network with `enableExternal` gets `enableBfd` and `dynamicRouting.localOnly` on its Fabric `Vpc`.
Fabric advertises the NAT and load balancer addresses only from the chassis that holds the port.
In bgp mode Fabric translates the floating IPs of such a VPC on its gateway chassis (centralized NAT), not on the host of the VM.
The advertised next hop is the router port on the gateway chassis, so a distributed NAT rule would never be translated there.
Fabric converges existing distributed rules of these VPCs within a minute, without a restart.
The outbound traffic of every VPC goes to the gateway of the transit network: make it the redundant gateway (VRRP or anycast) of the switch pair, not the address of one switch (see `docs/network-reference.md`).
A Network can pin its VRF id with `spec.vrfId`, a number from 1 to 65535 that is not 253, 254 or 255.
Only a member of the group `bedrock:bedrock-admins` can set it.
You can set it only when you create the Network.
Nobody can change or remove it after that.
Use it to keep the VRF id of a VPC that moves from another platform.
The Tenant field `spec.network.vrfId` has the same rules, and the Tenant controller gives it to the default Network that it creates.
A Tenant keeps the id of its default Network, so a migrated tenant keeps its VRF id.
The checks `VRFInUse` and `VRFReserved` then run on that Network.
Without `vrfId`, the operator picks the lowest free id from 1000 and records it in the annotation `network.bedrock.cloudyfolks.io/vrf-id`.
The operator never picks an id that a Network pins.
A Network gets `Ready=False` with the reason `VRFInUse` when another Network or another Fabric `Vpc` holds the id, and the operator does not make its Fabric Vpc.
When two Networks pin the same id, the older Network keeps it.
A Network gets `Ready=False` with the reason `VRFReserved` when the id is in `network.bgp.redistribute-tables`.
A provisioned Network that breaks this rule after a Setting change stays `Ready`, keeps its id, and shows the same text in the condition `VRFPolicy`.
The agent is the DaemonSet `kube-system/fabric-frr`.
The release installs it.
It runs only on the nodes that have the label `fabric.cloudyfolks.io/external-gw=true`.
Bedrock puts this label on each Host that has the role `fabric-gateway`, and removes it when the role is removed.
The ElasticIP and the `ExternalReady` condition of the Network report `FRRAgentMissing` until one agent pod is ready on a gateway node.

The BFD timers `network.bgp.bfd-detect-multiplier`, `network.bgp.bfd-receive-interval-ms` and `network.bgp.bfd-transmit-interval-ms` go to `spec.bfd` of the `BgpConf` (Fabric renders them into one FRR BFD profile for every peer); they apply only while `network.bgp.bfd` is `true`, and an empty one keeps the FRR default (3 x 300 ms, about 0.9 s to detect a dead link). Match them with the switch: the session runs at the slower of the two sides. This needs the Fabric release with `BgpConf.spec.bfd`; an older Fabric drops the field and keeps the FRR defaults.
The Settings `network.bgp.bfd`, `network.bgp.hold-time`, `network.bgp.keepalive-time`, `network.bgp.graceful-restart`, `network.bgp.advertise-filter` and `network.bgp.redistribute-tables` tune the BGP sessions.
Bedrock writes them to the `BgpConf` named `bedrock`.
Bedrock updates the `BgpConf` when one of them changes.
The advertise filter limits the routes that the agent sends to the peers.
The load balancer plane is the range of `network.load-balancer.cidr`.
Every Network uses the same range, so the agent must never advertise it.
Bedrock removes the plane from the filter before it writes the `BgpConf`.
The `BgpConf` can therefore show more entries than the Setting holds.
When the filter is empty, Bedrock writes the single entry `0.0.0.0/32`, which matches no route.
Fabric adds the NAT addresses of the ElasticIPs to the filter.
An empty filter therefore advertises only the ElasticIP routes, and with no ElasticIP it advertises nothing.
An entry that overlaps the plane is split into the parts outside the plane, and an entry inside the plane is dropped.
When nothing is left, the filter is the same single entry `0.0.0.0/32`.

#### BGP password

Fabric takes the TCP-MD5 password of the peers from `spec.password` of the `BgpConf`, as plain text.
Bedrock keeps the source in a Secret and copies it there:

```sh
kubectl -n bedrock-system create secret generic bgp-password --from-literal=password='<one word, at most 80 bytes>'
bedrock setting set network.bgp.password-secret bgp-password
```

The password must be one word without spaces or control characters, at most 80 bytes: FRR takes it as one word and Linux refuses a longer TCP-MD5 key.
Bedrock checks this before it writes the `BgpConf`.
When the Secret is missing, has no key `password` or breaks a rule, Bedrock reports `BGPNotConfigured` with the reason (never the value) and leaves the `BgpConf`, with its last password, as it is, so the sessions stay up.
Secrets are not watched: Bedrock reads the Secret again every 5 minutes, so a new password reaches the `BgpConf` within 5 minutes; change it on the switches in the same window.
An empty Setting removes the password.
Bedrock never logs the password and never puts it in an event or a condition.
Read access to `bgp-confs` is the access to the password: only cluster administrators, the Fabric components, the `fabric-frr` agent and the Bedrock operator have it. Do not grant `fabric.cloudyfolks.io` read access to anybody else.

Do not change `network.eip-mode` on a cluster that has ElasticIPs.
The mode is an install-time choice.

## Load balancers

A `LoadBalancer` becomes one `RouterLBRule` for each listener.
The ElasticIP of the LoadBalancer is the frontend.
The ElasticIP must name the LoadBalancer as its target.
The LoadBalancer must name the ElasticIP in `elasticIPRef`.
All targets of a listener must use the same target port.
All targets of a LoadBalancer must be on one Network.
A target names a VM with `vmRef` or a Container with `containerRef`. Set exactly one.
For a Container the operator uses the addresses of its ready pods as endpoints.
It reads the Fabric `IP` object of each pod. A pod without a Fabric `IP` object has no endpoint yet.
The endpoints follow the pods when a rolling update changes them.
When a Container has no ready pod, the operator keeps the rule with no endpoint and sets `Ready=True` with the reason `NoReadyPods`.
One listener can hold VMs and Containers.
The field `healthCheck` of a listener turns the Fabric health check on or off:

| Listener | Health check |
|---|---|
| `healthCheck` set, without `enabled` or with `enabled: true` | On. |
| `healthCheck: {enabled: false}` | Off. |
| TCP, no `healthCheck` | The Setting `network.load-balancer.default-health-check`. |
| UDP, no `healthCheck` | Off. A UDP check takes a backend out on an ICMP port unreachable, which some appliances send on purpose. |

`bedrock init` sets `network.load-balancer.default-health-check` to `true` on a new cluster, so an omitted TCP check is on.
A cluster installed before the Setting existed has no Setting, and its default `false` keeps an omitted check off, so the operator changes no listener.
A change of the Setting applies to every TCP listener without `healthCheck`.
Bedrock writes the annotation `fabric.cloudyfolks.io/service_health_check` on every rule, `true` or `false`, so the Fabric default never decides.
The choice applies to both public and internal rules for the listener.
Fabric probes every 5 seconds and takes an endpoint out after 3 failures.
The timing fields of `healthCheck` are not used.
The managed database frontend is never checked.

A LoadBalancer with `elasticIPRef` also keeps an internal address.
It has the same `Vip` and `SwitchLBRule` objects as an internal balancer, so tenant traffic reaches it on the load balancer plane.
This holds only when all targets use one Subnet.
A waiting `Vip` does not delay the public rules.
The field `status.address` stays the ElasticIP address.
The field `status.internalAddress` shows the address of the `Vip` in the load balancer plane.
It is empty while Fabric has not allocated the `Vip`, when the targets use more than one Subnet, and for a LoadBalancer without `elasticIPRef`.

A LoadBalancer without `elasticIPRef` is an internal balancer.
It becomes one Fabric `SwitchLBRule` for each listener and one Fabric `Vip`.
The `Vip` is a plain Fabric `Vip` in the load balancer plane of the Network, and Fabric allocates it.
Bedrock never writes the `Vip` type `switch_lb_vip`.
All targets of an internal LoadBalancer must use one Subnet.

The field `status.address` shows the address of the LoadBalancer.
For an internal LoadBalancer, it is the address of the `Vip` in the load balancer plane.
For a LoadBalancer with an ElasticIP, it is the address of the ElasticIP.
The field is empty while the address does not exist, and when the `Vip` or the ElasticIP goes.

### Load balancer plane

Every Network has one hidden Fabric `Subnet` named `<network>-lb`.
It has no Bedrock `Subnet` object, so tenants do not see it.
The range comes from `network.load-balancer.cidr` and `network.load-balancer.gateway`.
The Subnet is distributed, has no outgoing NAT and no DHCP, and has the MTU 1500.
The gateway is excluded, so no `Vip` takes it.
Every Network uses the same range, because the planes are separate in each Vpc.
Bedrock reserves the range, as it does the ranges of `network.reserved-cidrs`.
A Network range or a Subnet that overlaps it gets the reason `CIDRReserved`.
A Network that is provisioned already keeps working and gets the condition `RangePolicy`.
BGP never advertises the range.
Set the range before the first Network exists.
Fabric does not change the range of a Subnet, so a new value stops the reconcile of the Networks that exist.
A LoadBalancer waits with `FabricNotReady` until the plane Subnet of its Network exists.
The plane Subnet goes away with its Network.
A Network cannot go while an internal LoadBalancer holds a `Vip` in its plane.
The Network shows `Ready=False` with the reason `Terminating` and names up to three of these LoadBalancers.
Delete them, and the Network goes on.
When Fabric keeps the plane Subnet, the message names it.

An older release put the `Vip` in the Subnet of the targets.
That `Vip` used the MAC address of the router port, and it cut off the default gateway of a tenant.
The plane replaces it.

## Internet gateways

An `InternetGateway` gives the VMs of a Network a shared source address for traffic to the internet.
A VM that has no ElasticIP uses this address.
A VM that has an ElasticIP keeps using its own address.
The InternetGateway names a Network in `networkRef` and an ElasticIP in `elasticIPRef`.
It can also name a Subnet in `subnetRef`.
The ElasticIP must name the InternetGateway as its target with `kind: InternetGateway`.
The InternetGateway must name the ElasticIP in `elasticIPRef`.
An ElasticIP has one target, so an address that serves an InternetGateway cannot serve a VM or a LoadBalancer.
When the ElasticIP has another target, the InternetGateway reports `TargetMismatch` and has no rules.
The ElasticIP counts toward `quota.elasticIPs` like any other ElasticIP.
The Network must be external, and its Vpc must be connected to the provider network of the ElasticIP.

The operator writes one `OvnSnatRule` for each IPv4 range of the Network.
The rule names the Fabric `OvnEip` of the ElasticIP, the Vpc of the Network and the range in `v4IpCidr`.
When you add a range to the Network, the operator writes a rule for it.
When a range leaves the Network, the operator deletes its rule.
The rule name is `<network>-igw-` and 12 hex characters of a hash of the Network and the range.
The name does not depend on the order of the ranges.
With `subnetRef`, the operator writes one rule that names the Fabric `Subnet`, and no rule for the ranges.
The Subnet must be in the same project and on the same Network.
Use `subnetRef` when only one Subnet needs the shared address.

A Network has at most one InternetGateway.
When two InternetGateways name the same Network, the older one works.
The other one reports `GatewayExists` and writes no rule.
When the older one is deleted, the other one takes over.
The InternetGateway reports `Programmed` when Fabric has programmed every rule.
When the ElasticIP is deleted or changes its target, the operator deletes the rules.
When you delete the InternetGateway, the operator deletes the rules and then releases the object.
The sweeper deletes rules whose InternetGateway is gone.

## Cluster DNS

Bedrock runs cluster DNS itself. The Deployment `kube-system/coredns` has one replica for each host, up to two.
The replicas prefer different nodes. A roll starts the new pod before it stops an old one, so one pod stays ready. The PodDisruptionBudget `coredns` lets a drain stop one at a time.
The second replica comes with the first join, often before the new node is ready, so the scheduler puts it next to the first one. The operator then evicts one of them so that it moves to the new node (see `docs/maintenance.md`, "Replicas that share a host").
The addon `dns` sets the replica count.
The Service `kube-system/kube-dns` takes the tenth address of the service network, `10.96.0.10` with the default service network.
This is the address that the kubelet gives to every pod as its DNS server.

Bedrock turns off the CoreDNS of k0s with `--disable-components=coredns`.
k0s writes its own ConfigMap again, so a change of the forwarders does not stay.
The component `coredns` of the release holds the objects that do not change.
The addon `dns` owns the ConfigMap `kube-system/coredns`, and the condition `DNSReady` of the Cluster shows its state.

The Setting `dns.upstreams` sets where CoreDNS sends every name that is not in the cluster.

| Value | Result |
|---|---|
| empty | CoreDNS forwards to the `resolv.conf` of the node. |
| `217.218.127.127 217.218.155.155` | CoreDNS forwards to exactly these servers, in this order. |

Separate the addresses with single spaces.
CoreDNS reloads the ConfigMap by itself, so the change needs no restart.

Give the upstreams in the cluster configuration of `bedrock init` too, so the first CoreDNS never uses the node `resolv.conf`:

```yaml
spec:
  dns:
    upstreams: [217.218.127.127, 217.218.155.155]
```

`bedrock init` writes the Setting `dns.upstreams` from this list and renders it into the first CoreDNS.

Use `dns.upstreams` when a node has a resolver that only answers private zones.
A host with systemd-resolved can list that per-link resolver in `/run/systemd/resolve/resolv.conf` next to the public servers.
Names that are not in the private zones then get relay answers.
With `dns.upstreams` set, CoreDNS never reads the file of the node.

The kubelet reads a `resolv.conf` file for the pods that use the node DNS policy.
k0s chooses `/run/systemd/resolve/resolv.conf` by itself when `/etc/resolv.conf` has the systemd-resolved stub address `127.0.0.53` as its only server.
Bedrock uses this k0s behavior when `kubelet.resolv-conf` is empty. Set this Setting to an absolute resolver file path to use that file for Pods that use node DNS. The file must exist on each host before Bedrock writes the kubelet configuration.
If `/etc/resolv.conf` has other servers next to the stub, the kubelet reads that file and the pods get the stub address.
Make `/etc/resolv.conf` a link to the stub file in that case.

A cluster that Bedrock installed before this release runs the CoreDNS of k0s.
The operator moves it to the CoreDNS of the release in this order:

1. On each control plane node, add `coredns` to `--disable-components` in `/etc/systemd/system/k0scontroller.service` and restart k0s, one node at a time.
   The objects of k0s stay in the cluster, so cluster DNS keeps working. `bedrock init` and `bedrock join` write this flag on a new host.
2. The operator takes over the objects of k0s before it applies the group `coredns`.
   The objects have the same names (`coredns`, `kube-dns`, `system-coredns`), the same selector and the same Service address.
   Bedrock replaces each object in place, so nothing is deleted and the Service keeps its address.
   The only gap is the restart of the CoreDNS pods.
3. Bedrock removes the label `k0s.k0sproject.io/stack` from the objects, so k0s cannot prune them.
   It keeps the checksum annotation of k0s, so k0s does not write its own version back when it restarts.
4. The operator marks the Cluster with the annotation `bedrock.cloudyfolks.io/k0s-coredns-takeover: done`.
   Remove the old k0s manifest directory `/var/lib/k0s/manifests/coredns` by hand, and only when no object of the old k0s stack still has the label `k0s.k0sproject.io/stack=coredns`, because k0s would delete that object.

The result is one CoreDNS Deployment, owned by Bedrock.

Bedrock does not delete a CoreDNS that it did not create.
A cluster that runs another CoreDNS on the same Service address must remove it first.
Remove the Deployment and the Service of the other CoreDNS, and Bedrock creates its own at the next release apply.

## DNS zones

A Fabric `DNSZone` applies to a whole VPC.
A Bedrock `DNSZone` becomes one Fabric zone for each Network of the Subnets that name it in `dnsZoneRef`.
All Subnets of that Network see the names.
Use a single label, `@` or a full name in the zone as a record name.
Names are exact.
Wildcards are not supported.
An IPv4 address gives an A record.
An IPv6 address gives an AAAA record.

## Security groups

A `SecurityGroup` becomes a Fabric group.
All rules allow traffic.
A group with no egress rule allows all egress.
A group with at least one egress rule allows only those rules.
Traffic between two members of one group is not allowed unless a rule names the group.

The operator also creates a `NetworkPolicy` for each group.
The policy mirrors the rules.
It selects pods with the label `sg.bedrock.cloudyfolks.io/<group>`.
It names only the attachments of the namespace.
It therefore never reaches the pod network `eth0`.
Live migration and probes use `eth0`.
The policy never allows more than the Fabric group.

A group that a VM or a Container uses cannot be deleted.
Remove the group from the VM or the Container first.

## Underlay isolation

Warning: the address ranges of tenant VPCs can overlap the underlay.
A tenant range can contain the management range, the node addresses and the API address.
For this reason, isolation is by interface only.
Never write a rule that isolates tenants by their address.

A host can have a leg in a tenant-facing provider network.
A leg is a VLAN interface of the host, for example `br-public.30` for the transit network and `br-public.20` for the services plane.
Bedrock does not create the leg.
The name of the leg starts with the host bridge of the carrier provider network: `br-<carrier>`.
The carrier is the provider network that Bedrock makes for an interface, and by default it has the lowest pool name on that interface.
To choose the name, set `providerName` on the pools of the interface, for example `providerName: public` for `br-public`.
All pools of one interface must have the same `providerName`, and two interfaces must not share one.
A provider network that already exists on the interface keeps its name, and `providerName` does not rename it.
Make the leg with the network configuration of the OS.
Bedrock guards the leg.

### Host guard

Set `spec.network.tenantLegs` in the cluster configuration at install, or `spec.tenantLegs` of the `Cluster` object later.
Each entry has an `interface`, and an optional list `allowSources` of CIDRs.

```yaml
spec:
  tenantLegs:
    - interface: br-public.30
      allowSources: [100.65.0.1/32]
    - interface: br-public.20
```

The agent of every host reads the list from the `Cluster`.
When it cannot read the `Cluster`, it keeps the rules that the host holds, and `ManagementApplied` is `False` with the reason `ClusterUnreadable`.
The agent installs the nft table `inet bedrock_legs` and the unit `bedrock-tenant-legs.service`.
The rules are, for traffic that comes in on a leg:

- A new connection to a TCP or UDP port from 30000 to 32767 of a local address is dropped, before the NodePort rules of kube-proxy.
- Traffic to the host is accepted only if it is part of an established connection, comes from an address of `allowSources` of that leg, or is ICMP echo-request, destination-unreachable or time-exceeded, or an IPv6 neighbor discovery, packet-too-big, destination-unreachable or time-exceeded message. All other traffic is counted and dropped.
- Forwarded traffic is accepted only if it is part of an established connection or was translated by DNAT. All other traffic is counted and dropped.

Use the transit leg `allowSources` for the BGP peer.
An entry of `allowSources` must not have the prefix length 0. The configuration and the `Cluster` reject `0.0.0.0/0` and `::/0`.
A tenant on a leg cannot reach SSH, the API server, the kubelet or a NodePort of the host.

The unit has `DefaultDependencies=no`, `Before=network-pre.target` and `Wants=network-pre.target`.
It runs after `nftables.service`, because the stop of that service flushes the whole ruleset.
At boot, the table is loaded before the network comes up, so the rules on `iifname` are in place before the legs exist.
This guarantee holds only after the first apply on a host.
Until the agent applies the list for the first time, a leg that the host already has is not guarded.
A leg that a unit of your own makes must start after `network-pre.target`.
On every pass, the agent compares the rule file and the unit with the list, and lists the table to compare it with the table that it loaded.
If a file is missing or differs, the agent writes the guard again.
If the table is missing or its rules differ, the agent loads it again and the condition `ManagementApplied` of the `Host` shows a failure with the reason `GuardFailed` if that does not work.
A change of the list replaces the table in one nft transaction: the file creates, deletes and recreates the table.
No packet passes between the delete and the new rules.
If you remove all legs, the agent removes the unit, the file and the table.
This is allowed, but the guard is then gone on every host.
The operator sets the condition `TenantLegsGuarded` of the `Cluster` to `False` with the reason `NoTenantLegs` and raises a Warning event.
It does so whatever the condition was before, so a `False` of `HostsNotGuarded` or `LegInterfaceMissing` about the removed list does not stay.
A cluster that never had legs has no condition.
The agent applies the guard only on a host with management enabled (`spec.management.enabled`).
While the list is not empty, the condition is `True` only if every `Host` has management enabled and reports `ManagementApplied` and `TenantLegsPresent` as `True`.
A host with management disabled makes the condition `False` with the reason `HostsNotGuarded` and the message `management disabled`.
The condition does not block any other function of the cluster.
Each agent sets the condition `TenantLegsPresent` of its `Host`.
If a listed leg interface does not exist on the host, the condition is `False` with the reason `LegInterfaceMissing` and the interface names in the message.
In that case the operator sets `TenantLegsGuarded` to `False` with the reason `LegInterfaceMissing`, and the message names each host and interface.
The guard needs the `nftables` package on every host. Bedrock does not install it.
The preflight of `bedrock init` and `bedrock join` checks for `nft` when the list is not empty (check `nftables`).
On a host without `nft`, the step `tenantLegs` fails and `ManagementApplied` is `False`.

A host that came from the legacy Ansible roles already has the table `inet tenant_legs` and the unit `tenant-legs.service`.
The two tables do not conflict, because each one has its own name and both only drop.
Remove the legacy unit by hand only after `TenantLegsGuarded` is `True` and the counters of `bedrock_legs` go up on every host: `systemctl disable --now tenant-legs.service`, then delete `/etc/nftables.d/tenant-legs.nft` and the unit file.
Bedrock does not remove them.

### NodePort scope

Bedrock sets `spec.network.kubeProxy` in the k0s configuration: mode `iptables`, `nodePortAddresses` with the management CIDR, `metricsBindAddress` `0.0.0.0:10249` and `healthzBindAddress` `0.0.0.0:10256`.
A NodePort answers only on the management network of a host.
The management CIDR is `spec.network.managementCIDR` of the cluster configuration, and `spec.managementCIDR` of the `Cluster`.
If you do not set it at install, `bedrock init` uses the network of the address on `spec.network.managementInterface`.
If that interface has more than one IPv4 address, `bedrock init` stops and asks you to set `spec.network.managementCIDR`.
Controllers run k0s with dynamic config, so k0s reads `kubeProxy` from the object `clusterconfigs.k0s.k0sproject.io` `kube-system/k0s`, not from the file `k0s.yaml`.
At install, the file seeds that object on the first start of k0s. An adopted cluster is a new install, so it gets the setting in the same way.
On a running cluster, the operator patches only `spec.network.kubeProxy.nodePortAddresses` of that object, with `spec.managementCIDR` of the `Cluster`, when the field is empty.
It keeps every other `kubeProxy` field, a `nodePortAddresses` list that an administrator set, and a disabled kube-proxy.
Then it reads the object again, and the condition `NodePortsScoped` of the `Cluster` shows the result.
The condition is `False` with the reason `NoManagementCIDR`, `K0sConfigUnavailable`, `PatchFailed` or `NotApplied` when the setting is not in place.
k0s applies the change to kube-proxy by itself, and no restart is needed.
For a cluster that you made before this setting existed, set `spec.managementCIDR` of the `Cluster`.
Set it also when `spec.tenantLegs` is empty and a provider network has the role `transit` or `services`.
For an adopted cluster, use the value of the old `k0s_kube_proxy_node_port_addresses`.

### Switch rules

Add a rule on the switch too, with the same intent.
Drop the traffic of every tenant VLAN to the management range, except from the sources that you name, for example the BGP peer.
The host guard is the second layer.
Do not rely on only one of them.

### Lab check

On a host with a leg, run these commands from a machine on the tenant VLAN.
The first two must time out, and the BGP session must stay up.

```
nc -vz -w 3 <host leg address> 22
nc -vz -w 3 <host leg address> 30080
nft list table inet bedrock_legs
```

The counters of the `counter drop` rules must go up.

## Tenant management subnets

Today a tenant pod has one interface, and it is in the VPC of the tenant.
The platform cannot reach such a pod.
The setting `network.tenant-management.enabled` prepares a second shape.
In this shape the first interface (eth0) of a pod is on a shared platform Subnet.
The second interface (net1) is on the Subnet of the project.
The setting only makes the Subnets, the ACLs and the attachment.
It does not change a pod builder.
Until a pod builder uses them, no pod uses these objects.

The default is `false`.
`false` removes the objects that Bedrock made.

### Objects

The underlay controller makes these objects when the setting is `true`.
It removes them when the setting is `false` or when you remove the setting.

| Object | Name | Range or content |
|---|---|---|
| Fabric `Subnet` in the VPC `ovn-cluster` | `tenant-workload` | `network.tenant-management.workload-cidr`, default `100.72.0.0/13`. For customer code: containers and builds. |
| Fabric `Subnet` in the VPC `ovn-cluster` | `tenant-managed` | `network.tenant-management.managed-cidr`, default `100.80.0.0/13`. For the engines of the platform: databases and control planes. |
| `NetworkAttachmentDefinition` | `kube-system/vpc` | Type `fabric`, provider `vpc.kube-system.fabric`. It names no Subnet. Each pod picks the Subnet of net1 with the annotation `vpc.kube-system.fabric.cloudyfolks.io/logical_switch`. |

The gateway of each Subnet is its first host address: `100.72.0.1` and `100.80.0.1` by default.
The MTU is 1500.
The Subnets carry the label `network.bedrock.cloudyfolks.io/component: underlay`, so the sweeper keeps them.
Bedrock never sets `private` or `allowSubnets` on these Subnets.
These fields add their own ACLs at priority 1000 to 1002, and they would clash with the rules below.
Nothing is allocated for each tenant, so there is no tenant limit.
When a Subnet is too small, add a Subnet of the same class with the same ACLs.

A pod of the class `workload` has its eth0 on `tenant-workload`.
A pod of the class `managed` has its eth0 on `tenant-managed`.
The label `network.cloudyfolks.com/class` holds the class.
Other services use this label, so its name does not change.

### Ranges

Bedrock reserves both ranges, also when the setting is `false`.
No Network range and no Subnet can overlap them, even when you set `network.reserved-cidrs` to something narrow.
The two ranges must not overlap each other.
They must not overlap the other ranges of Bedrock.
These are the ranges of the settings `network.load-balancer.cidr`, `network.services.identity-range` and `database.vip-range`, the provider networks, the peering range, and the management, join, pod and service ranges of the cluster.
When shared egress is enabled, the tenant management ranges must also avoid `network.egress.managed-cidr`.
Bedrock refuses an overlap with the event reason `InvalidSettings`.
The prefix of each range must be 30 or shorter.

### Platform ranges

The set P is the list of platform ranges that a pod on eth0 must not open a new connection to.
Bedrock builds P from the cluster at each reconcile:

| Member | Source |
|---|---|
| Management range | `spec.managementCIDR` of the `Cluster`. It is not in P when it is empty. |
| Join range | `spec.joinCIDR` of the `Cluster`, default `100.64.0.0/16`. |
| Pod range | `spec.podCIDR` of the `Cluster`, default `10.16.0.0/16`. |
| Transit range | The CIDR of the provider network that has the role `transit`, or that `network.bgp.transit-network` names. |
| Services range | The CIDR of the provider network that has the role `services`. The identity range and `database.vip-range` are inside it. |

The service range (`spec.serviceCIDR` of the `Cluster`, default `10.96.0.0/12`) is not in P.
It is blocked on `tenant-workload` only.
The load balancer plane is not in P.
Each VPC has its own copy of it, and a pod does not reach it through eth0.

The ranges of P are platform ranges.
A tenant VPC can overlap some of them, for example the pod range.
The ACLs match only on eth0 of the two Subnets above, and never on net1.
So they do not isolate tenants by the address of a tenant VPC.

### Switch rules

Priority is the OVN priority.
A higher number wins.

| Subnet | Direction | Priority | Match | Action |
|---|---|---|---|---|
| `tenant-workload` | from-lport | 3500 | `ct.new && ip4.dst == {P, service range}` | drop |
| `tenant-workload` | from-lport | 3500 | `arp.op == 1 && arp.tpa != <gateway>` | drop |
| `tenant-workload` | to-lport | 2500 | Source and destination are in the range, and neither is the gateway. | drop |
| `tenant-workload` | to-lport | 2500 | `ip6` | drop |
| `tenant-workload` | to-lport | 1000 | `ip4.src == {P}` | allow-related |
| `tenant-managed` | from-lport | 3500 | `ct.new && ip4.dst == {P}` | drop |
| `tenant-managed` | to-lport | 2500 | `ip6` | drop |
| `tenant-managed` | to-lport | 1000 | `ip4.src == {P}` | allow-related |

- The drop at 3500 is above the allow of the node port group (3000). Without it a pod could open a connection to its own node.
- `ct.new` means the first packet of a connection. A reply to a connection that the platform started, for example a kubelet probe, is not new and passes.
- The rule at 1000 makes OVN track the connections that no other rule tracks. It is below the NetworkPolicy default drop (2000), so it never opens what a policy closes.
- The ACL runs before load balancing. A Service address matches as the Service address. `tenant-managed` pods reach the API server only through the Service address, the first address of the service range (`10.96.0.1` with the default), because the management range is in P. They cannot use the address of a node.
- The drop of ARP requests that are not for the gateway stops address scans on the shared L2.
- Both Subnets are IPv4 only. The `ip6` drop at 2500 stops IPv6 between pods on the shared L2, which no IPv4 rule covers.
- `tenant-managed` has no rule between its pods. The pods of one instance must reach each other. Use a NetworkPolicy for each instance to separate tenants.

### Disable

Set `network.tenant-management.enabled` to `false`.
Bedrock removes the two Subnets and the attachment.
Fabric keeps a Subnet until no pod uses it.
Move or delete the pods first.
Bedrock removes only a `kube-system/vpc` attachment that it made.
It never removes an attachment of the same name from another source.

### NetworkPolicy enforcement

The setting `network.policy-enforcement` sets `networkPolicies.enforcement` of the Fabric chart.
`standard` is the default of the chart.
`standard` blocks all traffic that no policy allows.
`lax` also lets ARP, DHCP and ICMP through.
Fabric before the move to Bedrock used `lax`.
Look at `kubectl get networkpolicies -A` before you change the value.

### OVN database TLS

The setting `network.ovn-tls` sets `networking.enableSsl` of the Fabric chart.
A new cluster starts with TLS: when the cluster configuration omits `spec.network.fabric.ovnTLS`, `bedrock init` turns it on for a Fabric that is not installed yet and records `true` in `network.ovn-tls`.
Set `spec.network.fabric.ovnTLS: false` to start a new cluster with plain TCP.
The Setting default stays `false`, so a cluster that has no `network.ovn-tls` Setting keeps plain TCP when the operator applies a new release.
`bedrock init` creates the Secret `kube-system/fabric-tls` before it applies the Fabric manifests.
A new Secret holds a CA (10 years) and a client and server certificate (2 years).
Init keeps the key of the CA in the Secret `bedrock-pki/fabric-tls-ca`, and the operator renews the certificate from it 14 months before it expires (see [fabric-tls](runbooks/renew-certificates.md#fabric-tls)).
The rotation of the Fabric controller (`networking.kubeOvnTlsRotationInterval`) is off: it would replace the CA.
If the Secret already exists, init checks its key and certificates and keeps the existing data.
Init records the configured mode in `network.ovn-tls`.
On a retry with the field omitted, init keeps the mode of the installed Fabric workloads.
If TLS is on and the setting is empty, init records `true`.
Init keeps a setting value that an administrator already set.
Change the mode of an installed Fabric cluster with the Setting `network.ovn-tls`.

### How a change reaches the cluster

`network.policy-enforcement`, `network.ovn-tls` and the tunnel BFD timers `network.tunnel-bfd-detect-multiplier`, `network.tunnel-bfd-receive-interval-ms` and `network.tunnel-bfd-transmit-interval-ms` are values of the Fabric release.
Bedrock reads them when it renders the release, as for the other values of Fabric.
A change reaches the cluster the next time the operator applies its component set, or at the next `bedrock release apply`.
A change of `network.policy-enforcement` restarts the Fabric controller.
A change of `network.ovn-tls` restarts ovn-central, the controller, the monitor, the pinger and every ovs-ovn pod.
A change of a tunnel BFD timer restarts the Fabric controller; the hosts apply it to their tunnels without a restart.
The ovs-ovn update strategy is `OnDelete`, so the operator restarts the ovs-ovn pods node by node when it applies the component set.
Plan a window for `network.ovn-tls`.

### OVN database members

The OVN databases run in the Deployment `ovn-central` in `kube-system`.
It has one replica for each node with the label `fabric/role=master`.
Each control-plane node has this label.
The list of the node addresses is the variable `NODE_IPS` of the Deployment.

The operator compares `NODE_IPS` with the addresses of the nodes that have the label.
When they differ, the operator renders the `fabric` group of the release again and applies it.
This happens when a control-plane node joins, and when a node object is deleted.
It does not happen when the list is the same.
The operator records the applied list in the annotation `bedrock.cloudyfolks.io/fabric-masters-applied` of the Cluster, so each list is applied once.
This apply has no Helm hooks: the version of Fabric stays, so the `pre-upgrade` and `post-upgrade` Jobs of the chart run only when the operator applies a new release.

When the cluster grows from one node to three nodes, the new pods join the raft cluster through the address of the first node.
The pod on the first node keeps its database file and stays up until the two new members are ready.
The cluster keeps its data, and it always has a majority.

When a node object is deleted, the replica count goes down and the other pods restart one by one.
The raft cluster still lists the removed member.
Remove it with `ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound <server id>`, and the same for `ovnsb_db.ctl` and `OVN_Southbound`.
Find the server ID in the output of `cluster/status`.

To check a cluster with three nodes, make sure that `kubectl -n kube-system get deployment ovn-central` shows 3/3.
The output of `cluster/status` must list three servers for each database.

### kubectl ko

Bedrock installs `kubectl-ko`, the kubectl plugin of Fabric, to `/usr/local/bin/kubectl-ko` on every host.
`bedrock init` and `bedrock join` take it from the bundle, and `bedrock bundle install` installs the one of a new release.
The bundle build reads it out of the Fabric image of the release, pinned by digest, so it has the version of the Fabric that runs.
`bundle.yaml` records the image and the SHA-256 of the script (`kubectlKo`); every install checks it.
An install without a bundle (`--bundle` not set) installs no `kubectl-ko`.

The plugin needs `kubectl` on the `PATH` and an admin kubeconfig (see the wrapper in the [datacenter install guide](install-datacenter.md)):

```
kubectl ko nb status
kubectl ko sb status
kubectl ko nb stale     # raft members that are no node any more
kubectl ko nb backup
```

## Client address

Traefik runs on each control-plane node, and the Service of Traefik uses `externalTrafficPolicy: Local`.
The VIP always sits on a node that has a Traefik pod, and the pod sees the real source address of each client.
The Service of Traefik has the address of the API VIP.
kube-vip elects the leader for Services with the lease of the control plane (`svc_leasename: plndr-cp-lock` in the DaemonSet), so the node that holds the API VIP also announces the Service.
With two leases, the two leaders can be on two nodes after a failover, and both nodes then answer ARP for the VIP.
With the policy `Cluster`, all clients would look like one node address.
The Setting `registry.admin-allow-cidrs` and the rate limit of the public object storage route (`objectstorage.rate-limit`) use the source address.
Without the policy `Local`, they would act on the node address and not on the client.

## Run a second ingress

The Traefik of Bedrock reads IngressRoutes, Middlewares, ServersTransports and Ingresses only in the namespaces `traefik`, `bedrock-system`, `bedrock-registry`, `cdi` and `rook-ceph`. These are the namespaces where Bedrock renders its own routes: the panel and API host, the sign-in host, the upload host, the registry and the public object storage host. A route in any other namespace is ignored by Bedrock. To run a second Traefik for your own workloads, install it in its own namespace with its own IngressClass and its own entry points, and give it only the namespaces of your workloads. Do not put your routes in the namespaces above, because the Traefik of Bedrock serves them there. The second Traefik must not read those namespaces either, or it serves the routes of Bedrock too.

## Settings

| Key | Default | Meaning |
|---|---|---|
| `network.eip-mode` | `l2` | How elastic IPs reach the physical network: `l2` or `bgp`. |
| `network.provider-networks` | empty | JSON list of provider networks with name, interface, vlan, cidr, gateway, excludeIPs, role, providerName and vlanInterfaces. |
| `network.bgp.local-asn` | empty | Local AS number of the FRR agent. |
| `network.bgp.router-id` | empty | Must stay empty. One cluster-wide router id gave every gateway node the same id, which BGP peers refuse; each gateway node uses its InternalIP. To choose the id of a node, set the Node annotation `fabric.cloudyfolks.io/bgp_router_id` (Fabric v1.2.9 and later) with a different address on each gateway node. |
| `network.bgp.peers` | empty | Comma list of `<ipv4>@<asn>`. |
| `network.bgp.transit-network` | empty | Provider network that carries the router ports in bgp mode. |
| `network.bgp.bfd` | `true` | Enable BFD on the BGP peers of the FRR agent. The Fabric `Vpc` of a Network in bgp mode always has BFD, and this Setting does not change it. |
| `network.bgp.bfd-detect-multiplier` | empty | BFD packets that may be lost before a session goes down, from 2 to 255. Empty keeps the FRR default 3. |
| `network.bgp.bfd-receive-interval-ms` | empty | Shortest interval in milliseconds, from 10 to 60000, at which a gateway node wants BFD packets. Empty keeps the FRR default 300. |
| `network.bgp.bfd-transmit-interval-ms` | empty | Shortest interval in milliseconds, from 10 to 60000, at which a gateway node sends BFD packets. Empty keeps the FRR default 300. |
| `network.bgp.password-secret` | empty | Name of a Secret in `bedrock-system` whose key `password` is the TCP-MD5 password of every BGP peer. Empty uses no password. See [BGP password](#bgp-password). |
| `network.bgp.hold-time` | `9s` | BGP hold time in whole seconds, from `3s` to `300s`. A peer refuses a hold time of `1s` or `2s`. |
| `network.bgp.keepalive-time` | `3s` | BGP keepalive time in whole seconds, from `1s` to `300s`. |
| `network.bgp.graceful-restart` | `true` | Keep the BGP routes while a peer restarts. |
| `network.bgp.advertise-filter` | empty | Comma list of `<cidr> ge <n> le <n>` entries. The mask length must not be more than `ge`, and `ge` must not be more than `le`, which is at most 32. The agent advertises only the matching routes and the ElasticIP routes. Empty advertises only the ElasticIP routes. |
| `network.bgp.redistribute-tables` | empty | Comma list of host routing table ids from 1 to 999. 253, 254 and 255 are reserved. Ids from 1000 up are the VRF ids of the VPCs, and the agent refuses a host table that equals one of them. The list must not hold a VRF id that a Network pins in `spec.vrfId`. |
| `network.dns-servers` | empty | Comma list of IPv4 resolvers that DHCP gives to guests. A Subnet that sets `dnsServers` uses its own list. Empty uses `network.services.resolver`. |
| `network.load-balancer.cidr` | `100.69.0.0/24` | IPv4 network of the load balancer plane. Every Network gets one hidden Fabric Subnet with this range, and internal load balancers take their virtual addresses there. Bedrock reserves it, so no Network range and no Subnet can overlap it. Set it before the first Network exists. BGP never advertises it. |
| `network.load-balancer.default-health-check` | `false` | Whether a TCP listener of a LoadBalancer without `healthCheck` gets the Fabric health check. A listener that sets `healthCheck` keeps its own choice, and a UDP listener without it is never checked. `bedrock init` sets `true` on a new cluster; a cluster without the Setting keeps `false`. See [Load balancers](#load-balancers). |
| `network.load-balancer.gateway` | `100.69.0.1` | IPv4 address of the plane gateway. It must be inside `network.load-balancer.cidr` and must not be its network or broadcast address. |
| `network.tenant-management.enabled` | `false` | Create the Subnets `tenant-workload` and `tenant-managed` in the default VPC, with their switch ACLs, and the NetworkAttachmentDefinition `kube-system/vpc`. `false` removes them. See [Tenant management subnets](#tenant-management-subnets). |
| `network.tenant-management.workload-cidr` | `100.72.0.0/13` | IPv4 network of `tenant-workload`. The gateway is its first host address. Bedrock reserves it. |
| `network.tenant-management.managed-cidr` | `100.80.0.0/13` | IPv4 network of `tenant-managed`. The gateway is its first host address. Bedrock reserves it. |
| `network.policy-enforcement` | `standard` | NetworkPolicy enforcement of Fabric: `standard` blocks all traffic that no policy allows, `lax` also lets ARP, DHCP and ICMP through. A change reaches the cluster when the operator applies its component set. |
| `network.ovn-tls` | `false` (`bedrock init` records `true` on a new cluster) | Encrypt the OVN database connections of Fabric with TLS. A change reaches the cluster when the operator applies its component set and restarts all OVN components. See [OVN database TLS](#ovn-database-tls). |
| `network.tunnel-bfd-detect-multiplier` | empty | BFD packets on the Geneve tunnels that may be lost before a host counts as dead and another gateway host takes over its gateway ports, from 2 to 255. Empty keeps the OVS default 3. See [gateway failover](network-reference.md#gateway-failover). |
| `network.tunnel-bfd-receive-interval-ms` | empty | Shortest interval in ms, from 100 to 60000, at which a host wants BFD packets on the tunnels. Empty keeps the OVS default 1000. Detection takes about the multiplier times the larger interval. |
| `network.tunnel-bfd-transmit-interval-ms` | empty | Shortest interval in ms, from 100 to 60000, at which a host sends BFD packets on the tunnels. Empty keeps the OVS default 100. |
| `network.peering.range` | `169.254.0.0/16` | IPv4 network from which each NetworkPeering without `connectCIDR` gets a /30 connect network. The prefix must be 30 or shorter. |
| `network.services.provider-network` | empty | Name of the provider network with the role `services`. Every external Network attaches to it. Empty turns the services plane off. |
| `network.services.identity-range` | empty | IPv4 network inside the services provider network. Each Network gets one address from it for source NAT. The prefix must be 30 or shorter. |
| `network.services.resolver` | empty | IPv4 address of the resolver on the services plane. DHCP gives it to guests when `network.dns-servers` is empty. |
| `network.egress.addresses` | empty | Ordered comma list of up to 16 distinct IPv4 addresses for [shared egress](#shared-egress). Empty turns it off. |
| `network.egress.provider-network` | empty | DNS label of the tenant provider network. Its CIDR and `excludeIPs` must contain all shared addresses. |
| `network.egress.router-address` | empty | IPv4 address in the first /24 of the services provider network, distinct from its gateway and the resolver. |
| `network.egress.block-prefix` | `26` | Prefix length for blocks of services identities, from 20 to 30. It must be at least the prefix length of `network.services.identity-range` and at most 12 bits longer (4096 blocks). |
| `network.egress.vrf-id` | empty | VRF ID for the shared egress router. Required whenever `network.egress.addresses` is nonempty. Choose an unused ID from 1 to 65535, excluding 253 to 255 and all IDs in `network.bgp.redistribute-tables`. |
| `network.egress.managed-cidr` | `100.88.0.0/16` | IPv4 range of the managed subnet. The prefix must be 30 or shorter. No Network range or Subnet may overlap it while shared egress is enabled. |
| `network.egress.managed-address` | empty | Optional IPv4 address for source NAT of the managed subnet. It must be in the tenant provider network's `excludeIPs` and distinct from all addresses in `network.egress.addresses`. |
| `network.egress.blocked-ports` | `25` | Comma list of distinct TCP destination ports from 1 to 65535 to block on shared egress. `none` blocks no ports. |
| `network.reserved-cidrs` | `100.64.0.0/10` | Comma list of IPv4 networks. No Network range and no Subnet can overlap them. They belong to the platform planes. The load balancer plane and the managed subnet of enabled shared egress are also reserved. Subnets must also avoid the cluster join range and enabled tenant management ranges. |
| `network.subnet-allowed-ranges` | `10.0.0.0/8,172.16.0.0/12,192.168.0.0/16` | Comma list of IPv4 networks. Every Subnet must be inside one of them. Use `0.0.0.0/0` to allow every address. |
| `network.mtu` | empty | MTU in bytes, from 576 to 9000, of every Subnet that sets no `mtu`. Empty lets Fabric choose. A running guest learns a new value at its next DHCP lease, and the pod interface of a VM keeps its MTU until the VM restarts. |

`bedrock init` writes `network.eip-mode` and `network.provider-networks` from the cluster configuration.
A provider network can have an `excludeIPs` list.
Fabric does not give out these addresses.

## How to read conditions

Read the reason of the `Ready` condition.
Then take the action in the table.

| Reason | Meaning and action |
|---|---|
| `AddressInUse` | An older ElasticIP holds this address, or, on a VM, another VM or another Fabric IP in the Subnet holds the pinned address. Choose another address. |
| `AddressOutsideProviderNetwork` | The address is not in the provider network. Choose an address in its CIDR. |
| `AddressOutsideSubnet` | The pinned address of a VM network is not in the Subnet CIDR. Choose an address in the CIDR. |
| `AddressReserved` | The address is the gateway, the network address, the broadcast address or an excluded address of the provider network or of the Subnet. Choose another one. |
| `Allocating` | Fabric has not given an address yet. Wait. |
| `Applied` | The Subnet is programmed. No action. |
| `Attached` | The ElasticIP is attached to its target. No action. |
| `BGPNotConfigured` | Bgp mode misses a Setting. Set the keys that the message names. |
| `CIDRReserved` | The Network or Subnet overlaps a range in `network.reserved-cidrs`, the load balancer plane or the managed subnet of shared egress when enabled. A Subnet can also overlap a provider network, the join subnet or a management range. Use another CIDR. A provisioned Subnet or Network shows the same text in the condition `RangePolicy`, and it stays `Ready`. |
| `CIDROutsideNetwork` | The Subnet CIDR is not inside any range of the Network. Use another CIDR, or add a range to `cidrs` of the Network. |
| `CIDROutsideAllowedRanges` | The Subnet CIDR is not inside a range of `network.subnet-allowed-ranges`. Use another CIDR, or ask an administrator to change the Setting. A provisioned Subnet shows the same text in the condition `RangePolicy`, and it stays `Ready`. |
| `CIDROverlap` | An older Subnet overlaps this one, or a NetworkPeering joins Networks whose ranges overlap or repeat a route. Use another CIDR, or do not peer these Networks. |
| `ConnectCIDRInUse` | An older NetworkPeering holds the connect network, or `network.peering.range` has no free /30. Set another `connectCIDR`, or widen the range. |
| `Connected` | The external connection works. No action. |
| `ElasticIPNotFound` | The ElasticIP of the LoadBalancer or of the InternetGateway does not exist, or it is being deleted. Create it. |
| `ElasticIPNotReady` | The ElasticIP is not ready. Wait or fix the ElasticIP. |
| `ExcludeIPsInvalid` | An excluded address or range is wrong. Use addresses inside the CIDR and ascending ranges. |
| `ExternalNotConnected` | The Vpc has no working external port. Check the Network and the gateway nodes. |
| `FRRAgentMissing` | No fabric-frr pod is ready on a gateway node. Give a Host the role `fabric-gateway` and check the DaemonSet `kube-system/fabric-frr`. |
| `FabricConflict` | A Fabric object with this name belongs to another owner. Rename the Bedrock object. |
| `FabricNotReady` | Fabric has not finished. Wait. If it stays, read the message. |
| `GatewayExists` | An older InternetGateway already serves this Network. Delete one of the two. |
| `GatewayInvalid` | The gateway is outside the CIDR or is the network or broadcast address. Use a usable address. |
| `InUse` | VMs, Containers or addresses still use the object. Delete or change them first. |
| `InvalidRecords` | A DNS record has a bad name or address. Fix the record. |
| `InvalidRules` | A security group rule is wrong. Use one of cidr and securityGroupRef, valid ports and a known protocol. |
| `NamespaceNotLabeled` | The namespace is not a project namespace. Create the object in a project namespace. |
| `NetworkNotOwned` | The Network belongs to another tenant. Use a Network of your tenant. |
| `NetworkNotExternal` | The Network has no external connection. Set `enableExternal` on the Network. |
| `NetworkNotFound` | The Network does not exist. Fix `networkRef`. |
| `NetworkNotReady` | The Network is not ready. Wait. |
| `NoPoolCapacity` | The ElasticIP names no provider network, and every `tenant` provider network is full or none exists. Add addresses or a `tenant` provider network. For a Network, `network.services.identity-range` has no free address. Widen the range. The operator checks again every few seconds. |
| `NoProviderNetwork` | The Network wants an external connection and no provider network exists. In L2 mode a provider network of the role `tenant` must exist. Set `network.provider-networks`. |
| `NoReadyPods` | A Container target has no ready pod. The rule stays with no endpoint for it. Wait for the pods, or look at the Container. |
| `NoTargets` | No target has an address yet. Wait for the VMs. |
| `NotAttached` | No Subnet names this zone in `dnsZoneRef`. Set `dnsZoneRef` on a Subnet. |
| `PeeringExists` | An older NetworkPeering already joins these two Networks. Delete this one. |
| `Pending` | Fabric has not connected the Network or the peering yet. Wait. |
| `Programmed` | Fabric has the object. No action. |
| `RefNotFound` | A rule names a security group that does not exist, or an InternetGateway names a Subnet that does not exist. Create it or fix the reference. |
| `QuotaExceeded` | The tenant already has as many ElasticIPs as `quota.elasticIPs` allows. Delete an ElasticIP or raise the quota of the tenant. The operator checks again when the quota or the count changes. |
| `Reserved` | The ElasticIP holds an address and has no target. No action. |
| `ServicesNotConfigured` | The services plane misses a Setting or a Setting is wrong. Set the keys that the message names. The Vpc keeps its other entries. |
| `TargetMismatch` | The target does not point back to this object. Fix the reference. |
| `TargetInUse` | An older ElasticIP already uses this VM interface. Delete one of the two ElasticIPs. |
| `TargetNetworkMismatch` | The targets are on more than one Network, or the Subnet of an InternetGateway is on another Network. Use targets of one Network. |
| `TargetNotFound` | The target does not exist. Fix the target. |
| `TargetPortsDiffer` | A listener has targets with different ports. Use one port. |
| `Terminating` | The object waits for its children. Delete the children first. |
| `UnknownProviderNetwork` | The provider network is not in `network.provider-networks`. Use a known name. |
| `Unsupported` | A Fabric kind is missing, a rule needs IPv6, or the request cannot be done. Read the message. |
| `VpcPending` | Fabric has not finished the Vpc. Wait. |
| `VpcReady` | The Vpc works. No action. |
| `VRFInUse` | Another Network or a Fabric Vpc holds the VRF id that `spec.vrfId` pins. Pin another id, or free the id. |
| `VRFReserved` | The VRF id that `spec.vrfId` pins is a host table in `network.bgp.redistribute-tables`. Pin another id, or remove the table from the Setting. A provisioned Network shows the same text in the condition `VRFPolicy`, and it stays `Ready`. |
| `WaitingForDefaultSecurityGroup` | Fabric has not programmed the default security group of the namespace yet. Wait. |
| `WaitingForAddress` | A VM has no address yet. Wait for the VM to start. |

## Limits

- Only IPv4 works.
- Network ranges and Subnet CIDRs must avoid `network.reserved-cidrs`, the load balancer plane (`network.load-balancer.cidr`) and, while shared egress is enabled, the managed subnet (`network.egress.managed-cidr`).
- A wide Network range can include a provider network or the join subnet. Individual Subnets must also avoid provider networks, the join subnet, enabled tenant management ranges, the API address and node addresses. The operator does not check the pod and service ranges, because tenant VPCs are isolated. The management range is known only as single addresses.
- A VM without an ElasticIP needs shared egress or an InternetGateway that covers its Subnet for outbound internet access.
- At most one InternetGateway serves a Network. A ready gateway scoped to one Subnet disables shared egress for all Subnets of the Network.
- A health check is on or off. The timing fields of `healthCheck` are not used.
- L2 mode has one default route, to the first `tenant` provider network by name.
- You cannot change the elastic IP mode on a cluster that has ElasticIPs.

## Upgrade notes

Internal load balancers move to the load balancer plane.
After the upgrade, every internal LoadBalancer gets a new virtual address from `<network>-lb`, so the address of the LoadBalancer changes.
Bedrock deletes the old `Vip` and writes a new one with a new name.
Update every client, DNS record and firewall rule that holds the old address.
List the addresses before the upgrade with `kubectl get vips -l network.bedrock.cloudyfolks.io/managed=true`.
A cluster that runs no internal LoadBalancer has no change.

The Network controller is now the only writer of the `vpcPeerings`, `staticRoutes` and `extraExternalSubnets` of a Fabric `Vpc` that a Network owns.
It writes each list as a whole from the Network, its `NetworkPeering` objects and its `spec.staticRoutes`.
A peering or a route that someone added to the Vpc by hand is removed at the next reconcile.
Before the upgrade, list them with `kubectl get vpcs -o yaml`.
Move every one of them to a `NetworkPeering` or to `spec.staticRoutes` of the Network.
An entry of `extraExternalSubnets` that the Vpc already has stays.

The services resolver becomes the default DNS server of guests.
When `network.services.resolver` is set, a Subnet with no `dnsServers` and an empty `network.dns-servers` gives the resolver to its guests through DHCP.
A running guest takes it at its next DHCP lease.
Before the upgrade, set `network.dns-servers` to the resolvers that the guests use now, so the default does not change.

An empty `network.bgp.advertise-filter` now advertises only the ElasticIP routes.
Before, a BGP cluster with no ElasticIP and an empty filter advertised all routes.
After this release, such a cluster stops advertising its tenant routes.
Set `network.bgp.advertise-filter` to the prefixes that you want to advertise, to keep them.

The settings `network.tenant-management.enabled`, `network.policy-enforcement` and `network.ovn-tls` keep the behavior of earlier releases by default.
`network.policy-enforcement` is `standard`, as in the chart.
A cluster that ran with `lax` before must set `lax` to keep its enforcement.

A Network whose name starts with a digit gets a Vpc named `v-<name>`, because Fabric builds OVN address set names from the Vpc name and they must start with a letter.
A Network that never became ready under the old name left a Vpc and a Subnet named with the bare Network name, and Fabric cannot delete them.
After the upgrade, Bedrock deletes the Network by the new names, and the sweep removes the old objects when Fabric can delete them.
If a `Vpc` or `Subnet` with a digit-leading name stays in `kubectl get vpcs,subnets.fabric.cloudyfolks.io`, remove its finalizers once with `kubectl patch <kind> <name> --type merge -p {metadata:{finalizers:null}}`.

## Inspect Fabric

List the Fabric objects of Bedrock:

```
kubectl get vpcs,subnets.fabric.cloudyfolks.io,ovn-eips,ovn-fips,ovn-snat-rules -l network.bedrock.cloudyfolks.io/managed=true
```

Read the NAT rules of a Vpc:

```
kubectl -n kube-system exec deployment/ovn-central -- ovn-nbctl lr-nat-list <vpc>
```
