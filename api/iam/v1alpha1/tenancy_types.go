package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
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
	// Storage capacity per VolumeType, by the name of the type. It counts in storage too.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(name, name.size() <= 40 && name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'))",message="a key must be the name of a volume type"
	// +kubebuilder:validation:XValidation:rule="self.all(name, !string(self[name]).startsWith('-'))",message="a limit must not be negative"
	StorageByType map[string]resource.Quantity `json:"storageByType,omitempty"`
	// Capacity of file shares. It counts in storage too.
	// +optional
	FileStorage *resource.Quantity `json:"fileStorage,omitempty"`
	// Storage of registry images, as the registry stores them. It does not count in storage.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!string(self).startsWith('-')",message="a limit must not be negative"
	RegistryStorage *resource.Quantity `json:"registryStorage,omitempty"`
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
	// Refuse new requests of users in every project of the tenant. Nothing is deleted.
	// +optional
	// +kubebuilder:default=false
	Suspended bool `json:"suspended,omitempty"`
}

// The observed state of the tenant.
type TenantStatus struct {
	commonv1.CommonStatus `json:",inline"`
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
// +kubebuilder:printcolumn:name="Suspended",type=boolean,JSONPath=`.spec.suspended`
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
	// Storage capacity per VolumeType, by the name of the type. It counts in storage too.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(name, name.size() <= 40 && name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$'))",message="a key must be the name of a volume type"
	// +kubebuilder:validation:XValidation:rule="self.all(name, !string(self[name]).startsWith('-'))",message="a limit must not be negative"
	StorageByType map[string]resource.Quantity `json:"storageByType,omitempty"`
	// Capacity of file shares. It counts in storage too.
	// +optional
	FileStorage *resource.Quantity `json:"fileStorage,omitempty"`
	// Storage of registry images, as the registry stores them. It does not count in storage.
	// +optional
	// +kubebuilder:validation:XValidation:rule="!string(self).startsWith('-')",message="a limit must not be negative"
	RegistryStorage *resource.Quantity `json:"registryStorage,omitempty"`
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
	// owner, editor, viewer or the name of a Role.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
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
	// Refuse new requests of users in the project. Nothing is deleted.
	// +optional
	// +kubebuilder:default=false
	Suspended bool `json:"suspended,omitempty"`
}

// The observed state of the project.
type ProjectStatus struct {
	commonv1.CommonStatus `json:",inline"`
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
// +kubebuilder:printcolumn:name="Suspended",type=boolean,JSONPath=`.spec.suspended`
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

func init() {
	SchemeBuilder.Register(&Tenant{}, &TenantList{}, &Project{}, &ProjectList{})
}
