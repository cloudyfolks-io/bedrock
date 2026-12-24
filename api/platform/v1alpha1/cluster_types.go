package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ClusterName = "cluster"

	AnnotationK0sCoreDNSTakeover = "bedrock.cloudyfolks.io/k0s-coredns-takeover"

	// ReasonApplyingRelease is the Progressing reason while the operator
	// applies its embedded release to a cluster that records another version.
	ReasonApplyingRelease = "ApplyingRelease"
	// ReasonOlderOperator is the Progressing reason of an operator whose
	// embedded release is older than the recorded cluster version.
	ReasonOlderOperator = "OlderOperator"

	ReasonWaitingForIdentity = "WaitingForIdentity"
	ReasonWaitingForHosts    = "WaitingForHosts"
	ReasonWaitingForQuorum   = "WaitingForQuorum"
	ReasonWaitingForOSDs     = "WaitingForOSDs"
	ReasonRenaming           = "Renaming"
	ReasonAdopted            = "Adopted"
	ReasonPoolSizeTooSmall   = "PoolSizeTooSmall"
	ReasonRenameFailed       = "RenameFailed"

	ConditionAvailable              = "Available"
	ConditionStorageReady           = "StorageReady"
	ConditionStorageAdopted         = "StorageAdopted"
	ConditionStorageCephxRestricted = "StorageCephxRestricted"
	ConditionStorageDeviceClass     = "StorageDeviceClass"
	ConditionStorageReplicas        = "StorageReplicas"
	ConditionVirtualizationReady    = "VirtualizationReady"
	ConditionPlatformReady          = "PlatformReady"
	ConditionAuthnReady             = "AuthnReady"
	ConditionUploadReady            = "UploadReady"
	ConditionProxyReady             = "ProxyReady"
	ConditionNodePortsScoped        = "NodePortsScoped"
	ConditionTenantLegsGuarded      = "TenantLegsGuarded"
	ConditionDNSReady               = "DNSReady"
	ConditionEgressReady            = "EgressReady"
	ConditionAlertReceiver          = "AlertReceiverConfigured"
	ConditionBackupTarget           = "BackupTargetConfigured"
	// ConditionBackupTargetAvailable mirrors the Velero
	// BackupStorageLocation of backup.target: False when Velero cannot use
	// the bucket (gone, wrong credentials, unreachable).
	ConditionBackupTargetAvailable = "BackupTargetAvailable"
)

// ReleaseBeingApplied reports whether the operator is applying its embedded
// release to the cluster.
func (c Cluster) ReleaseBeingApplied() bool {
	progressing := meta.FindStatusCondition(c.Status.Conditions, commonv1.ConditionProgressing)
	return progressing != nil && progressing.Status == metav1.ConditionTrue && progressing.Reason == ReasonApplyingRelease
}

// The address of the Kubernetes API.
type APISpec struct {
	// The virtual IP address.
	VIP string `json:"vip"`
	// How the address is announced: arp or bgp.
	// +kubebuilder:validation:Enum=arp;bgp
	// +kubebuilder:default=arp
	VIPMode string `json:"vipMode,omitempty"`
}

// The image registry settings.
type RegistrySpec struct {
	// A registry mirror.
	// +optional
	Mirror string `json:"mirror,omitempty"`
}

// A key management plugin.
type KMSSpec struct {
	// The unix socket of the plugin.
	// +kubebuilder:validation:Pattern=`^unix:///.+`
	Endpoint string `json:"endpoint"`
}

// Encryption of Kubernetes secrets.
type EncryptionSpec struct {
	// A key management plugin.
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`
	// rotate makes a new key, revert goes back to the previous one.
	// +kubebuilder:validation:Enum="";rotate;revert
	// +optional
	Action string `json:"action,omitempty"`
}

// A host interface that reaches tenant networks.
type TenantLegSpec struct {
	// The interface name.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+$`
	Interface string `json:"interface"`
	// The source ranges that may enter.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:items:XValidation:rule="isCIDR(self)",message="every allowSources entry must be a CIDR"
	// +kubebuilder:validation:items:XValidation:rule="!isCIDR(self) || cidr(self).prefixLength() > 0",message="allowSources must not match every address"
	AllowSources []string `json:"allowSources,omitempty"`
}

// The wanted state of the cluster.
// +kubebuilder:validation:XValidation:rule="(has(self.encryption) && has(self.encryption.kms)) == (has(oldSelf.encryption) && has(oldSelf.encryption.kms)) && (!(has(self.encryption) && has(self.encryption.kms)) || self.encryption.kms == oldSelf.encryption.kms)",message="encryption.kms is set at install and is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.storage) && has(self.storage.adopt)) == (has(oldSelf.storage) && has(oldSelf.storage.adopt)) && (!(has(self.storage) && has(self.storage.adopt)) || self.storage.adopt.fsid == oldSelf.storage.adopt.fsid)",message="storage.adopt cannot be added or removed after install and its fsid is immutable"
type ClusterSpec struct {
	// The address of the Kubernetes API.
	API APISpec `json:"api"`
	// The image registry settings.
	// +optional
	Registry RegistrySpec `json:"registry,omitempty"`
	// Encryption of Kubernetes secrets.
	// +optional
	Encryption EncryptionSpec `json:"encryption,omitempty"`
	// Storage settings.
	// +optional
	Storage ClusterStorageSpec `json:"storage,omitempty"`
	// PodCIDR is the pod network of the cluster, set at install from
	// spec.network.fabric.podCIDR of the init config.
	// +kubebuilder:default="10.16.0.0/16"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="podCIDR is set at install and is immutable"
	// +optional
	PodCIDR string `json:"podCIDR,omitempty"`
	// ServiceCIDR is the service network of the cluster, set at install from
	// spec.network.fabric.serviceCIDR of the init config. The cluster DNS
	// Service takes its tenth address.
	// +kubebuilder:default="10.96.0.0/12"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="serviceCIDR is set at install and is immutable"
	// +optional
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
	// JoinCIDR is the Fabric join network of the cluster, set at install from
	// spec.network.fabric.joinCIDR of the init config.
	// +kubebuilder:default="100.64.0.0/16"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="joinCIDR is immutable"
	// +optional
	JoinCIDR string `json:"joinCIDR,omitempty"`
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

// Storage settings.
type ClusterStorageSpec struct {
	// The existing Ceph cluster that was taken over.
	// +optional
	Adopt *AdoptSpec `json:"adopt,omitempty"`
}

// The state of a platform component.
type ComponentStatus struct {
	// The component.
	Name string `json:"name"`
	// Its version.
	Version string `json:"version,omitempty"`
	// Whether it works.
	Available bool `json:"available"`
	// Whether it works only in part.
	Degraded bool `json:"degraded"`
	// Details.
	Message string `json:"message,omitempty"`
}

// ClusterRelease is what the operator publishes about the release it applied,
// for readers that run before any node has the bundle: bedrock token create
// and bedrock join.
type ClusterRelease struct {
	// The Bedrock version.
	Version string `json:"version"`
	// The k0s version.
	K0sVersion string `json:"k0sVersion"`
	// The checksums of the k0s binaries.
	// +optional
	K0sChecksums map[string]string `json:"k0sChecksums,omitempty"`
	// The supported operating systems.
	// +optional
	SupportedOS []string `json:"supportedOS,omitempty"`
}

// The progress of a key rotation.
type EncryptionRotationStatus struct {
	// The current step.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The name of the previous key.
	// +optional
	OldKey string `json:"oldKey,omitempty"`
	// The name of the new key.
	// +optional
	NewKey string `json:"newKey,omitempty"`
	// Whether the rotation goes back.
	// +optional
	Reverting bool `json:"reverting,omitempty"`
	// The secrets that are encrypted again.
	// +optional
	RewrittenSecrets int64 `json:"rewrittenSecrets,omitempty"`
	// When the last rotation ended.
	// +optional
	LastRotatedAt *metav1.Time `json:"lastRotatedAt,omitempty"`
	// Details.
	// +optional
	Message string `json:"message,omitempty"`
}

// The state of the cluster.
type ClusterStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The Bedrock version that the cluster runs.
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	Release *ClusterRelease `json:"release,omitempty"`
	// The conditions of the cluster.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// The state of the components.
	// +optional
	Components []ComponentStatus `json:"components,omitempty"`
	// The progress of a key rotation.
	// +optional
	Encryption *EncryptionRotationStatus `json:"encryption,omitempty"`
	// OldImages says which images of older releases the hosts may remove,
	// and which objects still need the others (docs/upgrade.md, Old images).
	// +optional
	OldImages *OldImagesStatus `json:"oldImages,omitempty"`
}

// OldImagesStatus is the answer of the operator about the images that the
// hosts report in status.olderImages.
type OldImagesStatus struct {
	// Release is the release of the operator that gave the answer.
	Release string `json:"release"`
	// CheckedAt is the time of the answer. An agent ignores an old one.
	CheckedAt metav1.Time `json:"checkedAt"`
	// Removable are the images that nothing in the cluster needs.
	// +optional
	// +listType=set
	Removable []string `json:"removable,omitempty"`
	// Kept are the images that an object still needs.
	// +optional
	// +listType=map
	// +listMapKey=image
	Kept []KeptImage `json:"kept,omitempty"`
	// Message says why the operator removes nothing.
	// +optional
	Message string `json:"message,omitempty"`
}

type KeptImage struct {
	// Image is the name of the image.
	Image string `json:"image"`
	// UsedBy names some of the objects that need the image.
	// +listType=atomic
	UsedBy []string `json:"usedBy"`
}

// The Bedrock cluster. There is one, named cluster.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Available",type=string,JSONPath=`.status.conditions[?(@.type=="Available")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Cluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ClusterSpec   `json:"spec,omitempty"`
	Status            ClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Cluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Cluster{}, &ClusterList{})
}
