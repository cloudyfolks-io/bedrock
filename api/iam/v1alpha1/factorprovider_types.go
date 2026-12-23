package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	FactorUseSignIn       = "sign-in"
	FactorUseSecondFactor = "second-factor"
)

// The in-cluster Service of an add-on.
type FactorService struct {
	// The namespace of the Service.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// The name of the Service.
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	Name string `json:"name"`
	// The port of the Service that serves the factor API.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// The settings of a factor provider.
// +kubebuilder:validation:XValidation:rule="!('sign-in' in self.uses) || (has(self.groups) && size(self.groups) > 0)",message="groups is required with the use sign-in"
type FactorProviderSpec struct {
	// The name on the sign-in page.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	DisplayName string `json:"displayName"`
	// Where the add-on runs. Bedrock reaches it over mutual TLS as
	// <name>.<namespace>.svc. It takes no URL.
	Service FactorService `json:"service"`
	// What the add-on does: sign-in, second-factor or both. With sign-in,
	// whoever controls this add-on can sign in as every enrolled user of the
	// groups.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +kubebuilder:validation:items:Enum=sign-in;second-factor
	// +listType=set
	Uses []string `json:"uses"`
	// The groups whose users can use the add-on. Empty means all users, which
	// sign-in does not allow.
	// +optional
	// +listType=set
	Groups []string `json:"groups,omitempty"`
}

// An add-on that confirms a sign-in outside Bedrock, such as with a phone.
// Deleting it stops every use of the add-on.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z][a-z0-9]{1,20}$')",message="name is 2 to 21 lower case letters and digits and starts with a letter"
// +kubebuilder:validation:XValidation:rule="!(self.metadata.name in ['password', 'totp', 'recovery', 'ldap', 'oidc', 'webauthn', 'mfa', 'otp', 'hwk', 'pwd'])",message="name is reserved for a method of Bedrock"
// +kubebuilder:printcolumn:name="Display name",type=string,JSONPath=`.spec.displayName`
// +kubebuilder:printcolumn:name="Uses",type=string,JSONPath=`.spec.uses`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type FactorProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              FactorProviderSpec `json:"spec"`
}

// +kubebuilder:object:root=true
type FactorProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FactorProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(&FactorProvider{}, &FactorProviderList{})
}
