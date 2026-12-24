package v1alpha1

const (
	TenancyFieldManager     = "bedrock-tenancy"
	LabelFamily             = "bedrock.cloudyfolks.io/family"
	AuthnFieldManager       = "bedrock-authn"
	AuthnPrefix             = "bedrock:"
	GroupAdmins             = "bedrock-admins"
	UserAdmin               = "admin"
	AnnotationEnrollWriteAt = "bedrock.cloudyfolks.io/enroll-write-at"
	// Until when a removal of a second factor of a User is running.
	AnnotationFactorRemoval = "bedrock.cloudyfolks.io/factor-removal"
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
	// SubjectToken starts the user name of an API token with grants:
	// bedrock:token:<uid of the APIToken>.
	SubjectToken = "token:"
	// ExtraAPIToken and ExtraTokenUser name the APIToken and its user on a
	// request with an API token, also in the audit log.
	ExtraAPIToken  = "iam.cloudyfolks.io/api-token"
	ExtraTokenUser = "iam.cloudyfolks.io/token-user"
	// SubjectServiceAccount starts the subject of the token of a
	// ServiceAccount: sa:<namespace>:<name>.
	SubjectServiceAccount = "sa:"
	// ClaimServiceAccountSecret names the secret that a token was issued for.
	ClaimServiceAccountSecret = "bedrock_secret"
	// VerbSuspend on projects is the right to suspend and resume them, and to
	// write in a suspended project.
	VerbSuspend = "suspend"
	// ExtraOnBehalfOf names the customer that a request is made for. Such a
	// request has no right to write in a suspended project.
	ExtraOnBehalfOf = "iam.cloudyfolks.io/on-behalf-of"
)
