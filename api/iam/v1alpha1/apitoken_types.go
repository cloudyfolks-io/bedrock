package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// One right of a token: a role in a project, named as in a ServiceAccount.
type TokenGrant struct {
	// The Project.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Project string `json:"project"`
	// The uid of that Project. A later Project of the same name is not in the
	// grant.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	ProjectUID types.UID `json:"projectUID"`
	// The role in the project: owner, editor, viewer or a custom role.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Role string `json:"role"`
}

// The settings of an API token.
// +kubebuilder:validation:XValidation:rule="has(self.grants) == has(oldSelf.grants) && (!has(self.grants) || self.grants == oldSelf.grants)",message="grants is immutable"
type APITokenSpec struct {
	// The User that the token acts as.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="userRef is immutable"
	UserRef string `json:"userRef"`
	// The only rights of the token, one role for each project, and only while
	// the user holds that role. A token without grants has every right of its
	// user.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=project
	Grants []TokenGrant `json:"grants,omitempty"`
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
