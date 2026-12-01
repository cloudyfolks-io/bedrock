package token

import (
	"crypto/ed25519"
	"errors"
	"reflect"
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
		target     Binding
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
		{name: "wildcard repository", permission: "pushPull", scopes: []string{"repository:" + target.RepositoryNamespace() + "/*:pull"}},
		{name: "malformed actions on foreign repository", permission: "pull", scopes: []string{scope + "pull", "repository:other/app:pull,"}},
		{name: "malformed name", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "/../app:pull"}},
		{name: "missing action list", permission: "pull", scopes: []string{"repository:other/app:"}},
		{name: "namespace prefix lookalike", permission: "pull", scopes: []string{"repository:" + target.RepositoryNamespace() + "-other/app:pull"}, wantAccess: []resourceActions{}},
		{name: "cross-project pulls", permission: "pull", scopes: []string{"repository:" + otherProject.RepositoryNamespace() + "/app:pull"}, wantAccess: []resourceActions{}},
		{name: "host and port in foreign resource", permission: "pull", scopes: []string{"repository:registry.example:5000/" + repo + ":pull"}, wantAccess: []resourceActions{}},
		{name: "other registry in same project", permission: "pushPull", scopes: []string{"repository:" + otherRegistry.RepositoryNamespace() + "/app:pull,push"}, wantAccess: []resourceActions{}},
		{name: "cross-project credential on trusted route", binding: otherProject, permission: "pull"},
		{name: "stale registry credential on trusted route", binding: otherRegistry, permission: "pull"},
		{name: "missing UID on both records", binding: Binding{ProjectUID: "project-a"}, target: Binding{ProjectUID: "project-a"}, permission: "pull"},
		{name: "wrong service", service: "other.test", permission: "pull"},
		{name: "manage unsupported", permission: "manage", scopes: []string{scope + "pull"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			credential := Credential{Subject: "credential-uid", Binding: target, Permission: tt.permission}
			if tt.binding != (Binding{}) {
				credential.Binding = tt.binding
			}
			binding := target
			if tt.target != (Binding{}) {
				binding = tt.target
			}
			requestService := service
			if tt.service != "" {
				requestService = tt.service
			}

			response, err := issuer.Issue(credential, binding, requestService, tt.scopes)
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
			want := jwt.Expected{Issuer: "bedrock", Subject: credential.Subject, AnyAudience: jwt.Audience{service}, Time: response.IssuedAt}
			if err := claims.ValidateWithLeeway(want, 0); err != nil {
				t.Fatal(err)
			}
			if response.ExpiresIn != 60 || claims.ID == "" ||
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

	withoutSubject := Credential{Binding: target, Permission: "pull"}
	if response, err := issuer.Issue(withoutSubject, target, service, nil); !errors.Is(err, ErrDenied) || response != (Response{}) {
		t.Fatalf("want denial without an authenticated subject; got response %#v, error %v", response, err)
	}
}
