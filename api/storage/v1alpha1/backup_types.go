package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	BackupPhasePending    = "Pending"
	BackupPhaseInProgress = "InProgress"
	BackupPhaseCompleted  = "Completed"
	BackupPhaseFailed     = "Failed"

	RestorePhasePending    = "Pending"
	RestorePhaseInProgress = "InProgress"
	RestorePhaseCompleted  = "Completed"
	RestorePhaseFailed     = "Failed"
)

// What to back up and when.
type VirtualMachineBackupSpec struct {
	// The VM to back up.
	// +kubebuilder:validation:MinLength=1
	VMRef string `json:"vmRef"`
	// The backup location. The only location is default.
	// +kubebuilder:validation:MinLength=1
	Target string `json:"target"`
	// The schedule in cron format. Empty means one backup now.
	// +optional
	Schedule string `json:"schedule,omitempty"`
	// How many backups to keep.
	// +kubebuilder:validation:Minimum=1
	// +optional
	Keep int32 `json:"keep,omitempty"`
}

// A finished backup.
type VMBackupRecord struct {
	// The ID of the backup.
	// +kubebuilder:validation:MinLength=1
	ID string `json:"id"`
	// When the backup was made.
	Time metav1.Time `json:"time"`
	// The size in bytes.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
}

// The observed state of the backup.
type VirtualMachineBackupStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, InProgress, Completed or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// When the last backup was made.
	// +optional
	LastBackup *metav1.Time `json:"lastBackup,omitempty"`
	// The backups that exist.
	// +optional
	// +listType=atomic
	Backups []VMBackupRecord `json:"backups,omitempty"`
}

// A backup, once or on a schedule, of a VM.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bvmb
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="VM",type=string,JSONPath=`.spec.vmRef`
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
type VirtualMachineBackup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VirtualMachineBackupSpec   `json:"spec"`
	Status            VirtualMachineBackupStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VirtualMachineBackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachineBackup `json:"items"`
}

// Which backup to restore and where.
// +kubebuilder:validation:XValidation:rule="has(self.targetName) != (has(self.replace) && self.replace)",message="exactly one of targetName and replace must be set"
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a restore is immutable"
type VirtualMachineRestoreSpec struct {
	// The VirtualMachineBackup to restore from.
	// +kubebuilder:validation:MinLength=1
	BackupRef string `json:"backupRef"`
	// The backup to restore. Empty means the newest.
	// +optional
	BackupID string `json:"backupID,omitempty"`
	// The name of a new VM to restore into.
	// +optional
	TargetName string `json:"targetName,omitempty"`
	// Replace the VM of the backup.
	// +optional
	Replace bool `json:"replace,omitempty"`
}

// The observed state of the restore.
type VirtualMachineRestoreStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, InProgress, Completed or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The backup that is restored.
	// +optional
	BackupID string `json:"backupID,omitempty"`
}

// A restore of a VM from a backup.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bvmr
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Backup",type=string,JSONPath=`.spec.backupRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
type VirtualMachineRestore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VirtualMachineRestoreSpec   `json:"spec"`
	Status            VirtualMachineRestoreStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VirtualMachineRestoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VirtualMachineRestore `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VirtualMachineBackup{}, &VirtualMachineBackupList{}, &VirtualMachineRestore{}, &VirtualMachineRestoreList{})
}
