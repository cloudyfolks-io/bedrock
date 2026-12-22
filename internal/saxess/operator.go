package saxess

import (
	"context"
	"slices"
	"time"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CreateBedrockInvite is a trusted administrator operation, not a public API.
// The UID prevents a recreated Bedrock user from inheriting card enrollment.
func (b *Backend) CreateBedrockInvite(ctx context.Context, reader client.Reader, key client.ObjectKey, ttl time.Duration) (EnrollmentInvite, error) {
	var user iamv1.User
	if err := reader.Get(ctx, key, &user); err != nil {
		return EnrollmentInvite{}, err
	}
	if user.UID == "" || user.Spec.Disabled || !user.DeletionTimestamp.IsZero() {
		return EnrollmentInvite{}, ErrEnrollmentRejected
	}
	var groups iamv1.GroupList
	if err := reader.List(ctx, &groups, client.InNamespace(key.Namespace)); err != nil {
		return EnrollmentInvite{}, err
	}
	if !slices.Contains(policy.EffectiveGroups(user, groups.Items), iamv1.GroupAdmins) {
		return EnrollmentInvite{}, ErrEnrollmentRejected
	}
	return b.CreateInvite(ctx, string(user.UID), user.Spec.Email, ttl)
}
