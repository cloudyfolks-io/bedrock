package registry

import (
	"cmp"
	"context"
	"encoding/json"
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

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"

	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
)

// A login is small. An upload has no deadline.
const (
	tokenDeadline = 30 * time.Second
	// How often a running write is checked against the Registry of its path.
	ownerRecheck = 5 * time.Second
	markDeadline = 2 * time.Second
	// docker and crane show this to the person who pushes.
	writesBlockedMessage = "the registry removes unused blobs and takes no push now; try again in a few minutes"
)

type GateConfig struct {
	// Upstream is the hosted registry.
	Upstream *url.URL
	// Tokens serves the token endpoint.
	Tokens http.Handler
	// JWKSFile is the trust file that the registry reads.
	JWKSFile string
	// Realm is the public address of the token endpoint.
	Realm string
	// Owner is the UID of the Registry that owns a repository namespace, empty
	// when none does.
	Owner func(ctx context.Context, namespace string) (types.UID, error)
	// Blocked says that writes are refused for now; nil means never.
	Blocked func(ctx context.Context) (bool, error)
	// Written records that a Registry holds something else now.
	Written func(ctx context.Context, registry types.UID) error
	// Notify tells of a manifest that a Registry stored or deleted, and does
	// not wait; nil means that nothing is told.
	Notify func(registry types.UID, event Notification)
	// Mirror finds a RegistryMirror by name, nil when there is none; a nil
	// function means that there are no mirrors.
	Mirror func(ctx context.Context, name string) (*registryv1.RegistryMirror, error)
	// MirrorURL is the address of a mirror in the cluster; nil means its
	// Service.
	MirrorURL func(name string) *url.URL
	// HostsPassword reads the password of containerd on the Hosts.
	HostsPassword func(ctx context.Context) (string, error)
	// Cluster reads the storage limits of a Registry; nil means there are none.
	Cluster client.Reader
	// Stored counts what the repositories of a Registry store now, with the
	// digests of also that they link.
	Stored func(ctx context.Context, namespace string, also ...string) (map[string]int64, error)
	// Uploads counts the unfinished uploads of a Registry.
	Uploads func(ctx context.Context, namespace string) (int, error)
	// Reserve records what a running write adds until release is called, and
	// returns what the other writes of the scope record.
	Reserve func(ctx context.Context, scope string, adds map[string]int64) (others []map[string]int64, release func(), err error)
	// Guard records in a scope that something runs and says whether something
	// runs in another; nil means that pushes do not wait for retention.
	Guard func(ctx context.Context, scope, against string) (busy bool, release func(), err error)
	// RetentionWait is how long a manifest push waits for retention; zero
	// means a minute.
	RetentionWait time.Duration
	// Recheck is how often a running write is checked; zero means five seconds.
	Recheck time.Duration
}

type ownerKey struct{}

// gate stands in front of every write to the hosted registry, so that one
// Bedrock process sees it. Reads go to the registry without it.
type gate struct {
	config    GateConfig
	proxy     *httputil.ReverseProxy
	mirrors   *httputil.ReverseProxy
	manifests slots
}

func NewGate(config GateConfig) http.Handler {
	// The public host of the images, not the one of the request: retention
	// calls the gate by its Service.
	host := ""
	if realm, err := url.Parse(config.Realm); err == nil {
		host = realm.Host
	}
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
		ModifyResponse: func(response *http.Response) error {
			ctx := response.Request.Context()
			owner, owned := ctx.Value(ownerKey{}).(types.UID)
			// A stored blob or manifest gives 201, a deleted manifest 202.
			stored := response.StatusCode == http.StatusCreated ||
				(response.StatusCode == http.StatusAccepted && response.Request.Method == http.MethodDelete)
			if owned && stored {
				mark, cancel := context.WithTimeout(context.WithoutCancel(ctx), markDeadline)
				defer cancel()
				// The write is done. A lost mark only makes the status late.
				if err := config.Written(mark, owner); err != nil {
					logf.FromContext(ctx).WithName("registry-gate").Error(err, "mark a write")
				}
				if event, ok := notificationOf(response, host); ok && config.Notify != nil {
					config.Notify(owner, event)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// The gate cut this upload off itself.
			if body, ok := r.Context().Value(cappedKey{}).(*capped); ok && body.over.Load() {
				refuse(w, http.StatusForbidden, "DENIED", body.message)
				return
			}
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "forward a write", "method", r.Method, "path", r.URL.Path)
			refuse(w, http.StatusBadGateway, "UNAVAILABLE", "the registry does not answer")
		},
	}
	return &gate{config: config, proxy: proxy, mirrors: mirrorProxy(config), manifests: slots{total: make(chan struct{}, manifestsAtOnce)}}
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
			// Distribution asks these of the token.
			if method == http.MethodDelete {
				return write{repository: match[1], actions: "delete"}, 0
			}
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
	if strings.HasPrefix(r.URL.Path, mirrorPaths) {
		g.serveMirror(w, r)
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
	if g.config.Blocked != nil {
		blocked, err := g.config.Blocked(r.Context())
		if err != nil {
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "read whether writes are blocked")
			refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check the write now")
			return
		}
		if blocked {
			refuse(w, http.StatusForbidden, "DENIED", writesBlockedMessage)
			return
		}
	}
	// Without a credential the registry answers with its challenge.
	if values := r.Header.Values("Authorization"); len(values) > 0 {
		jwks, err := os.ReadFile(g.config.JWKSFile)
		if err != nil {
			logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "read the token trust")
			refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check tokens now")
			return
		}
		challenge := func(problem string) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="%s",scope="repository:%s:%s",error="%s"`,
				g.config.Realm, Service, target.repository, target.actions, problem))
			refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
		}
		scheme, raw, _ := strings.Cut(values[0], " ")
		access, err := token.Verify(raw, jwks, TokenIssuer, Service, time.Now())
		if len(values) != 1 || !strings.EqualFold(scheme, "Bearer") || err != nil {
			challenge("invalid_token")
			return
		}
		namespace := token.NamespaceOf(target.repository)
		if namespace != "" && namespace != SeedNamespace {
			// The answer below says whether a path has a Registry, which only
			// somebody who may write to it learns.
			for action := range strings.SplitSeq(target.actions, ",") {
				if !slices.Contains(access[target.repository], action) {
					challenge("insufficient_scope")
					return
				}
			}
			// A token names a path, and it outlives the Registry that had it.
			owner, err := g.config.Owner(r.Context(), namespace)
			if err != nil {
				logf.FromContext(r.Context()).WithName("registry-gate").Error(err, "read the Registry of a write")
				refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", "the registry cannot check the write now")
				return
			}
			if owner == "" {
				refuse(w, http.StatusForbidden, "DENIED", "no Registry owns this path")
				return
			}
			ctx, cancel := context.WithCancel(context.WithValue(r.Context(), ownerKey{}, owner))
			defer cancel()
			go g.cutWhenGone(ctx, cancel, namespace, owner)
			release, ok := g.apart(w, r, namespace)
			if !ok {
				return
			}
			defer release()
			admitted, done, ok := g.admit(w, r.WithContext(ctx), namespace)
			if !ok {
				return
			}
			defer done()
			r = admitted
		}
	}
	g.proxy.ServeHTTP(w, r)
}

// cutWhenGone ends a write whose Registry is deleted while it runs. An upload
// has no deadline, and what it writes after the images of the Registry are
// removed would be there for the next one of this name.
func (g *gate) cutWhenGone(ctx context.Context, cut context.CancelFunc, namespace string, owner types.UID) {
	ticker := time.NewTicker(cmp.Or(g.config.Recheck, ownerRecheck))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if now, err := g.config.Owner(ctx, namespace); err == nil && now != owner {
				cut()
				return
			}
		}
	}
}
