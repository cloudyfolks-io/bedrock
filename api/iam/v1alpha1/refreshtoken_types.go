package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// An OAuth refresh token.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type RefreshTokenSpec struct {
	// The chain of tokens that the token belongs to.
	Family string `json:"family"`
	// The User.
	UserRef string `json:"userRef"`
	// The OAuth client.
	ClientID string `json:"clientID"`
	// The granted scopes.
	// +optional
	// +listType=set
	Scopes []string `json:"scopes,omitempty"`
	// The audiences of the access tokens.
	// +optional
	// +listType=set
	Audience []string `json:"audience,omitempty"`
	// The authentication methods of the sign-in.
	// +optional
	// +listType=set
	AMR []string `json:"amr,omitempty"`
	// When the user signed in.
	AuthTime metav1.Time `json:"authTime"`
	// The Session of the sign-in.
	// +optional
	Session string `json:"session,omitempty"`
	// When the token stops working.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// The state of a token.
type RefreshTokenStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the token.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// When the token was exchanged for a new one.
	// +optional
	UsedAt *metav1.Time `json:"usedAt,omitempty"`
}

// A refresh token. The sign-in service manages it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.family`
// +kubebuilder:selectablefield:JSONPath=`.spec.userRef`
type RefreshToken struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RefreshTokenSpec   `json:"spec"`
	Status            RefreshTokenStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RefreshTokenList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RefreshToken `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RefreshToken{}, &RefreshTokenList{})
}
