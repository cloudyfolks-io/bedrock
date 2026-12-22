package store

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
)

func TestAFederatedUserTheProviderNoLongerConfirmsGetsNothing(t *testing.T) {
	c := startTestEnv(t)
	ctx := context.Background()
	dave := testUser("dave")
	dave.Spec.Source = "corp-ldap"
	provider := &iamv1.IdentityProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "corp-ldap", Namespace: "bedrock-system"},
		Spec: iamv1.IdentityProviderSpec{Type: iamv1.IdentityProviderTypeLDAP, LDAP: &iamv1.LDAPProvider{
			URL: "ldaps://directory.example.test", BindDN: "cn=reader", UserSearch: iamv1.LDAPUserSearch{BaseDN: "ou=people", UsernameAttribute: "uid"},
		}},
	}
	create(t, c, dave, provider, publicClient("bedrock-cli"))
	if provider.Spec.MaxUnverified != "24h" {
		t.Fatalf("maxUnverified defaults to %q, want 24h", provider.Spec.MaxUnverified)
	}
	for _, bad := range []string{"-1h", "1m", "soon"} {
		wrong := provider.DeepCopy()
		wrong.Spec.MaxUnverified = bad
		if err := c.Update(ctx, wrong); err == nil {
			t.Fatalf("maxUnverified %q must be refused", bad)
		}
	}
	provider.Spec.MaxUnverified = "1h"
	if err := c.Update(ctx, provider); err != nil {
		t.Fatal(err)
	}
	setStatus := func(status func(iamv1.UserStatus) iamv1.UserStatus) {
		t.Helper()
		var user iamv1.User
		if err := c.Get(ctx, client.ObjectKeyFromObject(dave), &user); err != nil {
			t.Fatal(err)
		}
		user.Status = status(user.Status)
		if err := c.Status().Update(ctx, &user); err != nil {
			t.Fatal(err)
		}
	}
	setStatus(func(s iamv1.UserStatus) iamv1.UserStatus { return methods.UpstreamConfirmed(s, testNow) })
	s := newTestStore(c, testNow, testSettings(), nil)
	refreshToken := issue(t, s, loginRequest("dave", "bedrock-cli"))
	cookie, err := s.CreateSession(ctx, methods.Subject{User: *dave, AMR: []string{"pwd"}}, "browser", "192.0.2.10")
	if err != nil {
		t.Fatal(err)
	}
	refused := func(s *Store, why string) {
		t.Helper()
		if _, err := s.Subject(ctx, "dave"); !errors.Is(err, ErrUpstreamInactive) || !errors.Is(err, ErrUserDisabled) {
			t.Fatalf("%s: Subject gave %v", why, err)
		}
		if _, err := s.TokenRequestByRefreshToken(ctx, refreshToken); !errors.Is(err, ErrUpstreamInactive) {
			t.Fatalf("%s: the refresh token gave %v", why, err)
		}
		if _, err := s.SessionByCookie(ctx, cookie); !errors.Is(err, ErrUpstreamInactive) {
			t.Fatalf("%s: the session of the account page gave %v", why, err)
		}
	}
	if _, err := s.Subject(ctx, "dave"); err != nil {
		t.Fatalf("a confirmed user: %v", err)
	}
	refused(newTestStore(c, testNow.Add(2*time.Hour), testSettings(), nil), "stale")

	setStatus(func(s iamv1.UserStatus) iamv1.UserStatus {
		return methods.UpstreamRejected(s, iamv1.ReasonNotFoundAtProvider)
	})
	refused(s, "rejected")

	setStatus(func(s iamv1.UserStatus) iamv1.UserStatus { return methods.UpstreamConfirmed(s, testNow) })
	if _, err := s.TokenRequestByRefreshToken(ctx, refreshToken); err != nil {
		t.Fatalf("a refusal must not spend the refresh token: %v", err)
	}
	if err := c.Delete(ctx, provider); err != nil {
		t.Fatal(err)
	}
	refused(s, "the provider is gone")
}
