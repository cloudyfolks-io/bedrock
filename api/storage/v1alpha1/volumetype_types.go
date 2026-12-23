package v1alpha1

import (
	"strings"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultVolumeType is the type whose class the storage add-on creates.
const DefaultVolumeType = "block"

const volumeTypeClassPrefix = "vt-"

// ClassOfType is the name of the StorageClass of a volume type.
func ClassOfType(name string) string {
	if name == DefaultVolumeType {
		return name
	}
	return volumeTypeClassPrefix + name
}

// TypeOfClass is the volume type of a StorageClass, or empty when the class
// belongs to no type.
func TypeOfClass(class string) string {
	if class == DefaultVolumeType {
		return class
	}
	name, found := strings.CutPrefix(class, volumeTypeClassPrefix)
	if !found || name == DefaultVolumeType {
		return ""
	}
	return name
}

// The wanted state of the volume type.
type VolumeTypeSpec struct {
	// What the type offers, for the users who choose it.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Description string `json:"description,omitempty"`
}

// The observed state of the volume type.
type VolumeTypeStatus struct {
	commonv1.CommonStatus `json:",inline"`
}

// A kind of block storage that a Volume or a root disk can name.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=vtype
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 40",message="the name must have at most 40 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Description",type=string,JSONPath=`.spec.description`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type VolumeType struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	// +optional
	Spec   VolumeTypeSpec   `json:"spec,omitempty"`
	Status VolumeTypeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type VolumeTypeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeType `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VolumeType{}, &VolumeTypeList{})
}
