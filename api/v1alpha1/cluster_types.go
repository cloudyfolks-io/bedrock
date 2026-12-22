package v1alpha1

import (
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
	progressing := meta.FindStatusCondition(c.Status.Conditions, ConditionProgressing)
	return progressing != nil && progressing.Status == metav1.ConditionTrue && progressing.Reason == ReasonApplyingRelease
}

type APISpec struct {
	VIP string `json:"vip"`
	// +kubebuilder:validation:Enum=arp;bgp
	// +kubebuilder:default=arp
	VIPMode string `json:"vipMode,omitempty"`
}

type RegistrySpec struct {
	// +optional
	Mirror string `json:"mirror,omitempty"`
}

type KMSSpec struct {
	// +kubebuilder:validation:Pattern=`^unix:///.+`
	Endpoint string `json:"endpoint"`
}

type EncryptionSpec struct {
	// +optional
	KMS *KMSSpec `json:"kms,omitempty"`
	// +kubebuilder:validation:Enum="";rotate;revert
	// +optional
	Action string `json:"action,omitempty"`
}

type TenantLegSpec struct {
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+$`
	Interface string `json:"interface"`
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:items:XValidation:rule="isCIDR(self)",message="every allowSources entry must be a CIDR"
	// +kubebuilder:validation:items:XValidation:rule="!isCIDR(self) || cidr(self).prefixLength() > 0",message="allowSources must not match every address"
	AllowSources []string `json:"allowSources,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.encryption) && has(self.encryption.kms)) == (has(oldSelf.encryption) && has(oldSelf.encryption.kms)) && (!(has(self.encryption) && has(self.encryption.kms)) || self.encryption.kms == oldSelf.encryption.kms)",message="encryption.kms is set at install and is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.storage) && has(self.storage.adopt)) == (has(oldSelf.storage) && has(oldSelf.storage.adopt)) && (!(has(self.storage) && has(self.storage.adopt)) || self.storage.adopt.fsid == oldSelf.storage.adopt.fsid)",message="storage.adopt cannot be added or removed after install and its fsid is immutable"
type ClusterSpec struct {
	API APISpec `json:"api"`
	// +optional
	Registry RegistrySpec `json:"registry,omitempty"`
	// +optional
	Encryption EncryptionSpec `json:"encryption,omitempty"`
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

type ClusterStorageSpec struct {
	// +optional
	Adopt *AdoptSpec `json:"adopt,omitempty"`
}

type ComponentStatus struct {
	Name      string `json:"name"`
	Version   string `json:"version,omitempty"`
	Available bool   `json:"available"`
	Degraded  bool   `json:"degraded"`
	Message   string `json:"message,omitempty"`
}

// ClusterRelease is what the operator publishes about the release it applied,
// for readers that run before any node has the bundle: bedrock token create
// and bedrock join.
type ClusterRelease struct {
	Version    string `json:"version"`
	K0sVersion string `json:"k0sVersion"`
	// +optional
	K0sChecksums map[string]string `json:"k0sChecksums,omitempty"`
	// +optional
	SupportedOS []string `json:"supportedOS,omitempty"`
}

type EncryptionRotationStatus struct {
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	OldKey string `json:"oldKey,omitempty"`
	// +optional
	NewKey string `json:"newKey,omitempty"`
	// +optional
	Reverting bool `json:"reverting,omitempty"`
	// +optional
	RewrittenSecrets int64 `json:"rewrittenSecrets,omitempty"`
	// +optional
	LastRotatedAt *metav1.Time `json:"lastRotatedAt,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

type ClusterStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	Version string `json:"version,omitempty"`
	// +optional
	Release *ClusterRelease `json:"release,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Components []ComponentStatus `json:"components,omitempty"`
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
	Image string `json:"image"`
	// UsedBy names some of the objects that need the image.
	// +listType=atomic
	UsedBy []string `json:"usedBy"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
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
