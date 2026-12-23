package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A sign-in method of a user.
type CredentialSpec struct {
	// The User.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="userRef is immutable"
	UserRef string `json:"userRef"`
	// password, totp, recovery or the name of a FactorProvider.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]{1,20}$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="method is immutable"
	Method string `json:"method"`
	// The Secret with the credential data.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
	// Whether the method of a FactorProvider is also a second factor of the
	// user. It is set when the object is created.
	// +optional
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="secondFactor is immutable"
	SecondFactor bool `json:"secondFactor,omitempty"`
}

// The state of a credential.
type CredentialStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the credential.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// When the credential was set up.
	// +optional
	EnrolledAt *metav1.Time `json:"enrolledAt,omitempty"`
	// When it was last used.
	// +optional
	LastUsed *metav1.Time `json:"lastUsed,omitempty"`
	// The last TOTP time step that was used, so a code works once.
	// +optional
	LastStep int64 `json:"lastStep,omitempty"`
}

// A password, TOTP, recovery codes or outside method of a user.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:selectablefield:JSONPath=`.spec.userRef`
type Credential struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              CredentialSpec   `json:"spec"`
	Status            CredentialStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type CredentialList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Credential `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Credential{}, &CredentialList{})
}
