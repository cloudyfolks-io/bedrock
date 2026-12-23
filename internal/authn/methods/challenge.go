package methods

import "time"

type Challenge struct {
	Type          string           `json:"type"`
	CSRF          string           `json:"csrf,omitempty"`
	Username      string           `json:"username,omitempty"`
	Methods       []string         `json:"methods,omitempty"`
	Providers     []ProviderChoice `json:"providers,omitempty"`
	SAxess        bool             `json:"saxess,omitempty"`
	SignInMethods []FactorChoice   `json:"signInMethods,omitempty"`
	Factor        *FactorChallenge `json:"factor,omitempty"`
	Factors       []FactorChoice   `json:"factors,omitempty"`
	Redirect      string           `json:"redirect,omitempty"`
	Enroll        *TOTPEnrollment  `json:"enroll,omitempty"`
	RecoveryCodes []string         `json:"recoveryCodes,omitempty"`
	Device        *DeviceChallenge `json:"device,omitempty"`
	Error         *ChallengeError  `json:"error,omitempty"`
}

type ProviderChoice struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Type        string `json:"type"`
}

// FactorChoice is a FactorProvider that the sign-in page offers.
type FactorChoice struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

// FactorChallenge is the wait for the add-on of a FactorProvider.
type FactorChallenge struct {
	Name        string    `json:"name"`
	DisplayName string    `json:"displayName"`
	Code        string    `json:"code"`
	ExpiresAt   time.Time `json:"expiresAt"`
}

type TOTPEnrollment struct {
	OTPAuthURL string `json:"otpauthURL"`
	Secret     string `json:"secret"`
}

type DeviceChallenge struct {
	UserCode string   `json:"userCode"`
	ClientID string   `json:"clientID"`
	Scopes   []string `json:"scopes"`
}

type ChallengeError struct {
	Code string `json:"code"`
}

const (
	ChallengeUsername      = "username"
	ChallengePassword      = "password"
	ChallengeTOTP          = "totp"
	ChallengeRecovery      = "recovery"
	ChallengeTOTPEnroll    = "totp-enroll"
	ChallengeProviders     = "providers"
	ChallengeRedirect      = "redirect"
	ChallengeFactor        = "factor"
	ChallengeDeviceConfirm = "device-confirm"
	ChallengeDone          = "done"
	ChallengeErrorType     = "error"
)
