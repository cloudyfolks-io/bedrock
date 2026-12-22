package housekeeping

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/go-ldap/ldap/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
)

// asAuthn gives a client that may only do what the bedrock-authn
// ServiceAccount may do.
func asAuthn(t *testing.T, admin client.Client, cfg *rest.Config) client.Client {
	t.Helper()
	for _, file := range []string{"10-rbac.yaml", "20-secret-policy.yaml"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "manifests", "85-authn", file))
		if err != nil {
			t.Fatal(err)
		}
		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
		for {
			var obj unstructured.Unstructured
			if err := decoder.Decode(&obj); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			if len(obj.Object) > 0 {
				create(t, admin, &obj)
			}
		}
	}
	impersonated := rest.CopyConfig(cfg)
	impersonated.Impersonate = rest.ImpersonationConfig{
		UserName: "system:serviceaccount:bedrock-system:bedrock-authn",
		Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:bedrock-system", "system:authenticated"},
	}
	c, err := client.New(impersonated, client.Options{Scheme: admin.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buffer := &bytes.Buffer{}
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(lockedWriter{&mu, buffer}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type directory struct {
	mu        sync.Mutex
	people    map[string][]string
	dialErr   error
	searchErr error
	dials     int
	searched  []string
}

var uidTerm = regexp.MustCompile(`\(uid=([^)]*)\)`)

func (d *directory) dial(context.Context, iamv1.IdentityProvider, []byte) (methods.LDAPConn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dials++
	if d.dialErr != nil {
		return nil, d.dialErr
	}
	return d, nil
}

func (d *directory) Bind(string, string) error { return nil }

func (d *directory) Close() error { return nil }

func (d *directory) Search(request *ldap.SearchRequest) (*ldap.SearchResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := uidTerm.FindStringSubmatch(request.Filter)[1]
	d.searched = append(d.searched, name)
	if d.searchErr != nil {
		return nil, d.searchErr
	}
	groups, found := d.people[name]
	if !found {
		return &ldap.SearchResult{}, nil
	}
	memberOf := make([]string, 0, len(groups))
	for _, group := range groups {
		memberOf = append(memberOf, "cn="+group+",ou=groups")
	}
	return &ldap.SearchResult{Entries: []*ldap.Entry{ldap.NewEntry("uid="+name+",ou=people", map[string][]string{"uid": {name}, "memberOf": memberOf})}}, nil
}

func (d *directory) set(change func(*directory)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change(d)
}

func (d *directory) counts() (int, []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	dials, searched := d.dials, slices.Clone(d.searched)
	d.dials, d.searched = 0, nil
	slices.Sort(searched)
	return dials, searched
}

func federated(name, provider string) *iamv1.User {
	return &iamv1.User{ObjectMeta: objectMeta(name), Spec: iamv1.UserSpec{Username: name, Source: provider}}
}

func loginsOf(user string) []client.Object {
	later := federatedExpiry()
	return []client.Object{
		&iamv1.Session{ObjectMeta: objectMeta("session-" + user), Spec: iamv1.SessionSpec{UserRef: user, AuthTime: later, ExpiresAt: later}},
		&iamv1.RefreshToken{ObjectMeta: objectMeta("refresh-" + user), Spec: iamv1.RefreshTokenSpec{Family: "family-" + user, UserRef: user, ClientID: "bedrock-cli", AuthTime: later, ExpiresAt: later}},
	}
}

func apiTokenOf(user string) *iamv1.APIToken {
	return &iamv1.APIToken{ObjectMeta: objectMeta("token-" + user), Spec: iamv1.APITokenSpec{UserRef: user}}
}

func userNamed(t *testing.T, c client.Client, name string) iamv1.User {
	t.Helper()
	var user iamv1.User
	if err := c.Get(context.Background(), objectKey(name), &user); err != nil {
		t.Fatal(err)
	}
	return user
}

func requireUpstream(t *testing.T, c client.Client, name, reason string) iamv1.User {
	t.Helper()
	user := userNamed(t, c, name)
	condition := meta.FindStatusCondition(user.Status.Conditions, iamv1.ConditionUpstreamActive)
	if condition == nil || condition.Reason != reason || (condition.Status == "True") != (reason == iamv1.ReasonVerified) {
		t.Fatalf("%s: condition %+v, want %s", name, condition, reason)
	}
	return user
}

func exists(t *testing.T, c client.Client, name string, obj client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), objectKey(name), obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func requireLogins(t *testing.T, c client.Client, user string, want bool) {
	t.Helper()
	session := exists(t, c, "session-"+user, &iamv1.Session{})
	refresh := exists(t, c, "refresh-"+user, &iamv1.RefreshToken{})
	if session != want || refresh != want {
		t.Fatalf("%s: session %t, refresh token %t, want %t", user, session, refresh, want)
	}
}

func check(t *testing.T, u *Upstream, now time.Time) {
	t.Helper()
	u.Clock = func() time.Time { return now }
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestUpstreamCheckOfLDAPUsers(t *testing.T) {
	c, cfg := startTestEnv(t)
	ctx := context.Background()
	provider := &iamv1.IdentityProvider{
		ObjectMeta: objectMeta("corp-ldap"),
		Spec: iamv1.IdentityProviderSpec{
			Type:      iamv1.IdentityProviderTypeLDAP,
			SecretRef: "bind",
			LDAP: &iamv1.LDAPProvider{
				URL: "ldaps://directory.example.test", BindDN: "cn=reader", MemberOfAttribute: "memberOf",
				UserSearch: iamv1.LDAPUserSearch{BaseDN: "ou=people", UsernameAttribute: "uid"},
			},
			GroupMapping: []iamv1.GroupMapping{{External: "platform-ops", Group: "ops"}},
		},
	}
	bind := &corev1.Secret{ObjectMeta: objectMeta("bind"), Data: map[string][]byte{"bindPassword": []byte("bind-password-value")}}
	bind.Labels = map[string]string{commonv1.LabelAuthn: "true"}
	local := &iamv1.User{ObjectMeta: objectMeta("local"), Spec: iamv1.UserSpec{Username: "local"}}
	create(t, c, provider, bind, local, federated("dave", "corp-ldap"), federated("erin", "corp-ldap"), federated("idle", "corp-ldap"), apiTokenOf("erin"))
	create(t, c, loginsOf("dave")...)
	create(t, c, loginsOf("local")...)
	log := captureLog(t)
	dir := &directory{people: map[string][]string{"dave": {"platform-ops"}, "erin": nil, "idle": nil}}
	u := &Upstream{Client: asAuthn(t, c, cfg), Dial: dir.dial}
	unchanged := func(names ...string) func() {
		t.Helper()
		before := map[string]string{}
		for _, name := range names {
			before[name] = userNamed(t, c, name).ResourceVersion
		}
		return func() {
			t.Helper()
			for _, name := range names {
				if got := userNamed(t, c, name).ResourceVersion; got != before[name] {
					t.Fatalf("%s was written", name)
				}
			}
		}
	}

	untouched := unchanged("local", "idle")
	check(t, u, t0)
	dave := requireUpstream(t, c, "dave", iamv1.ReasonVerified)
	if !dave.Status.UpstreamVerifiedAt.Time.Equal(t0) || !slices.Equal(dave.Spec.Groups, []string{"ops"}) {
		t.Fatalf("dave: verified %v, groups %v", dave.Status.UpstreamVerifiedAt, dave.Spec.Groups)
	}
	requireUpstream(t, c, "erin", iamv1.ReasonVerified)
	untouched()
	if dials, searched := dir.counts(); dials != 1 || !slices.Equal(searched, []string{"dave", "erin"}) {
		t.Fatalf("one connection and one search per signed-in user, got %d dials and %v", dials, searched)
	}

	quiet := unchanged("local", "idle", "dave", "erin")
	check(t, u, t0.Add(10*time.Minute))
	quiet()
	check(t, u, t0.Add(50*time.Minute))
	if got := userNamed(t, c, "dave").Status.UpstreamVerifiedAt; !got.Time.Equal(t0.Add(50 * time.Minute)) {
		t.Fatalf("upstreamVerifiedAt %v must follow within the slack", got)
	}

	for _, broken := range []func(*directory){
		func(d *directory) {
			d.dialErr = errors.New("connection refused")
			d.people = nil
		},
		func(d *directory) {
			d.dialErr, d.searchErr = nil, ldap.NewError(ldap.LDAPResultNoSuchObject, errors.New("no such object"))
		},
	} {
		dir.set(broken)
		quiet = unchanged("dave", "erin")
		check(t, u, t0.Add(100*time.Hour))
		quiet()
		requireLogins(t, c, "dave", true)
	}

	dir.set(func(d *directory) { d.searchErr, d.people = nil, map[string][]string{} })
	check(t, u, t0.Add(101*time.Hour))
	requireUpstream(t, c, "dave", iamv1.ReasonNotFoundAtProvider)
	requireUpstream(t, c, "erin", iamv1.ReasonNotFoundAtProvider)
	requireLogins(t, c, "dave", false)
	requireLogins(t, c, "local", true)
	if !exists(t, c, "token-erin", &iamv1.APIToken{}) {
		t.Fatal("an API token is refused, not deleted")
	}
	quiet = unchanged("erin")
	check(t, u, t0.Add(102*time.Hour))
	quiet()

	dir.set(func(d *directory) { d.people = map[string][]string{"erin": nil} })
	check(t, u, t0.Add(103*time.Hour))
	requireUpstream(t, c, "erin", iamv1.ReasonVerified)

	provider.Spec.Disabled = true
	if err := c.Update(ctx, provider); err != nil {
		t.Fatal(err)
	}
	dir.counts()
	check(t, u, t0.Add(104*time.Hour))
	requireUpstream(t, c, "erin", iamv1.ReasonProviderDisabled)
	if dials, _ := dir.counts(); dials != 0 {
		t.Fatalf("a disabled provider was dialled %d times", dials)
	}
	if err := c.Delete(ctx, provider); err != nil {
		t.Fatal(err)
	}
	create(t, c, federated("frank", "corp-ldap"), apiTokenOf("frank"))
	check(t, u, t0.Add(105*time.Hour))
	requireUpstream(t, c, "frank", iamv1.ReasonProviderDisabled)
	untouched()
	if strings.Contains(log.String(), "bind-password-value") {
		t.Fatalf("the log holds the bind password:\n%s", log)
	}
}

func TestUpstreamCheckStopsAskingAProviderThatDoesNotAnswer(t *testing.T) {
	c, cfg := startTestEnv(t)
	provider := &iamv1.IdentityProvider{
		ObjectMeta: objectMeta("corp-ldap"),
		Spec: iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeLDAP, SecretRef: "bind", LDAP: &iamv1.LDAPProvider{
			URL: "ldaps://directory.example.test", BindDN: "cn=reader", UserSearch: iamv1.LDAPUserSearch{BaseDN: "ou=people", UsernameAttribute: "uid"},
		}},
	}
	bind := &corev1.Secret{ObjectMeta: objectMeta("bind"), Data: map[string][]byte{"bindPassword": []byte("reader")}}
	create(t, c, provider, bind)
	for _, name := range []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"} {
		create(t, c, federated(name, "corp-ldap"), apiTokenOf(name))
	}
	dir := &directory{dialErr: errors.New("connection refused")}
	u := &Upstream{Client: asAuthn(t, c, cfg), Dial: dir.dial}

	check(t, u, t0)
	if dials, _ := dir.counts(); dials != maxUnreachable {
		t.Fatalf("%d dials to a provider that is down, want %d", dials, maxUnreachable)
	}
	dir.set(func(d *directory) {
		d.dialErr, d.people = nil, map[string][]string{}
		d.searchErr = ldap.NewError(ldap.LDAPResultUnwillingToPerform, errors.New("unwilling"))
	})
	check(t, u, t0.Add(10*time.Minute))
	_, second := dir.counts()
	check(t, u, t0.Add(20*time.Minute))
	_, third := dir.counts()
	if !slices.Equal(second, []string{"a1", "a2", "a6", "a7", "a8"}) || !slices.Equal(third, []string{"a1", "a2", "a3", "a4", "a5"}) {
		t.Fatalf("the users that were not asked for the longest come first: %v then %v", second, third)
	}
}

type issuer struct {
	server   *httptest.Server
	key      *rsa.PrivateKey
	mu       sync.Mutex
	live     map[string]string
	seen     []string
	groups   []string
	status   int
	code     string
	postOnly bool
	during   func()
}

func newIssuer(t *testing.T) *issuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &issuer{key: key, live: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.server.URL, "authorization_endpoint": f.server.URL + "/authorize",
			"token_endpoint": f.server.URL + "/token", "jwks_uri": f.server.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "key", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", f.token)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func refuseToken(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": description})
}

func (f *issuer) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	given := r.PostForm.Get("refresh_token")
	f.mu.Lock()
	during := f.during
	f.during = nil
	f.mu.Unlock()
	if during != nil {
		during()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, given)
	_, _, basic := r.BasicAuth()
	sub, known := f.live[given]
	switch {
	case f.status != 0:
		refuseToken(w, f.status, f.code, "cannot serve "+given)
		return
	case f.postOnly && basic:
		refuseToken(w, http.StatusUnauthorized, "invalid_client", "use the form")
		return
	case !known:
		refuseToken(w, http.StatusBadRequest, "invalid_grant", "unknown token "+given)
		return
	}
	delete(f.live, given)
	next := given + "-next"
	f.live[next] = sub
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: &jose.JSONWebKey{Key: f.key, KeyID: "key", Algorithm: "RS256", Use: "sig"}}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Dex puts the nonce of the sign-in into every refreshed ID token.
	idToken, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": f.server.URL, "sub": sub, "aud": "bedrock", "nonce": "nonce-of-the-sign-in",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": f.groups,
	}).Serialize()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access", "token_type": "Bearer", "expires_in": 60, "refresh_token": next, "id_token": idToken})
}

func (f *issuer) set(change func(*issuer)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *issuer) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := f.seen
	f.seen = nil
	return seen
}

func TestUpstreamCheckOfOIDCUsers(t *testing.T) {
	c, cfg := startTestEnv(t)
	ctx := context.Background()
	upstream := newIssuer(t)
	provider := &iamv1.IdentityProvider{
		ObjectMeta: objectMeta("corp-oidc"),
		Spec: iamv1.IdentityProviderSpec{
			Type: iamv1.IdentityProviderTypeOIDC, SecretRef: "client",
			OIDC:         &iamv1.OIDCProvider{Issuer: upstream.server.URL, ClientID: "bedrock"},
			GroupMapping: []iamv1.GroupMapping{{External: "platform-ops", Group: "ops"}},
		},
	}
	olive := federated("olive", "corp-oidc")
	create(t, c, provider, olive, apiTokenOf("olive"))
	create(t, c, loginsOf("olive")...)
	olive.Status.UpstreamSubject = "subject-olive"
	if err := c.Status().Update(ctx, olive); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	authn := asAuthn(t, c, cfg)
	signIn := func(grant string) {
		upstream.set(func(f *issuer) { f.live[grant] = "subject-olive" })
		if err := methods.KeepUpstreamGrant(ctx, authn, userNamed(t, c, "olive"), *provider.Spec.OIDC, grant); err != nil {
			t.Errorf("store the grant: %v", err)
		}
	}
	stored := func() string {
		t.Helper()
		var held corev1.Secret
		if err := c.Get(ctx, objectKey("olive-upstream"), &held); err != nil {
			if apierrors.IsNotFound(err) {
				return ""
			}
			t.Fatal(err)
		}
		return methods.UpstreamRefreshToken(held, userNamed(t, c, "olive"), *provider.Spec.OIDC)
	}
	u := &Upstream{Client: authn, RelyingParty: methods.DefaultRelyingParties(
		func([]byte) *http.Client { return http.DefaultClient },
		func(context.Context, iamv1.IdentityProvider) (string, error) { return "client-secret-value", nil },
	)}

	check(t, u, t0)
	if got := upstream.requests(); len(got) != 0 {
		t.Fatalf("without a stored grant there is nothing to ask: %v", got)
	}

	signIn("grant-a")
	upstream.set(func(f *issuer) { f.groups = []string{"platform-ops"} })
	check(t, u, t0)
	user := requireUpstream(t, c, "olive", iamv1.ReasonVerified)
	if stored() != "grant-a-next" || !slices.Equal(user.Spec.Groups, []string{"ops"}) {
		t.Fatalf("stored %q, groups %v", stored(), user.Spec.Groups)
	}
	upstream.set(func(f *issuer) { f.postOnly, f.groups = true, []string{} })
	check(t, u, t0.Add(10*time.Minute))
	if stored() != "grant-a-next-next" || len(userNamed(t, c, "olive").Spec.Groups) != 0 {
		t.Fatalf("stored %q, groups %v", stored(), userNamed(t, c, "olive").Spec.Groups)
	}
	upstream.requests()

	for status, code := range map[int]string{
		http.StatusInternalServerError: "invalid_grant",
		http.StatusBadGateway:          "server_error",
		http.StatusServiceUnavailable:  "temporarily_unavailable",
	} {
		upstream.set(func(f *issuer) { f.status, f.code, f.postOnly = status, code, false })
		before := userNamed(t, c, "olive").ResourceVersion
		check(t, u, t0.Add(100*time.Hour))
		if userNamed(t, c, "olive").ResourceVersion != before || stored() != "grant-a-next-next" {
			t.Fatalf("a %d changed something: stored %q", status, stored())
		}
		requireLogins(t, c, "olive", true)
	}
	upstream.set(func(f *issuer) { f.status = 0 })

	upstream.set(func(f *issuer) { f.during = func() { signIn("grant-b") } })
	check(t, u, t0.Add(101*time.Hour))
	if stored() != "grant-b" {
		t.Fatalf("a rotation must not replace the grant of a newer sign-in: %q", stored())
	}

	upstream.set(func(f *issuer) {
		f.during = func() {
			upstream.set(func(f *issuer) { delete(f.live, "grant-b") })
			signIn("grant-c")
			fresh := userNamed(t, c, "olive")
			fresh.Status = methods.UpstreamConfirmed(fresh.Status, t0.Add(101*time.Hour+time.Second))
			if err := c.Status().Update(ctx, &fresh); err != nil {
				t.Errorf("confirm: %v", err)
			}
		}
	})
	check(t, u, t0.Add(102*time.Hour))
	requireUpstream(t, c, "olive", iamv1.ReasonVerified)
	requireLogins(t, c, "olive", true)
	if stored() != "grant-c" {
		t.Fatalf("stored %q, want the grant of the newer sign-in", stored())
	}

	// Another replica rotated the token meanwhile, and only the Secret shows it.
	upstream.set(func(f *issuer) {
		f.during = func() {
			upstream.set(func(f *issuer) { delete(f.live, "grant-c") })
			signIn("grant-d")
		}
	})
	check(t, u, t0.Add(102*time.Hour+time.Minute))
	requireUpstream(t, c, "olive", iamv1.ReasonVerified)
	requireLogins(t, c, "olive", true)
	if stored() != "grant-d" {
		t.Fatalf("stored %q, want the newer grant", stored())
	}

	other := provider.DeepCopy()
	other.Spec.OIDC.Issuer = "https://elsewhere.example.test"
	if err := c.Update(ctx, other); err != nil {
		t.Fatal(err)
	}
	upstream.requests()
	check(t, u, t0.Add(103*time.Hour))
	if got := upstream.requests(); len(got) != 0 {
		t.Fatalf("a grant of one issuer went out after the issuer changed: %v", got)
	}
	other.Spec.OIDC.Issuer = upstream.server.URL
	if err := c.Update(ctx, other); err != nil {
		t.Fatal(err)
	}

	upstream.set(func(f *issuer) { delete(f.live, "grant-d") })
	check(t, u, t0.Add(104*time.Hour))
	requireUpstream(t, c, "olive", iamv1.ReasonGrantRevoked)
	requireLogins(t, c, "olive", false)
	if got := upstream.requests(); !slices.Equal(got, []string{"grant-d"}) {
		t.Fatalf("a refused grant is asked once, got %v", got)
	}
	if exists(t, c, "olive-upstream", &corev1.Secret{}) || !exists(t, c, "token-olive", &iamv1.APIToken{}) {
		t.Fatal("the dead grant goes and the API token stays")
	}
	check(t, u, t0.Add(105*time.Hour))
	if got := upstream.requests(); len(got) != 0 {
		t.Fatalf("nothing is left to ask: %v", got)
	}

	for _, secret := range []string{"grant-", "client-secret-value"} {
		if strings.Contains(log.String(), secret) {
			t.Fatalf("the log holds %q:\n%s", secret, log)
		}
	}
}

func TestRunChecksUpstreamAccounts(t *testing.T) {
	c, cfg := startTestEnv(t)
	create(t, c, federated("gina", "gone"), apiTokenOf("gina"))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, c, "replica-a", time.Minute, &Upstream{Client: c, Clock: time.Now}) }()
	eventually(t, "the leader to check gina", func() bool {
		return meta.IsStatusConditionFalse(userNamed(t, c, "gina").Status.Conditions, iamv1.ConditionUpstreamActive)
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func oidcFixture(t *testing.T, c client.Client, upstream *issuer, names ...string) iamv1.IdentityProvider {
	t.Helper()
	provider := &iamv1.IdentityProvider{
		ObjectMeta: objectMeta("corp-oidc"),
		Spec:       iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeOIDC, OIDC: &iamv1.OIDCProvider{Issuer: upstream.server.URL, ClientID: "bedrock"}},
	}
	create(t, c, provider)
	for _, name := range names {
		create(t, c, federated(name, "corp-oidc"), apiTokenOf(name))
		upstream.set(func(f *issuer) { f.live["grant-"+name] = "subject-" + name })
		if err := methods.KeepUpstreamGrant(context.Background(), c, userNamed(t, c, name), *provider.Spec.OIDC, "grant-"+name); err != nil {
			t.Fatal(err)
		}
	}
	return *provider
}

func testUpstream(c client.Client) *Upstream {
	return &Upstream{Client: c, Clock: time.Now, RelyingParty: methods.DefaultRelyingParties(
		func([]byte) *http.Client { return http.DefaultClient },
		func(context.Context, iamv1.IdentityProvider) (string, error) { return "client-secret-value", nil },
	)}
}

func TestUpstreamCheckGivesUpOnAProviderThatDoesNotServe(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	oidcFixture(t, c, upstream, "a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8")
	// Users without a stored grant stand between the others and say nothing
	// about the provider.
	for _, name := range []string{"a0", "a11", "a31", "a41"} {
		create(t, c, federated(name, "corp-oidc"), apiTokenOf(name))
	}
	cases := []struct {
		status   int
		code     string
		requests int
	}{
		// The first user is tried with the secret in the header and in the form.
		{http.StatusUnauthorized, "invalid_client", maxUnreachable + 1},
		{http.StatusInternalServerError, "server_error", maxUnreachable},
		{http.StatusInternalServerError, "invalid_grant", maxUnreachable},
		{http.StatusNotImplemented, "", maxUnreachable},
		{http.StatusTooManyRequests, "", maxUnreachable},
		{http.StatusForbidden, "", maxUnreachable},
		{http.StatusNotFound, "", maxUnreachable},
		// An OAuth error is about one user.
		{http.StatusBadRequest, "invalid_request", 8},
		{http.StatusForbidden, "access_denied", 8},
	}
	for _, tc := range cases {
		upstream.set(func(f *issuer) { f.status, f.code = tc.status, tc.code })
		check(t, testUpstream(c), t0)
		if got := upstream.requests(); len(got) != tc.requests {
			t.Errorf("%d %q: %d requests, want %d", tc.status, tc.code, len(got), tc.requests)
		}
	}
}

// secretWrites refuses the writes of Secrets that refuse picks. rotations counts
// the writes of a rotated token, and is 0 for any other write.
type secretWrites struct {
	client.Client
	mu        sync.Mutex
	rotations int
	refuse    func(rotation int) bool
}

func (s *secretWrites) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if held, ok := obj.(*corev1.Secret); ok {
		s.mu.Lock()
		rotation := 0
		if strings.HasSuffix(string(held.Data["refreshToken"]), "-next") {
			s.rotations++
			rotation = s.rotations
		}
		refused := s.refuse(rotation)
		s.mu.Unlock()
		if refused {
			return errors.New("admission webhook denied the request")
		}
	}
	return s.Client.Update(ctx, obj, opts...)
}

func storedGrant(t *testing.T, c client.Client, provider iamv1.IdentityProvider, user string) string {
	t.Helper()
	var held corev1.Secret
	if err := c.Get(context.Background(), objectKey(methods.UpstreamSecretName(user)), &held); err != nil {
		t.Fatal(err)
	}
	return methods.UpstreamRefreshToken(held, userNamed(t, c, user), *provider.Spec.OIDC)
}

func TestNoTokenIsSpentWhileSecretsCannotBeWritten(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	oidcFixture(t, c, upstream, "a1", "a2", "a3")
	u := testUpstream(&secretWrites{Client: c, refuse: func(int) bool { return true }})

	check(t, u, t0)
	check(t, u, t0.Add(10*time.Minute))
	if got := upstream.requests(); len(got) != 0 {
		t.Fatalf("tokens spent that could not be stored: %v", got)
	}
}

func TestAFailedStoreEndsThePass(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	oidcFixture(t, c, upstream, "a1", "a2", "a3")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	writes := &secretWrites{Client: c, refuse: func(rotation int) bool { return rotation > 0 }}
	// The store is tried for a minute. A shorter one does for the test.
	u := testUpstream(writes)
	u.rotateTimeout = time.Second

	if err := u.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if got := upstream.requests(); len(got) != 1 {
		t.Fatalf("%d tokens spent after a failed store, want 1: %v", len(got), got)
	}
}

func TestARotatedTokenOutlivesShortWriteFailures(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	provider := oidcFixture(t, c, upstream, "olive")
	u := testUpstream(&secretWrites{Client: c, refuse: func(rotation int) bool { return rotation > 0 && rotation <= 4 }})

	check(t, u, t0)
	if got := storedGrant(t, c, provider, "olive"); got != "grant-olive-next" {
		t.Fatalf("the rotated token was lost: %q", got)
	}
	requireUpstream(t, c, "olive", iamv1.ReasonVerified)
}

func TestASlowProviderDelaysNoOther(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	oidcFixture(t, c, upstream, "olive")
	ldapProvider := &iamv1.IdentityProvider{
		ObjectMeta: objectMeta("corp-ldap"),
		Spec: iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeLDAP, SecretRef: "bind", LDAP: &iamv1.LDAPProvider{
			URL: "ldaps://directory.example.test", BindDN: "cn=reader", UserSearch: iamv1.LDAPUserSearch{BaseDN: "ou=people", UsernameAttribute: "uid"},
		}},
	}
	bind := &corev1.Secret{ObjectMeta: objectMeta("bind"), Data: map[string][]byte{"bindPassword": []byte("reader")}}
	create(t, c, ldapProvider, bind, federated("dave", "corp-ldap"), apiTokenOf("dave"))
	entered, answer := make(chan struct{}), make(chan struct{})
	upstream.set(func(f *issuer) {
		f.during = func() {
			close(entered)
			<-answer
		}
	})
	dir := &directory{people: map[string][]string{"dave": nil}}
	u := testUpstream(c)
	u.Dial = dir.dial
	var checks sync.WaitGroup
	release := sync.OnceFunc(func() { close(answer) })
	t.Cleanup(func() {
		release()
		checks.Wait()
	})
	next := func() {
		checks.Go(func() {
			if err := u.Check(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	daveIs := func(status metav1.ConditionStatus) func() bool {
		return func() bool {
			condition := meta.FindStatusCondition(userNamed(t, c, "dave").Status.Conditions, iamv1.ConditionUpstreamActive)
			return condition != nil && condition.Status == status
		}
	}

	next()
	<-entered
	eventually(t, "the directory to confirm dave", daveIs(metav1.ConditionTrue))
	dir.set(func(d *directory) { d.people = map[string][]string{} })
	eventually(t, "the next check of the directory, while the other provider still hangs", func() bool {
		next()
		time.Sleep(100 * time.Millisecond)
		return daveIs(metav1.ConditionFalse)()
	})
	if got := upstream.requests(); len(got) != 0 {
		t.Fatalf("the directory was checked only after the other provider answered: %v", got)
	}
	release()
	checks.Wait()
	if got := upstream.requests(); !slices.Equal(got, []string{"grant-olive"}) {
		t.Fatalf("one pass of a provider runs at a time, got requests %v", got)
	}
}

func TestAPassLongerThanTheLimitIsLogged(t *testing.T) {
	c, _ := startTestEnv(t)
	upstream := newIssuer(t)
	oidcFixture(t, c, upstream, "a1", "a2")
	log := captureLog(t)
	u := testUpstream(c)
	const warning = "takes longer than its maxUnverified"

	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), warning) {
		t.Fatalf("a short pass was called long:\n%s", log)
	}
	now := t0
	u.Clock = func() time.Time {
		now = now.Add(12 * time.Hour)
		return now
	}
	if err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), warning) {
		t.Fatalf("the log says nothing of a pass of days:\n%s", log)
	}
}

func TestTheLeaseStaysUntilARotationIsStored(t *testing.T) {
	c, cfg := startTestEnv(t)
	upstream := newIssuer(t)
	provider := oidcFixture(t, c, upstream, "olive")
	entered, answer := make(chan struct{}), make(chan struct{})
	upstream.set(func(f *issuer) {
		f.during = func() {
			close(entered)
			<-answer
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, c, "replica-a", time.Minute, testUpstream(c)) }()
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("the leader never asked the provider")
	}
	cancel()
	time.Sleep(2 * time.Second)
	if got := holder(c); got != "replica-a" {
		close(answer)
		t.Fatalf("the lease went to %q while the old leader still rotates", got)
	}
	close(answer)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var stored corev1.Secret
	if err := c.Get(context.Background(), objectKey("olive-upstream"), &stored); err != nil {
		t.Fatal(err)
	}
	if got := methods.UpstreamRefreshToken(stored, userNamed(t, c, "olive"), *provider.Spec.OIDC); got != "grant-olive-next" {
		t.Fatalf("the rotated token was lost: %q", got)
	}
	if got := holder(c); got != "" {
		t.Fatalf("the lease must be released at the end, holder %q", got)
	}
}
