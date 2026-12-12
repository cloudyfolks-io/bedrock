package compat

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/distribution/distribution/v3/registry/auth"
	upstream "github.com/distribution/distribution/v3/registry/auth/token"
	"github.com/go-jose/go-jose/v4"
)

func TestDistributionAuthorization(t *testing.T) {
	const service, issuerName = "registry.test", "bedrock"
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	issuer, err := token.NewIssuer(issuerName, service, key)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := key.Public()
	keyID := upstream.GetJWKThumbprint(publicKey)
	if keyID == "" {
		t.Fatal("Distribution cannot compute the Ed25519 key ID")
	}

	retiredSeed := make([]byte, ed25519.SeedSize)
	retiredSeed[0] = 1
	retired := ed25519.NewKeyFromSeed(retiredSeed).Public().(ed25519.PublicKey)

	binding := token.Binding{ProjectUID: "project-a", RegistryUID: "registry-a"}
	const subject = "credential-uid"
	destination := binding.RepositoryNamespace() + "/app"
	localSource := binding.RepositoryNamespace() + "/base"
	foreignSource := token.Binding{ProjectUID: "project-b", RegistryUID: "registry-b"}.RepositoryNamespace() + "/base"
	destinationAccess := auth.Resource{Type: "repository", Name: destination}
	destinationPush := []auth.Access{
		{Resource: destinationAccess, Action: "pull"},
		{Resource: destinationAccess, Action: "push"},
	}
	for _, tt := range []struct {
		name        string
		source      string
		lookupKeyID string
		wantMount   bool
		wantPush    bool
	}{
		{name: "trusted key and source pull", source: localSource, lookupKeyID: keyID, wantMount: true, wantPush: true},
		{name: "foreign source denied but fallback push works", source: foreignSource, lookupKeyID: keyID, wantPush: true},
		{name: "public key under wrong ID is not trusted", source: localSource, lookupKeyID: "different-key-id"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The retired key stands first: Distribution must find the signer by ID.
			jwks, err := token.JWKS(retired, publicKey.(ed25519.PublicKey))
			if err != nil {
				t.Fatal(err)
			}
			if tt.lookupKeyID != keyID {
				jwks, err = json.Marshal(jose.JSONWebKeySet{
					Keys: []jose.JSONWebKey{{Key: publicKey, KeyID: tt.lookupKeyID}},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "jwks.json")
			if err := os.WriteFile(path, jwks, 0600); err != nil {
				t.Fatal(err)
			}
			controller, err := auth.GetAccessController("token", map[string]any{
				"realm": "https://auth.test/token", "issuer": issuerName, "service": service,
				"jwks": path, "signingalgorithms": []any{"EdDSA"},
			})
			if err != nil {
				t.Fatal(err)
			}
			response, err := issuer.Issue(subject, service, []string{
				"repository:" + destination + ":pull,push",
				"repository:" + tt.source + ":pull",
			}, token.Only(binding, token.PermissionPushPull))
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest("POST", "https://registry.test/v2/", nil)
			request.Header.Set("Authorization", "Bearer "+response.Token)

			sourcePull := auth.Access{Resource: auth.Resource{Type: "repository", Name: tt.source}, Action: "pull"}
			_, err = controller.Authorized(request, append(destinationPush, sourcePull)...)
			if (err == nil) != tt.wantMount {
				t.Fatalf("mount authorization: want allowed=%t, got error %v", tt.wantMount, err)
			}
			grant, err := controller.Authorized(request, destinationPush...)
			if (err == nil) != tt.wantPush {
				t.Fatalf("destination push authorization: want allowed=%t, got error %v", tt.wantPush, err)
			}
			if tt.wantPush && grant.User.Name != subject {
				t.Fatalf("authorized subject = %q; want %q", grant.User.Name, subject)
			}
		})
	}
}
