package proxy

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// accessCheckEvery is a variable for the tests.
var accessCheckEvery = defaultSessionCheck

// openAccess says whether a caller may still use what it opened. An error
// means that nobody knows.
type openAccess func(context.Context) (bool, error)

// whileAllowed cancels a request when its caller loses the right to it. A
// port forward is a channel into a VM for hours, and the access is otherwise
// reviewed only when it opens.
func whileAllowed(parent context.Context, every time.Duration, check openAccess, attributes []any) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				allowed, err := check(ctx)
				switch {
				case ctx.Err() != nil:
					return
				case err != nil:
					slog.WarnContext(ctx, "review the access of an open connection", append(slices.Clone(attributes), "error", err)...)
				case !allowed:
					slog.InfoContext(ctx, "access ended for an open connection", attributes...)
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// accessLeft reviews the access of user again. The token of a sign-in expires
// after an hour while the right stays, so the proxy asks for the user itself.
// An API token is reviewed as the caller: that also sees a revoked one.
func accessLeft(privileged client.Client, caller kubernetes.Interface, token string, user User, attributes authorizationv1.ResourceAttributes) openAccess {
	return func(ctx context.Context) (bool, error) {
		if secret.IsAPIToken(token) {
			allowed, err := reviewAccess(ctx, caller, attributes)
			if apierrors.IsUnauthorized(err) {
				return false, nil
			}
			return allowed, err
		}
		groups, mayUse, err := currentGroups(ctx, privileged, user)
		if err != nil || !mayUse {
			return false, err
		}
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: user.Name, Groups: groups, ResourceAttributes: &attributes}}
		if err := privileged.Create(ctx, review); err != nil {
			return false, err
		}
		return review.Status.Allowed, nil
	}
}

// currentGroups returns the groups that a new sign-in of user would have, and
// false for a User that is disabled or gone.
func currentGroups(ctx context.Context, reader client.Reader, user User) ([]string, bool, error) {
	name, isUser := strings.CutPrefix(user.Name, iamv1.AuthnPrefix)
	if !isUser {
		return user.Groups, true, nil
	}
	var stored iamv1.User
	err := reader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &stored)
	if apierrors.IsNotFound(err) || err == nil && stored.Spec.Disabled {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var groups iamv1.GroupList
	if err := reader.List(ctx, &groups, client.InNamespace(release.SystemNamespace)); err != nil {
		return nil, false, err
	}
	current := slices.DeleteFunc(slices.Clone(user.Groups), func(group string) bool { return strings.HasPrefix(group, iamv1.AuthnPrefix) })
	for _, group := range policy.EffectiveGroups(stored, groups.Items) {
		current = append(current, iamv1.AuthnPrefix+group)
	}
	return current, true, nil
}
