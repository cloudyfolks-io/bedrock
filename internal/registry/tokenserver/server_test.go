package tokenserver

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

type access struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

type fixture struct {
	handler *Handler
	key     ed25519.PrivateKey
	calls   int
	fail    error
}

func (f *fixture) Authenticate(_ context.Context, username, password string) (Identity, error) {
	f.calls++
	if f.fail != nil {
		return Identity{}, f.fail
	}
	if username != "alice" || password != "correct" {
		return Identity{}, ErrUnauthenticated
	}
	return Identity{Subject: "alice", Authorize: func(namespace string) (string, error) {
		switch namespace {
		case "mine/images":
			return token.PermissionPushPull, nil
		case "broken/images":
			return "", errors.New("lookup of another project failed")
		}
		return "", nil
	}}, nil
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{key: ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))}
	var services []Service
	for name, cache := range map[string]bool{"hosted": false, "cache": true} {
		issuer, err := token.NewIssuer("issuer", name, f.key)
		if err != nil {
			t.Fatal(err)
		}
		services = append(services, Service{Issuer: issuer, Cache: cache})
	}
	f.handler = &Handler{Auth: f, Services: Static(services)}
	return f
}

func (f *fixture) get(t *testing.T, user, password string, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, Path+"?"+query.Encode(), nil)
	if user != "" || password != "" {
		request.SetBasicAuth(user, password)
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, request)
	return recorder
}

func (f *fixture) grants(t *testing.T, recorder *httptest.ResponseRecorder, audience string) []access {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", recorder.Code, recorder.Body)
	}
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Token == "" || body.Token != body.AccessToken || body.ExpiresIn != 60 {
		t.Fatalf("unexpected token response %s: %v", recorder.Body, err)
	}
	parsed, err := jwt.ParseSigned(body.Token, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		t.Fatal(err)
	}
	var claims jwt.Claims
	var private struct {
		Access []access `json:"access"`
	}
	if err := parsed.Claims(f.key.Public(), &claims, &private); err != nil {
		t.Fatal(err)
	}
	if len(claims.Audience) != 1 || claims.Audience[0] != audience || claims.Subject != "alice" {
		t.Fatalf("token for %v subject %q, want audience %q", claims.Audience, claims.Subject, audience)
	}
	return private.Access
}

func TestTokenEndpointGrantsOnlyWhatTheIdentityHolds(t *testing.T) {
	f := newFixture(t)
	query := url.Values{"service": {"hosted"}, "scope": {"repository:mine/images/app:pull,push", "repository:theirs/images/app:pull registry:catalog:*"}, "account": {"mallory"}}
	recorder := f.get(t, "alice", "correct", query)
	got := f.grants(t, recorder, "hosted")
	if len(got) != 1 || got[0].Name != "mine/images/app" || strings.Join(got[0].Actions, ",") != "pull,push" {
		t.Fatalf("access %+v", got)
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("a token response must not be cached")
	}
	if got := f.grants(t, f.get(t, "alice", "correct", url.Values{"service": {"hosted"}}), "hosted"); len(got) != 0 {
		t.Fatalf("a login without a scope got %+v", got)
	}
}

func TestCacheServiceGrantsPullOnlyToEveryIdentity(t *testing.T) {
	f := newFixture(t)
	query := url.Values{"service": {"cache"}, "scope": {"repository:library/alpine:pull,push,delete"}}
	got := f.grants(t, f.get(t, "alice", "correct", query), "cache")
	if len(got) != 1 || got[0].Name != "library/alpine" || strings.Join(got[0].Actions, ",") != "pull" {
		t.Fatalf("access %+v", got)
	}
	if recorder := f.get(t, "", "", query); recorder.Code != http.StatusUnauthorized {
		t.Fatalf("the cache gave an anonymous token: HTTP %d", recorder.Code)
	}
}

func TestTokenEndpointRefusals(t *testing.T) {
	hosted := url.Values{"service": {"hosted"}, "scope": {"repository:mine/images/app:pull"}}
	for name, tt := range map[string]struct {
		user, password string
		query          url.Values
		fail           error
		status         int
		authenticated  bool
	}{
		"anonymous":            {query: hosted, status: http.StatusUnauthorized},
		"empty password":       {user: "alice", query: hosted, status: http.StatusUnauthorized},
		"wrong password":       {user: "alice", password: "wrong", query: hosted, status: http.StatusUnauthorized, authenticated: true},
		"oversized password":   {user: "alice", password: strings.Repeat("x", maxPasswordBytes+1), query: hosted, status: http.StatusUnauthorized},
		"oversized username":   {user: strings.Repeat("x", maxUsernameBytes+1), password: "correct", query: hosted, status: http.StatusUnauthorized},
		"invalid UTF-8":        {user: "alice", password: "\xff", query: hosted, status: http.StatusUnauthorized},
		"unknown service":      {user: "alice", password: "correct", query: url.Values{"service": {"other"}}, status: http.StatusBadRequest},
		"missing service":      {user: "alice", password: "correct", query: url.Values{}, status: http.StatusBadRequest},
		"malformed scope":      {user: "alice", password: "correct", query: url.Values{"service": {"hosted"}, "scope": {"repository:mine/../app:pull"}}, status: http.StatusBadRequest, authenticated: true},
		"oversized query":      {user: "alice", password: "correct", query: url.Values{"service": {"hosted"}, "scope": {strings.Repeat("a", maxRequestBytes)}}, status: http.StatusBadRequest},
		"directory down":       {user: "alice", password: "correct", query: hosted, fail: errors.New("apiserver timeout for project secret-project"), status: http.StatusServiceUnavailable, authenticated: true},
		"authorization lookup": {user: "alice", password: "correct", query: url.Values{"service": {"hosted"}, "scope": {"repository:broken/images/app:pull"}}, status: http.StatusServiceUnavailable, authenticated: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.fail = tt.fail
			recorder := f.get(t, tt.user, tt.password, tt.query)
			if recorder.Code != tt.status {
				t.Fatalf("HTTP %d, want %d: %s", recorder.Code, tt.status, recorder.Body)
			}
			if (f.calls > 0) != tt.authenticated {
				t.Fatalf("the authenticator saw %d calls", f.calls)
			}
			body := recorder.Body.String()
			if strings.Contains(body, `"token"`) || strings.Contains(body, "secret-project") || strings.Contains(body, "another project") {
				t.Fatalf("the refusal leaks: %s", body)
			}
			if challenge := recorder.Header().Get("WWW-Authenticate"); (challenge != "") != (tt.status == http.StatusUnauthorized) {
				t.Fatalf("challenge %q with HTTP %d", challenge, tt.status)
			}
		})
	}
}

func TestTokenEndpointOAuthForm(t *testing.T) {
	f := newFixture(t)
	post := func(form url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, Path, strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		recorder := httptest.NewRecorder()
		f.handler.ServeHTTP(recorder, request)
		return recorder
	}
	form := url.Values{"grant_type": {"password"}, "service": {"hosted"}, "scope": {"repository:mine/images/app:pull"}, "username": {"alice"}, "password": {"correct"}}
	if got := f.grants(t, post(form), "hosted"); len(got) != 1 || got[0].Name != "mine/images/app" {
		t.Fatalf("access %+v", got)
	}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", "anything")
	if recorder := post(form); recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "unsupported_grant_type") {
		t.Fatalf("a refresh grant must be refused: HTTP %d %s", recorder.Code, recorder.Body)
	}
	form.Set("grant_type", "password")
	form.Set("scope", strings.Repeat("a", maxRequestBytes))
	if recorder := post(form); recorder.Code != http.StatusBadRequest {
		t.Fatalf("an oversized form must be refused: HTTP %d", recorder.Code)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		recorder := httptest.NewRecorder()
		f.handler.ServeHTTP(recorder, httptest.NewRequest(method, Path, nil))
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: HTTP %d", method, recorder.Code)
		}
	}
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/token/extra", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("another path: HTTP %d", recorder.Code)
	}
}

func TestKeyFileFollowsARotation(t *testing.T) {
	path := t.TempDir() + "/current"
	keys := &KeyFile{Path: path, Issuer: "issuer", Names: map[string]bool{"hosted": false, "cache": true}}
	if _, _, err := keys.Service("hosted"); err == nil {
		t.Fatal("a missing key file must fail closed")
	}
	sign := func(seed byte) string {
		t.Helper()
		raw := make([]byte, ed25519.SeedSize)
		raw[0] = seed
		// A mounted Secret is replaced, never rewritten in place.
		if err := os.WriteFile(path+".new", raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path+".new", time.Time{}, time.Unix(int64(seed)*1000, 0)); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		service, known, err := keys.Service("cache")
		if err != nil || !known || !service.Cache {
			t.Fatalf("service %+v known %t: %v", service, known, err)
		}
		response, err := service.Issuer.Issue("subject", "cache", nil, pullOnly)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := jwt.ParseSigned(response.Token, []jose.SignatureAlgorithm{jose.EdDSA})
		if err != nil {
			t.Fatal(err)
		}
		if err := parsed.Claims(ed25519.NewKeyFromSeed(raw).Public(), &jwt.Claims{}); err != nil {
			t.Fatalf("the token is not signed with the key in the file: %v", err)
		}
		return parsed.Headers[0].KeyID
	}
	first, second := sign(1), sign(2)
	if first == second {
		t.Fatal("the rotation kept the old key")
	}
	if _, known, err := keys.Service("other"); err != nil || known {
		t.Fatalf("unknown service: %t %v", known, err)
	}
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := keys.Service("hosted"); err == nil {
		t.Fatal("a damaged key file must fail closed")
	}
}
