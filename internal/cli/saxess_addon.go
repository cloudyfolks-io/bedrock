package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"text/tabwriter"
	"time"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/authn/httpjson"
	"github.com/cloudyfolks-io/bedrock/internal/authn/login"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/saxess"
)

// The process of the sAxess add-on. Its image is the one of Bedrock, but no
// user of a host calls it, so the usage of bedrock does not list it.

const (
	saxessAddonUsage = `usage: bedrock saxess serve [--factor-listen :8443] [--mobile-listen :8444] [--health-listen :8081] [--tls-cert /tls/tls.crt] [--tls-key /tls/tls.key] [--client-ca /tls/ca.crt] [--public-url url]
       bedrock saxess devices
       bedrock saxess approve <device-id> --public-key <address>
       bedrock saxess revoke <device-id>`
	saxessNamespace   = "saxess"
	saxessStateSecret = "saxess-state"
	factorClientName  = "factor-client.bedrock-authn." + release.SystemNamespace + ".svc"
	// The limit of the mobile paths of the built-in sAxess.
	startsPerClientPerMinute = 600
)

// SAxessDeps are what the add-on reaches outside its process.
type SAxessDeps struct {
	Client func() (client.Client, error)
	Listen func(network, addr string) (net.Listener, error)
}

// inClusterClient reads without a cache: the replicas see each other's writes.
func inClusterClient() (client.Client, error) {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, err
	}
	return client.New(tunedRestConfig(cfg), client.Options{Scheme: clientgoscheme.Scheme})
}

func saxessAddonCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, saxessAddonUsage)
		return 2
	}
	if args[0] == "serve" {
		return RunSAxessServe(ctrl.SetupSignalHandler(), args[1:], SAxessDeps{Client: inClusterClient, Listen: net.Listen}, stdout, stderr)
	}
	return runSAxessAdmin(context.Background(), args, inClusterClient, stdout, stderr)
}

type saxessState struct {
	namespace, secret string
}

func saxessStateFlags(flags *flag.FlagSet) *saxessState {
	state := &saxessState{}
	flags.StringVar(&state.namespace, "namespace", saxessNamespace, "namespace of the add-on")
	flags.StringVar(&state.secret, "state-secret", saxessStateSecret, "state Secret, created if it is missing")
	return state
}

func (s saxessState) backend(c client.Client) (*saxess.Backend, *saxess.SecretStore) {
	store := saxess.NewSecretStore(c, c, client.ObjectKey{Namespace: s.namespace, Name: s.secret}).CreateIfMissing()
	return saxess.NewBackend(store, saxess.VerifyCardProof), store
}

func RunSAxessServe(ctx context.Context, args []string, deps SAxessDeps, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("saxess serve", flag.ContinueOnError)
	flags.SetOutput(stderr)
	factorListen := flags.String("factor-listen", ":8443", "address of the factor API for bedrock-authn")
	mobileListen := flags.String("mobile-listen", ":8444", "address of the paths of the sAxess Pro app")
	healthListen := flags.String("health-listen", ":8081", "address of /healthz and /readyz, plain HTTP")
	tlsCert := flags.String("tls-cert", "/tls/tls.crt", "TLS certificate file")
	tlsKey := flags.String("tls-key", "/tls/tls.key", "TLS private key file")
	clientCA := flags.String("client-ca", "/tls/ca.crt", "CA file that signs the client certificate of bedrock-authn")
	publicURL := flags.String("public-url", "", "URL of the add-on for the app, shown at an enrolment")
	state := saxessStateFlags(flags)
	if err := flags.Parse(args); err != nil {
		return 2
	}
	// A value of the account page has at most 128 characters.
	if flags.NArg() != 0 || len(*publicURL) > 128 {
		fmt.Fprintln(stderr, saxessAddonUsage)
		return 2
	}
	certificate := certificateFiles(*tlsCert, *tlsKey)
	if _, err := certificate(nil); err != nil {
		return fail(stderr, fmt.Errorf("tls: %w", err))
	}
	c, err := deps.Client()
	if err != nil {
		return fail(stderr, err)
	}
	backend, store := state.backend(c)
	ready := func(ctx context.Context) error { return store.View(ctx, func(*saxess.State) error { return nil }) }
	// Creates the state Secret, and fails early without the access to it.
	if err := ready(ctx); err != nil {
		return fail(stderr, fmt.Errorf("state: %w", err))
	}
	servers := []struct {
		address string
		handler http.Handler
		tls     *tls.Config
	}{
		{*factorListen, saxess.NewFactorHandler(backend, *publicURL), saxess.FactorTLSConfig(certificate, *clientCA, factorClientName)},
		{*mobileListen, limitMobile(saxess.NewMobileHandler(backend)), &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certificate}},
		{*healthListen, healthHandler(ready), nil},
	}
	served := make(chan error, len(servers))
	var running []*http.Server
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		for _, server := range running {
			_ = server.Shutdown(drain)
		}
	}()
	for _, s := range servers {
		listener, err := deps.Listen("tcp", s.address)
		if err != nil {
			return fail(stderr, err)
		}
		server := &http.Server{Handler: s.handler, ReadHeaderTimeout: readHeaderTimeout, TLSConfig: s.tls}
		running = append(running, server)
		go func() {
			if server.TLSConfig == nil {
				served <- server.Serve(listener)
				return
			}
			served <- server.ServeTLS(listener, "", "")
		}()
		fmt.Fprintf(stdout, "saxess serving on %s\n", listener.Addr())
	}
	if err := waitForStop(ctx, served, nil); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fail(stderr, err)
	}
	return 0
}

func limitMobile(next http.Handler) http.Handler {
	limiter := methods.NewRateLimiter(startsPerClientPerMinute, time.Minute)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow(login.ClientIP(r), time.Now()) {
			httpjson.WriteError(w, http.StatusTooManyRequests, methods.FailureRateLimited)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func healthHandler(ready func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := ready(r.Context()); err != nil {
			http.Error(w, "the state is unavailable", http.StatusServiceUnavailable)
		}
	})
	return mux
}

func runSAxessAdmin(ctx context.Context, args []string, newClient func() (client.Client, error), stdout, stderr io.Writer) int {
	op := args[0]
	flags := flag.NewFlagSet("saxess "+op, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprintln(stderr, saxessAddonUsage) }
	state := saxessStateFlags(flags)
	var publicKey string
	rest := args[1:]
	var deviceID string
	switch op {
	case "approve", "revoke":
		if len(rest) > 0 {
			deviceID, rest = rest[0], rest[1:]
		}
		if op == "approve" {
			flags.StringVar(&publicKey, "public-key", "", "card address that the user confirmed")
		}
	case "devices":
	default:
		flags.Usage()
		return 2
	}
	if err := flags.Parse(rest); err != nil {
		return 2
	}
	if flags.NArg() != 0 || (op != "devices" && deviceID == "") || (op == "approve" && publicKey == "") {
		flags.Usage()
		return 2
	}
	c, err := newClient()
	if err != nil {
		return fail(stderr, err)
	}
	backend, _ := state.backend(c)
	devices, err := backend.Devices(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	if op == "devices" {
		if err := printDevices(stdout, devices); err != nil {
			return fail(stderr, err)
		}
		return 0
	}
	for _, device := range devices {
		if device.ID != deviceID {
			continue
		}
		if op == "approve" {
			err = backend.ApproveDevice(ctx, device.Subject, deviceID, publicKey)
		} else {
			err = backend.RevokeDevice(ctx, device.Subject, deviceID)
		}
		if err != nil {
			return fail(stderr, err)
		}
		return 0
	}
	return fail(stderr, fmt.Errorf("no device %s", deviceID))
}

// The fingerprint is last: the app chooses it, and it can hold spaces.
func printDevices(w io.Writer, devices []saxess.EnrolledDevice) error {
	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "DEVICE\tUSER\tTYPE\tSTATUS\tREGISTERED\tPUBLIC KEY\tFINGERPRINT")
	for _, d := range devices {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.Username, d.DeviceType, d.Status,
			d.RegisteredAt.UTC().Format(time.RFC3339), d.PublicKey, d.Fingerprint)
	}
	return table.Flush()
}
