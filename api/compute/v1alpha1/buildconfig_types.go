package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DefaultSuccessfulBuildsHistoryLimit int32 = 5
	DefaultFailedBuildsHistoryLimit     int32 = 5
)

// The settings of repeated builds.
type BuildConfigSpec struct {
	BuildSpec `json:",inline"`
	// SuccessfulBuildsHistoryLimit is the number of Succeeded Builds of this BuildConfig to keep.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=5
	// +optional
	SuccessfulBuildsHistoryLimit *int32 `json:"successfulBuildsHistoryLimit,omitempty"`
	// FailedBuildsHistoryLimit is the number of Failed Builds of this BuildConfig to keep.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=5
	// +optional
	FailedBuildsHistoryLimit *int32 `json:"failedBuildsHistoryLimit,omitempty"`
}

// A reusable build definition. Each build of it is a Build.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bc
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'dockerfile'",message="a BuildConfig only supports Dockerfile builds"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="the name must have at most 63 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.output.image`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BuildConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BuildConfigSpec `json:"spec"`
}

// +kubebuilder:object:root=true
type BuildConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BuildConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BuildConfig{}, &BuildConfigList{})
}
