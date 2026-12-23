package plugin

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/cliauth"
	"golang.org/x/oauth2"
	clientauthenticationv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

type LoginDeps struct {
	Home string
	HTTP func(caFile string, ca []byte) (*http.Client, error)
	Open func(url string) error
	Now  func() time.Time
	// Kubeconfig is --kubeconfig and KubeconfigEnv is $KUBECONFIG: they
	// name the file to write, as in kubectl.
	Kubeconfig    string
	KubeconfigEnv string
	// ExecInfo is $KUBERNETES_EXEC_INFO, which kubectl sets when it asks
	// for a token.
	ExecInfo string
}

func (d LoginDeps) kubeconfigPath() string {
	if d.Kubeconfig != "" {
		return d.Kubeconfig
	}
	for _, path := range filepath.SplitList(d.KubeconfigEnv) {
		if path != "" {
			return path
		}
	}
	return filepath.Join(d.Home, ".kube", "config")
}

func login(ctx context.Context, conn Connection, args []string, stdout, stderr io.Writer) int {
	if conn.Context != "" || conn.Namespace != "" {
		fmt.Fprintln(stderr, "login takes no --context and no -n: it writes the context \"bedrock\"")
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	deps := LoginDeps{Home: home, HTTP: httpClientWithCA, Open: openURL, Now: time.Now, Kubeconfig: conn.Kubeconfig, KubeconfigEnv: os.Getenv("KUBECONFIG"), ExecInfo: os.Getenv("KUBERNETES_EXEC_INFO")}
	return RunLogin(ctx, args, deps, stdout, stderr)
}

type flowFunc func(ctx context.Context, c *http.Client, issuer, clientID string) (cliauth.Tokens, error)

func deviceFlow(stderr io.Writer) flowFunc {
	return func(ctx context.Context, c *http.Client, issuer, clientID string) (cliauth.Tokens, error) {
		return cliauth.DeviceLogin(ctx, c, issuer, clientID, func(uri, code string) {
			fmt.Fprintf(stderr, "open %s\n", uri)
			fmt.Fprintf(stderr, "code %s\n", code)
		})
	}
}

func loopbackFlow(deps LoginDeps) flowFunc {
	return func(ctx context.Context, c *http.Client, issuer, clientID string) (cliauth.Tokens, error) {
		return cliauth.LoopbackLogin(ctx, c, issuer, clientID, deps.Open)
	}
}

var errSignInExpired = errors.New("the sign-in expired and kubectl has no terminal to sign in again")

// clusterCAOf returns the CA of the kubeconfig that asks for a token.
func clusterCAOf(execInfo string) []byte {
	var info clientauthenticationv1.ExecCredential
	if err := json.Unmarshal([]byte(execInfo), &info); err != nil || info.Spec.Cluster == nil {
		return nil
	}
	return info.Spec.Cluster.CertificateAuthorityData
}

// saveClusterCA writes the CA to a file for --ca-file: a login by hand gets
// none from kubectl.
func saveClusterCA(home, issuer string, ca []byte) (string, error) {
	path := strings.TrimSuffix(cliauth.CachePath(home, issuer), ".json") + ".ca.crt"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	return path, atomicWriteFile(path, ca)
}

// interactive is false when kubectl says that nobody can answer a sign-in.
func interactive(execInfo string) bool {
	var info clientauthenticationv1.ExecCredential
	if err := json.Unmarshal([]byte(execInfo), &info); err != nil {
		return true
	}
	return info.Spec.Interactive
}

// renewTimeout bounds the wait for the cache lock and the refresh under it.
const renewTimeout = time.Minute

var errSignInNeeded = errors.New("sign-in needed")

func lockTokens(ctx context.Context, path string, stderr io.Writer) (func(), error) {
	return cliauth.LockCache(ctx, path, func() {
		fmt.Fprintln(stderr, "waiting for another command that renews the token")
	})
}

// refreshCached holds the lock from the read of the cache to its write. It
// returns errSignInNeeded when only a new sign-in gives a token. With
// execCredential that is only so without a usable refresh token: a server that
// fails for a moment must not start a sign-in under kubectl.
func refreshCached(ctx context.Context, c *http.Client, deps LoginDeps, issuer, clientID string, execCredential bool, stderr io.Writer) (cliauth.Tokens, error) {
	ctx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	path := cliauth.CachePath(deps.Home, issuer)
	unlock, err := lockTokens(ctx, path, stderr)
	if err != nil {
		return cliauth.Tokens{}, err
	}
	defer unlock()
	cached, err := cliauth.ReadCache(path)
	if err == nil && cliauth.Fresh(cached, deps.Now()) {
		return cached, nil
	}
	if err != nil || cached.RefreshToken == "" {
		return cliauth.Tokens{}, errSignInNeeded
	}
	refreshed, err := cliauth.Refresh(ctx, c, issuer, clientID, cached.RefreshToken)
	var refused *oauth2.RetrieveError
	if err != nil && (!execCredential || errors.As(err, &refused) && refused.ErrorCode == "invalid_grant") {
		return cliauth.Tokens{}, errSignInNeeded
	}
	if err != nil {
		return cliauth.Tokens{}, fmt.Errorf("renew the token: %w", err)
	}
	return refreshed, cliauth.WriteCache(path, refreshed)
}

// renewTokens returns a fresh cached token without the lock. The sign-in flow
// waits for a person, so it runs without the lock too. A nil flow fails instead.
func renewTokens(ctx context.Context, c *http.Client, deps LoginDeps, issuer, clientID string, flow flowFunc, execCredential bool, stderr io.Writer) (cliauth.Tokens, error) {
	path := cliauth.CachePath(deps.Home, issuer)
	if cached, err := cliauth.ReadCache(path); err == nil && cliauth.Fresh(cached, deps.Now()) {
		return cached, nil
	}
	tokens, err := refreshCached(ctx, c, deps, issuer, clientID, execCredential, stderr)
	if !errors.Is(err, errSignInNeeded) {
		return tokens, err
	}
	if flow == nil {
		return cliauth.Tokens{}, errSignInExpired
	}
	tokens, err = flow(ctx, c, issuer, clientID)
	if err != nil {
		return cliauth.Tokens{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, renewTimeout)
	defer cancel()
	unlock, err := lockTokens(ctx, path, stderr)
	if err != nil {
		return cliauth.Tokens{}, err
	}
	defer unlock()
	return tokens, cliauth.WriteCache(path, tokens)
}

type optionalPath struct {
	set   bool
	off   bool // =false: write no kubeconfig, not even that of --kubeconfig
	value string
}

func (p *optionalPath) String() string { return p.value }

func (p *optionalPath) Set(value string) error {
	p.off = value == "false"
	switch value {
	case "false":
		p.set = false
		p.value = ""
	case "true":
		p.set = true
		p.value = ""
	default:
		p.set = true
		p.value = value
	}
	return nil
}

func (p *optionalPath) IsBoolFlag() bool { return true }

func absolutePath(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	return filepath.Abs(path)
}

func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".kubeconfig-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		os.Remove(tempPath)
		return err
	}
	if err := temp.Close(); err != nil {
		os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, path); err != nil {
		os.Remove(tempPath)
		return err
	}
	return nil
}

func resolveSymlink(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, nil
		}
		return "", err
	}
	return resolved, nil
}

func writeKubeconfigFile(ctx context.Context, c *http.Client, issuer, caFile, path string) error {
	server, ca, err := cliauth.ClusterInfo(ctx, c, issuer)
	if err != nil {
		return err
	}
	absCAFile, err := absolutePath(caFile)
	if err != nil {
		return err
	}
	fresh, err := cliauth.Kubeconfig(server, ca, issuer, absCAFile)
	if err != nil {
		return err
	}
	addition, err := clientcmd.Load(fresh)
	if err != nil {
		return err
	}
	target, err := resolveSymlink(path)
	if err != nil {
		return err
	}
	existing, err := clientcmd.LoadFromFile(target)
	if os.IsNotExist(err) {
		existing = clientcmdapi.NewConfig()
	} else if err != nil {
		return err
	}
	for name, cluster := range addition.Clusters {
		existing.Clusters[name] = cluster
	}
	for name, authInfo := range addition.AuthInfos {
		existing.AuthInfos[name] = authInfo
	}
	for name, loginContext := range addition.Contexts {
		existing.Contexts[name] = loginContext
	}
	existing.CurrentContext = addition.CurrentContext
	merged, err := clientcmd.Write(*existing)
	if err != nil {
		return err
	}
	return atomicWriteFile(target, merged)
}

func RunLogin(ctx context.Context, args []string, deps LoginDeps, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("login", flag.ContinueOnError)
	flags.SetOutput(stderr)
	server := flags.String("server", "", "issuer URL, e.g. https://sso.example.com")
	clientID := flags.String("client-id", "bedrock-cli", "OAuth client ID")
	browser := flags.Bool("browser", false, "use the loopback authorization code flow instead of the device flow")
	caFile := flags.String("ca-file", "", "additional CA certificate for the authn server")
	var writeKubeconfig optionalPath
	flags.Var(&writeKubeconfig, "write-kubeconfig", "write a kubeconfig for the cluster, optionally =<path> (default: --kubeconfig, $KUBECONFIG or ~/.kube/config; =false to skip)")
	execCredential := flags.Bool("exec-credential", false, "print an ExecCredential instead of logging in interactively")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "unexpected argument %q; to name the kubeconfig path, use --write-kubeconfig=<path>\n", flags.Arg(0))
		return 2
	}
	if *server == "" {
		fmt.Fprintln(stderr, "--server is required")
		return 2
	}
	var clusterCA []byte
	if *execCredential {
		clusterCA = clusterCAOf(deps.ExecInfo)
	}
	client, err := deps.HTTP(*caFile, clusterCA)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	flow := deviceFlow(stderr)
	if *browser {
		flow = loopbackFlow(deps)
	}
	// Waiting for an approval that nobody sees blocks kubectl for the whole
	// life of the device code.
	if *execCredential && !interactive(deps.ExecInfo) {
		flow = nil
	}
	tokens, err := renewTokens(ctx, client, deps, *server, *clientID, flow, *execCredential, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, errSignInExpired) {
			path := *caFile
			if path == "" && len(clusterCA) > 0 {
				if path, err = saveClusterCA(deps.Home, *server, clusterCA); err != nil {
					fmt.Fprintln(stderr, err)
				}
			}
			ca := ""
			if path != "" {
				ca = " --ca-file " + shellWord(path)
			}
			fmt.Fprintf(stderr, "Run %s login --server %s%s\n", program, shellWord(*server), ca)
		}
		return 1
	}
	switch {
	case *execCredential:
		credential, err := cliauth.ExecCredential(tokens)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(credential))
	case writeKubeconfig.set || (deps.Kubeconfig != "" && !writeKubeconfig.off):
		path := writeKubeconfig.value
		if path == "" {
			path = deps.kubeconfigPath()
		}
		if err := writeKubeconfigFile(ctx, client, *server, *caFile, path); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote kubeconfig to %s\n", path)
	default:
		fmt.Fprintf(stdout, "logged in as %s\n", subjectOf(tokens.IDToken))
	}
	return 0
}

func subjectOf(idToken string) string {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Subject string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.Subject
}

func httpClientWithCA(caFile string, ca []byte) (*http.Client, error) {
	config, err := trust(caFile, ca)
	if err != nil {
		return nil, err
	}
	if config.RootCAs == nil {
		return http.DefaultClient, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	return &http.Client{Transport: transport}, nil
}

// trust adds the CA of the file and the CA ca to the system CAs.
func trust(caFile string, ca []byte) (*tls.Config, error) {
	if caFile == "" && len(ca) == 0 {
		return &tls.Config{}, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if len(ca) > 0 && !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("no certificates found in the CA of the kubeconfig")
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in %s", caFile)
		}
	}
	return &tls.Config{RootCAs: pool}, nil
}

// openURL hands a URL to the handler of the desktop.
func openURL(url string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
