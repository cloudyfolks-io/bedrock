package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	IdentityProviderTypeLDAP = "ldap"
	IdentityProviderTypeOIDC = "oidc"
)

// How to find users in LDAP.
type LDAPUserSearch struct {
	// Where the search starts.
	BaseDN string `json:"baseDN"`
	// The LDAP filter of user entries.
	// +optional
	Filter string `json:"filter,omitempty"`
	// The attribute with the user name.
	UsernameAttribute string `json:"usernameAttribute"`
	// The attribute with the display name.
	// +optional
	DisplayNameAttribute string `json:"displayNameAttribute,omitempty"`
	// The attribute with the email address.
	// +optional
	EmailAttribute string `json:"emailAttribute,omitempty"`
}

// How to find groups in LDAP.
type LDAPGroupSearch struct {
	// Where the search starts.
	BaseDN string `json:"baseDN"`
	// The LDAP filter of group entries.
	// +optional
	Filter string `json:"filter,omitempty"`
	// The attribute that lists the members.
	MemberAttribute string `json:"memberAttribute"`
	// The attribute with the group name.
	NameAttribute string `json:"nameAttribute"`
}

// An LDAP directory.
type LDAPProvider struct {
	// The URL of the server.
	URL string `json:"url"`
	// Upgrade the connection with StartTLS.
	// +optional
	StartTLS bool `json:"startTLS,omitempty"`
	// The account that searches the directory.
	BindDN string `json:"bindDN"`
	// How to find users.
	UserSearch LDAPUserSearch `json:"userSearch"`
	// How to find groups.
	// +optional
	GroupSearch *LDAPGroupSearch `json:"groupSearch,omitempty"`
	// The user attribute that lists groups.
	// +optional
	MemberOfAttribute string `json:"memberOfAttribute,omitempty"`
}

// An OpenID Connect provider.
type OIDCProvider struct {
	// The issuer URL.
	Issuer string `json:"issuer"`
	// The client ID at the provider.
	ClientID string `json:"clientID"`
	// The scopes to ask for.
	// +optional
	// +listType=set
	Scopes []string `json:"scopes,omitempty"`
	// The claim with the user name.
	// +optional
	UsernameClaim string `json:"usernameClaim,omitempty"`
	// The claim with the email address.
	// +optional
	EmailClaim string `json:"emailClaim,omitempty"`
	// The claim with the display name.
	// +optional
	NameClaim string `json:"nameClaim,omitempty"`
	// The claim with the groups.
	// +optional
	GroupsClaim string `json:"groupsClaim,omitempty"`
}

// Maps an external group to a Bedrock group.
type GroupMapping struct {
	// The group at the provider.
	External string `json:"external"`
	// The Bedrock Group.
	Group string `json:"group"`
}

// The settings of an identity provider.
// +kubebuilder:validation:XValidation:rule="(self.type == 'ldap') == has(self.ldap)",message="ldap is set exactly when type is ldap"
// +kubebuilder:validation:XValidation:rule="(self.type == 'oidc') == has(self.oidc)",message="oidc is set exactly when type is oidc"
type IdentityProviderSpec struct {
	// ldap or oidc.
	// +kubebuilder:validation:Enum=ldap;oidc
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="type is immutable"
	Type string `json:"type"`
	// The name on the sign-in page.
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// The LDAP settings.
	// +optional
	LDAP *LDAPProvider `json:"ldap,omitempty"`
	// The OpenID Connect settings.
	// +optional
	OIDC *OIDCProvider `json:"oidc,omitempty"`
	// Which external groups give which Bedrock groups.
	// +optional
	GroupMapping []GroupMapping `json:"groupMapping,omitempty"`
	// The Secret with the bind password or client secret.
	// +optional
	SecretRef string `json:"secretRef,omitempty"`
	// The CA certificates of the provider in PEM.
	// +optional
	CABundle string `json:"caBundle,omitempty"`
	// Whether sign-in with the provider is off.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
	// How long a user keeps access while the provider does not confirm the
	// account. 0s sets no limit.
	// +optional
	// +kubebuilder:default="24h"
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || duration(self) >= duration('30m')",message="maxUnverified is 0s for no limit, or at least 30m"
	MaxUnverified string `json:"maxUnverified,omitempty"`
}

// The state of an identity provider.
type IdentityProviderStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the provider.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// An external directory that users sign in with.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=idp
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type IdentityProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              IdentityProviderSpec   `json:"spec"`
	Status            IdentityProviderStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type IdentityProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []IdentityProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(&IdentityProvider{}, &IdentityProviderList{})
}
