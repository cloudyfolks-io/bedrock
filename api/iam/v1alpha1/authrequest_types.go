package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The progress of a sign-in.
type LoginState struct {
	// The step that the user is at.
	// +optional
	Step string `json:"step,omitempty"`
	// The user name that was entered.
	// +optional
	Username string `json:"username,omitempty"`
	// The identity provider of the sign-in.
	// +optional
	Provider string `json:"provider,omitempty"`
	// The first method that succeeded.
	// +optional
	Primary string `json:"primary,omitempty"`
	// The methods that succeeded.
	// +optional
	// +listType=set
	Completed []string `json:"completed,omitempty"`
	// What is still needed: second-factor.
	// +optional
	// +listType=set
	Required []string `json:"required,omitempty"`
	// A digest of the CSRF token.
	// +optional
	CSRFHash string `json:"csrfHash,omitempty"`
	// The state of the sign-in at the identity provider.
	// +optional
	Upstream string `json:"upstream,omitempty"`
	// Why the last step failed.
	// +optional
	Error string `json:"error,omitempty"`
	// The failed attempts.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Failures int32 `json:"failures,omitempty"`
	// The wait for an outside method.
	// +optional
	Factor *LoginFactor `json:"factor,omitempty"`
	// The UID of the Credential, when an outside method was the first one.
	// +optional
	PrimaryCredential string `json:"primaryCredential,omitempty"`
}

// A sign-in that waits for the add-on of a FactorProvider.
type LoginFactor struct {
	// The FactorProvider.
	Method string `json:"method"`
	// The id of the challenge at the add-on. Empty for a name that cannot use
	// the method.
	// +optional
	Challenge string `json:"challenge,omitempty"`
	// The UID of the Credential. Empty for a name that cannot use the method.
	// +optional
	Subject string `json:"subject,omitempty"`
	// The match code on the sign-in page.
	Code string `json:"code"`
	// When the wait ends.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// An OAuth authorization request.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
type AuthRequestSpec struct {
	// The OAuth client.
	ClientID string `json:"clientID"`
	// Where the browser goes after the sign-in.
	// +optional
	RedirectURI string `json:"redirectURI,omitempty"`
	// The requested scopes.
	// +optional
	// +listType=set
	Scopes []string `json:"scopes,omitempty"`
	// The state value of the client.
	// +optional
	State string `json:"state,omitempty"`
	// The nonce of the ID token.
	// +optional
	Nonce string `json:"nonce,omitempty"`
	// The OAuth response type.
	// +optional
	ResponseType string `json:"responseType,omitempty"`
	// The OAuth response mode.
	// +optional
	ResponseMode string `json:"responseMode,omitempty"`
	// The PKCE challenge.
	// +optional
	CodeChallenge string `json:"codeChallenge,omitempty"`
	// The PKCE challenge method.
	// +optional
	CodeChallengeMethod string `json:"codeChallengeMethod,omitempty"`
	// The OpenID Connect prompt values.
	// +optional
	// +listType=set
	Prompt []string `json:"prompt,omitempty"`
	// The largest age of the sign-in in seconds.
	// +optional
	MaxAge *int64 `json:"maxAge,omitempty"`
	// A user name that the client suggests.
	// +optional
	LoginHint string `json:"loginHint,omitempty"`
	// The preferred languages.
	// +optional
	// +listType=set
	UILocales []string `json:"uiLocales,omitempty"`
	// The DeviceRequest that the sign-in approves.
	// +optional
	DeviceRequest string `json:"deviceRequest,omitempty"`
	// When the request is no longer valid.
	ExpiresAt metav1.Time `json:"expiresAt"`
}

// The state of a sign-in.
type AuthRequestStatus struct {
	// The generation of the object that this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// The conditions of the request.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// The progress of the sign-in.
	// +optional
	Login LoginState `json:"login,omitempty"`
	// A digest of the browser cookie.
	// +optional
	CookieHash string `json:"cookieHash,omitempty"`
	// The user that signed in.
	// +optional
	Subject string `json:"subject,omitempty"`
	// When the user signed in.
	// +optional
	AuthTime *metav1.Time `json:"authTime,omitempty"`
	// The authentication methods that were used.
	// +optional
	// +listType=set
	AMR []string `json:"amr,omitempty"`
	// Whether the sign-in is complete.
	// +optional
	Done bool `json:"done,omitempty"`
	// The Session of the sign-in.
	// +optional
	Session string `json:"session,omitempty"`
}

// A sign-in in progress. The sign-in service manages it.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
type AuthRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AuthRequestSpec   `json:"spec"`
	Status            AuthRequestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type AuthRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AuthRequest `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AuthRequest{}, &AuthRequestList{})
}
