package store

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/keys"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	// The API server accepts an access token until it expires and reads no
	// User object. This lifetime is the time that a disabled user, or a user
	// removed from a group, keeps access with a token from before.
	accessTokenLifetime = 10 * time.Minute
	idTokenLifetime     = time.Hour
	audienceBedrock     = "bedrock"
	scopeGroups         = "groups"
	liveAuthRequests    = 5000
	liveDeviceRequests  = 1000
	liveKey             = "live"
)

var (
	_ op.Storage                        = (*Store)(nil)
	_ op.DeviceAuthorizationStorage     = (*Store)(nil)
	_ op.ClientCredentialsStorage       = (*Store)(nil)
	_ op.TokenExchangeStorage           = (*Store)(nil)
	_ op.CanSetUserinfoFromRequest      = (*Store)(nil)
	_ op.CanGetPrivateClaimsFromRequest = (*Store)(nil)
)

type Clock func() time.Time

type Config struct {
	Client      client.Client
	Reader      client.Reader
	Random      io.Reader
	Clock       Clock
	Settings    func(context.Context) (policy.Settings, error)
	Keys        func(context.Context) ([]keys.Key, error)
	AllowSAxess bool
}

type Store struct {
	client      client.Client
	reader      client.Reader
	random      io.Reader
	clock       Clock
	settings    func(context.Context) (policy.Settings, error)
	keys        func(context.Context) ([]keys.Key, error)
	allowSAxess bool
	created     createdRequests
}

type createdRequests struct {
	auth   *methods.RateLimiter
	device *methods.RateLimiter
}

func New(cfg Config) *Store {
	return &Store{
		client:      cfg.Client,
		reader:      cfg.Reader,
		random:      cfg.Random,
		clock:       cfg.Clock,
		settings:    cfg.Settings,
		keys:        cfg.Keys,
		allowSAxess: cfg.AllowSAxess,
		created: createdRequests{
			auth:   methods.NewRateLimiter(liveAuthRequests, authRequestLifetime),
			device: methods.NewRateLimiter(liveDeviceRequests, deviceLifetime),
		},
	}
}

func temporarilyUnavailable() *oidc.Error {
	return &oidc.Error{ErrorType: "temporarily_unavailable", Description: "too many sign-ins are in progress, try again later"}
}

type notFoundError struct{ kind string }

func (e notFoundError) Error() string { return e.kind + " not found" }

func (notFoundError) IsNotFound() {}

func isNotFound(err error) bool {
	var missing notFoundError
	return apierrors.IsNotFound(err) || errors.As(err, &missing)
}

func objectKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: release.SystemNamespace, Name: name}
}

func objectLabels(kind, name string) map[string]string {
	return map[string]string{commonv1.LabelKind: kind, commonv1.LabelName: commonv1.LabelValue(name)}
}

func due(expiresAt metav1.Time, now time.Time) bool {
	return !now.Before(expiresAt.Time)
}

func authnOwner() client.FieldOwner {
	return client.FieldOwner(iamv1.AuthnFieldManager)
}
