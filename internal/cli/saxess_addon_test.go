package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/saxess"
)

// writeSAxessPKI writes the files that the add-on mounts and those of
// bedrock-authn, both signed by one CA.
func writeSAxessPKI(t *testing.T) (serverDir, coreDir string) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	caKey := newKey()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(dnsName string, usage x509.ExtKeyUsage) string {
		key := newKey()
		template := &x509.Certificate{
			SerialNumber: big.NewInt(2), DNSNames: []string{dnsName},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage},
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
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
			"ca.crt":  {Type: "CERTIFICATE", Bytes: caDER},
		} {
			if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	return issue("saxess.saxess.svc", x509.ExtKeyUsageServerAuth),
		issue("factor-client.bedrock-authn.bedrock-system.svc", x509.ExtKeyUsageClientAuth)
}

func TestSAxessAddonServesAndIsAdministered(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c := fake.NewClientBuilder().Build()
	serverDir, coreDir := writeSAxessPKI(t)
	listeners := map[string]net.Listener{}
	for _, name := range []string{"factor", "mobile", "health"} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners[name] = listener
	}
	deps := SAxessDeps{
		Client: func() (client.Client, error) { return c, nil },
		Listen: func(_, address string) (net.Listener, error) { return listeners[address], nil },
	}
	var stderr bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- RunSAxessServe(ctx, []string{
			"--factor-listen", "factor", "--mobile-listen", "mobile", "--health-listen", "health",
			"--tls-cert", filepath.Join(serverDir, "tls.crt"), "--tls-key", filepath.Join(serverDir, "tls.key"),
			"--client-ca", filepath.Join(serverDir, "ca.crt"), "--public-url", "https://saxess.example.com",
		}, deps, io.Discard, &stderr)
	}()

	core := factor.New(iamv1.FactorProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "saxess"},
		Spec:       iamv1.FactorProviderSpec{Service: iamv1.FactorService{Namespace: "saxess", Name: "saxess", Port: 8443}},
	}, coreDir).DialingWith(func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listeners["factor"].Addr().String())
	})
	shown, err := core.Enrol(ctx, "subject-1", factor.EnrolmentRequest{Username: "alice", Email: "alice@example.com"})
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	var secret corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: "saxess", Name: "saxess-state"}, &secret); err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	caPEM, err := os.ReadFile(filepath.Join(serverDir, "ca.crt"))
	if err != nil || !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal(err)
	}
	web := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "saxess.saxess.svc"}}}
	mobile := "https://" + listeners["mobile"].Addr().String()
	status := func(client *http.Client, url string) int {
		t.Helper()
		response, err := client.Post(url, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	if got := status(web, mobile+"/v1/subjects/subject-1"); got != http.StatusNotFound {
		t.Fatalf("factor path on the mobile port: %d", got)
	}
	health := "http://" + listeners["health"].Addr().String()
	for _, path := range []string{"/healthz", "/readyz"} {
		if got := status(http.DefaultClient, health+path); got != http.StatusOK {
			t.Fatalf("%s: %d", path, got)
		}
	}
	limited := 0
	for range startsPerClientPerMinute + 1 {
		limited = status(web, mobile+"/api/employees/get-requests")
	}
	if limited != http.StatusTooManyRequests {
		t.Fatalf("request over the limit of an address: %d", limited)
	}

	// The invite of the QR code, redeemed as the app does without a card proof.
	var invite saxess.EnrollmentInvite
	if err := json.Unmarshal([]byte(shown.Display.QR), &invite); err != nil {
		t.Fatal(err)
	}
	state := saxess.NewSecretStore(c, c, client.ObjectKeyFromObject(&secret))
	backend := saxess.NewBackend(state, func(string, string, string) error { return nil })
	if _, err := backend.RegisterDevice(ctx, saxess.DeviceRegistration{
		InviteToken: invite.Token, InvitePayload: invite.Payload, DeviceID: "42", DeviceType: "ios",
		Fingerprint: "phone", PublicKey: "0xcard", Signature: "signature",
	}); err != nil {
		t.Fatal(err)
	}

	admin := func(want int, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runSAxessAdmin(ctx, args, deps.Client, &stdout, &stderr); code != want {
			t.Fatalf("%v: exit %d, %s", args, code, stderr.String())
		}
		return stdout.String()
	}
	row := func() []string { return strings.Fields(strings.Split(admin(0, "devices"), "\n")[1]) }
	if got := row(); got[0] != "42" || got[1] != "alice" || got[3] != "pending" || got[5] != "0xcard" {
		t.Fatalf("devices: %v", got)
	}
	admin(1, "approve", "42", "--public-key", "0xother")
	admin(1, "approve", "43", "--public-key", "0xcard")
	admin(0, "approve", "42", "--public-key", "0xcard")
	if got, err := core.Subject(ctx, "subject-1"); err != nil || got != factor.StateReady {
		t.Fatalf("subject after the approval: %q, %v", got, err)
	}
	admin(1, "revoke", "43")
	admin(0, "revoke", "42")
	if got := admin(0, "devices"); strings.Contains(got, "0xcard") {
		t.Fatalf("devices after the revocation: %s", got)
	}

	stop()
	if code := <-exit; code != 0 {
		t.Fatalf("serve: exit %d, %s", code, stderr.String())
	}
}

func TestSAxessAddonInvalidArguments(t *testing.T) {
	open := func() (client.Client, error) {
		t.Fatal("opened a client for invalid arguments")
		return nil, nil
	}
	for _, args := range [][]string{
		{"devices", "extra"},
		{"approve"},
		{"approve", "42"},
		{"revoke", "42", "extra"},
		{"invite", "alice"},
	} {
		if code := runSAxessAdmin(context.Background(), args, open, io.Discard, io.Discard); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	deps := SAxessDeps{Client: open}
	for _, args := range [][]string{
		{"extra"},
		{"--public-url", "https://" + strings.Repeat("a", 130)},
	} {
		if code := RunSAxessServe(context.Background(), args, deps, io.Discard, io.Discard); code != 2 {
			t.Errorf("serve %v: exit %d, want 2", args, code)
		}
	}
}

func TestSAxessAddonCommandIsHidden(t *testing.T) {
	if _, ok := Commands()["saxess"]; !ok {
		t.Fatal("Commands() must hold saxess")
	}
	var usage bytes.Buffer
	printUsage(&usage)
	if strings.Contains(usage.String(), "saxess") {
		t.Fatalf("usage names the add-on: %s", usage.String())
	}
}
