package factor

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

const (
	serverName  = "sax.addons.svc"
	clientName  = "factor-client.bedrock-authn.bedrock-system.svc"
	challengeID = "5f0c9a7e1b2d4c3a8e6f5a4b3c2d1e0f5f0c9a7e1b2d4c3a8e6f5a4b3c2d1e0f"
	subjectUID  = "9d3b6c1e-2f4a-4b7d-9c8e-1a2b3c4d5e6f"
	matchCode   = "4271"
)

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func template(serial int64) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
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
	return authority{cert: parsed, key: key}
}

func (a authority) pem() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})
}

func (a authority) issue(t *testing.T, serial int64, dnsName string, usage x509.ExtKeyUsage) (certPEM, keyPEM []byte) {
	t.Helper()
	cert := template(serial)
	cert.DNSNames = []string{dnsName}
	cert.KeyUsage, cert.ExtKeyUsage = x509.KeyUsageDigitalSignature, []x509.ExtKeyUsage{usage}
	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, cert, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func write(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeClientFiles(t *testing.T, dir string, ca authority, serial int64) {
	t.Helper()
	cert, key := ca.issue(t, serial, clientName, x509.ExtKeyUsageClientAuth)
	write(t, dir, "tls.crt", cert)
	write(t, dir, "tls.key", key)
	write(t, dir, "ca.crt", ca.pem())
}

type setup struct {
	ca      authority
	dir     string
	name    string
	version uint16
	issuer  *authority
	clients *x509.CertPool
}

// start serves handler as an add-on does and returns a client of it.
func start(t *testing.T, handler http.HandlerFunc, change ...func(*setup)) (*Client, *setup) {
	t.Helper()
	s := &setup{ca: newAuthority(t), dir: t.TempDir(), name: serverName, version: tls.VersionTLS13}
	writeClientFiles(t, s.dir, s.ca, 100)
	for _, apply := range change {
		apply(s)
	}
	issuer := s.ca
	if s.issuer != nil {
		issuer = *s.issuer
	}
	certPEM, keyPEM := issuer.issue(t, 2, s.name, x509.ExtKeyUsageServerAuth)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	clients := s.clients
	if clients == nil {
		clients = x509.NewCertPool()
		clients.AddCert(s.ca.cert)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clients, MinVersion: tls.VersionTLS12, MaxVersion: s.version}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	client := New(iamv1.FactorProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "sax"},
		Spec:       iamv1.FactorProviderSpec{Service: iamv1.FactorService{Namespace: "addons", Name: "sax", Port: 8443}},
	}, s.dir)
	client.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != serverName+":8443" {
			t.Errorf("dialled %s", address)
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	return client, s
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// raw answers with bytes that no HTTP server of Go would send.
func raw(response string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, response)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	return &out
}

const approved = `{"subject":"` + subjectUID + `","state":"approved","added":"later"}`

func poll(client *Client) (string, error) {
	return client.Challenge(context.Background(), challengeID, subjectUID)
}

func TestOperationsSendTheMessagesOfTheInterface(t *testing.T) {
	logged := captureLog(t)
	expiresAt := metav1.NewTime(time.Date(2026, 12, 23, 10, 2, 0, 0, time.UTC))
	var seen []string
	client, _ := start(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
		if !r.Close {
			t.Error("the connection stays open after the request")
		}
		if r.TLS.Version != tls.VersionTLS13 || r.TLS.ServerName != serverName || !slices.Equal(r.TLS.PeerCertificates[0].DNSNames, []string{clientName}) {
			t.Errorf("tls version %x, server name %q, client %v", r.TLS.Version, r.TLS.ServerName, r.TLS.PeerCertificates[0].DNSNames)
		}
		switch {
		case r.Method == http.MethodPut:
			answer(http.StatusOK, `{"state":"pending","expiresAt":"2026-12-23T10:02:00Z"}`)(w, r)
		case r.Method == http.MethodPost:
			answer(http.StatusOK, `{"expiresAt":"2026-12-23T10:02:00Z","display":{"text":"Scan it","values":[{"label":"Code","value":"abc"}],"qr":"token"}}`)(w, r)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasPrefix(r.URL.Path, "/v1/challenges/"):
			answer(http.StatusOK, approved)(w, r)
		default:
			answer(http.StatusOK, `{"subject":"`+subjectUID+`","state":"ready"}`)(w, r)
		}
	})
	ctx := context.Background()

	got, err := client.StartChallenge(ctx, challengeID, ChallengeRequest{Subject: subjectUID, Use: iamv1.FactorUseSignIn, Code: matchCode, ExpiresAt: expiresAt})
	if err != nil || !got.Equal(&expiresAt) {
		t.Fatalf("start: %v, %v", got, err)
	}
	if state, err := poll(client); err != nil || state != StateApproved {
		t.Fatalf("poll: %q, %v", state, err)
	}
	enrolment, err := client.Enrol(ctx, subjectUID, EnrolmentRequest{Username: "alice", Email: "alice@example.com"})
	if err != nil || !enrolment.ExpiresAt.Equal(&expiresAt) || enrolment.Display.Text != "Scan it" || enrolment.Display.QR != "token" || !slices.Equal(enrolment.Display.Values, []DisplayValue{{Label: "Code", Value: "abc"}}) {
		t.Fatalf("enrol: %+v, %v", enrolment, err)
	}
	if state, err := client.Subject(ctx, subjectUID); err != nil || state != StateReady {
		t.Fatalf("subject: %q, %v", state, err)
	}
	if err := client.Delete(ctx, subjectUID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	want := []string{
		`PUT /v1/challenges/` + challengeID + ` {"subject":"` + subjectUID + `","use":"sign-in","code":"4271","expiresAt":"2026-12-23T10:02:00Z"}`,
		`GET /v1/challenges/` + challengeID,
		`POST /v1/subjects/` + subjectUID + `/enrolments {"username":"alice","email":"alice@example.com"}`,
		`GET /v1/subjects/` + subjectUID,
		`DELETE /v1/subjects/` + subjectUID,
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("requests:\n%s", strings.Join(seen, "\n"))
	}
	if logged.Len() != 0 {
		t.Fatalf("a working add-on is logged: %s", logged)
	}
}

func TestEveryFailureIsUnavailableAndLoggedOnceWithoutSecrets(t *testing.T) {
	other := newAuthority(t)
	redirected := false
	cases := []struct {
		name    string
		handler http.HandlerFunc
		change  func(*setup)
		client  func(*Client)
		reason  string
	}{
		{name: "wrong ca", change: func(s *setup) { s.issuer = &other }, reason: "certificate signed by unknown authority"},
		{name: "wrong server name", change: func(s *setup) { s.name = "other.addons.svc" }},
		{name: "tls 1.2", change: func(s *setup) { s.version = tls.VersionTLS12 }},
		{name: "client certificate refused", change: func(s *setup) { s.clients = x509.NewCertPool() }, reason: "remote error: tls:"},
		{name: "no client certificate", change: func(s *setup) { _ = os.Remove(filepath.Join(s.dir, "tls.crt")) }},
		{name: "no ca", change: func(s *setup) { _ = os.Remove(filepath.Join(s.dir, "ca.crt")) }},
		{name: "empty ca", change: func(s *setup) { _ = os.WriteFile(filepath.Join(s.dir, "ca.crt"), nil, 0o600) }},
		{name: "redirect", handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				redirected = true
				answer(http.StatusOK, approved)(w, r)
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}},
		{name: "slow", handler: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, client: func(c *Client) { c.timeout = 200 * time.Millisecond }, reason: "context deadline exceeded"},
		{name: "hung handshake", client: func(c *Client) {
			c.timeout = 200 * time.Millisecond
			c.dial = func(context.Context, string, string) (net.Conn, error) {
				near, far := net.Pipe()
				t.Cleanup(func() { _ = far.Close() })
				return near, nil
			}
		}},
		{name: "too large", handler: answer(http.StatusOK, approved+strings.Repeat(" ", maxResponse))},
		{name: "too large header", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Padding", strings.Repeat("a", 2*maxResponse))
			answer(http.StatusOK, approved)(w, r)
		}},
		{name: "bad status line", handler: raw("HTTP/1.1 " + challengeID + "\r\n\r\n")},
		{name: "bad header line", handler: raw("HTTP/1.1 200 OK\r\nbad /v1/challenges/" + challengeID + "\r\n\r\n")},
		{name: "bad location", handler: raw("HTTP/1.1 307 Temporary Redirect\r\nLocation: :///v1/challenges/" + challengeID + "\r\nContent-Length: 0\r\n\r\n")},
		{name: "bad trailer", handler: raw("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\nbad " + subjectUID + "\r\n\r\n")},
		{name: "bad json", handler: answer(http.StatusOK, `{"subject":`)},
		{name: "unknown state", handler: answer(http.StatusOK, `{"subject":"`+subjectUID+`","state":"ready"}`)},
		{name: "wrong subject", handler: answer(http.StatusOK, `{"subject":"another","state":"approved"}`)},
		{name: "no content", handler: answer(http.StatusNoContent, "")},
		{name: "server error", handler: answer(http.StatusInternalServerError, approved)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			handler := tc.handler
			if handler == nil {
				handler = answer(http.StatusOK, approved)
			}
			var change []func(*setup)
			if tc.change != nil {
				change = append(change, tc.change)
			}
			client, _ := start(t, handler, change...)
			if tc.client != nil {
				tc.client(client)
			}
			state, err := poll(client)
			if !errors.Is(err, ErrUnavailable) || err.Error() != ErrUnavailable.Error() || state != "" {
				t.Fatalf("got %q, %v", state, err)
			}
			requireOneLine(t, logged.String(), "provider=sax")
			if !strings.Contains(logged.String(), tc.reason) {
				t.Fatalf("want the reason %q, got %q", tc.reason, logged)
			}
		})
	}
	if redirected {
		t.Fatal("the redirect was followed")
	}
}

func requireOneLine(t *testing.T, logged, want string) {
	t.Helper()
	if strings.Count(logged, "\n") != 1 || !strings.Contains(logged, want) {
		t.Fatalf("want one line with %q, got %q", want, logged)
	}
	for _, secret := range []string{challengeID, subjectUID, matchCode, "alice", "PRIVATE KEY"} {
		if strings.Contains(logged, secret) {
			t.Fatalf("the log holds %q: %s", secret, logged)
		}
	}
}

func TestAnAnswerOfExactlyTheLimitIsRead(t *testing.T) {
	client, _ := start(t, answer(http.StatusOK, approved+strings.Repeat(" ", maxResponse-len(approved))))
	if state, err := poll(client); err != nil || state != StateApproved {
		t.Fatalf("%q, %v", state, err)
	}
}

func TestTheTimeoutIsFiveSeconds(t *testing.T) {
	if got := New(iamv1.FactorProvider{}, "").timeout; got != 5*time.Second {
		t.Fatal(got)
	}
}

func TestTheFilesAreReadAtEachHandshake(t *testing.T) {
	captureLog(t)
	var serial int64
	client, s := start(t, func(w http.ResponseWriter, r *http.Request) {
		serial = r.TLS.PeerCertificates[0].SerialNumber.Int64()
		answer(http.StatusOK, approved)(w, r)
	})
	if _, err := poll(client); err != nil || serial != 100 {
		t.Fatalf("serial %d, %v", serial, err)
	}
	writeClientFiles(t, s.dir, s.ca, 101)
	if _, err := poll(client); err != nil || serial != 101 {
		t.Fatalf("serial %d after a new certificate, %v", serial, err)
	}
	write(t, s.dir, "ca.crt", newAuthority(t).pem())
	if _, err := poll(client); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("after another CA: %v", err)
	}
}

func TestAnswersThatAreNotUnavailable(t *testing.T) {
	logged := captureLog(t)
	ctx := context.Background()
	enrol := func(c *Client) error {
		_, err := c.Enrol(ctx, subjectUID, EnrolmentRequest{Username: "alice"})
		return err
	}
	startChallenge := func(c *Client) error {
		_, err := c.StartChallenge(ctx, challengeID, ChallengeRequest{Subject: subjectUID, Code: matchCode})
		return err
	}
	cases := []struct {
		name    string
		handler http.HandlerFunc
		call    func(*Client) error
		want    error
	}{
		{"unknown challenge", answer(http.StatusNotFound, ""), func(c *Client) error { _, err := poll(c); return err }, ErrNotFound},
		{"unknown subject", answer(http.StatusNotFound, ""), func(c *Client) error { _, err := c.Subject(ctx, subjectUID); return err }, ErrNotFound},
		{"busy", answer(http.StatusTooManyRequests, ""), startChallenge, ErrBusy},
		{"email required", answer(http.StatusUnprocessableEntity, `{"error":"email_required"}`), enrol, ErrEmailRequired},
		{"email taken", answer(http.StatusUnprocessableEntity, `{"error":"email_taken"}`), enrol, ErrEmailTaken},
	}
	for _, tc := range cases {
		client, _ := start(t, tc.handler)
		if err := tc.call(client); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if logged.Len() != 0 {
		t.Fatalf("logged: %s", logged)
	}
}

func TestBadAnswersOfTheOtherOperationsAreUnavailable(t *testing.T) {
	ctx := context.Background()
	startChallenge := func(c *Client) error {
		_, err := c.StartChallenge(ctx, challengeID, ChallengeRequest{Subject: subjectUID, Code: matchCode})
		return err
	}
	enrol := func(c *Client) error {
		_, err := c.Enrol(ctx, subjectUID, EnrolmentRequest{Username: "alice", Email: "alice@example.com"})
		return err
	}
	subject := func(c *Client) error { _, err := c.Subject(ctx, subjectUID); return err }
	remove := func(c *Client) error { return c.Delete(ctx, subjectUID) }
	enrolment := func(display string) http.HandlerFunc {
		return answer(http.StatusOK, `{"expiresAt":"2026-12-23T10:02:00Z","display":`+display+`}`)
	}
	value := `{"label":"l","value":"v"}`
	cases := []struct {
		name    string
		handler http.HandlerFunc
		call    func(*Client) error
	}{
		{"same id with another body", answer(http.StatusConflict, ""), startChallenge},
		{"unknown subject at start", answer(http.StatusNotFound, `{"error":"unknown_subject"}`), startChallenge},
		{"start not pending", answer(http.StatusOK, `{"state":"approved","expiresAt":"2026-12-23T10:02:00Z"}`), startChallenge},
		{"start without expiry", answer(http.StatusOK, `{"state":"pending"}`), startChallenge},
		{"enrolment without expiry", answer(http.StatusOK, `{"display":{}}`), enrol},
		{"long text", enrolment(`{"text":"` + strings.Repeat("a", 201) + `"}`), enrol},
		{"five values", enrolment(`{"values":[` + strings.Repeat(value+",", 4) + value + `]}`), enrol},
		{"long label", enrolment(`{"values":[{"label":"` + strings.Repeat("a", 33) + `"}]}`), enrol},
		{"long value", enrolment(`{"values":[{"value":"` + strings.Repeat("a", 129) + `"}]}`), enrol},
		{"long qr", enrolment(`{"qr":"` + strings.Repeat("a", 1025) + `"}`), enrol},
		{"unknown enrolment error", answer(http.StatusUnprocessableEntity, `{"error":"other"}`), enrol},
		{"subject unknown state", answer(http.StatusOK, `{"subject":"`+subjectUID+`","state":"approved"}`), subject},
		{"subject of another", answer(http.StatusOK, `{"subject":"another","state":"ready"}`), subject},
		{"delete not done", answer(http.StatusOK, ""), remove},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			client, _ := start(t, tc.handler)
			if err := tc.call(client); !errors.Is(err, ErrUnavailable) {
				t.Fatal(err)
			}
			requireOneLine(t, logged.String(), "provider=sax")
		})
	}
}

func TestADisplayAtItsLimitsIsRead(t *testing.T) {
	long := func(n int) string { return strings.Repeat("é", n) }
	value := `{"label":"` + long(32) + `","value":"` + long(128) + `"}`
	client, _ := start(t, answer(http.StatusOK, `{"expiresAt":"2026-12-23T10:02:00Z","display":{"text":"`+long(200)+`","values":[`+strings.Repeat(value+",", 3)+value+`],"qr":"`+long(1024)+`"}}`))
	if _, err := client.Enrol(context.Background(), subjectUID, EnrolmentRequest{}); err != nil {
		t.Fatal(err)
	}
}
