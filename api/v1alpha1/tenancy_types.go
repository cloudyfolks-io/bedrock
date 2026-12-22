package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	MemberRoleOwner  = "owner"
	MemberRoleEditor = "editor"
	MemberRoleViewer = "viewer"
)

// Limits or usage of a tenant.
type TenantQuota struct {
	// vCPUs.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// Storage capacity.
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`
	// Public addresses.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ElasticIPs *int32 `json:"elasticIPs,omitempty"`
	// Projects.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Projects *int32 `json:"projects,omitempty"`
}

// The private network of a tenant.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.vrfId) || (has(self.vrfId) && self.vrfId == oldSelf.vrfId)",message="vrfId is immutable once set"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.vrfId) || !has(self.vrfId)",message="vrfId can only be set when the Tenant is created"
type TenantNetworkSpec struct {
	// The IPv4 range of the network of the tenant.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="vpcCIDR must be a CIDR"
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || (cidr(self).ip().family() == 4 && cidr(self).prefixLength() <= 24)",message="vpcCIDR must be IPv4 with a prefix length of at most 24"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="vpcCIDR is immutable"
	VPCCIDR string `json:"vpcCIDR"`
	// The VRF number for BGP routing.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:validation:XValidation:rule="self < 253 || self > 255",message="vrfId must not be a host routing table: 253, 254 and 255 are reserved"
	VrfID *int32 `json:"vrfId,omitempty"`
}

// The wanted state of the tenant.
type TenantSpec struct {
	// The name that people see.
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// The users and groups that own the tenant.
	// +optional
	// +listType=atomic
	Owners []SubjectRef `json:"owners,omitempty"`
	// The limits of the tenant.
	// +optional
	Quota TenantQuota `json:"quota,omitempty"`
	// The private network of the tenant.
	Network TenantNetworkSpec `json:"network"`
}

// The observed state of the tenant.
type TenantStatus struct {
	CommonStatus `json:",inline"`
	// The router of the tenant network.
	// +optional
	VPC string `json:"vpc,omitempty"`
	// The provider networks that the tenant may use.
	// +optional
	// +listType=set
	ProviderNetworks []string `json:"providerNetworks,omitempty"`
	// What the tenant uses now.
	// +optional
	Usage TenantQuota `json:"usage,omitempty"`
}

// A customer or organization that owns projects.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Display Name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="VPC",type=string,JSONPath=`.status.vpc`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 30",message="the name must have at most 30 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]+$')",message="the name must be lowercase letters and digits only"
type Tenant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              TenantSpec   `json:"spec"`
	Status            TenantStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type TenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Tenant `json:"items"`
}

// Limits or usage of a project.
type ProjectQuota struct {
	// vCPUs.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`
	// Memory.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
	// Storage capacity.
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`
	// Virtual machines.
	// +optional
	// +kubebuilder:validation:Minimum=0
	VMs *int32 `json:"vms,omitempty"`
	// Containers.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Containers *int32 `json:"containers,omitempty"`
	// Kubernetes clusters.
	// +optional
	// +kubebuilder:validation:Minimum=0
	KubernetesClusters *int32 `json:"kubernetesClusters,omitempty"`
	// Databases.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Databases *int32 `json:"databases,omitempty"`
	// Container registries.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Registries *int32 `json:"registries,omitempty"`
}

// A user or group with a role in a project.
type ProjectMember struct {
	// The user or group.
	Ref SubjectRef `json:"ref"`
	// owner, editor or viewer.
	// +kubebuilder:validation:Enum=owner;editor;viewer
	Role string `json:"role"`
}

// The wanted state of the project.
type ProjectSpec struct {
	// The Tenant of the project.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tenantRef is immutable"
	TenantRef string `json:"tenantRef"`
	// The name that people see.
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// The users and groups of the project.
	// +optional
	// +listType=atomic
	Members []ProjectMember `json:"members,omitempty"`
	// The limits of the project.
	// +optional
	Quota ProjectQuota `json:"quota,omitempty"`
}

// The observed state of the project.
type ProjectStatus struct {
	CommonStatus `json:",inline"`
	// The namespace that holds the objects of the project.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// The default Subnet of the project.
	// +optional
	Subnet string `json:"subnet,omitempty"`
	// What the project uses now.
	// +optional
	Usage ProjectQuota `json:"usage,omitempty"`
}

// A group of resources with its own members and limits.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenantRef`
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.status.namespace`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 30",message="the name must have at most 30 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
type Project struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ProjectSpec   `json:"spec"`
	Status            ProjectStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ProjectList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Project `json:"items"`
}

// The wanted state of the network.
// +kubebuilder:validation:XValidation:rule="has(self.cidr) != has(self.cidrs)",message="set exactly one of cidr and cidrs; cidrs replaces cidr"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.cidr) || (has(self.cidr) && self.cidr == oldSelf.cidr) || (has(self.cidrs) && oldSelf.cidr in self.cidrs)",message="cidr can only be replaced by a cidrs list that holds it"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.cidrs) || (has(self.cidrs) && oldSelf.cidrs.all(c, c in self.cidrs))",message="cidrs can only be added to"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.vrfId) || (has(self.vrfId) && self.vrfId == oldSelf.vrfId)",message="vrfId is immutable once set"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.vrfId) || !has(self.vrfId)",message="vrfId can only be set when the Network is created"
type NetworkSpec struct {
	// The Tenant of the network.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tenantRef is immutable"
	TenantRef string `json:"tenantRef"`
	// The IPv4 range of the network. Use it or cidrs.
	// +optional
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="cidr must be a CIDR"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="cidr is immutable"
	CIDR string `json:"cidr,omitempty"`
	// The IPv4 ranges of the network.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:items:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4 && string(cidr(self).masked()) == self",message="every cidrs entry must be a canonical IPv4 network"
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.all(b, a == b || !isCIDR(a) || !isCIDR(b) || !(cidr(a).containsCIDR(b) || cidr(b).containsCIDR(a))))",message="the cidrs must not overlap each other"
	CIDRs []string `json:"cidrs,omitempty"`
	// Connect the router of the network to the external network.
	// +optional
	EnableExternal bool `json:"enableExternal,omitempty"`
	// Shared gives outgoing internet access through a shared address. Private gives none.
	// +optional
	// +kubebuilder:validation:Enum=Shared;Private
	// +kubebuilder:default=Shared
	InternetAccess string `json:"internetAccess,omitempty"`
	// The VRF number for BGP routing.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:validation:XValidation:rule="self < 253 || self > 255",message="vrfId must not be a host routing table: 253, 254 and 255 are reserved"
	VrfID *int32 `json:"vrfId,omitempty"`
	// Extra routes of the router of the network.
	// +optional
	// +listType=map
	// +listMapKey=cidr
	// +kubebuilder:validation:MaxItems=64
	StaticRoutes []NetworkStaticRoute `json:"staticRoutes,omitempty"`
}

// A static route.
type NetworkStaticRoute struct {
	// The destination range.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4 && string(cidr(self).masked()) == self && self != '0.0.0.0/0'",message="cidr must be a canonical IPv4 network other than the default route"
	CIDR string `json:"cidr"`
	// The address that the traffic goes to.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="nextHop must be an IPv4 address"
	NextHop string `json:"nextHop"`
}

func (s NetworkSpec) Ranges() []string {
	if len(s.CIDRs) > 0 {
		return s.CIDRs
	}
	if s.CIDR != "" {
		return []string{s.CIDR}
	}
	return nil
}

// A Subnet of a network.
type NetworkSubnetStatus struct {
	// The namespace of the Subnet.
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
	// The name of the Subnet.
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// The range of the Subnet.
	// +kubebuilder:validation:MaxLength=43
	CIDR string `json:"cidr"`
}

// The observed state of the network.
type NetworkStatus struct {
	CommonStatus `json:",inline"`
	// The router of the network.
	// +optional
	VPC string `json:"vpc,omitempty"`
	// The Subnets of the network.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=512
	Subnets []NetworkSubnetStatus `json:"subnets,omitempty"`
	// The identity of the network towards the platform services.
	// +optional
	// +kubebuilder:validation:MaxLength=45
	ServicesIdentity string `json:"servicesIdentity,omitempty"`
	// How outgoing traffic leaves: Shared, Dedicated, Private or None.
	// +optional
	// +kubebuilder:validation:Enum=None;Shared;Dedicated;Private
	Egress string `json:"egress,omitempty"`
	// The public address that outgoing traffic leaves with.
	// +optional
	// +kubebuilder:validation:MaxLength=45
	EgressAddress string `json:"egressAddress,omitempty"`
}

// A private network with its own router.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=net
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenantRef`
// +kubebuilder:printcolumn:name="CIDR",type=string,JSONPath=`.spec.cidr`
// +kubebuilder:printcolumn:name="CIDRs",type=string,JSONPath=`.spec.cidrs`
// +kubebuilder:printcolumn:name="VPC",type=string,JSONPath=`.status.vpc`
// +kubebuilder:printcolumn:name="Egress",type=string,JSONPath=`.status.egress`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 30 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label of at most 30 characters"
// +kubebuilder:validation:XValidation:rule="!self.metadata.name.startsWith('provider-') && self.metadata.name != 'ovn-cluster'",message="the name is reserved for the Fabric underlay"
type Network struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              NetworkSpec   `json:"spec"`
	Status            NetworkStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type NetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Network `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Tenant{}, &TenantList{}, &Project{}, &ProjectList{}, &Network{}, &NetworkList{})
}
