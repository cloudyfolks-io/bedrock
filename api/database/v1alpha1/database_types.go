package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DatabasePhaseProvisioning = "Provisioning"
	DatabasePhaseReady        = "Ready"
	DatabasePhaseUnhealthy    = "Unhealthy"
	DatabasePhaseSuspended    = "Suspended"
	DatabasePhaseRestoring    = "Restoring"
	DatabasePhaseUpgrading    = "Upgrading"
	DatabasePhaseDeleting     = "Deleting"
	DatabasePhaseFailed       = "Failed"

	DatabaseFieldManager = "bedrock-database"

	AnnotationResetPassword = "bedrock.cloudyfolks.io/reset-password"
	AnnotationRestart       = "bedrock.cloudyfolks.io/restart"
	AnnotationRefreshImage  = "bedrock.cloudyfolks.io/refresh-image"
	AnnotationAdopt         = "bedrock.cloudyfolks.io/adopt"

	AnnotationBackupRequested = "bedrock.cloudyfolks.io/backup-requested"

	DatabaseBackupRequestPending   = "Pending"
	DatabaseBackupRequestRunning   = "Running"
	DatabaseBackupRequestCompleted = "Completed"
	DatabaseBackupRequestFailed    = "Failed"
	DatabaseBackupRequestRefused   = "Refused"
)

// The backup that a new database starts from.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="restore is immutable"
type DatabaseRestore struct {
	// The UID of the database that made the backup.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	SourceUID string `json:"sourceUID"`
	// The point in time to restore. Empty means the newest.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern=`^[^.,]+([.,][0-9]{1,6}0*(Z|[+-][0-9]{2}:[0-9]{2}))?$`
	TargetTime        *metav1.Time `json:"targetTime,omitempty"`
	inexactTargetTime string       `json:"-"`
}

// Where the database is reachable.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpoint is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.loadBalancerRef) == has(self.port)",message="endpoint.loadBalancerRef and endpoint.port must be set together"
type DatabaseEndpointSpec struct {
	// A fixed IP address.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="endpoint.address must be an IPv4 address"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="endpoint.address is immutable"
	Address string `json:"address"`
	// The LoadBalancer that publishes the database.
	// +kubebuilder:validation:MaxLength=55
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +optional
	LoadBalancerRef string `json:"loadBalancerRef,omitempty"`
	// The port on the load balancer.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
}

func DatabaseEndpointClaimName(loadBalancerRef string) string {
	return "database-endpoint-" + loadBalancerRef
}

func DatabaseEndpointOpenName(loadBalancerRef string) string {
	return DatabaseEndpointClaimName(loadBalancerRef) + "-open"
}

func DatabaseEndpointStartName(loadBalancerRef string) string {
	return DatabaseEndpointClaimName(loadBalancerRef) + "-start"
}

// The backup settings.
// +kubebuilder:validation:XValidation:rule="!has(self.retentionDays) || self.enabled",message="retentionDays needs backup.enabled to be true"
type DatabaseBackupSpec struct {
	// Whether backups are made.
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`
	// How many days backups are kept.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=365
	// +optional
	RetentionDays *int32 `json:"retentionDays,omitempty"`
}

// The wanted state of the database.
// +kubebuilder:validation:XValidation:rule="self.engine != 'valkey' || !self.backup.enabled",message="a Valkey database has no backups: set backup.enabled to false"
// +kubebuilder:validation:XValidation:rule="self.engine != 'valkey' || !has(self.restore)",message="a Valkey database has no restore"
// +kubebuilder:validation:XValidation:rule="has(self.restore) == has(oldSelf.restore)",message="restore is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.endpoint) == has(oldSelf.endpoint)",message="endpoint is immutable"
type DatabaseSpec struct {
	// postgresql, mysql or valkey.
	// +kubebuilder:validation:Enum=postgresql;mysql;valkey
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="engine is immutable"
	Engine string `json:"engine"`
	// The engine version.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	// +kubebuilder:validation:Pattern=`^[0-9]+(\.[0-9]+)?$`
	Version string `json:"version"`
	// The DatabaseClass that sets CPU and memory.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Class string `json:"class"`
	// The disk size in GiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="storageGi cannot shrink"
	StorageGi int32 `json:"storageGi"`
	// The Subnet of the database.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="subnetRef is immutable"
	// +kubebuilder:default=default
	// +optional
	SubnetRef string `json:"subnetRef,omitempty"`
	// Where the database is reachable.
	// +optional
	Endpoint *DatabaseEndpointSpec `json:"endpoint,omitempty"`
	// The IPv4 ranges that may connect.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:items:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4",message="allowedCIDRs entries must be IPv4 CIDRs"
	// +optional
	// +listType=set
	AllowedCIDRs []string `json:"allowedCIDRs,omitempty"`
	// The backup settings.
	// +kubebuilder:default={enabled: true}
	Backup DatabaseBackupSpec `json:"backup"`
	// The backup to start from.
	// +optional
	Restore *DatabaseRestore `json:"restore,omitempty"`
	// Stop the database and keep its data.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// An address of a database.
type DatabaseAddress struct {
	// The Subnet of the address.
	// +kubebuilder:validation:MaxLength=63
	Subnet string `json:"subnet"`
	// The IP address.
	// +kubebuilder:validation:MaxLength=15
	IP string `json:"ip"`
	// The port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// A backup of a database.
type DatabaseBackupItem struct {
	// The ID of the backup.
	// +kubebuilder:validation:MaxLength=253
	ID string `json:"id"`
	// The state of the backup.
	// +kubebuilder:validation:MaxLength=63
	Phase string `json:"phase"`
	// When the backup began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// When the backup ended.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// The last backup that a user asked for.
type DatabaseBackupRequest struct {
	// When the backup was asked for.
	// +optional
	At *metav1.Time `json:"at,omitempty"`
	// Pending, Running, Completed, Failed or Refused.
	// +kubebuilder:validation:Enum=Pending;Running;Completed;Failed;Refused
	Phase string `json:"phase"`
	// The ID of the backup.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BackupID string `json:"backupID,omitempty"`
	// A short code for a failure or refusal.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Reason string `json:"reason,omitempty"`
	// Details of a failure or refusal.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Message string `json:"message,omitempty"`
}

// The state of the backups.
type DatabaseBackupStatus struct {
	// The last backup that a user asked for.
	// +optional
	Request *DatabaseBackupRequest `json:"request,omitempty"`
	// When the last backup ended.
	// +optional
	LastAt *metav1.Time `json:"lastAt,omitempty"`
	// The oldest time that can be restored.
	// +optional
	PITRFrom *metav1.Time `json:"pitrFrom,omitempty"`
	// The newest time that can be restored.
	// +optional
	PITRTo *metav1.Time `json:"pitrTo,omitempty"`
	// The storage that the backups use.
	// +kubebuilder:validation:Minimum=0
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
	// When the size was measured.
	// +optional
	SizeSampledAt *metav1.Time `json:"sizeSampledAt,omitempty"`
	// The backups.
	// +kubebuilder:validation:MaxItems=100
	// +optional
	// +listType=atomic
	Items []DatabaseBackupItem `json:"items,omitempty"`
}

// Measurements of a database.
type DatabaseStats struct {
	// The disk space in use.
	// +kubebuilder:validation:Minimum=0
	// +optional
	DiskUsedBytes int64 `json:"diskUsedBytes,omitempty"`
	// The open connections.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Connections int32 `json:"connections,omitempty"`
	// How far the replicas are behind.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ReplicationLagSeconds int32 `json:"replicationLagSeconds,omitempty"`
	// When the values were measured.
	// +optional
	SampledAt *metav1.Time `json:"sampledAt,omitempty"`
}

// The settings that the database runs with.
type DatabaseApplied struct {
	// The DatabaseClass.
	// +kubebuilder:validation:MaxLength=63
	Class string `json:"class"`
	// The engine version.
	// +kubebuilder:validation:MaxLength=16
	Version string `json:"version"`
	// The disk size in GiB.
	// +kubebuilder:validation:Minimum=0
	StorageGi int32 `json:"storageGi"`
	// The number of instances.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Instances int32 `json:"instances,omitempty"`
	// Whether the database is stopped.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
	// The last restart request that was handled.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	RestartToken string `json:"restartToken,omitempty"`
}

// The observed state of the database.
type DatabaseStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Provisioning, Ready, Unhealthy, Suspended, Restoring, Upgrading, Deleting or Failed.
	// +kubebuilder:validation:Enum=Provisioning;Ready;Unhealthy;Suspended;Restoring;Upgrading;Deleting;Failed
	// +optional
	Phase string `json:"phase,omitempty"`
	// The addresses to connect to.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	// +listType=atomic
	Addresses []DatabaseAddress `json:"addresses,omitempty"`
	// The address of the platform proxy for the database.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="proxyAddress must be an IPv4 address"
	// +optional
	ProxyAddress string `json:"proxyAddress,omitempty"`
	// The Secret with the login data.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// The number of instances.
	// +optional
	Instances int32 `json:"instances,omitempty"`
	// The state of the backups.
	// +optional
	Backup *DatabaseBackupStatus `json:"backup,omitempty"`
	// Measurements of the database.
	// +optional
	Stats *DatabaseStats `json:"stats,omitempty"`
	// The server image that runs.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Image string `json:"image,omitempty"`
	// The settings that the database runs with.
	// +optional
	Applied *DatabaseApplied `json:"applied,omitempty"`
}

// A managed database of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=db
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Engine",type=string,JSONPath=`.spec.engine`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.class`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Address",type=string,JSONPath=`.status.addresses[0].ip`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Database struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseSpec   `json:"spec"`
	Status            DatabaseStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DatabaseList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Database `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Database{}, &DatabaseList{})
}
