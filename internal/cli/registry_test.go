package cli

import (
	"bytes"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

type refusingTransport struct{ requests int }

func (r *refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.requests++
	return nil, errors.New("the test reached the network")
}

func TestRegistryCommandIsKnown(t *testing.T) {
	if _, ok := Commands()["registry"]; !ok {
		t.Fatal("Commands() must hold registry")
	}
	var out, errOut bytes.Buffer
	if code := Run([]string{"registry", "nope"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "bedrock registry seed") {
		t.Fatalf("code %d, stderr %q", code, errOut.String())
	}
}

func TestRegistrySeedRefusesUnsafeArgumentsBeforeAnyRequest(t *testing.T) {
	dir := t.TempDir()
	passwordFile := filepath.Join(dir, "password")
	if err := os.WriteFile(passwordFile, []byte("s3cret-in-a-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	base := []string{"--layout", dir, "--username", "robot+acme+ci"}
	for name, tt := range map[string]struct {
		args []string
		code int
		want string
	}{
		"no host":             {[]string{"--target", "seed/app@" + digest, "--password-file", passwordFile}, 1, "target:"},
		"tag":                 {[]string{"--target", "registry.example.com/seed/app:v1", "--password-file", passwordFile}, 1, "target:"},
		"short digest":        {[]string{"--target", "registry.example.com/seed/app@sha256:abc", "--password-file", passwordFile}, 1, "target:"},
		"plain without flag":  {[]string{"--target", "localhost:5000/seed/app@" + digest, "--password-file", passwordFile}, 1, "--plain-http"},
		"no password":         {[]string{"--target", "registry.example.com/seed/app@" + digest}, 1, registryPasswordEnv},
		"empty password file": {[]string{"--target", "registry.example.com/seed/app@" + digest, "--password-file", empty}, 1, "empty or too large"},
		"bad CA":              {[]string{"--target", "registry.example.com/seed/app@" + digest, "--password-file", passwordFile, "--ca-file", passwordFile}, 1, "no certificate found"},
		"password argument":   {[]string{"--target", "registry.example.com/seed/app@" + digest, "--password", "x"}, 2, "usage"},
		"missing layout":      {[]string{"--target", "registry.example.com/seed/app@" + digest}, 2, "usage"},
		"empty layout":        {[]string{"--target", "registry.example.com/seed/app@" + digest, "--password-file", passwordFile}, 1, "oci-layout"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(registryPasswordEnv, "")
			wire := &refusingTransport{}
			deps := RegistryDeps{Transport: func(*x509.CertPool) http.RoundTripper { return wire }}
			args := append(append([]string{}, base...), tt.args...)
			if name == "missing layout" {
				args = tt.args
			}
			var out, errOut bytes.Buffer
			code := RunRegistrySeed(t.Context(), args, deps, &out, &errOut)
			if code != tt.code || !strings.Contains(errOut.String(), tt.want) || wire.requests != 0 {
				t.Fatalf("code %d, %d requests, stderr %q", code, wire.requests, errOut.String())
			}
			if strings.Contains(errOut.String()+out.String(), "s3cret-in-a-file") {
				t.Fatal("the output holds the password")
			}
		})
	}
}

type refusedCredential struct{}

func (refusedCredential) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	if req.URL.Path == "/v2/" {
		rec.Header().Set("WWW-Authenticate", `Bearer realm="https://registry.example.com/token",service="bedrock-registry"`)
	}
	rec.WriteHeader(http.StatusUnauthorized)
	return rec.Result(), nil
}

func TestRegistrySeedNamesARefusedCredential(t *testing.T) {
	dir := t.TempDir()
	path, err := layout.Write(dir, empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	image, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := path.AppendImage(image); err != nil {
		t.Fatal(err)
	}
	digest, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(registryPasswordEnv, "s3cret-in-the-environment")
	deps := RegistryDeps{Transport: func(*x509.CertPool) http.RoundTripper { return refusedCredential{} }}
	var out, errOut bytes.Buffer
	code := RunRegistrySeed(t.Context(), []string{
		"--layout", dir, "--username", "robot+acme+ci", "--target", "registry.example.com/seed/app@" + digest.String(),
	}, deps, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "the registry refused the credential") {
		t.Fatalf("code %d, stderr %q", code, errOut.String())
	}
	if strings.Contains(errOut.String()+out.String(), "s3cret-in-the-environment") {
		t.Fatal("the output holds the password")
	}
}

func TestRegistryGateNeedsItsKeyItsRegistryAndDistinctServices(t *testing.T) {
	var out, errOut bytes.Buffer
	gate := []string{"--upstream", "http://registry:5000", "--realm", "https://registry.example.com/token"}
	args := append([]string{"--key-file", filepath.Join(t.TempDir(), "absent")}, gate...)
	if code := RunRegistryGate(t.Context(), args, RegistryDeps{}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "registry token key") {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	for name, args := range map[string][]string{
		"the same service twice": append([]string{"--service", "a", "--cache-service", "a"}, gate...),
		"no registry":            {"--realm", "https://registry.example.com/token"},
		"no realm":               {"--upstream", "http://registry:5000"},
		"an address without URL": {"--upstream", "registry:5000", "--realm", "https://registry.example.com/token"},
	} {
		if code := RunRegistryGate(t.Context(), args, RegistryDeps{}, &out, &errOut); code != 2 {
			t.Errorf("%s: exit %d", name, code)
		}
	}
}
