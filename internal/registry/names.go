// Package registry runs the Registry and RegistryCredential kinds on CNCF
// Distribution.
package registry

import (
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
)

const (
	Namespace = addons.RegistryNamespace

	// LabelRepositoryNamespace indexes a Registry by its repository namespace.
	// The label is a search key only: a reader must recompute the namespace
	// from the object UIDs before it trusts a match.
	LabelRepositoryNamespace = "bedrock.cloudyfolks.io/registry-namespace"

	// SeedNamespace holds platform images that an administrator imports by
	// digest. Every authenticated identity may pull from it.
	SeedNamespace = "seed"

	// RobotPrefix starts the login of a RegistryCredential:
	// robot+<namespace>+<name>. Neither name can hold a plus sign.
	RobotPrefix = "robot+"

	TokenIssuer  = "bedrock-registry-token"
	Service      = "bedrock-registry"
	CacheService = "bedrock-registry-cache"

	KeysSecret       = "registry-token-keys"
	KeyCurrent       = "current"
	KeyNext          = "next"
	KeyPrevious      = "previous"
	JWKSConfigMap    = "registry-token-jwks"
	JWKSFile         = "jwks.json"
	HTTPSecret       = "registry-http"
	HTTPSecretKey    = "REGISTRY_HTTP_SECRET"
	StoreIdentity    = "bedrock-registry"
	StoreAccessKey   = "REGISTRY_STORAGE_S3_ACCESSKEY"
	StoreSecretKey   = "REGISTRY_STORAGE_S3_SECRETKEY"
	verifierKey      = "sha256"
	verifierPrefix   = "credential-"
	credentialLabel  = "bedrock.cloudyfolks.io/registry-credential"
	dockerConfigKey  = ".dockerconfigjson"
	passwordBytes    = 32
	fieldManager     = registryv1.RegistryFieldManager
	finalizer        = "bedrock.cloudyfolks.io/registry"
	AnnotationRotate = "bedrock.cloudyfolks.io/rotate-registry-token-key"
	AnnotationJWKS   = "bedrock.cloudyfolks.io/registry-token-jwks-hash"
	AnnotationReset  = "bedrock.cloudyfolks.io/reset-secret"
)

func RobotUsername(namespace, name string) string {
	return RobotPrefix + namespace + "+" + name
}

func verifierName(uid string) string { return verifierPrefix + uid }
