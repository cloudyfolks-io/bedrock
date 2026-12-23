package v1alpha1

const (
	TenancyFieldManager     = "bedrock-tenancy"
	LabelFamily             = "bedrock.cloudyfolks.io/family"
	AuthnFieldManager       = "bedrock-authn"
	AuthnPrefix             = "bedrock:"
	GroupAdmins             = "bedrock-admins"
	UserAdmin               = "admin"
	AnnotationEnrollWriteAt = "bedrock.cloudyfolks.io/enroll-write-at"
	GrantAuthorizationCode  = "authorization_code"
	GrantRefreshToken       = "refresh_token"
	GrantClientCredentials  = "client_credentials"
	GrantDeviceCode         = "urn:ietf:params:oauth:grant-type:device_code"
	GrantTokenExchange      = "urn:ietf:params:oauth:grant-type:token-exchange"
	MethodPassword          = "password"
	MethodTOTP              = "totp"
	MethodRecovery          = "recovery"
	MethodLDAP              = "ldap"
	MethodOIDC              = "oidc"
	MethodSAxess            = "saxess"
	// SubjectServiceAccount starts the subject of the token of a
	// ServiceAccount: sa:<namespace>:<name>.
	SubjectServiceAccount = "sa:"
	// ClaimServiceAccountSecret names the secret that a token was issued for.
	ClaimServiceAccountSecret = "bedrock_secret"
)
