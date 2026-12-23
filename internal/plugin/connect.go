package plugin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	apiHostPrefix    = "api."
	handshakeTimeout = 30 * time.Second
	// A port forward answers when its relay reached the VM.
	forwardHandshakeTimeout = 90 * time.Second
	portForwardSubresource  = "portforward"
	caFileArg               = "--ca-file"
)

// load reads the kubeconfig with the flags of Connection.
func (c Connection) load() (*rest.Config, string, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = c.Kubeconfig
	overrides := &clientcmd.ConfigOverrides{CurrentContext: c.Context}
	overrides.Context.Namespace = c.Namespace
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	cfg, err := loader.ClientConfig()
	if err != nil {
		return nil, "", fmt.Errorf("%w\nSign in with %s login --server https://sso.<host> --write-kubeconfig, or pass --kubeconfig and --context", err, program)
	}
	namespace, _, err := loader.Namespace()
	if err != nil {
		return nil, "", err
	}
	return cfg, namespace, nil
}

// proxyOf is the address of the Bedrock proxy, which serves the consoles.
// A kubeconfig of Bedrock names api.<host> with the port of the API server;
// the proxy answers on the same name on port 443.
func proxyOf(server string) (*url.URL, error) {
	parsed, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(parsed.Hostname(), apiHostPrefix) {
		return nil, fmt.Errorf("the server of this kubeconfig is %s, not api.<host>: consoles and port forwards go through the Bedrock proxy. Sign in with %s login --server https://sso.<host> --write-kubeconfig", server, program)
	}
	return &url.URL{Scheme: "https", Host: parsed.Hostname()}, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// bearerOf returns the Authorization header that client-go would send,
// with the token of an exec plugin such as this one.
func bearerOf(ctx context.Context, cfg *rest.Config) (string, error) {
	var authorization string
	wrapped, err := rest.HTTPWrappersForConfig(cfg, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		authorization = r.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
	}))
	if err != nil {
		return "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Host, nil)
	if err != nil {
		return "", err
	}
	response, err := wrapped.RoundTrip(request)
	if err != nil {
		return "", err
	}
	_ = response.Body.Close()
	if !strings.HasPrefix(authorization, "Bearer ") {
		return "", fmt.Errorf("consoles and port forwards need a token sign-in, and this kubeconfig has none (a client certificate does not pass the proxy). Sign in with %s login --server https://sso.<host> --write-kubeconfig", program)
	}
	return authorization, nil
}

// proxyTLS trusts the system CAs and the CA file that the sign-in of the
// kubeconfig uses: the same CA signs sso.<host> and api.<host>.
func proxyTLS(cfg *rest.Config) (*tls.Config, error) {
	caFile := ""
	if cfg.ExecProvider != nil {
		args := cfg.ExecProvider.Args
		for i := 0; i+1 < len(args); i++ {
			if args[i] == caFileArg {
				caFile = args[i+1]
			}
		}
	}
	if caFile == "" {
		return &tls.Config{}, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificates found in %s", caFile)
	}
	return &tls.Config{RootCAs: pool}, nil
}

// dialVM opens a WebSocket subresource of a VM at the proxy with the token
// of the user.
func dialVM(ctx context.Context, cfg *rest.Config, proxy *url.URL, namespace, name, subresource string, query url.Values, flags string) (*websocket.Conn, error) {
	authorization, err := bearerOf(ctx, cfg)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := proxyTLS(cfg)
	if err != nil {
		return nil, err
	}
	target := proxy.JoinPath("apis/compute.cloudyfolks.io/v1alpha1/namespaces", namespace, "virtualmachines", name, subresource)
	target.Scheme = "wss"
	target.RawQuery = query.Encode()
	timeout := handshakeTimeout
	if subresource == portForwardSubresource {
		timeout = forwardHandshakeTimeout
	}
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, TLSClientConfig: tlsConfig, HandshakeTimeout: timeout}
	if cfg.Proxy != nil {
		dialer.Proxy = cfg.Proxy
	}
	// gorilla does not end the wait for the upgrade answer with ctx: closing
	// the connection does.
	release := func() bool { return true }
	dialer.NetDialContext = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(dialCtx, network, address)
		if err == nil {
			release = context.AfterFunc(ctx, func() { _ = conn.Close() })
		}
		return conn, err
	}
	conn, response, err := dialer.DialContext(ctx, target.String(), http.Header{"Authorization": {authorization}})
	release()
	if ctx.Err() != nil {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, fmt.Errorf("interrupted before the connection opened: %w", ctx.Err())
	}
	if err == nil {
		return conn, nil
	}
	if response == nil {
		var unknown x509.UnknownAuthorityError
		if errors.As(err, &unknown) {
			return nil, fmt.Errorf("%w\nSign in again with the CA of the platform: %s login --server https://sso.<host> --ca-file <file> --write-kubeconfig", err, program)
		}
		return nil, fmt.Errorf("connect to %s: %w\nCheck that this machine reaches port 443 of %s", target.Host, err, target.Host)
	}
	defer response.Body.Close()
	return nil, refusal(response, namespace, name, subresource, flags)
}

// refusal explains why the proxy did not open the subresource.
func refusal(response *http.Response, namespace, name, subresource, flags string) error {
	var body struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(response.Body, 1<<16)).Decode(&body)
	detail := body.Message
	if detail == "" {
		detail = body.Error
	}
	hint := ""
	switch response.StatusCode {
	case http.StatusUnauthorized:
		hint = fmt.Sprintf("Sign in again with %s login --server https://sso.<host>", program)
	case http.StatusForbidden:
		hint = fmt.Sprintf("You need get on virtualmachines/%s in the namespace %s: ask for the role editor or owner of the project", subresource, namespace)
	case http.StatusNotFound:
		hint = fmt.Sprintf("See the virtual machines with kubectl get virtualmachines.compute.cloudyfolks.io -n %s%s", namespace, flags)
	}
	what := "console of"
	if subresource == portForwardSubresource {
		what = "port forward to"
	}
	return fmt.Errorf("%s %s/%s refused: %d %s\n%s", what, namespace, name, response.StatusCode, detail, hint)
}
