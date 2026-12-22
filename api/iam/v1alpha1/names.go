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
	GrantDeviceCode         = "urn:ietf:params:oauth:grant-type:device_code"
	GrantTokenExchange      = "urn:ietf:params:oauth:grant-type:token-exchange"
	MethodPassword          = "password"
	MethodTOTP              = "totp"
	MethodRecovery          = "recovery"
	MethodLDAP              = "ldap"
	MethodOIDC              = "oidc"
	MethodSAxess            = "saxess"
)
