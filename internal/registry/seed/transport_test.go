package seed

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const password = "p4ss-never-in-errors"

// world is a registry and its token realm behind one in-memory transport.
type world struct {
	t           *testing.T
	realm       string
	actions     string
	tokens      int
	sawPassword []string
	sawBearer   []string
	status      int
}

func (w *world) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	if user, pass, ok := req.BasicAuth(); ok {
		w.sawPassword = append(w.sawPassword, req.URL.Host)
		if user != "robot+acme+ci" || pass != password {
			rec.WriteHeader(http.StatusUnauthorized)
			return rec.Result(), nil
		}
	}
	if bearer := req.Header.Get("Authorization"); strings.HasPrefix(bearer, "Bearer ") {
		w.sawBearer = append(w.sawBearer, req.URL.Host)
	}
	switch {
	case req.URL.Path == "/v2/" && req.Header.Get("Authorization") == "":
		rec.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="bedrock-registry"`, w.realm))
		rec.WriteHeader(http.StatusUnauthorized)
	case req.URL.Path == "/token":
		if w.status != 0 {
			rec.WriteHeader(w.status)
			break
		}
		if req.URL.Query().Get("service") != "bedrock-registry" || req.URL.Query().Get("scope") != "repository:seed/app:pull,push" {
			w.t.Errorf("token query %s", req.URL.RawQuery)
		}
		w.tokens++
		claims := fmt.Sprintf(`{"jti":"%d","access":[{"type":"repository","name":"seed/app","actions":[%s]}]}`, w.tokens, w.actions)
		fmt.Fprintf(rec, `{"token":"h.%s.s"}`, base64.RawURLEncoding.EncodeToString([]byte(claims)))
	default:
		rec.WriteHeader(http.StatusOK)
	}
	return rec.Result(), nil
}

func newTransport(w *world, registry string) *Transport {
	parsed, _ := url.Parse(registry)
	return &Transport{Base: w, Registry: url.URL{Scheme: parsed.Scheme, Host: parsed.Host}, Repository: "seed/app", Username: "robot+acme+ci", Password: password}
}

func do(t *testing.T, transport *Transport, target string) error {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err == nil {
		resp.Body.Close()
	}
	if err != nil && strings.Contains(err.Error(), password) {
		t.Fatalf("the error holds the password: %v", err)
	}
	return err
}

func TestTransportRefreshesTheTokenAndKeepsItOnTheRegistry(t *testing.T) {
	w := &world{t: t, realm: "https://registry.example.com/token", actions: `"pull","push"`}
	transport := newTransport(w, "https://registry.example.com")
	now := time.Unix(1000, 0)
	transport.now = func() time.Time { return now }
	for range 3 {
		if err := do(t, transport, "https://registry.example.com/v2/seed/app/blobs/uploads/"); err != nil {
			t.Fatal(err)
		}
	}
	if w.tokens != 1 || len(w.sawPassword) != 1 || w.sawPassword[0] != "registry.example.com" || len(w.sawBearer) != 3 {
		t.Fatalf("%d tokens, password to %v, bearer to %v", w.tokens, w.sawPassword, w.sawBearer)
	}
	now = now.Add(tokenAge)
	if err := do(t, transport, "https://registry.example.com/v2/seed/app/manifests/sha256:x"); err != nil || w.tokens != 2 {
		t.Fatalf("no fresh token after %s: %d tokens, %v", tokenAge, w.tokens, err)
	}
	for _, other := range []string{"https://evil.example.com/v2/", "http://registry.example.com/v2/", "https://registry.example.com:8443/v2/"} {
		if err := do(t, transport, other); err == nil {
			t.Errorf("a token went to %s", other)
		}
	}
	if len(w.sawBearer) != 4 {
		t.Fatalf("bearer to %v", w.sawBearer)
	}
}

func TestTransportGuardsThePassword(t *testing.T) {
	for name, tt := range map[string]struct {
		realm, registry, override, actions string
		status                             int
		want                               string
		sent                               bool
	}{
		"realm on another host":        {realm: "https://login.evil.example/token", want: "on another host"},
		"realm on another port":        {realm: "https://registry.example.com:8443/token", want: "on another host"},
		"plain realm for https":        {realm: "http://registry.example.com/token", want: "on another host"},
		"explicit realm":               {realm: "https://ignored.example/token", override: "https://sso.example.com/token", sent: true},
		"explicit plain realm":         {realm: "https://ignored.example/token", override: "http://sso.example.com/token", want: "must use https"},
		"plain registry and realm":     {realm: "http://127.0.0.1:5000/token", registry: "http://127.0.0.1:5000", sent: true},
		"realm with credentials":       {realm: "https://user:pw@registry.example.com/token", want: "invalid token challenge"},
		"wrong password":               {realm: "https://registry.example.com/token", status: http.StatusUnauthorized, want: "refused the credential", sent: true},
		"token service down":           {realm: "https://registry.example.com/token", status: http.StatusServiceUnavailable, want: "HTTP 503", sent: true},
		"credential that may not push": {realm: "https://registry.example.com/token", actions: `"pull"`, want: "may not push", sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := &world{t: t, realm: tt.realm, actions: `"pull","push"`, status: tt.status}
			if tt.actions != "" {
				w.actions = tt.actions
			}
			registry := "https://registry.example.com"
			if tt.registry != "" {
				registry = tt.registry
			}
			transport := newTransport(w, registry)
			transport.Realm = tt.override
			err := do(t, transport, registry+"/v2/seed/app/blobs/uploads/")
			if (tt.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.want)) {
				t.Fatalf("want %q, got %v", tt.want, err)
			}
			if cause := transport.Err(); (cause == nil) != (err == nil) || (cause != nil && cause.Error() != err.Error()) {
				t.Fatalf("Err() = %v after %v", cause, err)
			}
			if (len(w.sawPassword) > 0) != tt.sent {
				t.Fatalf("password sent to %v", w.sawPassword)
			}
			if err != nil && len(w.sawBearer) != 0 {
				t.Fatalf("a refused login still sent a token to %v", w.sawBearer)
			}
		})
	}
}
