package account

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/login"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/authn/store"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	csrfContext = "bedrock-account-csrf:"
)

var errNoTOTPEnrollment = errors.New("account: the TOTP method enrolled nothing")

type Deps struct {
	Store    *store.Store
	Client   client.Client
	Methods  methods.Registry
	Settings func(context.Context) (policy.Settings, error)
	Random   io.Reader
	Clock    func() time.Time
	Limiter  *methods.RateLimiter
	// FactorCertDir and FactorDial reach the add-ons of factor providers.
	FactorCertDir string
	FactorDial    factor.Dialer
	// Slot waits for one of the argon2 slots, for the routes that call an
	// add-on or need a password only sometimes. Nil does not limit.
	Slot func(context.Context) (func(), bool)
}

type caller struct {
	session iamv1.Session
	cookie  string
	user    iamv1.User
}

type action func(w http.ResponseWriter, r *http.Request, deps Deps, who caller)

type userView struct {
	Name        string   `json:"name"`
	Username    string   `json:"username"`
	DisplayName string   `json:"displayName"`
	Email       string   `json:"email"`
	Source      string   `json:"source"`
	Groups      []string `json:"groups"`
}

type methodView struct {
	Method     string       `json:"method"`
	EnrolledAt *metav1.Time `json:"enrolledAt"`
	LastUsed   *metav1.Time `json:"lastUsed"`
}

type accountView struct {
	User    userView     `json:"user"`
	Methods []methodView `json:"methods"`
	Factors []factorView `json:"factors"`
	// Proof is what adding or removing a method asks for.
	Proof string `json:"proof"`
	CSRF  string `json:"csrf"`
}

type sessionView struct {
	ID        string       `json:"id"`
	Current   bool         `json:"current"`
	AuthTime  metav1.Time  `json:"authTime"`
	LastSeen  *metav1.Time `json:"lastSeen"`
	UserAgent string       `json:"userAgent"`
	ClientIP  string       `json:"clientIP"`
}

type passwordBody struct {
	Current string `json:"current"`
	New     string `json:"new"`
}

type codeBody struct {
	Code string `json:"code"`
}

func Handler(deps Deps) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /api/v1/account", withSession(deps, show))
	mux.Handle("POST /api/v1/account/password", withCSRF(deps, changePassword))
	mux.Handle("POST /api/v1/account/totp", withCSRF(deps, beginTOTP))
	mux.Handle("POST /api/v1/account/totp/verify", withCSRF(deps, verifyTOTP))
	mux.Handle("DELETE /api/v1/account/totp", withCSRF(deps, removeTOTP))
	mux.Handle("POST /api/v1/account/factors/{name}", withCSRF(deps, addFactor))
	mux.Handle("POST /api/v1/account/factors/{name}/confirm", withCSRF(deps, confirmFactor))
	mux.Handle("DELETE /api/v1/account/factors/{name}", withCSRF(deps, removeFactor))
	mux.Handle("POST /api/v1/account/recovery-codes", withCSRF(deps, newRecoveryCodes))
	mux.Handle("GET /api/v1/account/grants", withSession(deps, listGrants))
	mux.Handle("GET /api/v1/account/tokens", withSession(deps, listTokens))
	mux.Handle("POST /api/v1/account/tokens", withCSRF(deps, createToken))
	mux.Handle("DELETE /api/v1/account/tokens/{id}", withCSRF(deps, revokeToken))
	mux.Handle("GET /api/v1/account/sessions", withSession(deps, listSessions))
	mux.Handle("DELETE /api/v1/account/sessions/{id}", withCSRF(deps, revokeSession))
	mux.Handle("POST /api/v1/account/logout", withCSRF(deps, logout))
	return mux
}

func withSession(deps Deps, next action) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who, ok := authenticate(w, r, deps)
		if !ok {
			return
		}
		next(w, r, deps, who)
	})
}

func withCSRF(deps Deps, next action) http.Handler {
	return withSession(deps, func(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
		if !login.CheckCSRF(secret.SHA256Hex(csrfFor(who.cookie)), r.Header.Get("X-CSRF-Token")) {
			httpjson.WriteError(w, http.StatusForbidden, "csrf")
			return
		}
		next(w, r, deps, who)
	})
}

func authenticate(w http.ResponseWriter, r *http.Request, deps Deps) (caller, bool) {
	cookie, err := r.Cookie(login.CookieSession)
	if err != nil || cookie.Value == "" {
		denySession(w)
		return caller{}, false
	}
	session, err := deps.Store.SessionByCookie(r.Context(), cookie.Value)
	if err != nil || !deps.Clock().Before(session.Spec.ExpiresAt.Time) {
		denySession(w)
		return caller{}, false
	}
	user, err := deps.Store.User(r.Context(), session.Spec.UserRef)
	if err != nil || user.Spec.Disabled {
		denySession(w)
		return caller{}, false
	}
	return caller{session: session, cookie: cookie.Value, user: user}, true
}

func denySession(w http.ResponseWriter) {
	login.ClearCookie(w, login.CookieSession)
	httpjson.WriteError(w, http.StatusUnauthorized, "no_session")
}

func show(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	subject, err := deps.Store.Subject(r.Context(), who.user.Name)
	if err != nil {
		internal(w, r, err)
		return
	}
	var credentials iamv1.CredentialList
	if err := deps.Client.List(r.Context(), &credentials, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": who.user.Name}); err != nil {
		internal(w, r, err)
		return
	}
	factors, err := viewFactors(r.Context(), deps.Client, subject.Groups, credentials.Items)
	if err != nil {
		internal(w, r, err)
		return
	}
	proof, err := proofKind(r.Context(), deps.Client, who.user, who.session)
	if err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, accountView{User: viewUser(who.user, subject.Groups), Methods: viewMethods(credentials.Items), Factors: factors, Proof: proof, CSRF: csrfFor(who.cookie)})
}

func changePassword(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	if who.user.Spec.Source != "" {
		httpjson.WriteError(w, http.StatusConflict, "not_local")
		return
	}
	body, err := httpjson.Decode[passwordBody](w, r)
	if err != nil {
		httpjson.WriteDecodeError(w, err)
		return
	}
	var weak *methods.PasswordError
	if errors.As(methods.CheckPassword(who.user, body.New), &weak) {
		httpjson.WriteError(w, http.StatusBadRequest, weak.Code)
		return
	}
	result, err := complete(r, deps, who, iamv1.MethodPassword, methods.Answer{Type: methods.ChallengePassword, Username: who.user.Spec.Username, Password: body.Current})
	if err != nil {
		internal(w, r, err)
		return
	}
	if result.Subject == nil {
		refuse(w, failureOf(result))
		return
	}
	if err := methods.SetPassword(r.Context(), deps.Client, deps.Random, who.user, body.New); err != nil {
		internal(w, r, err)
		return
	}
	if err := RevokeLogins(r.Context(), deps.Client, who.user.Name, who.session.Name); err != nil {
		internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// RevokeLogins deletes the user's API tokens, refresh tokens and sessions,
// except the session named keep and the refresh tokens bound to it, so the
// browser that changed the password stays signed in.
func RevokeLogins(ctx context.Context, c client.Client, user, keep string) error {
	byUser := []client.ListOption{client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": user}}
	var apiTokens iamv1.APITokenList
	if err := c.List(ctx, &apiTokens, byUser...); err != nil {
		return err
	}
	for i := range apiTokens.Items {
		if err := client.IgnoreNotFound(c.Delete(ctx, &apiTokens.Items[i])); err != nil {
			return err
		}
	}
	var tokens iamv1.RefreshTokenList
	if err := c.List(ctx, &tokens, byUser...); err != nil {
		return err
	}
	for i := range tokens.Items {
		if keep != "" && tokens.Items[i].Spec.Session == keep {
			continue
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, &tokens.Items[i])); err != nil {
			return err
		}
	}
	var sessions iamv1.SessionList
	if err := c.List(ctx, &sessions, byUser...); err != nil {
		return err
	}
	for i := range sessions.Items {
		if sessions.Items[i].Name == keep {
			continue
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, &sessions.Items[i])); err != nil {
			return err
		}
	}
	return nil
}

func beginTOTP(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	// Next to an outside second factor, a stolen session must not add TOTP.
	outside, err := secondMethods(r.Context(), deps.Client, who.user.Name)
	if err != nil {
		internal(w, r, err)
		return
	}
	if len(outside) > 0 && !prove(w, r, deps, who) {
		return
	}
	// Looked at only now: the client can hold back the body of the proof, and
	// TOTP that was set up meanwhile must not be deleted below.
	enrolled, err := hasEnrolled(r.Context(), deps.Client, who.user.Name, iamv1.MethodTOTP)
	if err != nil {
		internal(w, r, err)
		return
	}
	if enrolled {
		httpjson.WriteError(w, http.StatusConflict, "already_enrolled")
		return
	}
	if err := deleteCredential(r.Context(), deps.Client, who.user.Name, iamv1.MethodTOTP); err != nil {
		internal(w, r, err)
		return
	}
	enrollment, err := enroll(r.Context(), deps, who, iamv1.MethodTOTP)
	if err != nil {
		internal(w, r, err)
		return
	}
	if enrollment.TOTP == nil {
		internal(w, r, errNoTOTPEnrollment)
		return
	}
	httpjson.Write(w, http.StatusOK, enrollment.TOTP)
}

func verifyTOTP(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	body, err := httpjson.Decode[codeBody](w, r)
	if err != nil {
		httpjson.WriteDecodeError(w, err)
		return
	}
	result, err := complete(r, deps, who, iamv1.MethodTOTP, methods.Answer{Type: methods.ChallengeTOTP, Code: body.Code})
	if err != nil {
		internal(w, r, err)
		return
	}
	if result.Subject == nil {
		refuse(w, failureOf(result))
		return
	}
	answerRecoveryCodes(w, r, deps, who)
}

func removeTOTP(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	ctx, unlock, ok := lockRemovals(w, r, deps, who)
	if !ok {
		return
	}
	defer unlock()
	settings, err := deps.Settings(ctx)
	if err != nil {
		internal(w, r, err)
		return
	}
	groups, err := deps.Store.Groups(ctx)
	if err != nil {
		internal(w, r, err)
		return
	}
	outside, err := secondMethods(ctx, deps.Client, who.user.Name)
	if err != nil {
		internal(w, r, err)
		return
	}
	// An outside factor keeps a second factor required without any policy.
	if len(outside) > 0 || policy.SecondFactorRequired(settings, who.user, groups, iamv1.OAuthClient{}) {
		usable, err := store.UsableSecondFactors(ctx, deps.Client, who.user, policy.EffectiveGroups(who.user, groups), outside)
		if err != nil {
			internal(w, r, err)
			return
		}
		if len(usable) == 0 {
			httpjson.WriteError(w, http.StatusConflict, "second_factor_required")
			return
		}
	}
	removed := []string{iamv1.MethodTOTP}
	// Recovery codes belong to any second factor.
	if len(outside) == 0 {
		removed = append(removed, iamv1.MethodRecovery)
	}
	for _, method := range removed {
		if err := deleteCredential(ctx, deps.Client, who.user.Name, method); err != nil {
			internal(w, r, err)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func newRecoveryCodes(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	enrolled, err := hasEnrolled(r.Context(), deps.Client, who.user.Name, iamv1.MethodTOTP)
	if err != nil {
		internal(w, r, err)
		return
	}
	outside, err := secondMethods(r.Context(), deps.Client, who.user.Name)
	if err != nil {
		internal(w, r, err)
		return
	}
	if !enrolled && len(outside) == 0 {
		httpjson.WriteError(w, http.StatusConflict, "totp_not_enrolled")
		return
	}
	answerRecoveryCodes(w, r, deps, who)
}

// secondMethods returns the outside methods that are a second factor of the user.
func secondMethods(ctx context.Context, c client.Client, user string) ([]string, error) {
	var credentials iamv1.CredentialList
	if err := c.List(ctx, &credentials, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": user}); err != nil {
		return nil, err
	}
	return store.SecondFactorMethods(credentials.Items), nil
}

func answerRecoveryCodes(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	if !deps.Limiter.Allow(login.AttemptKey(login.ClientIP(r), who.user.Spec.Username), deps.Clock()) {
		refuse(w, methods.FailureRateLimited)
		return
	}
	enrollment, err := enroll(r.Context(), deps, who, iamv1.MethodRecovery)
	if err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, map[string][]string{"recoveryCodes": enrollment.RecoveryCodes})
}

func listSessions(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	var sessions iamv1.SessionList
	if err := deps.Client.List(r.Context(), &sessions, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": who.user.Name}); err != nil {
		internal(w, r, err)
		return
	}
	httpjson.Write(w, http.StatusOK, viewSessions(sessions.Items, who.session.Name, deps.Clock()))
}

func revokeSession(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	session, found, err := ownSession(r.Context(), deps.Client, who, r.PathValue("id"))
	if err != nil {
		internal(w, r, err)
		return
	}
	if !found {
		httpjson.WriteError(w, http.StatusNotFound, "not_found")
		return
	}
	if err := endSession(r.Context(), deps.Client, session); err != nil {
		internal(w, r, err)
		return
	}
	if session.Name == who.session.Name {
		login.ClearCookie(w, login.CookieSession)
	}
	w.WriteHeader(http.StatusNoContent)
}

func logout(w http.ResponseWriter, r *http.Request, deps Deps, who caller) {
	if err := endSession(r.Context(), deps.Client, who.session); err != nil {
		internal(w, r, err)
		return
	}
	login.ClearCookie(w, login.CookieSession)
	w.WriteHeader(http.StatusNoContent)
}

func ownSession(ctx context.Context, c client.Client, who caller, id string) (iamv1.Session, bool, error) {
	if !validID(id) {
		return iamv1.Session{}, false, nil
	}
	var session iamv1.Session
	err := c.Get(ctx, clientKey(id), &session)
	switch {
	case apierrors.IsNotFound(err):
		return iamv1.Session{}, false, nil
	case err != nil:
		return iamv1.Session{}, false, err
	}
	return session, session.Spec.UserRef == who.user.Name, nil
}

func endSession(ctx context.Context, c client.Client, session iamv1.Session) error {
	var tokens iamv1.RefreshTokenList
	if err := c.List(ctx, &tokens, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": session.Spec.UserRef}); err != nil {
		return err
	}
	for _, token := range tokens.Items {
		if token.Spec.Session != session.Name {
			continue
		}
		if err := client.IgnoreNotFound(c.Delete(ctx, &token)); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(c.Delete(ctx, &session))
}

func hasEnrolled(ctx context.Context, c client.Client, user, method string) (bool, error) {
	var credential iamv1.Credential
	err := c.Get(ctx, clientKey(iamv1.CredentialName(user, method)), &credential)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return credential.Status.EnrolledAt != nil, nil
}

func deleteCredential(ctx context.Context, c client.Client, user, method string) error {
	var credential iamv1.Credential
	err := c.Get(ctx, clientKey(iamv1.CredentialName(user, method)), &credential)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return err
	}
	if err := client.IgnoreNotFound(c.Delete(ctx, &credential)); err != nil {
		return err
	}
	owned := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: credential.Spec.SecretRef}}
	return client.IgnoreNotFound(c.Delete(ctx, owned))
}

func complete(r *http.Request, deps Deps, who caller, name string, given methods.Answer) (methods.Result, error) {
	method, err := registered(deps, name)
	if err != nil {
		return methods.Result{}, err
	}
	flow := methods.Flow{ClientIP: login.ClientIP(r), Now: deps.Clock()}
	// The LDAP method reads the account from the sign-in.
	flow.AuthRequest.Status.Login = iamv1.LoginState{Username: who.user.Spec.Username, Provider: who.user.Spec.Source}
	if !deps.Limiter.Allow(login.AttemptKey(flow.ClientIP, who.user.Spec.Username), flow.Now) {
		return methods.Result{Failure: methods.FailureRateLimited}, nil
	}
	return method.Complete(r.Context(), flow, who.user, given)
}

func enroll(ctx context.Context, deps Deps, who caller, name string) (methods.Enrollment, error) {
	method, err := registered(deps, name)
	if err != nil {
		return methods.Enrollment{}, err
	}
	return method.Enroll(ctx, who.user, methods.Answer{})
}

func registered(deps Deps, name string) (methods.Method, error) {
	method, ok := deps.Methods[name]
	if !ok {
		return nil, fmt.Errorf("account: method %q is not registered", name)
	}
	return method, nil
}

func viewUser(user iamv1.User, groups []string) userView {
	return userView{
		Name:        user.Name,
		Username:    user.Spec.Username,
		DisplayName: user.Spec.DisplayName,
		Email:       user.Spec.Email,
		Source:      user.Spec.Source,
		Groups:      append([]string{}, groups...),
	}
}

func viewMethods(credentials []iamv1.Credential) []methodView {
	views := make([]methodView, 0, len(credentials))
	for _, credential := range credentials {
		if credential.Status.EnrolledAt != nil {
			views = append(views, methodView{Method: credential.Spec.Method, EnrolledAt: credential.Status.EnrolledAt, LastUsed: credential.Status.LastUsed})
		}
	}
	slices.SortFunc(views, func(a, b methodView) int { return cmp.Compare(a.Method, b.Method) })
	return views
}

func viewSessions(sessions []iamv1.Session, current string, now time.Time) []sessionView {
	views := make([]sessionView, 0, len(sessions))
	for _, session := range sessions {
		if !now.Before(session.Spec.ExpiresAt.Time) {
			continue
		}
		views = append(views, sessionView{
			ID:        session.Name,
			Current:   session.Name == current,
			AuthTime:  session.Spec.AuthTime,
			LastSeen:  session.Status.LastSeen,
			UserAgent: session.Spec.UserAgent,
			ClientIP:  session.Spec.ClientIP,
		})
	}
	return views
}

func csrfFor(cookie string) string {
	return secret.SHA256Hex(csrfContext + cookie)
}

func failureOf(result methods.Result) string {
	if result.Failure != "" {
		return result.Failure
	}
	return methods.FailureInvalidCredentials
}

func refuse(w http.ResponseWriter, failure string) {
	if failure == methods.FailureRateLimited {
		httpjson.WriteError(w, http.StatusTooManyRequests, failure)
		return
	}
	httpjson.WriteError(w, http.StatusForbidden, failure)
}

func validID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for _, char := range id {
		if !('0' <= char && char <= '9' || 'a' <= char && char <= 'f') {
			return false
		}
	}
	return true
}

func clientKey(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: release.SystemNamespace, Name: name}
}

func internal(w http.ResponseWriter, r *http.Request, err error) {
	httpjson.Internal(w, r, "account request failed", err)
}
