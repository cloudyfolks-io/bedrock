package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Which tokens the client may ask for by token exchange.
type TokenExchange struct {
	// The allowed audiences.
	// +listType=set
	Audiences []string `json:"audiences"`
}

// The settings of an OAuth client.
// +kubebuilder:validation:XValidation:rule="!self.public || size(self.secretRef) == 0",message="a public client has no secretRef"
// +kubebuilder:validation:XValidation:rule="self.public || size(self.secretRef) != 0",message="a confidential client requires secretRef"
type OAuthClientSpec struct {
	// The client ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clientID is immutable"
	ClientID string `json:"clientID"`
	// A public client has no secret.
	// +optional
	// +kubebuilder:default=false
	Public bool `json:"public,omitempty"`
	// The allowed redirect URIs.
	// +optional
	// +listType=set
	RedirectURIs []string `json:"redirectURIs,omitempty"`
	// The allowed grant types.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=authorization_code;refresh_token;"urn:ietf:params:oauth:grant-type:device_code";"urn:ietf:params:oauth:grant-type:token-exchange"
	GrantTypes []string `json:"grantTypes,omitempty"`
	// Users of the client must sign in with a second factor.
	// +optional
	RequireSecondFactor bool `json:"requireSecondFactor,omitempty"`
	// The token exchange rules.
	// +optional
	TokenExchange *TokenExchange `json:"tokenExchange,omitempty"`
	// The Secret with the client secret.
	// +optional
	// +kubebuilder:default=""
	SecretRef string `json:"secretRef,omitempty"`
}

// The state of a client.
type OAuthClientStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the client.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// An application that signs users in with Bedrock.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Public",type=boolean,JSONPath=`.spec.public`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type OAuthClient struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              OAuthClientSpec   `json:"spec"`
	Status            OAuthClientStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type OAuthClientList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []OAuthClient `json:"items"`
}

func init() {
	SchemeBuilder.Register(&OAuthClient{}, &OAuthClientList{})
}
