// Package factortest serves the factor API of a fake add-on over mutual TLS.
package factortest

import (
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
	"log"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	serverName = "addon.addons.svc"
	clientName = "factor-client.bedrock-authn.bedrock-system.svc"
)

// Challenge is a challenge that the add-on was asked to confirm.
type Challenge struct {
	ID      string
	Request factor.ChallengeRequest
	State   string
}

// Addon is a fake add-on. Its challenges are pending until Decide.
type Addon struct {
	// CertDir holds the files of the client certificate of bedrock-authn.
	CertDir string

	t          *testing.T
	address    string
	mu         sync.Mutex
	challenges []Challenge
	calls      int
	expiresAt  *metav1.Time
	override   http.HandlerFunc
	subjects   map[string]string
	enrolments []factor.EnrolmentRequest
}

// Provider is a FactorProvider of the add-on that offers sign-in to the groups.
func Provider(name string, groups ...string) *iamv1.FactorProvider {
	return &iamv1.FactorProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: release.SystemNamespace},
		Spec: iamv1.FactorProviderSpec{
			DisplayName: "Phone " + name,
			Service:     iamv1.FactorService{Namespace: "addons", Name: "addon", Port: 8443},
			Uses:        []string{iamv1.FactorUseSignIn},
			Groups:      groups,
		},
	}
}

func Start(t *testing.T) *Addon {
	t.Helper()
	ca, caKey := authority(t)
	a := &Addon{CertDir: t.TempDir(), t: t, subjects: map[string]string{}}
	clientCert, clientKey := issue(t, ca, caKey, clientName, x509.ExtKeyUsageClientAuth)
	for name, data := range map[string][]byte{
		"tls.crt": clientCert, "tls.key": clientKey,
		"ca.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}),
	} {
		if err := os.WriteFile(filepath.Join(a.CertDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pair, err := tls.X509KeyPair(issue(t, ca, caKey, serverName, x509.ExtKeyUsageServerAuth))
	if err != nil {
		t.Fatal(err)
	}
	clients := x509.NewCertPool()
	clients.AddCert(ca)
	server := httptest.NewUnstartedServer(a)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, MinVersion: tls.VersionTLS13}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	a.address = server.Listener.Addr().String()
	return a
}

// Dial reaches the add-on in place of the name of its Service.
func (a *Addon) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	if address != serverName+":8443" {
		a.t.Errorf("dialled %s", address)
	}
	return (&net.Dialer{}).DialContext(ctx, network, a.address)
}

func (a *Addon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.calls++
	override := a.override
	a.mu.Unlock()
	if override != nil {
		override(w, r)
		return
	}
	a.Serve(w, r)
}

// Serve answers as the add-on does without an override.
func (a *Addon) Serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rest, found := strings.CutPrefix(r.URL.Path, "/v1/subjects/"); found {
		a.serveSubject(w, r, rest)
		return
	}
	id := filepath.Base(r.URL.Path)
	switch r.Method {
	case http.MethodPut:
		var request factor.ChallengeRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		a.challenges = append(a.challenges, Challenge{ID: id, Request: request, State: factor.StatePending})
		expiresAt := request.ExpiresAt
		if a.expiresAt != nil {
			expiresAt = *a.expiresAt
		}
		_ = json.NewEncoder(w).Encode(factor.PendingChallenge{State: factor.StatePending, ExpiresAt: expiresAt})
	case http.MethodGet:
		for _, challenge := range a.challenges {
			if challenge.ID == id {
				_ = json.NewEncoder(w).Encode(factor.Status{Subject: challenge.Request.Subject, State: challenge.State})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *Addon) serveSubject(w http.ResponseWriter, r *http.Request, rest string) {
	subject, action, _ := strings.Cut(rest, "/")
	switch {
	case r.Method == http.MethodPost && action == "enrolments":
		var request factor.EnrolmentRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		a.enrolments = append(a.enrolments, request)
		if a.subjects[subject] == "" {
			a.subjects[subject] = factor.StatePending
		}
		_ = json.NewEncoder(w).Encode(factor.Enrolment{
			ExpiresAt: metav1.NewTime(time.Now().Add(10 * time.Minute)),
			Display:   factor.Display{Text: "Scan the code", Values: []factor.DisplayValue{{Label: "Token", Value: "abc"}}, QR: "addon:abc"},
		})
	case r.Method == http.MethodGet && action == "" && a.subjects[subject] != "":
		_ = json.NewEncoder(w).Encode(factor.Status{Subject: subject, State: a.subjects[subject]})
	case r.Method == http.MethodDelete && action == "":
		delete(a.subjects, subject)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Approve makes every enrolled subject ready.
func (a *Addon) Approve() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for subject := range a.subjects {
		a.subjects[subject] = factor.StateReady
	}
}

// Subjects returns the state of every subject that the add-on knows.
func (a *Addon) Subjects() map[string]string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return maps.Clone(a.subjects)
}

// Enrolments returns every enrolment that the add-on was asked to start.
func (a *Addon) Enrolments() []factor.EnrolmentRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]factor.EnrolmentRequest(nil), a.enrolments...)
}

// Answer replaces what the add-on does with a request. Nil restores it.
func (a *Addon) Answer(handler http.HandlerFunc) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.override = handler
}

// ExpireAt makes the add-on keep new challenges until then only.
func (a *Addon) ExpireAt(at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	expiresAt := metav1.NewTime(at)
	a.expiresAt = &expiresAt
}

// Decide gives every challenge the state.
func (a *Addon) Decide(state string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.challenges {
		a.challenges[i].State = state
	}
}

func (a *Addon) Challenges() []Challenge {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Challenge(nil), a.challenges...)
}

// Calls counts every request that reached the add-on.
func (a *Addon) Calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func template(serial int64) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
}

func authority(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	cert := template(1)
	cert.Subject = pkix.Name{CommonName: "test ca"}
	cert.IsCA, cert.BasicConstraintsValid, cert.KeyUsage = true, true, x509.KeyUsageCertSign
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return parsed, key
}

func issue(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dnsName string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	cert := template(2)
	cert.DNSNames = []string{dnsName}
	cert.KeyUsage, cert.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{usage}
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, cert, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}
