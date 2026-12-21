package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type PlatformSpec struct {
	Host string `json:"host"`
	// +kubebuilder:validation:Enum=SelfSigned;LetsEncrypt;Custom
	// +optional
	TLSMode string `json:"tlsMode,omitempty"`
}

const (
	ProviderRoleTenant   = "tenant"
	ProviderRolePlatform = "platform"
	ProviderRoleTransit  = "transit"
	ProviderRoleServices = "services"
)

type ProviderNetworkSpec struct {
	Name      string `json:"name"`
	Interface string `json:"interface"`
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	ProviderName string `json:"providerName,omitempty"`
	// +optional
	Vlan    int32  `json:"vlan,omitempty"`
	CIDR    string `json:"cidr"`
	Gateway string `json:"gateway"`
	// +optional
	// +listType=set
	ExcludeIPs []string `json:"excludeIPs,omitempty"`
	// +kubebuilder:validation:Enum=tenant;platform;transit;services
	// +optional
	Role string `json:"role,omitempty"`
	// VlanInterfaces are host VLAN interfaces on Interface, such as
	// bond0.10 for the management network of a host with one bond. They
	// stay kernel VLAN devices with their addresses: the kernel delivers
	// their VLAN before the OVS bridge of Interface, so they keep working
	// while Interface is a bridge port. Bedrock accepts such an interface as
	// managementInterface and keeps provider networks off its VLAN id; it
	// does not pass the list to Fabric. Each name is <interface>.<vlan id>.
	// Provider networks on the same interface share the list. See
	// docs/network-reference.md for the one-bond layout.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^[a-zA-Z0-9_-]+\.[0-9]{1,4}$`
	// +kubebuilder:validation:items:MaxLength=15
	// +listType=set
	// +optional
	VlanInterfaces []string `json:"vlanInterfaces,omitempty"`
}

type FabricSpec struct {
	// PodCIDR is the pod network, default 10.16.0.0/16. It is set at
	// install and cannot change later.
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
	// ServiceCIDR is the service network, default 10.96.0.0/12. The cluster
	// DNS Service takes its tenth address. It is set at install and cannot
	// change later.
	// +optional
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
	// JoinCIDR is the Fabric join network between the nodes and the pods,
	// default 100.64.0.0/16. It is set at install and cannot change later.
	// +optional
	JoinCIDR string `json:"joinCIDR,omitempty"`
	OVNTLS   *bool  `json:"ovnTLS,omitempty"`
	// +kubebuilder:validation:Enum=bgp;l2
	// +optional
	EIPMode string `json:"eipMode,omitempty"`
	// +optional
	ProviderNetworks []ProviderNetworkSpec `json:"providerNetworks,omitempty"`
}

type ClusterNetworkSpec struct {
	ManagementInterface string `json:"managementInterface"`
	// +optional
	StorageVlan int32 `json:"storageVlan,omitempty"`
	// +optional
	MigrationVlan int32 `json:"migrationVlan,omitempty"`
	// +optional
	Fabric FabricSpec `json:"fabric,omitempty"`
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9000
	// +optional
	PodMTU int32 `json:"podMTU,omitempty"`
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="managementCIDR must be a CIDR"
	// +optional
	ManagementCIDR string `json:"managementCIDR,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=interface
	// +kubebuilder:validation:MaxItems=16
	TenantLegs []TenantLegSpec `json:"tenantLegs,omitempty"`
}

type StorageSpec struct {
	// +optional
	Devices []string `json:"devices,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// +kubebuilder:validation:Enum=aes;aes256k
	// +optional
	CephxCipher string `json:"cephxCipher,omitempty"`
	// +optional
	Adopt *AdoptSpec `json:"adopt,omitempty"`
}

type AdoptSpec struct {
	FSID string `json:"fsid"`
	// +optional
	KeyFile  string         `json:"keyFile,omitempty"`
	Monitors []AdoptMonitor `json:"monitors"`
	Hosts    []AdoptHost    `json:"hosts"`
	Pools    AdoptPools     `json:"pools"`
	// +optional
	Cephx *runtime.RawExtension `json:"cephx,omitempty"`
}

type AdoptMonitor struct {
	ID      string `json:"id"`
	Node    string `json:"node"`
	Address string `json:"address"`
}

type AdoptHost struct {
	Node    string   `json:"node"`
	Devices []string `json:"devices"`
}

type AdoptPools struct {
	Block       string `json:"block"`
	Filesystem  string `json:"filesystem"`
	ObjectStore string `json:"objectStore"`
}

type VirtualizationSpec struct {
	// +optional
	Emulation bool `json:"emulation,omitempty"`
}

type BundleRegistrySpec struct {
	// +optional
	Bundle string `json:"bundle,omitempty"`
	// +optional
	Mirror string `json:"mirror,omitempty"`
}

type DNSSpec struct {
	// +optional
	Upstreams []string `json:"upstreams,omitempty"`
}

type EgressSpec struct {
	// +optional
	HTTPProxy string `json:"httpProxy,omitempty"`
	// +optional
	NoProxy []string `json:"noProxy,omitempty"`
	// +optional
	DNS01Nameservers []string `json:"dns01Nameservers,omitempty"`
}

type HostDefaults struct {
	// +optional
	Management bool `json:"management,omitempty"`
	// MaintenanceWindow sets the window for automatic k0s
	// certificate renewal on the initial host (for example, "Sun 02:00-04:00").
	// +optional
	MaintenanceWindow string `json:"maintenanceWindow,omitempty"`
}

type ClusterConfigSpec struct {
	Version string  `json:"version"`
	API     APISpec `json:"api"`
	// +optional
	Platform PlatformSpec       `json:"platform,omitempty"`
	Network  ClusterNetworkSpec `json:"network"`
	Storage  StorageSpec        `json:"storage"`
	// +optional
	Virtualization VirtualizationSpec `json:"virtualization,omitempty"`
	// +optional
	Registry BundleRegistrySpec `json:"registry,omitempty"`
	// +optional
	Encryption EncryptionSpec `json:"encryption,omitempty"`
	// +optional
	DNS DNSSpec `json:"dns,omitempty"`
	// +optional
	Egress EgressSpec `json:"egress,omitempty"`
	// +optional
	Addons map[string]bool `json:"addons,omitempty"`
	// +optional
	Host HostDefaults `json:"host,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=control-plane;ceph-osd;fabric-gateway;workload
	Roles []string `json:"roles"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
type ClusterConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ClusterConfigSpec `json:"spec"`
}

func init() {
	SchemeBuilder.Register(&ClusterConfig{})
}
