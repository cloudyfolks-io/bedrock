package saxesstest_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/keys"
	"github.com/cloudyfolks-io/bedrock/internal/authn/server"
	"github.com/cloudyfolks-io/bedrock/internal/cli"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/saxess/saxesstest"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

// With this variable the test binary is the bedrock command, so the add-on runs
// as a process of its own.
const bedrockProcess = "SAXESSTEST_BEDROCK"

func TestMain(m *testing.M) {
	if os.Getenv(bedrockProcess) != "" {
		os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
	}
	testenv.Main(m)
}

const (
	host          = "example.test"
	consoleSecret = "console-client-secret"
	addonDNS      = "saxess.saxess.svc"
	coreDNS       = "factor-client.bedrock-authn.bedrock-system.svc"
)

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func newAuthority(t *testing.T) authority {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return authority{cert: cert, key: key, pool: pool}
}

// issue writes tls.crt, tls.key and ca.crt, as a mounted certificate Secret.
func (a authority) issue(t *testing.T, dnsName string, usage x509.ExtKeyUsage) string {
	t.Helper()
	key := newKey(t)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{dnsName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, block := range map[string]*pem.Block{
		"tls.crt": {Type: "CERTIFICATE", Bytes: der},
		"tls.key": {Type: "EC PRIVATE KEY", Bytes: keyDER},
		"ca.crt":  {Type: "CERTIFICATE", Bytes: a.cert.Raw},
	} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func writeKubeconfig(t *testing.T, cfg *rest.Config) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	config := clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"test": {Server: cfg.Host, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"test": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData, Token: cfg.BearerToken}},
		Contexts:       map[string]*clientcmdapi.Context{"test": {Cluster: "test", AuthInfo: "test"}},
		CurrentContext: "test",
	}
	if err := clientcmd.WriteToFile(config, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// addon is "bedrock saxess serve" as a process. Off, it has no address.
type addon struct {
	env  []string
	args []string

	process        *exec.Cmd
	stderr         bytes.Buffer
	factor, mobile atomic.Pointer[string]
}

func (a *addon) command(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], append([]string{"saxess"}, args...)...)
	cmd.Env = a.env
	return cmd
}

func (a *addon) start(t *testing.T) {
	t.Helper()
	a.stderr.Reset()
	process := a.command(a.args...)
	process.Stderr = &a.stderr
	stdout, err := process.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	a.process = process
	lines := bufio.NewScanner(stdout)
	var addresses []string
	for len(addresses) < 3 && lines.Scan() {
		address, serving := strings.CutPrefix(lines.Text(), "saxess serving on ")
		if serving {
			addresses = append(addresses, address)
		}
	}
	if len(addresses) != 3 {
		a.stop()
		t.Fatalf("bedrock saxess serve: %s", a.stderr.String())
	}
	a.factor.Store(&addresses[0])
	a.mobile.Store(&addresses[1])
}

func (a *addon) stop() {
	a.factor.Store(nil)
	a.mobile.Store(nil)
	if a.process == nil {
		return
	}
	_ = a.process.Process.Signal(syscall.SIGTERM)
	_ = a.process.Wait()
	a.process = nil
}

func dial(ctx context.Context, address *string) (net.Conn, error) {
	if address == nil {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", *address)
}

func seed(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	for _, object := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "saxess"}},
		&platformv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
			Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-platform-ca", Namespace: release.SystemNamespace},
			Data:       map[string]string{"ca.crt": "-----BEGIN CERTIFICATE-----\nMIIBtest\n-----END CERTIFICATE-----\n"},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-console-client", Namespace: release.SystemNamespace},
			Data:       map[string][]byte{"clientSecret": []byte(consoleSecret)},
		},
		&iamv1.OAuthClient{
			ObjectMeta: metav1.ObjectMeta{Name: "bedrock-console", Namespace: release.SystemNamespace},
			Spec: iamv1.OAuthClientSpec{
				ClientID: "bedrock-console", SecretRef: "bedrock-console-client",
				RedirectURIs: []string{"https://console." + host + "/oauth/callback"},
				GrantTypes:   []string{iamv1.GrantAuthorizationCode},
			},
		},
	} {
		if err := c.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	if err := settings.Seed(ctx, c); err != nil {
		t.Fatal(err)
	}
	var setting platformv1.Setting
	if err := c.Get(ctx, client.ObjectKey{Name: "platform.host"}, &setting); err != nil {
		t.Fatal(err)
	}
	setting.Spec.Value = host
	if err := c.Update(ctx, &setting); err != nil {
		t.Fatal(err)
	}
	key, err := keys.Generate(rand.Reader, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := keys.Save(ctx, c, key); err != nil {
		t.Fatal(err)
	}
}

// The flow of the end-to-end suite against the add-on process and the sign-in
// server. What Traefik, the NetworkPolicy and the ServiceAccount do is left to
// that suite.
func TestSAxessAddonFlow(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cfg := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()[:1]})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	seed(t, c)
	docs, err := os.ReadFile("../../../docs/authn.md")
	if err != nil {
		t.Fatal(err)
	}

	ca := newAuthority(t)
	serverDir := ca.issue(t, addonDNS, x509.ExtKeyUsageServerAuth)
	process := &addon{
		env: append(os.Environ(), bedrockProcess+"=1", "KUBECONFIG="+writeKubeconfig(t, cfg)),
		args: []string{
			"serve", "--factor-listen", "127.0.0.1:0", "--mobile-listen", "127.0.0.1:0", "--health-listen", "127.0.0.1:0",
			"--tls-cert", filepath.Join(serverDir, "tls.crt"), "--tls-key", filepath.Join(serverDir, "tls.key"),
			"--client-ca", filepath.Join(serverDir, "ca.crt"), "--public-url", "https://saxess." + host,
		},
	}
	t.Cleanup(process.stop)

	var ahead atomic.Int64
	now := func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	handler, err := server.New(context.Background(), server.Config{
		RestConfig: cfg, Random: rand.Reader, Clock: now,
		FactorCertDir: ca.issue(t, coreDNS, x509.ExtKeyUsageClientAuth),
		FactorDial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, process.factor.Load())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	signIn := httptest.NewTLSServer(handler)
	t.Cleanup(signIn.Close)
	signInCA := x509.NewCertPool()
	signInCA.AddCert(signIn.Certificate())
	signInAddress := signIn.Listener.Addr().String()

	transport := &http.Transport{
		// The two names of the flow, each on its listener.
		DialTLSContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			target, config := &signInAddress, &tls.Config{ServerName: "example.com", RootCAs: signInCA}
			if strings.HasPrefix(address, "saxess.") {
				target, config = process.mobile.Load(), &tls.Config{ServerName: addonDNS, RootCAs: ca.pool}
			}
			raw, err := dial(ctx, target)
			if err != nil {
				return nil, err
			}
			return tls.Client(raw, config), nil
		},
		DisableKeepAlives: true,
	}

	saxesstest.Run(t, saxesstest.Installation{
		Host: host, Transport: transport, Kube: c, ConsoleSecret: consoleSecret, Docs: docs,
		Admin: func(args ...string) (string, error) {
			out, err := process.command(args...).CombinedOutput()
			return string(out), err
		},
		Toggle: func(t *testing.T, on bool) {
			if on {
				process.start(t)
			} else {
				process.stop()
			}
		},
		Now: now,
		Expire: func(_ *testing.T, deadline time.Time) {
			ahead.Add(int64(deadline.Sub(now()) + time.Second))
		},
	})
}
