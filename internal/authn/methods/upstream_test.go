package methods

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/zitadel/oidc/v3/pkg/op"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

type oneEntry struct{ entry *ldap.Entry }

func (d oneEntry) Bind(string, string) error { return nil }

func (d oneEntry) Search(*ldap.SearchRequest) (*ldap.SearchResult, error) {
	return &ldap.SearchResult{Entries: []*ldap.Entry{d.entry}}, nil
}

func (d oneEntry) Close() error { return nil }

func requireConfirmed(t *testing.T, c client.Client, name string, at time.Time) iamv1.User {
	t.Helper()
	var user iamv1.User
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: "bedrock-system", Name: name}, &user); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(user.Status.Conditions, iamv1.ConditionUpstreamActive)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != iamv1.ReasonVerified {
		t.Fatalf("%s: condition %+v, want True Verified", name, condition)
	}
	if user.Status.UpstreamVerifiedAt == nil || !user.Status.UpstreamVerifiedAt.Time.Equal(at) {
		t.Fatalf("%s: upstreamVerifiedAt %v, want %v", name, user.Status.UpstreamVerifiedAt, at)
	}
	return user
}

func TestLDAPSignInRecordsThatTheDirectoryHasTheUser(t *testing.T) {
	c, _ := startTestEnv(t)
	ctx := context.Background()
	provider := iamv1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "corp-ldap"},
		Spec: iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeLDAP, SecretRef: "bind", LDAP: &iamv1.LDAPProvider{
			URL: "ldaps://directory.example.test", BindDN: "cn=reader", UserSearch: iamv1.LDAPUserSearch{BaseDN: "ou=people", UsernameAttribute: "uid"},
		}},
	}
	bind := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "bind"}, Data: map[string][]byte{"bindPassword": []byte("reader")}}
	for _, obj := range []client.Object{&provider, bind} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	entry := ldap.NewEntry("uid=alice,ou=people", map[string][]string{"uid": {"alice"}})
	method := NewLDAP(c, func(context.Context, iamv1.IdentityProvider, []byte) (LDAPConn, error) { return oneEntry{entry}, nil })
	first := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

	for _, now := range []time.Time{first, first.Add(48 * time.Hour)} {
		result, err := method.Complete(ctx, Flow{AuthRequest: loginRequestFor("corp-ldap", "alice"), Now: now}, iamv1.User{}, Answer{Password: "secret"})
		if err != nil || result.Subject == nil {
			t.Fatalf("sign-in: %+v, %v", result, err)
		}
		requireConfirmed(t, c, "alice", now)
	}
}

func offlineDiscovery(t *testing.T, scopes []string) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 server.URL,
			"authorization_endpoint": server.URL + "/authorize",
			"token_endpoint":         server.URL + "/token",
			"jwks_uri":               server.URL + "/jwks",
			"scopes_supported":       scopes,
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestOIDCAsksForOfflineAccessWhenTheProviderOffersIt(t *testing.T) {
	c, _ := startTestEnv(t)
	ctx := op.ContextWithIssuer(context.Background(), "https://sso.example.test")
	offers := offlineDiscovery(t, []string{"openid", "offline_access"})
	lacks := offlineDiscovery(t, []string{"openid"})
	cases := []struct {
		name   string
		issuer string
		scopes []string
		want   bool
	}{
		{"offered", offers.URL, nil, true},
		{"not-offered", lacks.URL, nil, false},
		{"admin-chose-the-scopes", offers.URL, []string{"openid"}, false},
	}
	for _, tc := range cases {
		provider := oidcProviderFixture("offline-"+tc.name, tc.issuer)
		provider.Spec.OIDC.Scopes = tc.scopes
		if err := c.Create(ctx, &provider); err != nil {
			t.Fatal(err)
		}
		parties := DefaultRelyingParties(func([]byte) *http.Client { return http.DefaultClient }, func(context.Context, iamv1.IdentityProvider) (string, error) { return "secret", nil })
		cookie := UpstreamCookie{Verifier: "verifier-value-long-enough-0123456789", Nonce: "nonce", State: "request"}
		request := iamv1.AuthRequest{Status: iamv1.AuthRequestStatus{Login: iamv1.LoginState{Provider: provider.Name, Upstream: EncodeUpstream(cookie)}}}
		challenge, err := NewOIDC(c, parties).Begin(ctx, Flow{AuthRequest: request}, iamv1.User{})
		if err != nil {
			t.Fatal(err)
		}
		redirect, err := url.Parse(challenge.Redirect)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(strings.Fields(redirect.Query().Get("scope")), "offline_access"); got != tc.want {
			t.Fatalf("%s: offline_access asked = %t, want %t (%s)", tc.name, got, tc.want, redirect.Query().Get("scope"))
		}
	}
}

func TestOIDCSignInKeepsTheGrantOfTheUser(t *testing.T) {
	c, _ := startTestEnv(t)
	issuer := newFakeUpstreamIssuer(t)
	provider := oidcProviderFixture("grant-oidc", issuer.server.URL)
	ctx := op.ContextWithIssuer(context.Background(), "https://sso.example.test")
	if err := c.Create(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	method := NewOIDC(c, fixedRelyingParty("client-secret"))
	cookie := UpstreamCookie{Verifier: "verifier-value-long-enough-0123456789", Nonce: "a-nonce-value", State: "auth-request-1"}
	request := iamv1.AuthRequest{Status: iamv1.AuthRequestStatus{Login: iamv1.LoginState{Provider: provider.Name, Upstream: EncodeUpstream(cookie)}}}
	signIn := func(now time.Time, refreshToken string) {
		t.Helper()
		issuer.refreshToken = refreshToken
		issuer.claims = map[string]any{
			"iss": issuer.server.URL, "sub": "subject-1", "aud": provider.Spec.OIDC.ClientID,
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": cookie.Nonce,
			"preferred_username": "olive",
		}
		result, err := method.Complete(ctx, Flow{AuthRequest: request, Now: now}, iamv1.User{}, Answer{Code: "auth-code-1"})
		if err != nil || result.Subject == nil {
			t.Fatalf("sign-in: %+v, %v", result, err)
		}
	}
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	key := client.ObjectKey{Namespace: "bedrock-system", Name: "olive-upstream"}

	for i, token := range []string{"first-grant", "second-grant"} {
		at := now.Add(time.Duration(i) * time.Hour)
		signIn(at, token)
		user := requireConfirmed(t, c, "olive", at)
		var stored corev1.Secret
		if err := c.Get(ctx, key, &stored); err != nil {
			t.Fatal(err)
		}
		if got := UpstreamRefreshToken(stored, user, *provider.Spec.OIDC); got != token {
			t.Fatalf("stored refresh token %q, want %q", got, token)
		}
		if stored.Labels[commonv1.LabelAuthn] != "true" {
			t.Fatalf("the Secret lacks the authn label: %v", stored.Labels)
		}
		if len(stored.OwnerReferences) != 1 || stored.OwnerReferences[0].UID != user.UID || stored.OwnerReferences[0].Kind != "User" {
			t.Fatalf("owner references %+v, want the User", stored.OwnerReferences)
		}
		other := *provider.Spec.OIDC
		other.Issuer = "https://elsewhere.example.test"
		if got := UpstreamRefreshToken(stored, user, other); got != "" {
			t.Fatal("a token of one issuer must never go to another")
		}
		replaced := user
		replaced.UID = "another-user"
		if got := UpstreamRefreshToken(stored, replaced, *provider.Spec.OIDC); got != "" {
			t.Fatal("a new user of the same name must not inherit the token")
		}
	}

	signIn(now.Add(3*time.Hour), "")
	if err := c.Get(ctx, key, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a sign-in without a refresh token must drop the old one, got %v", err)
	}
}

func TestKeepUpstreamGrantLeavesASecretThatIsNotAGrant(t *testing.T) {
	c, _ := startTestEnv(t)
	ctx := context.Background()
	credentials := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "corp-upstream", Labels: map[string]string{commonv1.LabelAuthn: "true"}},
		Data:       map[string][]byte{"clientSecret": []byte("the-client-secret")},
	}
	if err := c.Create(ctx, credentials); err != nil {
		t.Fatal(err)
	}
	user := iamv1.User{ObjectMeta: metav1.ObjectMeta{Name: "corp", UID: "user-uid"}}
	provider := iamv1.OIDCProvider{Issuer: "https://issuer.example.test", ClientID: "bedrock"}
	untouched := func(after string) {
		t.Helper()
		var stored corev1.Secret
		if err := c.Get(ctx, client.ObjectKeyFromObject(credentials), &stored); err != nil {
			t.Fatalf("%s: %v", after, err)
		}
		if stored.ResourceVersion != credentials.ResourceVersion {
			t.Fatalf("%s: the credentials were written", after)
		}
	}

	if err := KeepUpstreamGrant(ctx, c, user, provider, "a-grant"); err == nil {
		t.Fatal("the sign-in must fail when its grant has no place")
	}
	untouched("a sign-in with a refresh token")
	if err := KeepUpstreamGrant(ctx, c, user, provider, ""); err != nil {
		t.Fatal(err)
	}
	untouched("a sign-in without a refresh token")
}
