package policy

import (
	"context"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const defaultMaxUnverified = 24 * time.Hour

// MaxUnverified gives how long a user of the provider stays without a new
// confirmation. 0 sets no limit.
func MaxUnverified(provider iamv1.IdentityProvider) time.Duration {
	limit, err := time.ParseDuration(provider.Spec.MaxUnverified)
	if err != nil {
		return defaultMaxUnverified
	}
	return limit
}

// UpstreamSlack is how far status.upstreamVerifiedAt may lag behind the last
// check, so that not every check writes it. The limit counts it in, so the lag
// never cuts a user early.
func UpstreamSlack(limit time.Duration) time.Duration {
	if limit == 0 {
		return time.Hour
	}
	return min(limit/24, time.Hour)
}

// UpstreamRefused tells whether a federated user lost its access. The provider
// is nil when it is gone. A disabled one refuses before any check wrote it down.
func UpstreamRefused(user iamv1.User, provider *iamv1.IdentityProvider, now time.Time) bool {
	if user.Spec.Source == "" {
		return false
	}
	if provider == nil || provider.Spec.Disabled || meta.IsStatusConditionFalse(user.Status.Conditions, iamv1.ConditionUpstreamActive) {
		return true
	}
	limit := MaxUnverified(*provider)
	if limit == 0 {
		return false
	}
	verified := user.Status.UpstreamVerifiedAt
	return verified == nil || now.Sub(verified.Time) >= limit+UpstreamSlack(limit)
}

// CheckUpstream reads the provider of the user and applies UpstreamRefused.
func CheckUpstream(ctx context.Context, reader client.Reader, user iamv1.User, now time.Time) (bool, error) {
	if user.Spec.Source == "" {
		return false, nil
	}
	var provider iamv1.IdentityProvider
	err := reader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: user.Spec.Source}, &provider)
	if apierrors.IsNotFound(err) {
		return UpstreamRefused(user, nil, now), nil
	}
	if err != nil {
		return false, err
	}
	return UpstreamRefused(user, &provider, now), nil
}
