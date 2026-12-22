package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A browser session.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type SessionSpec struct {
	// The User.
	UserRef string `json:"userRef"`
	// The authentication methods of the sign-in.
	// +optional
	// +listType=set
	AMR []string `json:"amr,omitempty"`
	// When the user signed in.
	AuthTime metav1.Time `json:"authTime"`
	// The browser.
	// +optional
	UserAgent string `json:"userAgent,omitempty"`
	// The address of the browser.
	// +optional
	ClientIP string `json:"clientIP,omitempty"`
	// When the session ends.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// The state of a session.
type SessionStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the session.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// When the session was last used.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// A signed-in browser of a user.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.userRef`
type Session struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SessionSpec   `json:"spec"`
	Status            SessionStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SessionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Session `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Session{}, &SessionList{})
}
