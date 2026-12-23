package policy

import (
	"slices"
	"strings"
	"time"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const secretIDLength = 16

// ServiceAccountGroups gives the groups of the token of account. An account in
// bedrock-system has its own groups, one in a project has the scope group of
// its role.
func ServiceAccountGroups(account iamv1.ServiceAccount) []string {
	if account.Namespace != release.SystemNamespace {
		return []string{iamv1.ScopeClaim(account.Namespace, account.Spec.Role)}
	}
	return slices.DeleteFunc(slices.Clone(account.Spec.Groups), func(group string) bool { return strings.HasPrefix(group, iamv1.ScopeGroupPrefix) })
}

// SecretID names a secret by its hash, in a token.
func SecretID(sha256 string) string {
	return sha256[:min(len(sha256), secretIDLength)]
}

// SecretUsable says whether a secret signs in at now.
func SecretUsable(secret iamv1.ServiceAccountSecret, now time.Time) bool {
	return secret.ExpiresAt == nil || now.Before(secret.ExpiresAt.Time)
}

// ServiceAccountHolds says whether a token that was issued for the secret with
// id is still good.
func ServiceAccountHolds(account iamv1.ServiceAccount, id string, now time.Time) bool {
	return !account.Spec.Disabled && slices.ContainsFunc(account.Spec.Secrets, func(secret iamv1.ServiceAccountSecret) bool {
		return SecretID(secret.SHA256) == id && SecretUsable(secret, now)
	})
}
