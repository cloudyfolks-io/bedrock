package housekeeping

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"golang.org/x/oauth2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	checkUpstreamEvery = 10 * time.Minute
	// After this many failures in a row the provider does not answer, and the
	// rest of its users wait for the next pass.
	maxUnreachable = 5
	// Long enough for a restart of the API server.
	defaultRotateTimeout = time.Minute
	storeEvery           = time.Second
	// annotationPass changes with the write that proves, before a pass spends a
	// token, that the new one can be stored.
	annotationPass = "bedrock.cloudyfolks.io/upstream-pass"
)

var (
	errUnreachable = errors.New("the identity provider does not answer")
	errStore       = errors.New("the refresh token cannot be stored, no other token is spent in this pass")
)

// Upstream asks the identity providers whether the federated users who can
// still reach the cluster are still there. It alone rotates the stored OIDC
// refresh tokens.
type Upstream struct {
	Client       client.Client
	Dial         methods.LDAPDialer
	RelyingParty methods.RelyingParties
	Clock        func() time.Time

	// rotateTimeout replaces the default in tests.
	rotateTimeout time.Duration

	mu sync.Mutex
	// running has the pass in flight of each provider. It closes at the end.
	running   map[string]chan struct{}
	attempted sync.Map
}

type verdict struct {
	// reason of the condition. Empty: the provider was not asked.
	reason string
	groups []string
	// hasGroups tells that the provider named the groups of the user.
	hasGroups bool
	// deadGrant is the stored grant that the provider refused.
	deadGrant *corev1.Secret
}

type probe func(ctx context.Context, user iamv1.User) (verdict, error)

func (u *Upstream) run(ctx context.Context) {
	ticker := time.NewTicker(checkUpstreamEvery)
	defer ticker.Stop()
	for {
		if err := u.start(ctx); err != nil && ctx.Err() == nil {
			slog.ErrorContext(ctx, "check upstream accounts", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// wait returns when no pass runs, so that a rotated token is stored before the
// process ends.
func (u *Upstream) wait() {
	for {
		var done chan struct{}
		u.mu.Lock()
		for _, done = range u.running {
			break
		}
		u.mu.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

// Check asks every provider about its signed-in users and returns when no pass
// runs.
func (u *Upstream) Check(ctx context.Context) error {
	if err := u.start(ctx); err != nil {
		return err
	}
	u.wait()
	return nil
}

// start begins a pass for every provider that has none in flight, so that a slow
// provider delays no other.
func (u *Upstream) start(ctx context.Context) error {
	var users iamv1.UserList
	if err := u.Client.List(ctx, &users, client.InNamespace(release.SystemNamespace)); err != nil {
		return err
	}
	federated := slices.DeleteFunc(users.Items, func(user iamv1.User) bool { return user.Spec.Source == "" || user.Spec.Disabled })
	if len(federated) == 0 {
		return nil
	}
	signedIn, err := u.signedIn(ctx)
	if err != nil {
		return err
	}
	var providers iamv1.IdentityProviderList
	if err := u.Client.List(ctx, &providers, client.InNamespace(release.SystemNamespace)); err != nil {
		return err
	}
	bySource := map[string][]iamv1.User{}
	for _, user := range federated {
		if signedIn[user.Name] {
			bySource[user.Spec.Source] = append(bySource[user.Spec.Source], user)
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	// Under the lock: no pass begins after wait saw none.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if u.running == nil {
		u.running = map[string]chan struct{}{}
	}
	for source, group := range bySource {
		if u.running[source] != nil {
			continue
		}
		var provider *iamv1.IdentityProvider
		if i := slices.IndexFunc(providers.Items, func(p iamv1.IdentityProvider) bool { return p.Name == source }); i >= 0 {
			provider = &providers.Items[i]
		}
		done := make(chan struct{})
		u.running[source] = done
		go func() {
			defer func() {
				u.mu.Lock()
				defer u.mu.Unlock()
				delete(u.running, source)
				close(done)
			}()
			u.checkProvider(ctx, provider, group)
		}()
	}
	return nil
}

// signedIn names the users that hold a session, a refresh token or an API token.
func (u *Upstream) signedIn(ctx context.Context) (map[string]bool, error) {
	var sessions iamv1.SessionList
	var refreshTokens iamv1.RefreshTokenList
	var apiTokens iamv1.APITokenList
	for _, list := range []client.ObjectList{&sessions, &refreshTokens, &apiTokens} {
		if err := u.Client.List(ctx, list, client.InNamespace(release.SystemNamespace)); err != nil {
			return nil, err
		}
	}
	users := map[string]bool{}
	for _, session := range sessions.Items {
		users[session.Spec.UserRef] = true
	}
	for _, token := range refreshTokens.Items {
		users[token.Spec.UserRef] = true
	}
	for _, token := range apiTokens.Items {
		users[token.Spec.UserRef] = true
	}
	return users, nil
}

func (u *Upstream) lastAttempt(user string) time.Time {
	at, _ := u.attempted.Load(user)
	attempted, _ := at.(time.Time)
	return attempted
}

// checkProvider asks one provider about one user at a time.
func (u *Upstream) checkProvider(ctx context.Context, provider *iamv1.IdentityProvider, users []iamv1.User) {
	slices.SortStableFunc(users, func(a, b iamv1.User) int { return u.lastAttempt(a.Name).Compare(u.lastAttempt(b.Name)) })
	ask, done := u.probeFor(provider)
	defer done()
	defer u.warnSlowPass(ctx, provider, len(users), u.Clock())
	unreachable := 0
	for _, user := range users {
		if ctx.Err() != nil {
			return
		}
		u.attempted.Store(user.Name, u.Clock())
		found, err := ask(ctx, user)
		// A user that the provider was not asked about says nothing about it.
		if err == nil && found.reason == "" {
			continue
		}
		if err == nil {
			err = u.apply(ctx, user, provider, found)
		}
		if err != nil {
			slog.ErrorContext(ctx, "upstream check failed, nothing changes", "user", user.Name, "provider", user.Spec.Source, "error", err)
		}
		if errors.Is(err, errStore) {
			return
		}
		if !errors.Is(err, errUnreachable) {
			unreachable = 0
			continue
		}
		if unreachable++; unreachable == maxUnreachable {
			return
		}
	}
}

// warnSlowPass tells that users go without a confirmation for longer than their
// provider allows.
func (u *Upstream) warnSlowPass(ctx context.Context, provider *iamv1.IdentityProvider, users int, started time.Time) {
	if provider == nil {
		return
	}
	limit, took := policy.MaxUnverified(*provider), u.Clock().Sub(started)
	if limit > 0 && took >= limit {
		slog.WarnContext(ctx, "a check of the provider takes longer than its maxUnverified, its users can be refused meanwhile", "provider", provider.Name, "users", users, "took", took, "maxUnverified", limit)
	}
}

func (u *Upstream) probeFor(provider *iamv1.IdentityProvider) (probe, func()) {
	nothing := func() {}
	switch {
	case provider == nil || provider.Spec.Disabled:
		return func(context.Context, iamv1.User) (verdict, error) {
			return verdict{reason: iamv1.ReasonProviderDisabled}, nil
		}, nothing
	case provider.Spec.Type == iamv1.IdentityProviderTypeLDAP && provider.Spec.LDAP != nil:
		return u.ldapProbe(*provider)
	case provider.Spec.Type == iamv1.IdentityProviderTypeOIDC && provider.Spec.OIDC != nil:
		return u.oidcProbe(*provider), nothing
	}
	return func(context.Context, iamv1.User) (verdict, error) { return verdict{}, nil }, nothing
}

// ldapProbe searches every user on one connection.
func (u *Upstream) ldapProbe(provider iamv1.IdentityProvider) (probe, func()) {
	var conn methods.LDAPConn
	drop := func() {
		if conn != nil {
			_ = conn.Close()
			conn = nil
		}
	}
	return func(ctx context.Context, user iamv1.User) (verdict, error) {
		if conn == nil {
			dialed, err := methods.ConnectLDAP(ctx, u.Client, u.Dial, provider)
			if err != nil {
				return verdict{}, fmt.Errorf("%w: %w", errUnreachable, err)
			}
			conn = dialed
		}
		groups, found, err := methods.FindLDAPUser(conn, provider, user.Spec.Username)
		switch {
		case errors.Is(err, methods.ErrAmbiguousLDAPUser):
			return verdict{}, err
		case err != nil:
			drop()
			return verdict{}, fmt.Errorf("%w: %w", errUnreachable, err)
		case !found:
			return verdict{reason: iamv1.ReasonNotFoundAtProvider}, nil
		}
		return verdict{reason: iamv1.ReasonVerified, groups: groups, hasGroups: true}, nil
	}, drop
}

func (u *Upstream) oidcProbe(provider iamv1.IdentityProvider) probe {
	var party rp.RelyingParty
	style := oauth2.AuthStyleInHeader
	writable := false
	return func(ctx context.Context, user iamv1.User) (verdict, error) {
		var stored corev1.Secret
		err := u.Client.Get(ctx, objectName(methods.UpstreamSecretName(user.Name)), &stored)
		if apierrors.IsNotFound(err) {
			return verdict{}, nil
		}
		if err != nil {
			return verdict{}, err
		}
		token := methods.UpstreamRefreshToken(stored, user, *provider.Spec.OIDC)
		if token == "" {
			return verdict{}, nil
		}
		if party == nil {
			discovered, err := u.RelyingParty(ctx, provider, "")
			if err != nil {
				return verdict{}, fmt.Errorf("%w: %w", errUnreachable, err)
			}
			party = discovered
		}
		if !writable {
			err := u.proveWritable(ctx, &stored)
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return verdict{}, nil
			}
			if err != nil {
				return verdict{}, fmt.Errorf("%w: %w", errStore, err)
			}
			writable = true
		}
		// The provider spends the old token when it answers, so the answer is
		// read and stored even when this replica stops to lead meanwhile.
		held, cancel := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(u.rotateTimeout, defaultRotateTimeout))
		defer cancel()
		fresh, err := refreshGrant(held, party, style, token)
		if style == oauth2.AuthStyleInHeader && clientRefused(err) {
			// Not every provider takes the client secret in the header. The
			// refusal spent nothing.
			style = oauth2.AuthStyleInParams
			fresh, err = refreshGrant(held, party, style, token)
		}
		if grantRevoked(err) {
			return u.revoked(held, stored)
		}
		if err != nil {
			return verdict{}, tokenError(err)
		}
		if fresh.RefreshToken != token {
			err := u.storeRotated(held, stored, fresh.RefreshToken)
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				// A sign-in replaced the grant meanwhile and confirms the user.
				return verdict{}, nil
			}
			if err != nil {
				return verdict{}, fmt.Errorf("%w: %w", errStore, err)
			}
		}
		return refreshedVerdict(held, party, provider, user, fresh)
	}
}

// grantRevoked takes no server error for an answer about the user.
func grantRevoked(err error) bool {
	var refused *oauth2.RetrieveError
	return errors.As(err, &refused) && refused.ErrorCode == string(oidc.InvalidGrant) && refused.Response.StatusCode < http.StatusInternalServerError
}

// revoked drops the refusal when the refused token is no longer the stored
// one, for example because another replica rotated it meanwhile.
func (u *Upstream) revoked(ctx context.Context, refused corev1.Secret) (verdict, error) {
	var now corev1.Secret
	if err := u.Client.Get(ctx, client.ObjectKeyFromObject(&refused), &now); err != nil {
		return verdict{}, client.IgnoreNotFound(err)
	}
	if now.ResourceVersion != refused.ResourceVersion {
		return verdict{}, nil
	}
	return verdict{reason: iamv1.ReasonGrantRevoked, deadGrant: &refused}, nil
}

// refreshGrant does not use rp.RefreshTokens: that checks the nonce of the ID
// token, which some providers repeat, and drops the rotated token on failure.
func refreshGrant(ctx context.Context, party rp.RelyingParty, style oauth2.AuthStyle, token string) (*oauth2.Token, error) {
	config := *party.OAuthConfig()
	config.Endpoint.AuthStyle = style
	return config.TokenSource(context.WithValue(ctx, oauth2.HTTPClient, party.HttpClient()), &oauth2.Token{RefreshToken: token}).Token()
}

func clientRefused(err error) bool {
	var refused *oauth2.RetrieveError
	return errors.As(err, &refused) && (refused.ErrorCode == string(oidc.InvalidClient) || refused.Response.StatusCode == http.StatusUnauthorized)
}

// tokenError leaves the body of the answer out, which may repeat what was sent.
func tokenError(err error) error {
	var refused *oauth2.RetrieveError
	if !errors.As(err, &refused) {
		return fmt.Errorf("%w: %w", errUnreachable, err)
	}
	answered := fmt.Errorf("the token endpoint answered %d %q", refused.Response.StatusCode, refused.ErrorCode)
	status := refused.Response.StatusCode
	// Without an OAuth error, 403 and 404 come from something in front of the
	// endpoint. A refused client secret fails for every user alike.
	if status >= http.StatusInternalServerError || status == http.StatusTooManyRequests || clientRefused(err) ||
		refused.ErrorCode == "" && (status == http.StatusForbidden || status == http.StatusNotFound) {
		return fmt.Errorf("%w: %w", errUnreachable, answered)
	}
	return answered
}

func (u *Upstream) proveWritable(ctx context.Context, stored *corev1.Secret) error {
	if stored.Annotations == nil {
		stored.Annotations = map[string]string{}
	}
	stored.Annotations[annotationPass] = u.Clock().UTC().Format(time.RFC3339Nano)
	return u.Client.Update(ctx, stored, client.FieldOwner(iamv1.AuthnFieldManager))
}

// storeRotated tries for as long as ctx lasts: without the new token the
// provider no longer knows the user.
func (u *Upstream) storeRotated(ctx context.Context, stored corev1.Secret, token string) error {
	var failed error
	err := wait.PollUntilContextCancel(ctx, storeEvery, true, func(ctx context.Context) (bool, error) {
		next := methods.WithUpstreamRefreshToken(stored, token)
		failed = u.Client.Update(ctx, &next, client.FieldOwner(iamv1.AuthnFieldManager))
		if apierrors.IsConflict(failed) || apierrors.IsNotFound(failed) {
			return false, failed
		}
		return failed == nil, nil
	})
	if err != nil && failed != nil {
		return failed
	}
	return err
}

// refreshedVerdict confirms the user, with the groups of the new ID token when
// there is one that verifies.
func refreshedVerdict(ctx context.Context, party rp.RelyingParty, provider iamv1.IdentityProvider, user iamv1.User, fresh *oauth2.Token) (verdict, error) {
	confirmed := verdict{reason: iamv1.ReasonVerified}
	raw, _ := fresh.Extra("id_token").(string)
	if raw == "" {
		return confirmed, nil
	}
	verifier := *party.IDTokenVerifier()
	verifier.Nonce = nil
	claims, err := rp.VerifyIDToken[*oidc.IDTokenClaims](ctx, raw, &verifier)
	if err != nil {
		slog.WarnContext(ctx, "the refreshed ID token does not verify, the groups stay", "user", user.Name, "error", err)
		return confirmed, nil
	}
	if user.Status.UpstreamSubject != "" && claims.Subject != user.Status.UpstreamSubject {
		return verdict{}, errors.New("the refreshed ID token names another subject")
	}
	confirmed.groups, confirmed.hasGroups = methods.ClaimedGroups(provider, claims.Claims)
	return confirmed, nil
}

func (u *Upstream) apply(ctx context.Context, user iamv1.User, provider *iamv1.IdentityProvider, found verdict) error {
	switch found.reason {
	case "":
		return nil
	case iamv1.ReasonVerified:
		return unlessChanged(u.confirm(ctx, user, policy.MaxUnverified(*provider), found))
	}
	return unlessChanged(u.reject(ctx, user, found))
}

// unlessChanged drops a verdict about an object that changed meanwhile, for
// example by a sign-in. The next pass decides again.
func unlessChanged(err error) error {
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// confirm writes only what differs: the groups, the condition, and the time
// once it lags too far.
func (u *Upstream) confirm(ctx context.Context, user iamv1.User, limit time.Duration, found verdict) error {
	if found.hasGroups && !slices.Equal(user.Spec.Groups, found.groups) {
		user.Spec.Groups = found.groups
		if err := u.Client.Update(ctx, &user, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
			return err
		}
	}
	now := u.Clock()
	verified := user.Status.UpstreamVerifiedAt
	if meta.IsStatusConditionTrue(user.Status.Conditions, iamv1.ConditionUpstreamActive) && verified != nil &&
		now.Sub(verified.Time) < policy.UpstreamSlack(limit)-checkUpstreamEvery {
		return nil
	}
	user.Status = methods.UpstreamConfirmed(user.Status, now)
	return u.Client.Status().Update(ctx, &user, client.FieldOwner(iamv1.AuthnFieldManager))
}

// reject blocks the user and ends its logins. API tokens stay: they work again
// after a good check.
func (u *Upstream) reject(ctx context.Context, user iamv1.User, found verdict) error {
	condition := meta.FindStatusCondition(user.Status.Conditions, iamv1.ConditionUpstreamActive)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != found.reason {
		user.Status = methods.UpstreamRejected(user.Status, found.reason)
		if err := u.Client.Status().Update(ctx, &user, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
			return err
		}
		slog.InfoContext(ctx, "the identity provider no longer confirms the user", "user", user.Name, "provider", user.Spec.Source, "reason", found.reason)
	}
	if err := u.endLogins(ctx, user.Name); err != nil {
		return err
	}
	if found.deadGrant == nil {
		return nil
	}
	return u.Client.Delete(ctx, found.deadGrant, client.Preconditions{UID: &found.deadGrant.UID, ResourceVersion: &found.deadGrant.ResourceVersion})
}

func (u *Upstream) endLogins(ctx context.Context, name string) error {
	var user iamv1.User
	if err := u.Client.Get(ctx, objectName(name), &user); err != nil {
		return err
	}
	if !meta.IsStatusConditionFalse(user.Status.Conditions, iamv1.ConditionUpstreamActive) {
		return nil
	}
	byUser := []client.ListOption{client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": name}}
	var sessions iamv1.SessionList
	if err := u.Client.List(ctx, &sessions, byUser...); err != nil {
		return err
	}
	var refreshTokens iamv1.RefreshTokenList
	if err := u.Client.List(ctx, &refreshTokens, byUser...); err != nil {
		return err
	}
	logins := make([]client.Object, 0, len(sessions.Items)+len(refreshTokens.Items))
	for i := range sessions.Items {
		logins = append(logins, &sessions.Items[i])
	}
	for i := range refreshTokens.Items {
		logins = append(logins, &refreshTokens.Items[i])
	}
	for _, login := range logins {
		if err := client.IgnoreNotFound(u.Client.Delete(ctx, login)); err != nil {
			return err
		}
	}
	return nil
}

func objectName(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: release.SystemNamespace, Name: name}
}
