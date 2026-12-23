package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// One secret of a service account. Only its hash is stored.
type ServiceAccountSecret struct {
	// The SHA-256 of the secret, as 64 hex characters.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SHA256 string `json:"sha256"`
	// When the secret stops working.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
}

// The wanted state of the service account.
type ServiceAccountSpec struct {
	// What the account is for.
	// +optional
	Description string `json:"description,omitempty"`
	// Stops new tokens and ends open connections.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
	// The secrets that sign the account in. A second one makes rotation possible.
	// +optional
	// +kubebuilder:validation:MaxItems=2
	// +listType=atomic
	Secrets []ServiceAccountSecret `json:"secrets,omitempty"`
	// The role in the project: owner, editor, viewer or a custom role. Only for an account in the namespace of a project, and required there.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Role string `json:"role,omitempty"`
	// The groups of the account. Only for an account in bedrock-system.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.all(g, !g.startsWith('scope:'))",message="a group does not start with scope:"
	// +listType=set
	Groups []string `json:"groups,omitempty"`
}

// The observed state of the service account.
type ServiceAccountStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// When the account last got a token, to the minute.
	// +optional
	LastUsed *metav1.Time `json:"lastUsed,omitempty"`
}

// An identity that is not a person. It gets tokens with the client_credentials grant.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=bsa
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Role",type=string,JSONPath=`.spec.role`
// +kubebuilder:printcolumn:name="Disabled",type=boolean,JSONPath=`.spec.disabled`
// +kubebuilder:printcolumn:name="Last Used",type=date,JSONPath=`.status.lastUsed`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ServiceAccount struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ServiceAccountSpec   `json:"spec"`
	Status            ServiceAccountStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type ServiceAccountList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ServiceAccount `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ServiceAccount{}, &ServiceAccountList{})
}
