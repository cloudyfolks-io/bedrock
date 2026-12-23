package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const authenticatedGroup = "system:authenticated"

// accessCheckEvery is a variable for the tests.
var accessCheckEvery = defaultSessionCheck

// openAccess says whether a caller may still use what it opened. An error
// means that nobody knows.
type openAccess func(context.Context) (bool, error)

// guard returns the writer and the request of a connection that ends when check
// says no. A WebSocket client is told why.
func guard(w http.ResponseWriter, r *http.Request, check openAccess, attributes []any) (http.ResponseWriter, *http.Request, context.CancelFunc) {
	var told []func()
	if isWebSocketUpgrade(r) {
		revocable := &revocableWriter{ResponseWriter: w}
		w, told = revocable, []func(){revocable.revoke}
	}
	ctx, cancel := whileAllowed(r.Context(), accessCheckEvery, check, attributes, told...)
	return w, r.WithContext(ctx), cancel
}

// whileAllowed cancels a request when its caller loses the right to it. A
// console, a terminal or a port forward is a channel into a workload for hours,
// and the access is otherwise reviewed only when it opens. ended runs before
// the cancel.
func whileAllowed(parent context.Context, every time.Duration, check openAccess, attributes []any, ended ...func()) (context.Context, context.CancelFunc) {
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
					for _, end := range ended {
						end()
					}
					cancel()
					return
				}
			}
		}
	}()
	return ctx, cancel
}

// accessLeft reviews the access of user again, to each of attributes. The token
// of a sign-in expires after an hour while the right stays, so the proxy asks
// for the user itself. An API token is reviewed as the caller: that also sees a
// revoked one.
func accessLeft(privileged client.Client, caller kubernetes.Interface, token string, user User, attributes ...authorizationv1.ResourceAttributes) openAccess {
	return func(ctx context.Context) (bool, error) {
		if secret.IsAPIToken(token) {
			return callerMay(ctx, caller, attributes)
		}
		groups, mayUse, err := currentGroups(ctx, privileged, user)
		if err != nil || !mayUse {
			return false, err
		}
		return userMay(ctx, privileged, user.Name, groups, attributes)
	}
}

// impersonatedAccessLeft is accessLeft for a caller that acts as another user:
// the caller still may do that, and the other user still has the right.
func impersonatedAccessLeft(privileged client.Client, config *rest.Config, token string, user User, as rest.ImpersonationConfig, attributes []authorizationv1.ResourceAttributes) (openAccess, error) {
	if secret.IsAPIToken(token) {
		config.Impersonate = as
		reviews, err := kubernetes.NewForConfig(config)
		if err != nil {
			return nil, err
		}
		return accessLeft(privileged, reviews, token, user, attributes...), nil
	}
	stillImpersonates := accessLeft(privileged, nil, token, user, rightToImpersonate(as)...)
	return func(ctx context.Context) (bool, error) {
		allowed, err := stillImpersonates(ctx)
		if err != nil || !allowed {
			return false, err
		}
		return userMay(ctx, privileged, as.UserName, as.Groups, attributes)
	}, nil
}

func rightToImpersonate(as rest.ImpersonationConfig) []authorizationv1.ResourceAttributes {
	user := authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "users", Name: as.UserName}
	if account, found := strings.CutPrefix(as.UserName, "system:serviceaccount:"); found {
		user.Resource = "serviceaccounts"
		user.Namespace, user.Name, _ = strings.Cut(account, ":")
	}
	rights := []authorizationv1.ResourceAttributes{user}
	for _, group := range as.Groups {
		rights = append(rights, authorizationv1.ResourceAttributes{Verb: "impersonate", Resource: "groups", Name: group})
	}
	return rights
}

func callerMay(ctx context.Context, caller kubernetes.Interface, attributes []authorizationv1.ResourceAttributes) (bool, error) {
	for _, one := range attributes {
		allowed, err := reviewAccess(ctx, caller, one)
		if apierrors.IsUnauthorized(err) {
			return false, nil
		}
		if err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

func userMay(ctx context.Context, privileged client.Client, user string, groups []string, attributes []authorizationv1.ResourceAttributes) (bool, error) {
	// The API server puts every user that signed in into this group.
	if !slices.Contains(groups, authenticatedGroup) {
		groups = append(slices.Clone(groups), authenticatedGroup)
	}
	for _, one := range attributes {
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{User: user, Groups: groups, ResourceAttributes: &one}}
		if err := privileged.Create(ctx, review); err != nil || !review.Status.Allowed {
			return false, err
		}
	}
	return true, nil
}

// currentGroups returns the groups that a new sign-in of user would have, and
// false for a User that is disabled, gone or cut off by its identity provider.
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
	if refused, err := policy.CheckUpstream(ctx, reader, stored, time.Now()); err != nil || refused {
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
