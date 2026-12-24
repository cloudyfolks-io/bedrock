package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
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

// accessLeft reviews the access of user again, to each of attributes. It does
// not ask with the token. The token of a sign-in expires after an hour while the
// right stays.
func accessLeft(privileged client.Client, token string, user User, attributes ...authorizationv1.ResourceAttributes) openAccess {
	return func(ctx context.Context) (bool, error) {
		groups, mayUse, err := currentGroups(ctx, privileged, token, user)
		if err != nil || !mayUse {
			return false, err
		}
		allowed, err := userMay(ctx, privileged, user.Name, groups, attributes)
		if err != nil || !allowed {
			return false, err
		}
		return suspensionAllows(ctx, privileged, user.Name, groups, false, attributes)
	}
}

// impersonatedAccessLeft is accessLeft for a caller that acts as another user:
// the caller still may do that, and the other user still has the right.
func impersonatedAccessLeft(privileged client.Client, token string, user User, as rest.ImpersonationConfig, attributes []authorizationv1.ResourceAttributes) openAccess {
	stillImpersonates := accessLeft(privileged, token, user, rightToImpersonate(as)...)
	groups := as.Groups
	// The API server gives a service account that is named without groups the
	// groups of its namespace.
	if namespace, _, err := serviceaccount.SplitUsername(as.UserName); err == nil && len(groups) == 0 {
		groups = serviceaccount.MakeGroupNames(namespace)
	}
	return func(ctx context.Context) (bool, error) {
		allowed, err := stillImpersonates(ctx)
		if err != nil || !allowed {
			return false, err
		}
		allowed, err = userMay(ctx, privileged, as.UserName, groups, attributes)
		if err != nil || !allowed {
			return false, err
		}
		return suspensionAllows(ctx, privileged, as.UserName, groups, actsOnBehalf(as), attributes)
	}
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
	if as.UID != "" {
		rights = append(rights, authorizationv1.ResourceAttributes{Verb: "impersonate", Group: authenticationv1.GroupName, Resource: "uids", Name: as.UID})
	}
	for key, values := range as.Extra {
		if name, err := url.PathUnescape(key); err == nil {
			key = name
		}
		for _, value := range values {
			rights = append(rights, authorizationv1.ResourceAttributes{Verb: "impersonate", Group: authenticationv1.GroupName, Resource: "userextras", Subresource: key, Name: value})
		}
	}
	return rights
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
// false for a User that is disabled, gone or cut off by its identity provider,
// for a ServiceAccount that no longer takes the secret of token and for an API
// token that is revoked or expired.
func currentGroups(ctx context.Context, reader client.Reader, token string, user User) ([]string, bool, error) {
	if secret.IsAPIToken(token) {
		return apiTokenGroups(ctx, reader, token, user)
	}
	if account, found := strings.CutPrefix(user.Name, iamv1.AuthnPrefix+iamv1.SubjectServiceAccount); found {
		return serviceAccountGroups(ctx, reader, token, account, user.Groups)
	}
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
	return withBedrockGroups(user.Groups, policy.EffectiveGroups(stored, groups.Items)), true, nil
}

// apiTokenGroups is currentGroups for an API token. The API server answers 401
// when a token is revoked and also when authn is away, so the proxy reads the
// APIToken itself. It gives the groups that the webhook of authn would give now,
// which for a token with grants are those of the grants that its user holds.
func apiTokenGroups(ctx context.Context, reader client.Reader, token string, user User) ([]string, bool, error) {
	var stored iamv1.APIToken
	err := reader.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: secret.SHA256Hex(token)}, &stored)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	identity, ok, err := policy.TokenIdentity(ctx, reader, stored, time.Now())
	if err != nil || !ok || identity.Username != user.Name {
		return nil, false, err
	}
	others := slices.DeleteFunc(slices.Clone(user.Groups), func(group string) bool { return strings.HasPrefix(group, iamv1.AuthnPrefix) })
	return append(others, identity.Groups...), true, nil
}

// withBedrockGroups replaces the Bedrock groups among groups.
func withBedrockGroups(groups, bedrock []string) []string {
	current := slices.DeleteFunc(slices.Clone(groups), func(group string) bool { return strings.HasPrefix(group, iamv1.AuthnPrefix) })
	for _, group := range bedrock {
		current = append(current, iamv1.AuthnPrefix+group)
	}
	return current
}

// serviceAccountGroups is currentGroups for the account <namespace>:<name>.
func serviceAccountGroups(ctx context.Context, reader client.Reader, token, account string, groups []string) ([]string, bool, error) {
	namespace, name, _ := strings.Cut(account, ":")
	var stored iamv1.ServiceAccount
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &stored)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil || !policy.ServiceAccountHolds(stored, secretOfToken(token), time.Now()) {
		return nil, false, err
	}
	return withBedrockGroups(groups, policy.ServiceAccountGroups(stored)), true, nil
}

// secretOfToken names the secret that the token of a ServiceAccount was issued
// for. The API server has checked the token by the time the proxy reads it.
func secretOfToken(token string) string {
	_, rest, _ := strings.Cut(token, ".")
	payload, _, _ := strings.Cut(rest, ".")
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ""
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return ""
	}
	id, _ := claims[iamv1.ClaimServiceAccountSecret].(string)
	return id
}
