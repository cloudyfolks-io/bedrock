package token

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestIssue(t *testing.T) {
	const service = "registry.test"
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	issuer, err := NewIssuer("bedrock", service, key)
	if err != nil {
		t.Fatal(err)
	}
	target := Binding{ProjectUID: "project-a", RegistryUID: "registry-a"}
	otherProject := Binding{ProjectUID: "project-b", RegistryUID: target.RegistryUID}
	otherRegistry := Binding{ProjectUID: target.ProjectUID, RegistryUID: "registry-b"}
	repo := target.RepositoryNamespace() + "/app"
	source := target.RepositoryNamespace() + "/base/layer"
	scope := "repository:" + repo + ":"
	destinationPush := resourceActions{Type: "repository", Name: repo, Actions: []string{"pull", "push"}}

	for _, tt := range []struct {
		name       string
		binding    Binding
		service    string
		permission string
		scopes     []string
		wantAccess []resourceActions
	}{
		{
			name: "mount with source pull", permission: "pushPull",
			scopes: []string{scope + "pull,push", "repository:" + source + ":pull"},
			wantAccess: []resourceActions{
				destinationPush,
				{Type: "repository", Name: source, Actions: []string{"pull"}},
			},
		},
		{
			name: "mount without source pull keeps destination push", permission: "pushPull",
			scopes:     []string{scope + "pull,push repository:" + otherProject.RepositoryNamespace() + "/app:pull"},
			wantAccess: []resourceActions{destinationPush},
		},
		{
			name: "pull-only push challenge intersects actions", permission: "pull",
			scopes:     []string{scope + "pull,push"},
			wantAccess: []resourceActions{{Type: "repository", Name: repo, Actions: []string{"pull"}}},
		},
		{
			name: "push-only request gets no pull or push from pull credential", permission: "pull",
			scopes: []string{scope + "push"}, wantAccess: []resourceActions{},
		},
		{
			name: "pull request does not gain push from pushPull credential", permission: "pushPull",
			scopes:     []string{scope + "pull"},
			wantAccess: []resourceActions{{Type: "repository", Name: repo, Actions: []string{"pull"}}},
		},
		{
			name: "unscoped login", permission: "pull", wantAccess: []resourceActions{},
		},
		{
			name: "unauthorized actions and catalog omitted", permission: "pushPull",
			scopes:     []string{scope + "*,delete,pull,push", "registry:catalog:*"},
			wantAccess: []resourceActions{destinationPush},
		},
		{
			name: "manage adds delete", permission: "manage",
			scopes:     []string{scope + "delete,pull,push"},
			wantAccess: []resourceActions{{Type: "repository", Name: repo, Actions: []string{"delete", "pull", "push"}}},
		},
		{
			name: "pushPull never deletes", permission: "pushPull",
			scopes: []string{scope + "delete"}, wantAccess: []resourceActions{},
		},
		{
			name: "repeated scopes merge into one entry", permission: "pushPull",
			scopes:     []string{scope + "push", scope + "pull", scope + "pull"},
			wantAccess: []resourceActions{destinationPush},
		},
		{name: "repository without a namespace", permission: "pushPull", scopes: []string{"repository:app:pull"}, wantAccess: []resourceActions{}},
		{name: "namespace alone", permission: "pushPull", scopes: []string{"repository:" + target.RepositoryNamespace() + ":pull"}, wantAccess: []resourceActions{}},
		{name: "too many scopes", permission: "pull", scopes: []string{strings.Repeat(scope+"pull ", maxScopes+1)}},
		{name: "too many namespaces", permission: "pull", scopes: []string{"repository:a/x:pull repository:b/x:pull repository:c/x:pull repository:d/x:pull repository:e/x:pull"}},
		{name: "oversized scope", permission: "pull", scopes: []string{"repository:" + strings.Repeat("a/", maxScopeBytes/2) + "x:pull"}},
		{name: "empty path component", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "//app:pull"}},
		{name: "uppercase name", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "/App:pull"}},
		{name: "wildcard repository", permission: "pushPull", scopes: []string{"repository:" + target.RepositoryNamespace() + "/*:pull"}},
		{name: "malformed actions on foreign repository", permission: "pull", scopes: []string{scope + "pull", "repository:other/app:pull,"}},
		{name: "malformed name", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "/../app:pull"}},
		{name: "missing action list", permission: "pull", scopes: []string{"repository:other/app:"}},
		{name: "namespace prefix lookalike", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "-other/app:pull"}, wantAccess: []resourceActions{}},
		{name: "cross-project pulls", permission: "pull", scopes: []string{"repository:" + otherProject.RepositoryNamespace() + "/app:pull"}, wantAccess: []resourceActions{}},
		{name: "host and port in foreign resource", permission: "pull", scopes: []string{"repository:registry.example:5000/" + repo + ":pull"}, wantAccess: []resourceActions{}},
		{name: "other registry in same project", permission: "pushPull", scopes: []string{"repository:" + otherRegistry.RepositoryNamespace() + "/app:pull,push"}, wantAccess: []resourceActions{}},
		{name: "credential of another project", binding: otherProject, permission: "pushPull", scopes: []string{scope + "pull,push"}, wantAccess: []resourceActions{}},
		{name: "credential of a recreated registry", binding: otherRegistry, permission: "pushPull", scopes: []string{scope + "pull,push"}, wantAccess: []resourceActions{}},
		{name: "binding without a registry UID owns nothing", binding: Binding{ProjectUID: "project-a"}, permission: "pushPull", scopes: []string{"repository:/app:pull"}},
		{name: "binding without a registry UID grants nothing", binding: Binding{ProjectUID: "project-a"}, permission: "pushPull", scopes: []string{"repository:br/app:pull", scope + "pull"}, wantAccess: []resourceActions{}},
		{name: "wrong service", service: "other.test", permission: "pull"},
		{name: "unknown permission grants nothing", permission: "admin", scopes: []string{scope + "pull,push"}, wantAccess: []resourceActions{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const subject = "credential-uid"
			binding := target
			if tt.binding != (Binding{}) {
				binding = tt.binding
			}
			requestService := service
			if tt.service != "" {
				requestService = tt.service
			}

			response, err := issuer.Issue(subject, requestService, tt.scopes, Only(binding, tt.permission))
			if tt.wantAccess == nil {
				if !errors.Is(err, ErrDenied) || response != (Response{}) {
					t.Fatalf("want denial without a token; got response %#v, error %v", response, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			token, err := jwt.ParseSigned(response.Token, []jose.SignatureAlgorithm{jose.EdDSA})
			if err != nil {
				t.Fatal(err)
			}
			var claims jwt.Claims
			var private struct {
				Access []resourceActions `json:"access"`
			}
			if err := token.Claims(key.Public(), &claims, &private); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(private.Access, tt.wantAccess) {
				t.Fatalf("access = %#v; want %#v", private.Access, tt.wantAccess)
			}
			want := jwt.Expected{Issuer: "bedrock", Subject: subject, AnyAudience: jwt.Audience{service}, Time: response.IssuedAt}
			if err := claims.ValidateWithLeeway(want, 0); err != nil {
				t.Fatal(err)
			}
			if response.AccessToken != response.Token || response.ExpiresIn != 60 || claims.ID == "" ||
				!claims.IssuedAt.Time().Equal(response.IssuedAt) ||
				!claims.NotBefore.Time().Equal(response.IssuedAt) ||
				!claims.Expiry.Time().Equal(response.IssuedAt.Add(time.Minute)) {
				t.Fatalf("unexpected token dates or ID: response expires_in=%d, claims=%+v", response.ExpiresIn, claims)
			}
			// Distribution v3.1.2 applies a 60-second expiration leeway.
			want.Time = response.IssuedAt.Add(2*time.Minute + time.Second)
			if err := claims.ValidateWithLeeway(want, time.Minute); !errors.Is(err, jwt.ErrExpired) {
				t.Fatalf("expected expired token; got %v", err)
			}
		})
	}

	if response, err := issuer.Issue("", service, nil, Only(target, "pull")); !errors.Is(err, ErrDenied) || response != (Response{}) {
		t.Fatalf("want denial without an authenticated subject; got response %#v, error %v", response, err)
	}
	if response, err := issuer.Issue("subject", service, nil, nil); !errors.Is(err, ErrDenied) || response != (Response{}) {
		t.Fatalf("want denial without an authorizer; got response %#v, error %v", response, err)
	}
	failing := func(string) (string, error) { return "pushPull", errors.New("lookup failed") }
	if response, err := issuer.Issue("subject", service, []string{scope + "pull"}, failing); err == nil || errors.Is(err, ErrDenied) || response != (Response{}) {
		t.Fatalf("an authorizer error must fail closed and stay distinct from a denial; got %#v, %v", response, err)
	}
}

func TestRepositoryNamespaceFitsALabelAndSeparatesBindings(t *testing.T) {
	seen := map[string]Binding{}
	for _, binding := range []Binding{
		{ProjectUID: "a", RegistryUID: "bc"}, {ProjectUID: "ab", RegistryUID: "c"},
		{ProjectUID: "1:a", RegistryUID: "b"}, {ProjectUID: "a", RegistryUID: "b"},
	} {
		namespace := binding.RepositoryNamespace()
		if len(namespace) != 43 || !localName.MatchString(namespace+"/app") {
			t.Fatalf("namespace %q is not a 43-character path component", namespace)
		}
		if other, taken := seen[namespace]; taken {
			t.Fatalf("%v and %v share %s", binding, other, namespace)
		}
		seen[namespace] = binding
	}
	if got := (Binding{RegistryUID: "x"}).RepositoryNamespace(); got != "" {
		t.Fatalf("a binding without a project owns %q", got)
	}
}

func TestJWKSNamesKeysByTheSignerKeyID(t *testing.T) {
	current := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	retiredSeed := make([]byte, ed25519.SeedSize)
	retiredSeed[0] = 1
	retired := ed25519.NewKeyFromSeed(retiredSeed)
	public := func(key ed25519.PrivateKey) ed25519.PublicKey { return key.Public().(ed25519.PublicKey) }
	raw, err := JWKS(public(current), public(retired), public(current))
	if err != nil {
		t.Fatal(err)
	}
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(raw, &set); err != nil || len(set.Keys) != 2 {
		t.Fatalf("want two distinct keys, got %s: %v", raw, err)
	}
	if strings.Contains(string(raw), `"d"`) {
		t.Fatalf("the JWKS holds private key material: %s", raw)
	}
	for _, key := range []ed25519.PrivateKey{current, retired} {
		issuer, err := NewIssuer("bedrock", "registry.test", key)
		if err != nil {
			t.Fatal(err)
		}
		response, err := issuer.Issue("subject", "registry.test", nil, Only(Binding{}, "pull"))
		if err != nil {
			t.Fatal(err)
		}
		token, err := jwt.ParseSigned(response.Token, []jose.SignatureAlgorithm{jose.EdDSA})
		if err != nil {
			t.Fatal(err)
		}
		trusted := set.Key(token.Headers[0].KeyID)
		if len(trusted) != 1 {
			t.Fatalf("the JWKS does not name the signer key %q", token.Headers[0].KeyID)
		}
		if err := token.Claims(trusted[0].Key, &jwt.Claims{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := JWKS(); err == nil {
		t.Fatal("an empty JWKS must be refused")
	}
	if _, err := JWKS(ed25519.PublicKey("short")); err == nil {
		t.Fatal("a malformed key must be refused")
	}
}
