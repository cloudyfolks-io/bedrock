package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const AlgorithmES256 = "ES256"

// A key that signs tokens.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type SigningKeySpec struct {
	// ES256.
	// +kubebuilder:validation:Enum=ES256
	Algorithm string `json:"algorithm"`
	// The Secret with the private key.
	SecretRef string `json:"secretRef"`
	// When the key starts to sign.
	NotBefore metav1.Time `json:"notBefore"`
	// When the key is retired.
	RetireAfter metav1.Time `json:"retireAfter"`
}

// The state of a key.
type SigningKeyStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the key.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// A token signing key. The platform manages it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
type SigningKey struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SigningKeySpec   `json:"spec"`
	Status            SigningKeyStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type SigningKeyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SigningKey `json:"items"`
}

func init() {
	SchemeBuilder.Register(&SigningKey{}, &SigningKeyList{})
}

func SigningKeyName(notBefore time.Time) string {
	return "k-" + notBefore.UTC().Format("20060102t150405z")
}
