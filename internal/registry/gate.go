package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
)

// A login is small. An upload has no deadline.
const tokenDeadline = 30 * time.Second

type GateConfig struct {
	// Upstream is the hosted registry.
	Upstream *url.URL
	// Tokens serves the token endpoint.
	Tokens http.Handler
	// JWKSFile is the trust file that the registry reads.
	JWKSFile string
	// Realm is the public address of the token endpoint.
	Realm string
}

// gate stands in front of every write to the hosted registry, so that one
// Bedrock process sees it. Reads go to the registry without it.
type gate struct {
	config GateConfig
	proxy  *httputil.ReverseProxy
}

func NewGate(config GateConfig) http.Handler {
	proxy := &httputil.ReverseProxy{
		// The registry is one Service inside the cluster: no proxy applies.
		Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, MaxIdleConnsPerHost: 32, IdleConnTimeout: time.Minute, DisableCompression: true},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(config.Upstream)
			// The registry sees the path that the gate parsed.
			r.Out.URL.RawPath = ""
			r.Out.Host = r.In.Host
			r.Out.Header["X-Forwarded-For"] = r.In.Header["X-Forwarded-For"]
			r.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "forward a write", "method", r.Method, "path", r.URL.Path)
			refuse(w, http.StatusBadGateway, "UNAVAILABLE", "the registry does not answer")
		},
	}
	return &gate{config: config, proxy: proxy}
}

// NewGateServer serves the gate. It has no read or write deadline: an upload
// takes as long as it takes. The token endpoint sets its own.
func NewGateServer(handler http.Handler) *http.Server {
	return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10}
}

func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string][]map[string]string{"errors": {{"code": code, "message": message}}})
}

const repositoryName = token.PathComponent + `(?:/` + token.PathComponent + `)*`

var (
	uploadPath   = regexp.MustCompile(`^/v2/(` + repositoryName + `)/blobs/uploads/([A-Za-z0-9_=-]*)$`)
	manifestPath = regexp.MustCompile(`^/v2/(` + repositoryName + `)/manifests/[A-Za-z0-9_][A-Za-z0-9._+:=-]{0,255}$`)
	blobPath     = regexp.MustCompile(`^/v2/(` + repositoryName + `)/blobs/[a-z0-9]+(?:[.+_-][a-z0-9]+)*:[A-Za-z0-9=_-]+$`)
)

type write struct {
	repository string
	actions    string
}

// parseWrite knows every write of the registry API that the gate lets pass. A
// blob delete is not one of them: it would take a blob from under the
// manifests that name it.
func parseWrite(method, path string) (write, int) {
	if match := uploadPath.FindStringSubmatch(path); match != nil {
		started := match[2] != ""
		if (method == http.MethodPost && !started) || (started && method != http.MethodPost) {
			return write{repository: match[1], actions: "pull,push"}, 0
		}
		return write{}, http.StatusNotFound
	}
	if match := manifestPath.FindStringSubmatch(path); match != nil {
		switch method {
		case http.MethodPut:
			return write{repository: match[1], actions: "pull,push"}, 0
		case http.MethodDelete:
			return write{repository: match[1], actions: "delete"}, 0
		}
		return write{}, http.StatusNotFound
	}
	if method == http.MethodDelete && blobPath.MatchString(path) {
		return write{}, http.StatusMethodNotAllowed
	}
	return write{}, http.StatusNotFound
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == tokenserver.Path {
		deadline := time.Now().Add(tokenDeadline)
		control := http.NewResponseController(w)
		_ = control.SetReadDeadline(deadline)
		_ = control.SetWriteDeadline(deadline)
		ctx, cancel := context.WithDeadline(r.Context(), deadline)
		defer cancel()
		g.config.Tokens.ServeHTTP(w, r.WithContext(ctx))
		return
	}
	switch r.Method {
	case http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete:
	default:
		refuse(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "reads go to the registry")
		return
	}
	target, status := parseWrite(r.Method, r.URL.Path)
	if status != 0 {
		refuse(w, status, "UNSUPPORTED", "the registry does not take this request")
		return
	}
	// Without a credential the registry answers with its challenge.
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		jwks, err := os.ReadFile(g.config.JWKSFile)
		if err != nil {
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "read the token trust")
			refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check tokens now")
			return
		}
		scheme, raw, _ := strings.Cut(values[0], " ")
		if len(values) != 1 || !strings.EqualFold(scheme, "Bearer") || token.Verify(raw, jwks, TokenIssuer, Service, time.Now()) != nil {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="%s",scope="repository:%s:%s",error="invalid_token"`,
				g.config.Realm, Service, target.repository, target.actions))
			refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
			return
		}
	}
	g.proxy.ServeHTTP(w, r)
}
