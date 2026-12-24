package registry

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
)

const mirrorPaths = "/v2/" + mirrorsNamespace + "/"

// What a client reads through a mirror.
var mirrorPath = regexp.MustCompile(`^` + mirrorPaths + `([a-z0-9]+(?:-+[a-z0-9]+)*)/(` + repositoryName + `)` +
	`/(manifests/[A-Za-z0-9_][A-Za-z0-9._+:=-]{0,255}|blobs/[a-z0-9]+(?:[.+_-][a-z0-9]+)*:[A-Za-z0-9=_-]+|tags/list)$`)

type mirrorTargetKey struct{}

type mirrorTarget struct {
	url *url.URL
	// path is the one that the mirror serves, prefix the one of the client.
	path, prefix string
}

func mirrorProxy(config GateConfig) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		// No deadline for the response: a mirror answers a miss only when it
		// has fetched and verified the whole blob.
		Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, MaxIdleConnsPerHost: 32, IdleConnTimeout: time.Minute, DisableCompression: true},
		Rewrite: func(r *httputil.ProxyRequest) {
			target := r.In.Context().Value(mirrorTargetKey{}).(mirrorTarget)
			r.SetURL(target.url)
			r.Out.URL.Path, r.Out.URL.RawPath = target.path, ""
			// The credential of the client is for the gate.
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
		},
		ModifyResponse: func(response *http.Response) error {
			// containerd answers a challenge with the pull secret of a Pod,
			// which is not for this registry.
			response.Header.Del("WWW-Authenticate")
			if link := response.Header.Get("Link"); link != "" {
				target := response.Request.Context().Value(mirrorTargetKey{}).(mirrorTarget)
				response.Header.Set("Link", strings.Replace(link, "/v2/", target.prefix, 1))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "read through a mirror", "path", r.URL.Path)
			refuse(w, http.StatusBadGateway, "UNAVAILABLE", "the mirror does not answer")
		},
	}
}

// serveMirror authorizes a read through a mirror and forwards it. containerd
// goes on to the next registry of its list after every refusal.
func (g *gate) serveMirror(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		refuse(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "a mirror takes no write")
		return
	}
	match := mirrorPath.FindStringSubmatch(r.URL.Path)
	if match == nil || g.config.Mirror == nil {
		refuse(w, http.StatusNotFound, "NAME_UNKNOWN", "no mirror serves this path")
		return
	}
	name, repository, rest := match[1], match[2], match[3]
	hosts, ok := g.mayRead(w, r, mirrorsNamespace+"/"+name+"/"+repository)
	if !ok {
		return
	}
	mirror, err := g.config.Mirror(r.Context(), name)
	if err != nil {
		unread(w, r, err, "read the mirror")
		return
	}
	if mirror == nil || mirror.Status.Endpoint == "" || !mirror.DeletionTimestamp.IsZero() {
		refuse(w, http.StatusNotFound, "NAME_UNKNOWN", "no mirror serves this path")
		return
	}
	// A token was authorized when it was signed; the password of the Hosts
	// is checked against the mirror here.
	if hosts && !openToAll(mirror) {
		refuse(w, http.StatusForbidden, "DENIED", "the Hosts do not pull through this mirror")
		return
	}
	target := mirrorTarget{path: "/v2/" + repository + "/" + rest, prefix: mirrorPaths + name + "/"}
	if g.config.MirrorURL != nil {
		target.url = g.config.MirrorURL(name)
	} else {
		target.url = &url.URL{Scheme: "http", Host: mirrorWorkload(name) + ":5000"}
	}
	g.mirrors.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mirrorTargetKey{}, target)))
}

func unread(w http.ResponseWriter, r *http.Request, err error, what string) {
	logf.FromContext(r.Context()).WithName("registry-gate").Error(err, what)
	refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check the read now")
}

// mayRead checks the password of the Hosts, or a token with pull on the
// repository. It answers the request itself when neither holds.
func (g *gate) mayRead(w http.ResponseWriter, r *http.Request, repository string) (hosts, ok bool) {
	if username, password, basic := r.BasicAuth(); basic {
		var want string
		if g.config.HostsPassword != nil {
			var err error
			if want, err = g.config.HostsPassword(r.Context()); err != nil {
				unread(w, r, err, "read the password of the Hosts")
				return false, false
			}
		}
		if username == MirrorHostsUser && want != "" && subtle.ConstantTimeCompare([]byte(password), []byte(want)) == 1 {
			return true, true
		}
		// Without a challenge, so containerd does not try the pull secret of
		// a Pod here.
		refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		return false, false
	}
	challenge := func(problem string) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="%s",scope="repository:%s:pull"%s`,
			g.config.Realm, Service, repository, problem))
		refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
	}
	scheme, raw, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		challenge("")
		return false, false
	}
	jwks, err := os.ReadFile(g.config.JWKSFile)
	if err != nil {
		unread(w, r, err, "read the token trust")
		return false, false
	}
	access, err := token.Verify(raw, jwks, TokenIssuer, Service, time.Now())
	if err != nil {
		challenge(`,error="invalid_token"`)
		return false, false
	}
	if !slices.Contains(access[repository], "pull") {
		challenge(`,error="insufficient_scope"`)
		return false, false
	}
	return false, true
}

// HostsPassword reads the password with which the Hosts pull through mirrors,
// empty when there is none yet.
func HostsPassword(c client.Reader) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		var secret corev1.Secret
		err := c.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: MirrorHostsSecret}, &secret)
		if err = client.IgnoreNotFound(err); err != nil {
			return "", errors.Join(errors.New("read the Secret "+MirrorHostsSecret), err)
		}
		return string(secret.Data[MirrorHostsKey]), nil
	}
}
