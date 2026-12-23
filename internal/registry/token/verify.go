package token

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Verify checks that a token was signed by a key of the JWKS, for this issuer
// and service, and has not expired. The leeway is the one of Distribution. It
// says nothing about what the token grants: that stays with the registry.
func Verify(raw string, jwks []byte, issuer, service string, now time.Time) error {
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(jwks, &set); err != nil {
		return fmt.Errorf("registry token JWKS: %w", err)
	}
	parsed, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return err
	}
	if len(parsed.Headers) != 1 {
		return errors.New("a registry token has one signature")
	}
	keys := set.Key(parsed.Headers[0].KeyID)
	if len(keys) == 0 {
		return errors.New("an unknown key signed the registry token")
	}
	var claims jwt.Claims
	if err := parsed.Claims(keys[0].Key, &claims); err != nil {
		return err
	}
	if claims.Expiry == nil {
		return errors.New("the registry token does not expire")
	}
	return claims.ValidateWithLeeway(jwt.Expected{Issuer: issuer, AnyAudience: jwt.Audience{service}, Time: now}, jwt.DefaultLeeway)
}
