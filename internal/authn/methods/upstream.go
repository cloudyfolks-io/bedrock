package methods

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	upstreamKind      = "UpstreamToken"
	upstreamTokenKey  = "refreshToken"
	upstreamIssuerKey = "issuer"
	upstreamClientKey = "clientID"
)

var upstreamMessages = map[string]string{
	iamv1.ReasonVerified:           "the identity provider has the account",
	iamv1.ReasonNotFoundAtProvider: "the directory has no user that matches the filter",
	iamv1.ReasonGrantRevoked:       "the identity provider refused the refresh token",
	iamv1.ReasonProviderDisabled:   "the identity provider is disabled or gone",
}

// UpstreamConfirmed gives the status of a user that its provider confirmed at now.
func UpstreamConfirmed(status iamv1.UserStatus, now time.Time) iamv1.UserStatus {
	next := withUpstreamCondition(status, metav1.ConditionTrue, iamv1.ReasonVerified)
	next.UpstreamVerifiedAt = &metav1.Time{Time: now}
	return next
}

// UpstreamRejected gives the status of a user that its provider no longer has.
func UpstreamRejected(status iamv1.UserStatus, reason string) iamv1.UserStatus {
	return withUpstreamCondition(status, metav1.ConditionFalse, reason)
}

func withUpstreamCondition(status iamv1.UserStatus, value metav1.ConditionStatus, reason string) iamv1.UserStatus {
	next := *status.DeepCopy()
	commonv1.SetCondition(&next.Conditions, metav1.Condition{Type: iamv1.ConditionUpstreamActive, Status: value, Reason: reason, Message: upstreamMessages[reason]})
	return next
}

func confirmUpstream(ctx context.Context, c client.Client, name, subject string, now time.Time) (iamv1.User, error) {
	var confirmed iamv1.User
	err := retry.RetryOnConflict(conflictRetryBackoff, func() error {
		var fresh iamv1.User
		if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &fresh); err != nil {
			return err
		}
		fresh.Status = UpstreamConfirmed(fresh.Status, now)
		if subject != "" {
			fresh.Status.UpstreamSubject = subject
		}
		if err := c.Status().Update(ctx, &fresh, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
			return err
		}
		confirmed = fresh
		return nil
	})
	return confirmed, err
}

// ClaimedGroups gives the Bedrock groups of an ID token. found is false when
// the token says nothing about groups.
func ClaimedGroups(provider iamv1.IdentityProvider, claims map[string]any) ([]string, bool) {
	claim, found := claims[stringOr(provider.Spec.OIDC.GroupsClaim, "groups")]
	if !found {
		return nil, false
	}
	return policy.MapGroups(provider.Spec.GroupMapping, claimStrings(claim)), true
}

// UpstreamSecretName names the Secret with the refresh token that the provider
// of a user gave.
func UpstreamSecretName(user string) string {
	return user + "-upstream"
}

// UpstreamRefreshToken gives the token of the Secret only for the user and the
// provider that it came from.
func UpstreamRefreshToken(stored corev1.Secret, user iamv1.User, provider iamv1.OIDCProvider) string {
	owned := slices.ContainsFunc(stored.OwnerReferences, func(owner metav1.OwnerReference) bool { return owner.UID == user.UID })
	if !owned || string(stored.Data[upstreamIssuerKey]) != provider.Issuer || string(stored.Data[upstreamClientKey]) != provider.ClientID {
		return ""
	}
	return string(stored.Data[upstreamTokenKey])
}

// WithUpstreamRefreshToken gives the Secret with the rotated token.
func WithUpstreamRefreshToken(stored corev1.Secret, token string) corev1.Secret {
	next := *stored.DeepCopy()
	next.Data[upstreamTokenKey] = []byte(token)
	return next
}

func upstreamSecret(user iamv1.User, provider iamv1.OIDCProvider, token string) *corev1.Secret {
	name := UpstreamSecretName(user.Name)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: release.SystemNamespace,
			Labels: map[string]string{
				commonv1.LabelAuthn: "true",
				commonv1.LabelKind:  upstreamKind,
				commonv1.LabelName:  commonv1.LabelValue(name),
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: user.Name, UID: user.UID}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			upstreamTokenKey:  []byte(token),
			upstreamIssuerKey: []byte(provider.Issuer),
			upstreamClientKey: []byte(provider.ClientID),
		},
	}
}

// KeepUpstreamGrant stores the grant of a new sign-in. A sign-in without a
// refresh token drops the old one, which belongs to an older grant.
func KeepUpstreamGrant(ctx context.Context, c client.Client, user iamv1.User, provider iamv1.OIDCProvider, token string) error {
	desired := upstreamSecret(user, provider, token)
	raced := func(err error) bool { return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) }
	return retry.OnError(conflictRetryBackoff, raced, func() error {
		var current corev1.Secret
		err := c.Get(ctx, client.ObjectKeyFromObject(desired), &current)
		if apierrors.IsNotFound(err) {
			if token == "" {
				return nil
			}
			return c.Create(ctx, desired.DeepCopy(), client.FieldOwner(iamv1.AuthnFieldManager))
		}
		if err != nil {
			return err
		}
		// The username comes from the provider, so the name can be that of the
		// credentials of an IdentityProvider.
		if current.Labels[commonv1.LabelKind] != upstreamKind {
			if token == "" {
				return nil
			}
			return fmt.Errorf("methods: the Secret %s is not a stored refresh token and stays", current.Name)
		}
		if token == "" {
			return client.IgnoreNotFound(c.Delete(ctx, &current))
		}
		current.Labels, current.OwnerReferences, current.Data = desired.Labels, desired.OwnerReferences, desired.Data
		return c.Update(ctx, &current, client.FieldOwner(iamv1.AuthnFieldManager))
	})
}
