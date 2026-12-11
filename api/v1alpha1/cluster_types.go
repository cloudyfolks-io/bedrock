package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ClusterName = "cluster"

	AnnotationK0sCoreDNSTakeover = "bedrock.cloudyfolks.io/k0s-coredns-takeover"

	PhaseIdle         = "Idle"
	PhasePreflight    = "Preflight"
	PhaseBackup       = "Backup"
	PhasePreload      = "Preload"
	PhaseControlPlane = "ControlPlane"
	PhaseComponents   = "Components"
	PhaseWorkers      = "Workers"
	PhaseVerify       = "Verify"
	PhaseFailed       = "Failed"

	UpgradeActionResume = "resume"
	UpgradeActionAbort  = "abort"

	ReasonUpgrading     = "Upgrading"
	ReasonBlocked       = "Blocked"
	ReasonAborted       = "Aborted"
	ReasonRestoring     = "Restoring"
	ReasonRestoreManual = "RestoreManual"
	ReasonPhaseFailed   = "PhaseFailed"
	ReasonUpgraded      = "Upgraded"

	ReasonWaitingForIdentity = "WaitingForIdentity"
	ReasonWaitingForHosts    = "WaitingForHosts"
	ReasonWaitingForQuorum   = "WaitingForQuorum"
	ReasonWaitingForOSDs     = "WaitingForOSDs"
	ReasonRenaming           = "Renaming"
	ReasonAdopted            = "Adopted"
	ReasonPoolSizeTooSmall   = "PoolSizeTooSmall"
	ReasonRenameFailed       = "RenameFailed"

	ConditionAvailable              = "Available"
	ConditionUpgradeBlocked         = "UpgradeBlocked"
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

type UpgradeSpec struct {
	// +kubebuilder:validation:Enum="";resume;abort
	// +optional
	Action string `json:"action,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="(has(self.encryption) && has(self.encryption.kms)) == (has(oldSelf.encryption) && has(oldSelf.encryption.kms)) && (!(has(self.encryption) && has(self.encryption.kms)) || self.encryption.kms == oldSelf.encryption.kms)",message="encryption.kms is set at install and is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.storage) && has(self.storage.adopt)) == (has(oldSelf.storage) && has(oldSelf.storage.adopt)) && (!(has(self.storage) && has(self.storage.adopt)) || self.storage.adopt.fsid == oldSelf.storage.adopt.fsid)",message="storage.adopt cannot be added or removed after install and its fsid is immutable"
type ClusterSpec struct {
	DesiredVersion string  `json:"desiredVersion"`
	API            APISpec `json:"api"`
	// +optional
	MaintenanceWindow string `json:"maintenanceWindow,omitempty"`
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	NodeConcurrency int32 `json:"nodeConcurrency,omitempty"`
	// +optional
	Registry RegistrySpec `json:"registry,omitempty"`
	// +optional
	Encryption EncryptionSpec `json:"encryption,omitempty"`
	// +optional
	Upgrade UpgradeSpec `json:"upgrade,omitempty"`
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

type BackupRecord struct {
	Time     metav1.Time `json:"time"`
	Location string      `json:"location"`
	Digest   string      `json:"digest"`
}

type UpgradeStatus struct {
	From           string      `json:"from"`
	To             string      `json:"to"`
	StartedAt      metav1.Time `json:"startedAt"`
	PhaseStartedAt metav1.Time `json:"phaseStartedAt"`
	// +kubebuilder:validation:Minimum=1
	Attempt int32 `json:"attempt"`
	// +optional
	Backup string `json:"backup,omitempty"`
	// +optional
	FailedPhase string `json:"failedPhase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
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
	Phase string `json:"phase,omitempty"`
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// +optional
	Components []ComponentStatus `json:"components,omitempty"`
	// +optional
	Backups []BackupRecord `json:"backups,omitempty"`
	// +optional
	Upgrade *UpgradeStatus `json:"upgrade,omitempty"`
	// +optional
	Encryption *EncryptionRotationStatus `json:"encryption,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Desired",type=string,JSONPath=`.spec.desiredVersion`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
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
