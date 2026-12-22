package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	FileSharePhasePending   = "Pending"
	FileSharePhaseAvailable = "Available"
	FileSharePhaseResizing  = "Resizing"
	FileSharePhaseFailed    = "Failed"
)

const (
	// FileShareClass is the StorageClass of the claim of a FileShare.
	FileShareClass = "filesystem"
	// FileShareGroup is the group of the files of a share: virtiofsd of
	// KubeVirt runs as this group, so a workload of the same group can share
	// files with a virtual machine.
	FileShareGroup = int64(107)
)

// FileShareClaimName is the name of the claim of a FileShare.
func FileShareClaimName(share string) string {
	return "share-" + share
}

// The wanted state of the file share.
type FileShareSpec struct {
	// The size in GiB.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self >= oldSelf",message="sizeGi can only grow"
	SizeGi int32 `json:"sizeGi"`
}

// The observed state of the file share.
type FileShareStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// Pending, Available, Resizing or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The size in GiB that the storage provides.
	// +optional
	ActualSizeGi int32 `json:"actualSizeGi,omitempty"`
}

// A shared file system of a project that several workloads mount at once.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=share
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 36",message="the name must have at most 36 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Size",type=integer,JSONPath=`.spec.sizeGi`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type FileShare struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              FileShareSpec   `json:"spec"`
	Status            FileShareStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type FileShareList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FileShare `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FileShare{}, &FileShareList{})
}
