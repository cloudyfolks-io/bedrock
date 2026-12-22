package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// An OAuth authorization code.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type AuthCodeSpec struct {
	// The AuthRequest that the code belongs to.
	AuthRequest string `json:"authRequest"`
	// When the code stops working.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// The state of a code.
type AuthCodeStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the code.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// An OAuth authorization code. The sign-in service manages it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
type AuthCode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AuthCodeSpec   `json:"spec"`
	Status            AuthCodeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AuthCodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AuthCode `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AuthCode{}, &AuthCodeList{})
}
