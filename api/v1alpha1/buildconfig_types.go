package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:validation:XValidation:rule="self.spec.type == 'dockerfile'",message="a BuildConfig only supports Dockerfile builds"
// +kubebuilder:printcolumn:name="Image",type=string,JSONPath=`.spec.output.image`
type BuildConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BuildSpec `json:"spec"`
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
