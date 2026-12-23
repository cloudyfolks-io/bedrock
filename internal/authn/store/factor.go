package store

import (
	"context"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// ErrOutsideRevoked means that the outside method of a sign-in no longer holds.
var ErrOutsideRevoked = fmt.Errorf("%w: its outside method no longer holds", errLoginNotDone)

// BuiltInSAxess reports a sign-in with the built-in sAxess. A FactorProvider
// can have the same name, and its sign-in has a PrimaryCredential.
func BuiltInSAxess(state iamv1.LoginState) bool {
	return state.Primary == iamv1.MethodSAxess && state.PrimaryCredential == ""
}

// OutsideCredential returns the Credential with which the user can use an
// outside method now, and false when the user cannot.
func OutsideCredential(ctx context.Context, reader client.Reader, user iamv1.User, groups []string, method, use string) (iamv1.Credential, bool, error) {
	var none iamv1.Credential
	var provider iamv1.FactorProvider
	if err := reader.Get(ctx, objectKey(method), &provider); err != nil {
		return none, false, client.IgnoreNotFound(err)
	}
	if !slices.Contains(provider.Spec.Uses, use) || !InProviderGroups(provider, groups) {
		return none, false, nil
	}
	var credential iamv1.Credential
	if err := reader.Get(ctx, objectKey(iamv1.CredentialName(user.Name, method)), &credential); err != nil {
		return none, false, client.IgnoreNotFound(err)
	}
	if credential.Spec.UserRef != user.Name || credential.Spec.Method != method || credential.UID == "" ||
		credential.Status.EnrolledAt == nil || !credential.DeletionTimestamp.IsZero() || !ownedBy(credential, user) ||
		(use == iamv1.FactorUseSecondFactor && !credential.Spec.SecondFactor) {
		return none, false, nil
	}
	return credential, true, nil
}

// InProviderGroups reports whether a user of the groups can use the provider.
func InProviderGroups(provider iamv1.FactorProvider, groups []string) bool {
	member := func(group string) bool { return slices.Contains(groups, group) }
	return len(provider.Spec.Groups) == 0 || slices.ContainsFunc(provider.Spec.Groups, member)
}

// SecondFactorMethods returns the outside methods that are a second factor of
// the owner of the credentials. The Credential alone decides this, so that no
// change to a FactorProvider lowers what a sign-in needs.
func SecondFactorMethods(credentials []iamv1.Credential) []string {
	var demanded []string
	for _, credential := range credentials {
		switch credential.Spec.Method {
		case iamv1.MethodPassword, iamv1.MethodTOTP, iamv1.MethodRecovery:
			continue
		}
		if credential.Spec.SecondFactor && credential.Status.EnrolledAt != nil {
			demanded = append(demanded, credential.Spec.Method)
		}
	}
	slices.Sort(demanded)
	return demanded
}

// UsableSecondFactors returns the providers of those methods with which the
// user can confirm now.
func UsableSecondFactors(ctx context.Context, reader client.Reader, user iamv1.User, groups, methods []string) ([]iamv1.FactorProvider, error) {
	var usable []iamv1.FactorProvider
	for _, method := range methods {
		_, found, err := OutsideCredential(ctx, reader, user, groups, method, iamv1.FactorUseSecondFactor)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		var provider iamv1.FactorProvider
		if err := reader.Get(ctx, objectKey(method), &provider); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		usable = append(usable, provider)
	}
	return usable, nil
}

// A user that is created again under the same name has another UID and does not
// get the factor.
func ownedBy(credential iamv1.Credential, user iamv1.User) bool {
	for _, owner := range credential.OwnerReferences {
		if owner.APIVersion == iamv1.GroupVersion.String() && owner.Kind == "User" && user.UID != "" && owner.UID == user.UID {
			return true
		}
	}
	return false
}

func checkOutsideSignIn(ctx context.Context, reader client.Reader, subject string, state iamv1.LoginState) error {
	var user iamv1.User
	if err := reader.Get(ctx, objectKey(subject), &user); err != nil {
		if apierrors.IsNotFound(err) {
			return ErrOutsideRevoked
		}
		return err
	}
	if user.Spec.Username != state.Username || user.Spec.Disabled || !user.DeletionTimestamp.IsZero() {
		return ErrOutsideRevoked
	}
	var groups iamv1.GroupList
	if err := reader.List(ctx, &groups, client.InNamespace(release.SystemNamespace)); err != nil {
		return err
	}
	credential, usable, err := OutsideCredential(ctx, reader, user, policy.EffectiveGroups(user, groups.Items), state.Primary, iamv1.FactorUseSignIn)
	if err != nil {
		return err
	}
	if !usable || string(credential.UID) != state.PrimaryCredential {
		return ErrOutsideRevoked
	}
	return nil
}
