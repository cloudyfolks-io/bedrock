package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry"
	"github.com/cloudyfolks-io/bedrock/internal/registry/seed"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	registryUsage = "usage: bedrock registry gate --upstream <url> --realm <url> [--listen :8080] [--key-file /keys/current] [--jwks /trust/jwks.json] [--bucket name] [--service name] [--cache-service name]\n" +
		"       bedrock registry seed --layout <dir> --target <host>/<repository>@sha256:<digest> --username <login> --password-file <file> [--ca-file <pem>] [--token-realm <url>] [--plain-http] [--max-bytes <n>]"
	registryPasswordEnv = "BEDROCK_REGISTRY_PASSWORD"
	registryMaxSecret   = 8 << 10
	// An upload that runs when the gate stops gets this long to end. The pod
	// has a grace period that is a little longer.
	gateDrain = 10 * time.Minute
)

type RegistryDeps struct {
	RestConfig func() (*rest.Config, error)
	Listen     func(network, addr string) (net.Listener, error)
	// Transport reaches the destination registry of a seed.
	Transport func(roots *x509.CertPool) http.RoundTripper
}

func registryCommand(args []string, stdout, stderr io.Writer) int {
	deps := RegistryDeps{RestConfig: ctrl.GetConfig, Listen: net.Listen, Transport: registryTransport}
	if len(args) > 0 && args[0] == "gate" {
		return RunRegistryGate(ctrl.SetupSignalHandler(), args[1:], deps, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "seed" {
		return RunRegistrySeed(ctrl.SetupSignalHandler(), args[1:], deps, stdout, stderr)
	}
	fmt.Fprintln(stderr, registryUsage)
	return 2
}

// registryTransport talks only to the destination. It reads no proxy from
// the environment: a seed must work, and must stay, inside an isolated site.
func registryTransport(roots *x509.CertPool) http.RoundTripper {
	return &http.Transport{
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		ForceAttemptHTTP2:     true,
	}
}

func RunRegistryGate(ctx context.Context, args []string, deps RegistryDeps, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("registry gate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	listen := flags.String("listen", ":8080", "address to serve HTTP on; TLS ends at the ingress")
	keyFile := flags.String("key-file", "/keys/"+registry.KeyCurrent, "file with the Ed25519 seed that signs tokens")
	service := flags.String("service", registry.Service, "service name of the registry")
	cacheService := flags.String("cache-service", "", "service name of the pull-through cache; empty means none")
	jwksFile := flags.String("jwks", "/trust/"+registry.JWKSFile, "trust file of the registry, which checks the tokens of writes")
	bucket := flags.String("bucket", "bedrock-registry", "bucket of the registry, which the storage limits are counted in")
	upstream := flags.String("upstream", "", "address of the hosted registry, which takes the writes")
	realm := flags.String("realm", "", "public address of the token endpoint")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *service == "" || *service == *cacheService {
		fmt.Fprintln(stderr, registryUsage)
		return 2
	}
	target, err := url.Parse(*upstream)
	if err != nil || target.Scheme == "" || target.Host == "" || *realm == "" {
		fmt.Fprintln(stderr, registryUsage)
		return 2
	}
	keys := &tokenserver.KeyFile{Path: *keyFile, Issuer: registry.TokenIssuer, Names: map[string]bool{*service: false}}
	if *cacheService != "" {
		keys.Names[*cacheService] = true
	}
	if _, _, err := keys.Service(*service); err != nil {
		return fail(stderr, fmt.Errorf("registry token key: %w", err))
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, authenticationv1.AddToScheme, authorizationv1.AddToScheme, bedrockapi.AddToScheme} {
		if err := add(scheme); err != nil {
			return fail(stderr, err)
		}
	}
	cfg, err := deps.RestConfig()
	if err != nil {
		return fail(stderr, err)
	}
	objects, err := cluster.New(cfg, func(options *cluster.Options) {
		options.Scheme = scheme
		options.Cache.ByObject = registry.GateCache()
	})
	if err != nil {
		return fail(stderr, err)
	}
	background := make(chan error, 1)
	go func() { background <- objects.Start(ctx) }()
	directory := &registry.Directory{Reader: objects.GetClient(), Reviews: objects.GetClient()}
	mux := http.NewServeMux()
	webhooks := &registry.Webhooks{Cluster: objects.GetClient(), Events: objects.GetEventRecorderFor("bedrock-registry-gate")}
	mux.Handle("/", registry.NewGate(registry.CountIn(registry.GateConfig{
		Upstream: target, JWKSFile: *jwksFile, Realm: *realm,
		Tokens: &tokenserver.Handler{Auth: directory, Services: keys},
		Owner:  directory.Owner, Written: registry.MarkWritten(objects.GetClient()),
		Blocked: registry.WritesBlocked(objects.GetClient()),
		Notify:  webhooks.Notify,
	}, objects.GetClient(), &s3.Client{}, objectstorage.Endpoint, *bucket)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		wait, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if _, _, err := keys.Service(*service); err != nil || !objects.GetCache().WaitForCacheSync(wait) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	listener, err := deps.Listen("tcp", *listen)
	if err != nil {
		return fail(stderr, err)
	}
	server := registry.NewGateServer(mux)
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	fmt.Fprintf(stdout, "registry gate on %s\n", listener.Addr())
	var stopped error
	select {
	case stopped = <-served:
	case stopped = <-background:
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.Background(), gateDrain)
	defer cancel()
	if err := server.Shutdown(drain); err != nil {
		return fail(stderr, err)
	}
	if stopped != nil && !errors.Is(stopped, http.ErrServerClosed) && ctx.Err() == nil {
		return fail(stderr, stopped)
	}
	return 0
}

func registryPassword(file string) (string, error) {
	if file == "" {
		if value := os.Getenv(registryPasswordEnv); value != "" {
			return value, nil
		}
		return "", fmt.Errorf("give --password-file or set %s", registryPasswordEnv)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("password file: %w", err)
	}
	value := strings.TrimRight(string(raw), "\r\n")
	if value == "" || len(value) > registryMaxSecret {
		return "", errors.New("the password file is empty or too large")
	}
	return value, nil
}

func RunRegistrySeed(ctx context.Context, args []string, deps RegistryDeps, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("registry seed", flag.ContinueOnError)
	flags.SetOutput(stderr)
	layout := flags.String("layout", "", "directory of an OCI image layout that holds the image")
	target := flags.String("target", "", "destination as <host>/<repository>@sha256:<digest>")
	username := flags.String("username", "", "registry login, a robot login or any name with a Bedrock token as the password")
	passwordFile := flags.String("password-file", "", "file with the password; default: the variable "+registryPasswordEnv)
	caFile := flags.String("ca-file", "", "PEM file with the CA of the registry; default: the system roots")
	realm := flags.String("token-realm", "", "token address to trust when it is not on the registry host")
	plain := flags.Bool("plain-http", false, "talk to the registry without TLS; for a local test registry only")
	maxBytes := flags.Int64("max-bytes", 0, "most blob bytes of the image; default 16 GiB")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *layout == "" || *target == "" || *username == "" || *maxBytes < 0 {
		fmt.Fprintln(stderr, registryUsage)
		return 2
	}
	options := []name.Option{name.StrictValidation}
	if *plain {
		options = append(options, name.Insecure)
	}
	digest, err := name.NewDigest(*target, options...)
	if err != nil {
		return fail(stderr, fmt.Errorf("target: %w", err))
	}
	repo := digest.Context()
	// The library fills in Docker Hub for a name without a host.
	if !strings.HasPrefix(*target, repo.RegistryStr()+"/") {
		return fail(stderr, errors.New("target: name the registry host explicitly"))
	}
	if repo.Scheme() == "http" && !*plain {
		return fail(stderr, errors.New("target: a registry without TLS needs --plain-http"))
	}
	password, err := registryPassword(*passwordFile)
	if err != nil {
		return fail(stderr, err)
	}
	var roots *x509.CertPool
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			return fail(stderr, fmt.Errorf("ca file: %w", err))
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return fail(stderr, errors.New("ca file: no certificate found"))
		}
	}
	wire := &seed.Transport{
		Base:       deps.Transport(roots),
		Registry:   url.URL{Scheme: repo.Scheme(), Host: repo.RegistryStr()},
		Repository: repo.RepositoryStr(),
		Username:   *username, Password: password, Realm: *realm,
	}
	report, err := release.SeedVerifiedOCI(ctx, *layout, digest, wire, release.SeedOptions{MaxBytes: *maxBytes})
	if err != nil {
		// The seed hides the cause of a transport failure. A refused
		// credential is the cause that the operator must see.
		if cause := wire.Err(); cause != nil {
			err = fmt.Errorf("%w: %v", err, cause)
		}
		fmt.Fprintf(stderr, "seed %s: %v (%d of the missing objects were uploaded; run the command again to continue)\n", *target, err, report.Uploaded)
		return 1
	}
	fmt.Fprintf(stdout, "seeded %s: %d blobs and %d manifests verified, %d uploaded\n", *target, report.Blobs, report.Manifests, report.Uploaded)
	return 0
}
