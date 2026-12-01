// Package token issues bearer tokens for CNCF Distribution's token authenticator.
package token

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Distribution v3.1.2 allows another minute of verifier clock skew after exp.
const lifetime = 60 * time.Second

const (
	pathComponent = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
	hostComponent = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
)

var (
	ErrDenied    = errors.New("registry token request denied")
	scopeType    = regexp.MustCompile(`^[a-z0-9]+(?:\([a-z0-9]+\))?$`)
	scopeName    = regexp.MustCompile(`^(?:` + hostComponent + `(?:\.` + hostComponent + `)*(?::[0-9]+)?/)?` + pathComponent + `(?:/` + pathComponent + `)*$`)
	scopeActions = regexp.MustCompile(`^(?:[a-z]+|\*)(?:,(?:[a-z]+|\*))*$`)
)

// Binding identifies a Registry instance and its owning Project by their object UIDs.
type Binding struct {
	ProjectUID  string
	RegistryUID string
}

// RepositoryNamespace is the first component of every repository name for the
// binding. Recreating either resource must not give access to its old names.
func (b Binding) RepositoryNamespace() string {
	if b.ProjectUID == "" || b.RegistryUID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(b.ProjectUID), b.ProjectUID, b.RegistryUID)))
	return fmt.Sprintf("br-%x", digest)
}

// Credential is the result of authenticating a credential and resolving its
// grant from trusted records. It must not be built from token request fields.
// Subject identifies the credential; Permission takes RegistryCredential values.
type Credential struct {
	Subject    string
	Binding    Binding
	Permission string
}

// Response is the Distribution token endpoint's response body.
type Response struct {
	Token     string    `json:"token"`
	ExpiresIn int       `json:"expires_in"`
	IssuedAt  time.Time `json:"issued_at"`
}

type resourceActions struct {
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

type Issuer struct {
	issuer  string
	service string
	signer  jose.Signer
}

// NewIssuer takes the issuer and service configured in Distribution and a
// provisioned signing key. Distribution can trust its public key via a
// certificate bundle or a JWKS with the RFC 7638 thumbprint as the key ID.
func NewIssuer(issuer, service string, key ed25519.PrivateKey) (*Issuer, error) {
	if issuer == "" || service == "" || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("registry token issuer requires an issuer, service, and Ed25519 key")
	}
	if !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, errors.New("invalid Ed25519 signing key")
	}
	public := jose.JSONWebKey{Key: key.Public()}
	thumbprint, err := public.Thumbprint(crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("registry token key thumbprint: %w", err)
	}
	options := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", base64.RawURLEncoding.EncodeToString(thumbprint))
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: slices.Clone(key)}, options)
	if err != nil {
		return nil, fmt.Errorf("registry token signer: %w", err)
	}
	return &Issuer{issuer: issuer, service: service, signer: signer}, nil
}

// Issue takes the target resolved from a trusted Registry and its owning
// Project, and the untrusted service and scope query parameters from the client.
func (i *Issuer) Issue(credential Credential, target Binding, service string, scopes []string) (Response, error) {
	namespace := target.RepositoryNamespace()
	if credential.Subject == "" || credential.Binding != target || namespace == "" || service != i.service {
		return Response{}, ErrDenied
	}
	if credential.Permission != "pull" && credential.Permission != "pushPull" {
		return Response{}, ErrDenied
	}

	// An authenticated, unscoped login receives an empty access array.
	access := make([]resourceActions, 0)
	for _, scopeValue := range scopes {
		for scope := range strings.FieldsSeq(scopeValue) {
			kind, rest, _ := strings.Cut(scope, ":")
			// A resource name can contain a hostname with a port.
			separator := strings.LastIndexByte(rest, ':')
			if separator < 0 || !scopeType.MatchString(kind) {
				return Response{}, ErrDenied
			}
			name, actions := rest[:separator], rest[separator+1:]
			if len(name) > 255 || !scopeName.MatchString(name) || !scopeActions.MatchString(actions) {
				return Response{}, ErrDenied
			}
			if kind != "repository" || !strings.HasPrefix(name, namespace+"/") {
				continue
			}

			// Omit ungranted actions. In particular, keep the destination grant
			// when a client requests a blob mount from another registry.
			var granted []string
			for action := range strings.SplitSeq(actions, ",") {
				switch action {
				case "pull":
					granted = append(granted, action)
				case "push":
					if credential.Permission == "pushPull" {
						granted = append(granted, action)
					}
				}
			}
			if len(granted) > 0 {
				access = append(access, resourceActions{Type: "repository", Name: name, Actions: granted})
			}
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	claims := jwt.Claims{
		Issuer:    i.issuer,
		Subject:   credential.Subject,
		Audience:  jwt.Audience{i.service},
		Expiry:    jwt.NewNumericDate(now.Add(lifetime)),
		NotBefore: jwt.NewNumericDate(now),
		IssuedAt:  jwt.NewNumericDate(now),
		ID:        rand.Text(),
	}
	token, err := jwt.Signed(i.signer).Claims(claims).Claims(struct {
		Access []resourceActions `json:"access"`
	}{Access: access}).Serialize()
	if err != nil {
		return Response{}, fmt.Errorf("sign registry token: %w", err)
	}
	return Response{Token: token, ExpiresIn: int(lifetime / time.Second), IssuedAt: now}, nil
}
