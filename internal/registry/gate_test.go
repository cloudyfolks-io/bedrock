package registry

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/types"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

func signedToken(t *testing.T, key ed25519.PrivateKey, repositories ...string) string {
	t.Helper()
	issuer, err := token.NewIssuer(TokenIssuer, Service, key)
	if err != nil {
		t.Fatal(err)
	}
	var scopes []string
	for _, repository := range repositories {
		scopes = append(scopes, "repository:"+repository+":pull,push,delete")
	}
	response, err := issuer.Issue("subject", Service, scopes, func(string) (string, error) { return token.PermissionManage, nil })
	if err != nil {
		t.Fatal(err)
	}
	return response.Token
}

func TestGateForwardsOnlyWritesThatItUnderstands(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, unknown, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	var reached []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		reached = append(reached, r.Method+" "+r.URL.RequestURI()+" "+r.Host+" "+string(body))
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	gate := NewGate(GateConfig{
		Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(jwks)), Realm: "https://registry.example.com/token",
		Tokens:  http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		Owner:   func(context.Context, string) (types.UID, error) { return "reg-a", nil },
		Written: func(context.Context, types.UID) error { return nil },
	})
	server := httptest.NewServer(gate)
	t.Cleanup(server.Close)

	call := func(method, path string, authorization ...string) (int, string) {
		t.Helper()
		reached = nil
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader("data"))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "registry.example.com"
		for _, value := range authorization {
			req.Header.Add("Authorization", value)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("WWW-Authenticate")
	}

	good := "Bearer " + signedToken(t, private, "acme/images/app", "acme/images/team/app", "seed/app")
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, write := range [][2]string{
		{http.MethodPost, "/v2/acme/images/app/blobs/uploads/"},
		{http.MethodPost, "/v2/acme/images/team/app/blobs/uploads/?mount=" + digest + "&from=acme/images/app"},
		{http.MethodPatch, "/v2/acme/images/app/blobs/uploads/0b6c9d0e-1f2a-4b3c-8d4e-5f6071829304?_state=x_-%3D"},
		{http.MethodPut, "/v2/acme/images/app/blobs/uploads/0b6c9d0e?digest=" + digest},
		{http.MethodDelete, "/v2/acme/images/app/blobs/uploads/0b6c9d0e"},
		{http.MethodPut, "/v2/seed/app/manifests/v1.2_3-rc"},
		{http.MethodDelete, "/v2/acme/images/app/manifests/" + digest},
	} {
		for name, authorization := range map[string][]string{"a valid token": {good}, "no token": nil} {
			if status, _ := call(write[0], write[1], authorization...); status != http.StatusAccepted || len(reached) != 1 ||
				reached[0] != write[0]+" "+write[1]+" registry.example.com data" {
				t.Errorf("%s %s with %s: HTTP %d, registry got %q", write[0], write[1], name, status, reached)
			}
		}
	}

	for name, refused := range map[string]struct {
		method, path  string
		authorization []string
		status        int
	}{
		"a forged token":        {http.MethodPut, "/v2/acme/images/app/manifests/v1", []string{"Bearer " + signedToken(t, unknown)}, http.StatusUnauthorized},
		"a broken token":        {http.MethodPut, "/v2/acme/images/app/manifests/v1", []string{"Bearer nonsense"}, http.StatusUnauthorized},
		"an empty header":       {http.MethodPut, "/v2/acme/images/app/manifests/v1", []string{""}, http.StatusUnauthorized},
		"a password":            {http.MethodPut, "/v2/acme/images/app/manifests/v1", []string{"Basic dXNlcjpwYXNz"}, http.StatusUnauthorized},
		"two headers":           {http.MethodPut, "/v2/acme/images/app/manifests/v1", []string{good, "Bearer nonsense"}, http.StatusUnauthorized},
		"a blob delete":         {http.MethodDelete, "/v2/acme/images/app/blobs/" + digest, []string{good}, http.StatusMethodNotAllowed},
		"a read":                {http.MethodGet, "/v2/acme/images/app/manifests/v1", []string{good}, http.StatusMethodNotAllowed},
		"the catalog":           {http.MethodPost, "/v2/_catalog", []string{good}, http.StatusNotFound},
		"a dot segment":         {http.MethodPut, "/v2/acme/images/../other/manifests/v1", []string{good}, http.StatusNotFound},
		"an encoded slash":      {http.MethodPut, "/v2/acme/images/app/manifests/v1%2Fx", []string{good}, http.StatusNotFound},
		"an upload without id":  {http.MethodPatch, "/v2/acme/images/app/blobs/uploads/", []string{good}, http.StatusNotFound},
		"a post on an upload":   {http.MethodPost, "/v2/acme/images/app/blobs/uploads/0b6c9d0e", []string{good}, http.StatusNotFound},
		"a post on a manifest":  {http.MethodPost, "/v2/acme/images/app/manifests/v1", []string{good}, http.StatusNotFound},
		"another path of /v2/":  {http.MethodPut, "/v2/acme/images/app/tags/v1", []string{good}, http.StatusNotFound},
		"a path outside of /v2": {http.MethodPut, "/debug", []string{good}, http.StatusNotFound},
	} {
		if status, _ := call(refused.method, refused.path, refused.authorization...); status != refused.status || len(reached) != 0 {
			t.Errorf("%s: HTTP %d, registry got %q", name, status, reached)
		}
	}

	// The client gets a new token only from a challenge like the one of the registry.
	_, challenge := call(http.MethodPut, "/v2/acme/images/app/manifests/v1", "Bearer nonsense")
	if want := `Bearer realm="https://registry.example.com/token",service="bedrock-registry",scope="repository:acme/images/app:pull,push",error="invalid_token"`; challenge != want {
		t.Errorf("challenge %q", challenge)
	}
	if status, _ := call(http.MethodGet, "/token"); status != http.StatusTeapot {
		t.Errorf("token request: HTTP %d", status)
	}
}

func writeFileIn(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGateRefusesEveryWriteWhileWritesAreBlocked(t *testing.T) {
	reached := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	blocked, broken := true, error(nil)
	gate := httptest.NewServer(NewGate(GateConfig{
		Upstream: target, Tokens: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		Blocked: func(context.Context) (bool, error) { return blocked, broken },
	}))
	t.Cleanup(gate.Close)
	call := func(method, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, gate.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	want := `{"errors":[{"code":"DENIED","message":"` + writesBlockedMessage + `"}]}` + "\n"
	for _, write := range [][2]string{
		{http.MethodPost, "/v2/acme/images/app/blobs/uploads/"},
		{http.MethodPut, "/v2/seed/app/manifests/v1"},
		{http.MethodDelete, "/v2/acme/images/app/manifests/v1"},
	} {
		if status, body := call(write[0], write[1]); status != http.StatusForbidden || body != want || reached != 0 {
			t.Errorf("%v: HTTP %d %q, registry reached %d times", write, status, body, reached)
		}
	}
	if status, _ := call(http.MethodGet, "/token"); status != http.StatusTeapot {
		t.Errorf("a login during the collection: HTTP %d", status)
	}
	broken = errors.New("no cache")
	if status, _ := call(http.MethodPost, "/v2/acme/images/app/blobs/uploads/"); status != http.StatusServiceUnavailable || reached != 0 {
		t.Errorf("an unknown state: HTTP %d, registry reached %d times", status, reached)
	}
	blocked, broken = false, nil
	if status, _ := call(http.MethodPost, "/v2/acme/images/app/blobs/uploads/"); status != http.StatusAccepted || reached != 1 {
		t.Errorf("after the collection: HTTP %d", status)
	}
}
