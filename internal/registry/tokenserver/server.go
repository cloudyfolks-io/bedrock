// Package tokenserver serves the Distribution token endpoint for Bedrock
// identities. It authenticates a credential, asks which repository namespaces
// the identity may use, and returns a short-lived token for one registry.
package tokenserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

const (
	Path = "/token"

	// A Bedrock access token is a JWT of a few kilobytes.
	maxPasswordBytes = 8 << 10
	maxUsernameBytes = 512
	maxRequestBytes  = 16 << 10
)

// ErrUnauthenticated means that the credential is unknown, wrong, or revoked.
// An Authenticator returns any other error only for a failed lookup.
var ErrUnauthenticated = errors.New("registry credential rejected")

// Identity is an authenticated caller. Authorize decides from trusted records.
type Identity struct {
	Subject   string
	Authorize token.Authorizer
}

type Authenticator interface {
	Authenticate(ctx context.Context, username, password string) (Identity, error)
}

// Service is one Distribution instance. A cache is a read-only pull-through
// mirror of public upstream content: every authenticated identity may pull
// from it and nobody may push.
type Service struct {
	Issuer *token.Issuer
	Cache  bool
}

// Services finds the Distribution instance that a token request names.
type Services interface {
	Service(name string) (Service, bool, error)
}

// Static is a fixed set of services.
type Static []Service

func (s Static) Service(name string) (Service, bool, error) {
	for _, service := range s {
		if service.Issuer != nil && service.Issuer.Service() == name {
			return service, true, nil
		}
	}
	return Service{}, false, nil
}

type Handler struct {
	Auth     Authenticator
	Services Services
}

type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func deny(w http.ResponseWriter, status int, code, message string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="Bedrock registry", charset="UTF-8"`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string][]failure{"errors": {{Code: code, Message: message}}})
}

func pullOnly(string) (string, error) { return token.PermissionPull, nil }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path != Path {
		deny(w, http.StatusNotFound, "NOT_FOUND", "not found")
		return
	}
	var username, password, service string
	var scopes []string
	switch r.Method {
	case http.MethodGet:
		if len(r.URL.RawQuery) > maxRequestBytes {
			deny(w, http.StatusBadRequest, "DENIED", "the token request is too large")
			return
		}
		query := r.URL.Query()
		service, scopes = query.Get("service"), query["scope"]
		// The account parameter is a hint from the client. It never selects an identity.
		username, password, _ = r.BasicAuth()
	case http.MethodPost:
		// The OAuth2 form of the token endpoint. A refresh token would outlive
		// a revoked credential, so only the password grant exists.
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		if err := r.ParseForm(); err != nil {
			deny(w, http.StatusBadRequest, "DENIED", "the token request is malformed or too large")
			return
		}
		if r.PostForm.Get("grant_type") != "password" {
			deny(w, http.StatusBadRequest, "unsupported_grant_type", "only the password grant is supported")
			return
		}
		service, scopes = r.PostForm.Get("service"), r.PostForm["scope"]
		username, password = r.PostForm.Get("username"), r.PostForm.Get("password")
	default:
		w.Header().Set("Allow", "GET, POST")
		deny(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "method not allowed")
		return
	}

	log := logf.FromContext(r.Context()).WithName("registry-token")
	target, known, err := h.Services.Service(service)
	if err != nil {
		log.Error(err, "load the registry token key")
		deny(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot sign tokens now")
		return
	}
	if !known {
		deny(w, http.StatusBadRequest, "DENIED", "unknown registry service")
		return
	}
	// There are no anonymous tokens: every repository belongs to a Project.
	if username == "" || password == "" || len(username) > maxUsernameBytes || len(password) > maxPasswordBytes ||
		!utf8.ValidString(username) || !utf8.ValidString(password) {
		deny(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}
	identity, err := h.Auth.Authenticate(r.Context(), username, password)
	if errors.Is(err, ErrUnauthenticated) {
		deny(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return
	}
	if err != nil || identity.Subject == "" || identity.Authorize == nil {
		// The error can name objects of other Projects. Keep it in the log.
		log.Error(err, "authenticate a registry credential")
		deny(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check credentials now")
		return
	}
	authorize := identity.Authorize
	if target.Cache {
		authorize = pullOnly
	}
	response, err := target.Issuer.Issue(identity.Subject, service, scopes, authorize)
	if errors.Is(err, token.ErrDenied) {
		deny(w, http.StatusBadRequest, "DENIED", "the requested scope is not valid")
		return
	}
	if err != nil {
		log.Error(err, "issue a registry token", "subject", identity.Subject)
		deny(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot authorize the request now")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}
