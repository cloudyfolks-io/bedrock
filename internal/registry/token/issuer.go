// Package token issues bearer tokens for CNCF Distribution's token authenticator.
package token

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
	// A blob mount needs two scopes. The caps bound the token size and the
	// authorization lookups that one unauthenticated-size request can cause.
	maxScopes     = 16
	maxNamespaces = 4
	maxScopeBytes = 4096

	PermissionPull     = "pull"
	PermissionPushPull = "pushPull"
	PermissionManage   = "manage"

	pathComponent = `[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*`
	hostComponent = `[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?`
)

var (
	ErrDenied    = errors.New("registry token request denied")
	scopeType    = regexp.MustCompile(`^[a-z0-9]+(?:\([a-z0-9]+\))?$`)
	scopeName    = regexp.MustCompile(`^(?:` + hostComponent + `(?:\.` + hostComponent + `)*(?::[0-9]+)?/)?` + pathComponent + `(?:/` + pathComponent + `)*$`)
	localName    = regexp.MustCompile(`^` + pathComponent + `(?:/` + pathComponent + `)+$`)
	scopeActions = regexp.MustCompile(`^(?:[a-z]+|\*)(?:,(?:[a-z]+|\*))*$`)
)

// Binding identifies a Registry instance and its owning Project namespace by
// their object UIDs.
type Binding struct {
	ProjectUID  string
	RegistryUID string
}

// RepositoryNamespace is the first component of every repository name for the
// binding. Recreating either resource must not give access to its old names.
// The value fits a Kubernetes label so that a controller can index it.
func (b Binding) RepositoryNamespace() string {
	if b.ProjectUID == "" || b.RegistryUID == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%s", len(b.ProjectUID), b.ProjectUID, b.RegistryUID)))
	return fmt.Sprintf("br-%x", digest[:20])
}

// Authorizer returns the permission that an authenticated identity holds on
// one repository namespace, the first component of a repository name. It must
// decide from trusted records only. An empty permission grants nothing.
type Authorizer func(namespace string) (string, error)

// Only grants permission on the namespace of one binding.
func Only(binding Binding, permission string) Authorizer {
	owned := binding.RepositoryNamespace()
	return func(namespace string) (string, error) {
		if owned == "" || namespace != owned {
			return "", nil
		}
		return permission, nil
	}
}

// Response is the Distribution token endpoint's response body.
type Response struct {
	Token       string    `json:"token"`
	AccessToken string    `json:"access_token"`
	ExpiresIn   int       `json:"expires_in"`
	IssuedAt    time.Time `json:"issued_at"`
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

func keyID(public crypto.PublicKey) (string, error) {
	thumbprint, err := (&jose.JSONWebKey{Key: public}).Thumbprint(crypto.SHA256)
	if err != nil {
		return "", fmt.Errorf("registry token key thumbprint: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(thumbprint), nil
}

// JWKS renders the trust file for Distribution's auth.token.jwks option. List
// the signing key first and keep a retired key until its tokens have expired.
func JWKS(keys ...ed25519.PublicKey) ([]byte, error) {
	set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{}}
	for _, key := range keys {
		if len(key) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 public key")
		}
		id, err := keyID(key)
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(set.Keys, func(known jose.JSONWebKey) bool { return known.KeyID == id }) {
			continue
		}
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: key, KeyID: id, Algorithm: string(jose.EdDSA), Use: "sig"})
	}
	if len(set.Keys) == 0 {
		return nil, errors.New("a registry token JWKS needs at least one key")
	}
	return json.Marshal(set)
}

// NewIssuer takes the issuer and service configured in Distribution and a
// provisioned signing key. Distribution trusts the public key through a JWKS
// that names it by its RFC 7638 thumbprint; see JWKS.
func NewIssuer(issuer, service string, key ed25519.PrivateKey) (*Issuer, error) {
	if issuer == "" || service == "" || len(key) != ed25519.PrivateKeySize {
		return nil, errors.New("registry token issuer requires an issuer, service, and Ed25519 key")
	}
	if !key.Equal(ed25519.NewKeyFromSeed(key.Seed())) {
		return nil, errors.New("invalid Ed25519 signing key")
	}
	id, err := keyID(key.Public())
	if err != nil {
		return nil, err
	}
	options := (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", id)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: slices.Clone(key)}, options)
	if err != nil {
		return nil, fmt.Errorf("registry token signer: %w", err)
	}
	return &Issuer{issuer: issuer, service: service, signer: signer}, nil
}

// Service is the audience of every token and the only accepted service value.
func (i *Issuer) Service() string { return i.service }

func grantedActions(permission, requested string) []string {
	allowed := map[string]bool{}
	switch permission {
	case PermissionManage:
		allowed["delete"] = true
		fallthrough
	case PermissionPushPull:
		allowed["push"] = true
		fallthrough
	case PermissionPull:
		allowed["pull"] = true
	}
	// Never copy "*": Distribution matches actions literally, and a later
	// action name must not be granted by an old wildcard.
	var granted []string
	for _, action := range []string{"delete", "pull", "push"} {
		if allowed[action] && slices.Contains(strings.Split(requested, ","), action) {
			granted = append(granted, action)
		}
	}
	return granted
}

// Issue signs a token for an authenticated subject. The service and scope
// values are the untrusted query parameters from the client. A scope that the
// authorizer does not grant is left out; a scope that is not well formed
// denies the request.
func (i *Issuer) Issue(subject, service string, scopes []string, authorize Authorizer) (Response, error) {
	if subject == "" || authorize == nil || service != i.service {
		return Response{}, ErrDenied
	}

	// An authenticated, unscoped login receives an empty access array.
	access := make([]resourceActions, 0)
	permissions := map[string]string{}
	count, size := 0, 0
	for _, scopeValue := range scopes {
		if size += len(scopeValue); size > maxScopeBytes {
			return Response{}, ErrDenied
		}
		for scope := range strings.FieldsSeq(scopeValue) {
			if count++; count > maxScopes {
				return Response{}, ErrDenied
			}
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
			// A name with a registry host belongs to another registry. A name
			// with one component has no namespace and no owner.
			if kind != "repository" || !localName.MatchString(name) {
				continue
			}
			namespace, _, _ := strings.Cut(name, "/")
			permission, known := permissions[namespace]
			if !known {
				if len(permissions) == maxNamespaces {
					return Response{}, ErrDenied
				}
				var err error
				if permission, err = authorize(namespace); err != nil {
					return Response{}, fmt.Errorf("authorize registry namespace: %w", err)
				}
				permissions[namespace] = permission
			}

			// Omit ungranted actions. In particular, keep the destination grant
			// when a client requests a blob mount from a repository it cannot read.
			granted := grantedActions(permission, actions)
			if len(granted) == 0 {
				continue
			}
			if at := slices.IndexFunc(access, func(known resourceActions) bool { return known.Name == name }); at >= 0 {
				merged := append(access[at].Actions, granted...)
				slices.Sort(merged)
				access[at].Actions = slices.Compact(merged)
				continue
			}
			access = append(access, resourceActions{Type: "repository", Name: name, Actions: granted})
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	claims := jwt.Claims{
		Issuer:    i.issuer,
		Subject:   subject,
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
	return Response{Token: token, AccessToken: token, ExpiresIn: int(lifetime / time.Second), IssuedAt: now}, nil
}
