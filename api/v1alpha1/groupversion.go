// +kubebuilder:object:generate=true
// +groupName=bedrock.cloudyfolks.io
package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/scheme"
)

var (
	GroupVersion  = schema.GroupVersion{Group: "bedrock.cloudyfolks.io", Version: "v1alpha1"}
	SchemeBuilder = &scheme.Builder{GroupVersion: GroupVersion}
	AddToScheme   = SchemeBuilder.AddToScheme
)

const (
	LabelKind = "bedrock.cloudyfolks.io/kind"
	LabelName = "bedrock.cloudyfolks.io/name"

	LabelTenant  = "bedrock.cloudyfolks.io/tenant"
	LabelProject = "bedrock.cloudyfolks.io/project"

	// LabelOpenStorageClass with the value true opens a StorageClass for the projects.
	LabelOpenStorageClass = "storage.bedrock.cloudyfolks.io/open-to-tenants"

	TenancyFieldManager       = "bedrock-tenancy"
	ImagesFieldManager        = "bedrock-images"
	ComputeFieldManager       = "bedrock-compute"
	NetworkFieldManager       = "bedrock-network"
	BackupFieldManager        = "bedrock-backup"
	ObjectStorageFieldManager = "bedrock-objectstorage"
	RegistryFieldManager      = "bedrock-registry"
	AddonsFieldManager        = "bedrock-addons"
	ProxyFieldManager         = "bedrock-proxy"

	LabelAuthn        = "bedrock.cloudyfolks.io/authn"
	LabelFamily       = "bedrock.cloudyfolks.io/family"
	AuthnFieldManager = "bedrock-authn"
	AuthnPrefix       = "bedrock:"
	GroupAdmins       = "bedrock-admins"
	UserAdmin         = "admin"

	AnnotationEnrollWriteAt = "bedrock.cloudyfolks.io/enroll-write-at"

	GrantAuthorizationCode = "authorization_code"
	GrantRefreshToken      = "refresh_token"
	GrantDeviceCode        = "urn:ietf:params:oauth:grant-type:device_code"
	GrantTokenExchange     = "urn:ietf:params:oauth:grant-type:token-exchange"

	MethodPassword = "password"
	MethodTOTP     = "totp"
	MethodRecovery = "recovery"
	MethodLDAP     = "ldap"
	MethodOIDC     = "oidc"
	MethodSAxess   = "saxess"
)
