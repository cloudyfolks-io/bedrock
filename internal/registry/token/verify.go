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
// returns the actions that the token grants per repository.
func Verify(raw string, jwks []byte, issuer, service string, now time.Time) (map[string][]string, error) {
	var set jose.JSONWebKeySet
	if err := json.Unmarshal(jwks, &set); err != nil {
		return nil, fmt.Errorf("registry token JWKS: %w", err)
	}
	parsed, err := jwt.ParseSigned(raw, []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return nil, err
	}
	if len(parsed.Headers) != 1 {
		return nil, errors.New("a registry token has one signature")
	}
	keys := set.Key(parsed.Headers[0].KeyID)
	if len(keys) == 0 {
		return nil, errors.New("an unknown key signed the registry token")
	}
	var claims jwt.Claims
	var granted struct {
		Access []resourceActions `json:"access"`
	}
	if err := parsed.Claims(keys[0].Key, &claims, &granted); err != nil {
		return nil, err
	}
	if claims.Expiry == nil {
		return nil, errors.New("the registry token does not expire")
	}
	if err := claims.ValidateWithLeeway(jwt.Expected{Issuer: issuer, AnyAudience: jwt.Audience{service}, Time: now}, jwt.DefaultLeeway); err != nil {
		return nil, err
	}
	access := map[string][]string{}
	for _, resource := range granted.Access {
		if resource.Type == "repository" {
			access[resource.Name] = resource.Actions
		}
	}
	return access, nil
}
