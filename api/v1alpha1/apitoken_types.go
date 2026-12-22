package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The settings of an API token.
type APITokenSpec struct {
	// The User that the token acts as.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="userRef is immutable"
	UserRef string `json:"userRef"`
	// What the token may be used for.
	// +optional
	// +listType=set
	Scopes []string `json:"scopes,omitempty"`
	// When the token stops working.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// What the token is for.
	// +optional
	Description string `json:"description,omitempty"`
}

// The state of an API token.
type APITokenStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the token.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// When the token was last used.
	// +optional
	LastUsed *metav1.Time `json:"lastUsed,omitempty"`
}

// A long-lived token of a user for scripts and tools.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.userRef`
// +kubebuilder:printcolumn:name="User",type=string,JSONPath=`.spec.userRef`
// +kubebuilder:printcolumn:name="Expires",type=string,JSONPath=`.spec.expiresAt`
// +kubebuilder:printcolumn:name="Last Used",type=date,JSONPath=`.status.lastUsed`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type APIToken struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              APITokenSpec   `json:"spec"`
	Status            APITokenStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type APITokenList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []APIToken `json:"items"`
}

func init() {
	SchemeBuilder.Register(&APIToken{}, &APITokenList{})
}
