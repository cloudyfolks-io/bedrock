package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DeviceStatePending  = "Pending"
	DeviceStateApproved = "Approved"
	DeviceStateDenied   = "Denied"
)

// An OAuth device authorization request.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type DeviceRequestSpec struct {
	// The OAuth client.
	ClientID string `json:"clientID"`
	// The requested scopes.
	// +optional
	// +listType=set
	Scopes []string `json:"scopes,omitempty"`
	// The requested audiences.
	// +optional
	// +listType=set
	Audience []string `json:"audience,omitempty"`
	// A digest of the code that the user types.
	UserCodeHash string `json:"userCodeHash"`
	// When the request is no longer valid.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// The state of a device request.
type DeviceRequestStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the request.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Pending, Approved or Denied.
	// +kubebuilder:validation:Enum=Pending;Approved;Denied
	// +optional
	State string `json:"state,omitempty"`
	// The user that approved.
	// +optional
	Subject string `json:"subject,omitempty"`
	// The authentication methods that were used.
	// +optional
	// +listType=set
	AMR []string `json:"amr,omitempty"`
	// When the user signed in.
	// +optional
	AuthTime *metav1.Time `json:"authTime,omitempty"`
	// When the client last asked for the result.
	// +optional
	LastPoll *metav1.Time `json:"lastPoll,omitempty"`
}

// A device sign-in in progress. The sign-in service manages it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.userCodeHash`
type DeviceRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DeviceRequestSpec   `json:"spec"`
	Status            DeviceRequestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DeviceRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DeviceRequest `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DeviceRequest{}, &DeviceRequestList{})
}
