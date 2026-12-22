package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/mail"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// Whether the identity provider of a user still has the account.
	ConditionUpstreamActive = "UpstreamActive"

	ReasonVerified           = "Verified"
	ReasonNotFoundAtProvider = "NotFoundAtProvider"
	ReasonGrantRevoked       = "GrantRevoked"
	ReasonProviderDisabled   = "ProviderDisabled"
)

// The account data of a user.
type UserSpec struct {
	// The sign-in name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="username is immutable"
	Username string `json:"username"`
	// The name that people see.
	// +optional
	DisplayName string `json:"displayName,omitempty"`
	// The email address.
	// +optional
	Email string `json:"email,omitempty"`
	// Whether the user is blocked from signing in.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
	// The groups of the user.
	// +optional
	// +listType=set
	Groups []string `json:"groups,omitempty"`
	// The sign-in methods that the user may use.
	// +optional
	// +listType=set
	// +kubebuilder:validation:items:Enum=password;totp;recovery;ldap;oidc
	Methods []string `json:"methods,omitempty"`
	// Where the account comes from, such as an identity provider.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="source is immutable"
	Source string `json:"source,omitempty"`
}

// The state of a user.
type UserStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the user.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// When the user last signed in.
	// +optional
	LastLogin *metav1.Time `json:"lastLogin,omitempty"`
	// Until when sign-in is locked after failed attempts.
	// +optional
	LockedUntil *metav1.Time `json:"lockedUntil,omitempty"`
	// The failed attempts in the current window.
	// +optional
	FailedAttempts int32 `json:"failedAttempts,omitempty"`
	// When the current window of failed attempts began.
	// +optional
	FailureWindowStart *metav1.Time `json:"failureWindowStart,omitempty"`
	// How many times the account was locked.
	// +optional
	Locks int32 `json:"locks,omitempty"`
	// The ID of the user at the identity provider.
	// +optional
	UpstreamSubject string `json:"upstreamSubject,omitempty"`
	// When the identity provider last confirmed the account. It can be up to
	// an hour behind.
	// +optional
	UpstreamVerifiedAt *metav1.Time `json:"upstreamVerifiedAt,omitempty"`
}

// A user account.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Username",type=string,JSONPath=`.spec.username`
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.source`
// +kubebuilder:printcolumn:name="Disabled",type=boolean,JSONPath=`.spec.disabled`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type User struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              UserSpec   `json:"spec"`
	Status            UserStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type UserList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []User `json:"items"`
}

func init() {
	SchemeBuilder.Register(&User{}, &UserList{})
}

func lowerASCII(raw string) string {
	out := []byte(raw)
	for i, b := range out {
		if b >= 'A' && b <= 'Z' {
			out[i] = b + ('a' - 'A')
		}
	}
	return string(out)
}

func NormalizeUsername(raw string) (string, error) {
	normalized := lowerASCII(strings.TrimSpace(raw))
	if len(validation.IsDNS1123Subdomain(normalized)) == 0 {
		return normalized, nil
	}
	if _, err := mail.ParseAddress(normalized); err == nil {
		return normalized, nil
	}
	return "", fmt.Errorf("username %q is not a DNS-1123 subdomain or an email address", raw)
}

func UserObjectName(username string) string {
	if len(username) <= 63 && len(validation.IsDNS1123Subdomain(username)) == 0 {
		return username
	}
	sum := sha256.Sum256([]byte(username))
	return "u-" + hex.EncodeToString(sum[:])[:20]
}

func CredentialName(user, method string) string {
	return user + "-" + method
}
