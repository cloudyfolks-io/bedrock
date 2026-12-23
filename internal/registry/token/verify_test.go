package token

import (
	"crypto/ed25519"
	"reflect"
	"testing"
	"time"
)

func TestVerifyAcceptsOnlyALiveTokenOfTheService(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, unknown, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(issuerName, service string, key ed25519.PrivateKey) string {
		issuer, err := NewIssuer(issuerName, service, key)
		if err != nil {
			t.Fatal(err)
		}
		response, err := issuer.Issue("subject", service, nil, Only("", ""))
		if err != nil {
			t.Fatal(err)
		}
		return response.Token
	}
	good := sign("issuer", "service", private)
	now := time.Now()
	if _, err := Verify(good, jwks, "issuer", "service", now); err != nil {
		t.Fatal(err)
	}
	// The registry accepts a token for a minute of clock skew, and so does this.
	if _, err := Verify(good, jwks, "issuer", "service", now.Add(lifetime+30*time.Second)); err != nil {
		t.Fatalf("a token inside the leeway: %v", err)
	}
	refused := func(raw string, jwks []byte, issuerName, service string, at time.Time) error {
		_, err := Verify(raw, jwks, issuerName, service, at)
		return err
	}
	for name, check := range map[string]error{
		"expired":       refused(good, jwks, "issuer", "service", now.Add(lifetime+2*time.Minute)),
		"unknown key":   refused(sign("issuer", "service", unknown), jwks, "issuer", "service", now),
		"other issuer":  refused(sign("someone", "service", private), jwks, "issuer", "service", now),
		"other service": refused(sign("issuer", "cache", private), jwks, "issuer", "service", now),
		"not a token":   refused("a.b.c", jwks, "issuer", "service", now),
		"no trust":      refused(good, []byte("{}"), "issuer", "service", now),
	} {
		if check == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVerifyReturnsWhatTheTokenGrants(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := NewIssuer("issuer", "service", private)
	if err != nil {
		t.Fatal(err)
	}
	response, err := issuer.Issue("subject", "service", []string{"repository:acme/images/app:pull,push"}, Only("acme/images", PermissionPushPull))
	if err != nil {
		t.Fatal(err)
	}
	access, err := Verify(response.Token, jwks, "issuer", "service", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(access, map[string][]string{"acme/images/app": {"pull", "push"}}) {
		t.Fatalf("access %v", access)
	}
}
