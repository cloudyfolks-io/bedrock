package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Where the first content of a volume comes from.
// +kubebuilder:validation:XValidation:rule="[has(self.image), has(self.snapshotRef), has(self.volumeRef)].filter(set, set).size() <= 1",message="at most one source must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.image) || self.image.name.matches('^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$')",message="image.name must be a DNS subdomain"
type VolumeDataSource struct {
	// An image to copy.
	// +optional
	Image *commonv1.ImageRef `json:"image,omitempty"`
	// A VolumeSnapshot to restore.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	SnapshotRef string `json:"snapshotRef,omitempty"`
	// A Volume to clone.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +optional
	VolumeRef string `json:"volumeRef,omitempty"`
}

// The wanted state of the volume.
// +kubebuilder:validation:XValidation:rule="has(self.type) == has(oldSelf.type) && (!has(self.type) || self.type == oldSelf.type)",message="type cannot be added, changed or removed"
type VolumeSpec struct {
	// The size in GiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="sizeGi can only grow"
	SizeGi int32 `json:"sizeGi"`
	// The VolumeType of the volume. Empty means the type of the source, or else
	// the type that the Setting storage.default-volume-type names.
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="type is immutable"
	// +optional
	Type string `json:"type,omitempty"`
	// The first content of the volume. Empty means a blank volume.
	// +optional
	Source *VolumeDataSource `json:"source,omitempty"`
	// The disk bus that the volume uses in a VM: virtio, sata or scsi.
	// +kubebuilder:validation:Enum=virtio;sata;scsi
	// +kubebuilder:default=virtio
	// +optional
	Bus string `json:"bus,omitempty"`
}

// The observed state of the volume.
type VolumeStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Available, InUse, Resizing or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The VolumeType that the volume got when its claim was made.
	// +optional
	Type string `json:"type,omitempty"`
	// The VM that uses the volume.
	// +optional
	AttachedTo string `json:"attachedTo,omitempty"`
	// The size in GiB that the storage provides.
	// +optional
	ActualSizeGi int32 `json:"actualSizeGi,omitempty"`
}

// A block storage volume of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=vol
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.spec.sizeGi`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Attached To",type=string,JSONPath=`.status.attachedTo`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Volume struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VolumeSpec   `json:"spec"`
	Status            VolumeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Volume `json:"items"`
}

// The wanted state of the snapshot.
type VolumeSnapshotSpec struct {
	// The Volume to copy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="volumeRef is immutable"
	VolumeRef string `json:"volumeRef"`
	// How long to keep the snapshot.
	// +optional
	Retention *metav1.Duration `json:"retention,omitempty"`
}

// The observed state of the snapshot.
type VolumeSnapshotStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Ready or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The VolumeType of the volume that the snapshot copies.
	// +optional
	VolumeType string `json:"volumeType,omitempty"`
	// The size of the snapshot in bytes.
	// +optional
	SizeBytes int64 `json:"sizeBytes,omitempty"`
}

// A point-in-time copy of a Volume.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=volsnap
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Volume",type=string,JSONPath=`.spec.volumeRef`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Bytes",type=integer,JSONPath=`.status.sizeBytes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VolumeSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VolumeSnapshotSpec   `json:"spec"`
	Status            VolumeSnapshotStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeSnapshot `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Volume{}, &VolumeList{}, &VolumeSnapshot{}, &VolumeSnapshotList{})
}
