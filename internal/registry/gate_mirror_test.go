package registry

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

func mirrorObject(name, endpoint string, login, shared bool) *registryv1.RegistryMirror {
	mirror := &registryv1.RegistryMirror{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       registryv1.RegistryMirrorSpec{Upstream: name + ".example.com", Shared: shared},
		Status:     registryv1.RegistryMirrorStatus{Endpoint: endpoint},
	}
	if login {
		mirror.Spec.CredentialsSecretRef = &registryv1.RegistryMirrorSecretRef{Name: "login"}
	}
	return mirror
}

func TestOnlyWhoMayReadPullsThroughAMirrorWithALogin(t *testing.T) {
	access := &reviews{
		tokens: map[string]authenticationv1.UserInfo{"token-admin": {Username: "root"}, "token-user": {Username: "vic"}},
		allowed: map[string][]string{
			"root": {"update registrymirrors /private"},
			"vic":  {"get registrymirrors /private"},
		},
	}
	cluster := fakeCluster(t, access, mirrorObject("public", "e", false, false), mirrorObject("private", "e", true, false), mirrorObject("team", "e", true, true))
	directory := &Directory{Reader: cluster, Reviews: cluster}
	for login, want := range map[string][]string{"token-admin": {"pull", "pull", "pull", ""}, "token-user": {"pull", "", "pull", ""}} {
		identity, err := directory.Authenticate(t.Context(), "anyone", login)
		if err != nil {
			t.Fatal(err)
		}
		if got := permissions(t, identity, "mirrors/public", "mirrors/private", "mirrors/team", "mirrors/absent"); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s holds %q, want %q", login, got, want)
		}
	}
}

func TestGateServesAMirrorOnlyToWhoMayRead(t *testing.T) {
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		w.Header().Set("WWW-Authenticate", `Bearer realm="https://upstream.example.com/token"`)
		w.Header().Set("Link", `</v2/library/app/tags/list?last=a>; rel="next"`)
	}))
	t.Cleanup(upstream.Close)
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	jwks, err := token.JWKS(key.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	trust := t.TempDir() + "/jwks.json"
	if err := os.WriteFile(trust, jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	cluster := fakeCluster(t, nil, mirrorObject("public", "e", false, false), mirrorObject("private", "e", true, false),
		mirrorObject("team", "e", true, true), mirrorObject("refused", "", false, false))
	gate := NewGate(GateConfig{
		Upstream: target, JWKSFile: trust, Realm: "https://registry.example.com/token",
		Mirror:        (&Directory{Reader: cluster}).Mirror,
		MirrorURL:     func(string) *url.URL { return target },
		HostsPassword: func(context.Context) (string, error) { return "hosts-password", nil },
	})
	bearer := func(repository string) string {
		t.Helper()
		issuer, err := token.NewIssuer(TokenIssuer, Service, key)
		if err != nil {
			t.Fatal(err)
		}
		response, err := issuer.Issue("subject", Service, []string{"repository:" + repository + ":pull"}, func(string) (string, error) { return token.PermissionPull, nil })
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + response.Token
	}
	basic := func(user, password string) string {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	}
	hosts := basic(MirrorHostsUser, "hosts-password")
	const manifest = "/manifests/latest"
	for name, tt := range map[string]struct {
		method, path, authorization string
		status                      int
		challenge                   bool
	}{
		"the hosts, a public mirror":       {path: "/v2/mirrors/public/library/app" + manifest, authorization: hosts, status: http.StatusOK},
		"the hosts, a shared mirror":       {path: "/v2/mirrors/team/library/app" + manifest, authorization: hosts, status: http.StatusOK},
		"the hosts, a mirror with a login": {path: "/v2/mirrors/private/library/app" + manifest, authorization: hosts, status: http.StatusForbidden},
		"a wrong password of the hosts":    {path: "/v2/mirrors/public/library/app" + manifest, authorization: basic(MirrorHostsUser, "guess"), status: http.StatusUnauthorized},
		"another user with the password":   {path: "/v2/mirrors/public/library/app" + manifest, authorization: basic("admin", "hosts-password"), status: http.StatusUnauthorized},
		"a token":                          {path: "/v2/mirrors/private/library/app/blobs/sha256:abc", authorization: bearer("mirrors/private/library/app"), status: http.StatusOK},
		"a token of one component":         {path: "/v2/mirrors/public/pause" + manifest, authorization: bearer("mirrors/public/pause"), status: http.StatusOK},
		"a token of another repository":    {path: "/v2/mirrors/private/library/app" + manifest, authorization: bearer("mirrors/public/library/app"), status: http.StatusUnauthorized, challenge: true},
		"no credential":                    {path: "/v2/mirrors/public/library/app" + manifest, status: http.StatusUnauthorized, challenge: true},
		"a mirror that serves nothing":     {path: "/v2/mirrors/refused/library/app" + manifest, authorization: hosts, status: http.StatusNotFound},
		"no such mirror":                   {path: "/v2/mirrors/absent/library/app" + manifest, authorization: hosts, status: http.StatusNotFound},
		"a push":                           {method: http.MethodPost, path: "/v2/mirrors/public/library/app/blobs/uploads/", authorization: hosts, status: http.StatusMethodNotAllowed},
		"a delete":                         {method: http.MethodDelete, path: "/v2/mirrors/public/library/app" + manifest, authorization: hosts, status: http.StatusMethodNotAllowed},
		"the catalog":                      {path: "/v2/mirrors/public/_catalog", authorization: hosts, status: http.StatusNotFound},
		"a path out of the mirror":         {path: "/v2/mirrors/public/../private/app" + manifest, authorization: hosts, status: http.StatusNotFound},
	} {
		method := tt.method
		if method == "" {
			method = http.MethodGet
		}
		request := httptest.NewRequest(method, "/", nil)
		request.URL.Path = tt.path
		if tt.authorization != "" {
			request.Header.Set("Authorization", tt.authorization)
		}
		seen = nil
		recorder := httptest.NewRecorder()
		gate.ServeHTTP(recorder, request)
		if recorder.Code != tt.status {
			t.Errorf("%s: HTTP %d, want %d: %s", name, recorder.Code, tt.status, recorder.Body)
			continue
		}
		// containerd would answer a challenge with the pull secret of a Pod.
		challenge := recorder.Header().Get("WWW-Authenticate")
		if (challenge != "") != tt.challenge || strings.Contains(challenge, "upstream.example.com") {
			t.Errorf("%s: challenge %q", name, challenge)
		}
		if (len(seen) == 1) != (tt.status == http.StatusOK) {
			t.Errorf("%s: the mirror saw %v", name, seen)
		}
		// The mirror gets the path of the upstream and no credential.
		if tt.status == http.StatusOK {
			want := "GET " + strings.Replace(tt.path, "/v2/mirrors/"+strings.Split(tt.path, "/")[3]+"/", "/v2/", 1) + " "
			if seen[0] != want {
				t.Errorf("%s: the mirror saw %q, want %q", name, seen[0], want)
			}
			if link := recorder.Header().Get("Link"); !strings.HasPrefix(link, "</v2/mirrors/") {
				t.Errorf("%s: link %q", name, link)
			}
		}
	}
}
