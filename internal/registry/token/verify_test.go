package token

import (
	"crypto/ed25519"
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
	if err := Verify(good, jwks, "issuer", "service", now); err != nil {
		t.Fatal(err)
	}
	// The registry accepts a token for a minute of clock skew, and so does this.
	if err := Verify(good, jwks, "issuer", "service", now.Add(lifetime+30*time.Second)); err != nil {
		t.Fatalf("a token inside the leeway: %v", err)
	}
	for name, check := range map[string]error{
		"expired":       Verify(good, jwks, "issuer", "service", now.Add(lifetime+2*time.Minute)),
		"unknown key":   Verify(sign("issuer", "service", unknown), jwks, "issuer", "service", now),
		"other issuer":  Verify(sign("someone", "service", private), jwks, "issuer", "service", now),
		"other service": Verify(sign("issuer", "cache", private), jwks, "issuer", "service", now),
		"not a token":   Verify("a.b.c", jwks, "issuer", "service", now),
		"no trust":      Verify(good, []byte("{}"), "issuer", "service", now),
	} {
		if check == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
