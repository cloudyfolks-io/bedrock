package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The public address of the platform.
type PlatformSpec struct {
	// The domain of the platform.
	Host string `json:"host"`
	// SelfSigned, LetsEncrypt or Custom.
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

// A physical network that carries external traffic.
type ProviderNetworkSpec struct {
	// The name of the network.
	Name string `json:"name"`
	// The host interface of the network.
	Interface string `json:"interface"`
	// The name of the provider network in Fabric.
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	ProviderName string `json:"providerName,omitempty"`
	// The VLAN id.
	// +optional
	Vlan int32 `json:"vlan,omitempty"`
	// The address range.
	CIDR string `json:"cidr"`
	// The gateway address.
	Gateway string `json:"gateway"`
	// Addresses that are never assigned.
	// +optional
	// +listType=set
	ExcludeIPs []string `json:"excludeIPs,omitempty"`
	// tenant, platform, transit or services.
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

// The settings of the network layer.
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
	// Encrypt the control traffic of the network.
	OVNTLS *bool `json:"ovnTLS,omitempty"`
	// How public addresses are announced: bgp or l2.
	// +kubebuilder:validation:Enum=bgp;l2
	// +optional
	EIPMode string `json:"eipMode,omitempty"`
	// The physical networks for external traffic.
	// +optional
	ProviderNetworks []ProviderNetworkSpec `json:"providerNetworks,omitempty"`
}

// The network of the cluster.
type ClusterNetworkSpec struct {
	// The host interface for management traffic.
	ManagementInterface string `json:"managementInterface"`
	// The VLAN id of storage traffic.
	// +optional
	StorageVlan int32 `json:"storageVlan,omitempty"`
	// The VLAN id of live migration traffic.
	// +optional
	MigrationVlan int32 `json:"migrationVlan,omitempty"`
	// The settings of the network layer.
	// +optional
	Fabric FabricSpec `json:"fabric,omitempty"`
	// The MTU of the pod network.
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9000
	// +optional
	PodMTU int32 `json:"podMTU,omitempty"`
	// The range of the management network.
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="managementCIDR must be a CIDR"
	// +optional
	ManagementCIDR string `json:"managementCIDR,omitempty"`
	// Host interfaces that reach tenant networks.
	// +optional
	// +listType=map
	// +listMapKey=interface
	// +kubebuilder:validation:MaxItems=16
	TenantLegs []TenantLegSpec `json:"tenantLegs,omitempty"`
}

// The storage of the cluster.
type StorageSpec struct {
	// The devices of the first host that Ceph uses.
	// +optional
	Devices []string `json:"devices,omitempty"`
	// The number of copies of the data.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Replicas int32 `json:"replicas,omitempty"`
	// The cipher of Ceph keys: aes or aes256k.
	// +kubebuilder:validation:Enum=aes;aes256k
	// +optional
	CephxCipher string `json:"cephxCipher,omitempty"`
	// An existing Ceph cluster to take over.
	// +optional
	Adopt *AdoptSpec `json:"adopt,omitempty"`
}

// An existing Ceph cluster to take over.
type AdoptSpec struct {
	// The fsid of the Ceph cluster.
	FSID string `json:"fsid"`
	// A file with the keys of the Ceph cluster.
	// +optional
	KeyFile string `json:"keyFile,omitempty"`
	// The monitors of the cluster.
	Monitors []AdoptMonitor `json:"monitors"`
	// The hosts with storage devices.
	Hosts []AdoptHost `json:"hosts"`
	// The pools to use.
	Pools AdoptPools `json:"pools"`
	// Ceph authentication settings to keep.
	// +optional
	Cephx *runtime.RawExtension `json:"cephx,omitempty"`
}

// A Ceph monitor.
type AdoptMonitor struct {
	// The monitor ID.
	ID string `json:"id"`
	// The host of the monitor.
	Node string `json:"node"`
	// The address of the monitor.
	Address string `json:"address"`
}

// A host with Ceph devices.
type AdoptHost struct {
	// The host.
	Node string `json:"node"`
	// Its devices.
	Devices []string `json:"devices"`
}

// The Ceph pools to use.
type AdoptPools struct {
	// The pool of block volumes.
	Block string `json:"block"`
	// The file system.
	Filesystem string `json:"filesystem"`
	// The object store.
	ObjectStore string `json:"objectStore"`
}

// The settings of virtualization.
type VirtualizationSpec struct {
	// Run VMs without hardware virtualization.
	// +optional
	Emulation bool `json:"emulation,omitempty"`
}

// Where the images of the release come from.
type BundleRegistrySpec struct {
	// The path of a release bundle.
	// +optional
	Bundle string `json:"bundle,omitempty"`
	// A registry mirror.
	// +optional
	Mirror string `json:"mirror,omitempty"`
}

// The DNS settings.
type DNSSpec struct {
	// The DNS servers that the cluster forwards to.
	// +optional
	Upstreams []string `json:"upstreams,omitempty"`
}

// How the cluster reaches outside services.
type EgressSpec struct {
	// An HTTP proxy for outgoing requests.
	// +optional
	HTTPProxy string `json:"httpProxy,omitempty"`
	// Destinations that bypass the proxy.
	// +optional
	NoProxy []string `json:"noProxy,omitempty"`
	// The name servers that certificate DNS checks use.
	// +optional
	DNS01Nameservers []string `json:"dns01Nameservers,omitempty"`
}

// Settings of the first host.
type HostDefaults struct {
	// Whether Bedrock manages its operating system.
	// +optional
	Management bool `json:"management,omitempty"`
	// MaintenanceWindow sets the window for automatic k0s
	// certificate renewal on the initial host (for example, "Sun 02:00-04:00").
	// +optional
	MaintenanceWindow string `json:"maintenanceWindow,omitempty"`
}

// The settings of a new cluster.
type ClusterConfigSpec struct {
	// The Bedrock version.
	Version string `json:"version"`
	// The address of the Kubernetes API.
	API APISpec `json:"api"`
	// The public address of the platform.
	// +optional
	Platform PlatformSpec `json:"platform,omitempty"`
	// The network.
	Network ClusterNetworkSpec `json:"network"`
	// The storage.
	Storage StorageSpec `json:"storage"`
	// Virtualization settings.
	// +optional
	Virtualization VirtualizationSpec `json:"virtualization,omitempty"`
	// Where the images come from.
	// +optional
	Registry BundleRegistrySpec `json:"registry,omitempty"`
	// Encryption of Kubernetes secrets.
	// +optional
	Encryption EncryptionSpec `json:"encryption,omitempty"`
	// DNS settings.
	// +optional
	DNS DNSSpec `json:"dns,omitempty"`
	// Outgoing traffic settings.
	// +optional
	Egress EgressSpec `json:"egress,omitempty"`
	// Which optional components to install.
	// +optional
	Addons map[string]bool `json:"addons,omitempty"`
	// Settings of the first host.
	// +optional
	Host HostDefaults `json:"host,omitempty"`
	// The roles of the first host.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:items:Enum=control-plane;ceph-osd;fabric-gateway;workload
	Roles []string `json:"roles"`
}

// The configuration file of bedrock init.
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
