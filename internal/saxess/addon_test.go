package saxess

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
)

const (
	addonDNSName = "saxess.saxess.svc"
	coreDNSName  = "factor-client.bedrock-authn.bedrock-system.svc"
	cardAddress  = "0x7e5f4552091a69125d5dfcb7b8c2659029395bdf"
)

func signWithCard(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	compact := secpecdsa.SignCompact(secp256k1.PrivKeyFromBytes([]byte{1}), digest[:], false)
	return "0x" + hex.EncodeToString(append(compact[1:], compact[0]-27))
}

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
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
	return testCA{cert: cert, key: key}
}

// issue writes tls.crt, tls.key and ca.crt into a new directory.
func (ca testCA) issue(t *testing.T, dnsName string, usages ...x509.ExtKeyUsage) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2), DNSNames: []string{dnsName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: usages,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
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
		"ca.crt":  {Type: "CERTIFICATE", Bytes: ca.cert.Raw},
	} {
		if err := os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// addon is the add-on with its two listeners and the client of bedrock-authn.
type addon struct {
	t       *testing.T
	backend *Backend
	now     time.Time
	ca      testCA
	core    *factor.Client
	coreDir string
	caFile  string
	address string
	mobile  *httptest.Server
}

func startAddon(t *testing.T) *addon {
	t.Helper()
	a := &addon{t: t, ca: newTestCA(t), now: time.Now().UTC().Truncate(time.Second)}
	c := fake.NewClientBuilder().Build()
	a.backend = NewBackend(NewSecretStore(c, c, client.ObjectKey{Namespace: "saxess", Name: "saxess-state"}).CreateIfMissing(), VerifyCardProof)
	a.backend.now = func() time.Time { return a.now }

	serverDir := a.ca.issue(t, addonDNSName, x509.ExtKeyUsageServerAuth)
	pair, err := tls.LoadX509KeyPair(filepath.Join(serverDir, "tls.crt"), filepath.Join(serverDir, "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.caFile = filepath.Join(serverDir, "ca.crt")
	server := httptest.NewUnstartedServer(NewFactorHandler(a.backend, "https://saxess.example.com"))
	// StartTLS of httptest adds a certificate of its own to a config without one.
	server.TLS = FactorTLSConfig(
		func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &pair, nil },
		a.caFile, coreDNSName,
	)
	server.TLS.Certificates = []tls.Certificate{pair}
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	a.address = server.Listener.Addr().String()

	a.coreDir = a.ca.issue(t, coreDNSName, x509.ExtKeyUsageClientAuth)
	a.core = factor.New(iamv1.FactorProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "saxess"},
		Spec:       iamv1.FactorProviderSpec{Service: iamv1.FactorService{Namespace: "saxess", Name: "saxess", Port: 8443}},
	}, a.coreDir).DialingWith(a.dial)

	a.mobile = httptest.NewServer(NewMobileHandler(a.backend))
	t.Cleanup(a.mobile.Close)
	return a
}

func (a *addon) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, network, a.address)
}

// raw calls the factor API as bedrock-authn does, for what its client hides.
func (a *addon) raw(dir, method, path, body string) (int, error) {
	a.t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(a.ca.cert)
	config := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: addonDNSName, RootCAs: roots}
	if dir != "" {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil {
			a.t.Fatal(err)
		}
		// Sent whatever the server asks for, so that the server judges it.
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
	}
	transport := &http.Transport{TLSClientConfig: config, DialContext: a.dial}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(method, "https://"+addonDNSName+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		return 0, err
	}
	_ = response.Body.Close()
	return response.StatusCode, nil
}

func (a *addon) status(method, path, body string) int {
	a.t.Helper()
	status, err := a.raw(a.coreDir, method, path, body)
	if err != nil {
		a.t.Fatal(err)
	}
	return status
}

func (a *addon) request(use, subject string) factor.ChallengeRequest {
	return factor.ChallengeRequest{Subject: subject, Use: use, Code: "4271", ExpiresAt: metav1.NewTime(a.now.Add(2 * time.Minute))}
}

func challengeID(n int) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(n)))
	return hex.EncodeToString(sum[:])
}

type phone struct {
	a      *addon
	email  string
	token  string
	device string
}

func (a *addon) mobileCall(path, token, body string) (*http.Response, []byte) {
	a.t.Helper()
	request, err := http.NewRequest(http.MethodPost, a.mobile.URL+path, strings.NewReader(body))
	if err != nil {
		a.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		a.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		a.t.Fatal(err)
	}
	return response, data
}

// redeem redeems what the account page shows with the card.
func (a *addon) redeem(fingerprint string, shown factor.Enrolment) (*http.Response, []byte) {
	a.t.Helper()
	values := map[string]string{}
	for _, value := range shown.Display.Values {
		values[value.Label] = value.Value
	}
	body, _ := json.Marshal(map[string]string{
		"invite_token": values["Invite payload"], "public_key": cardAddress, "signed_msg": signWithCard(values["Invite payload"]),
		"device_type": "android", "fingerprint": fingerprint,
	})
	return a.mobileCall("/api/employees/devices/register", values["Invite token"], string(body))
}

func (a *addon) register(email, fingerprint string, shown factor.Enrolment) phone {
	a.t.Helper()
	response, data := a.redeem(fingerprint, shown)
	var registered RegisteredDevice
	if response.StatusCode != http.StatusOK || json.Unmarshal(data, &registered) != nil {
		a.t.Fatalf("register: %d %s", response.StatusCode, data)
	}
	return phone{a: a, email: email, token: response.Header.Get("X-SAxess-Device-Token"), device: strconv.FormatInt(registered.ID, 10)}
}

func (a *addon) enrol(subject, username, email string) factor.Enrolment {
	a.t.Helper()
	shown, err := a.core.Enrol(context.Background(), subject, factor.EnrolmentRequest{Username: username, Email: email})
	if err != nil {
		a.t.Fatal(err)
	}
	return shown
}

// ready enrols the subject with a phone that an administrator approved.
func (a *addon) ready(subject, username string) phone {
	a.t.Helper()
	email := username + "@example.com"
	p := a.register(email, "phone-of-"+subject, a.enrol(subject, username, email))
	if err := a.backend.ApproveDevice(context.Background(), subject, p.device, cardAddress); err != nil {
		a.t.Fatal(err)
	}
	return p
}

func (p phone) requests() (int, []MobileRequest) {
	p.a.t.Helper()
	response, data := p.a.mobileCall("/api/employees/get-requests", p.token, "")
	var requests []MobileRequest
	if response.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, &requests); err != nil {
			p.a.t.Fatal(err)
		}
	}
	return response.StatusCode, requests
}

func (p phone) consent(id, payload string) int {
	p.a.t.Helper()
	body, _ := json.Marshal(map[string]string{"auth_req_id": id, "email": p.email, "device_id": p.device, "signed_msg": signWithCard(payload)})
	response, _ := p.a.mobileCall("/api/auth/send_consent", p.token, string(body))
	return response.StatusCode
}

func (a *addon) challengeState(id, subject, want string) {
	a.t.Helper()
	if got, err := a.core.Challenge(context.Background(), id, subject); err != nil || got != want {
		a.t.Fatalf("challenge state %q, %v, want %q", got, err, want)
	}
}

func (a *addon) subjectState(subject, want string) {
	a.t.Helper()
	got, err := a.core.Subject(context.Background(), subject)
	if want == "" && errors.Is(err, factor.ErrNotFound) {
		return
	}
	if err != nil || got != want {
		a.t.Fatalf("subject state %q, %v, want %q", got, err, want)
	}
}

func TestAddonEnrolApproveAndRevoke(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	a.subjectState("subject-1", "")
	shown := a.enrol("subject-1", "alice", "alice@example.com")
	if !shown.ExpiresAt.Time.Equal(a.now.Add(10*time.Minute)) || shown.Display.Text == "" || shown.Display.QR == "" ||
		shown.Display.Values[0] != (factor.DisplayValue{Label: "Server", Value: "https://saxess.example.com"}) {
		t.Fatalf("enrolment %+v", shown)
	}
	a.subjectState("subject-1", factor.StatePending)
	p := a.register("alice@example.com", "phone", shown)
	a.subjectState("subject-1", factor.StatePending)
	if status, _ := p.requests(); status != http.StatusUnauthorized {
		t.Fatalf("pending device: %d", status)
	}
	if err := a.backend.ApproveDevice(ctx, "subject-1", p.device, cardAddress); err != nil {
		t.Fatal(err)
	}
	a.subjectState("subject-1", factor.StateReady)

	id := challengeID(1)
	request := a.request(iamv1.FactorUseSecondFactor, "subject-1")
	expiresAt, err := a.core.StartChallenge(ctx, id, request)
	if err != nil || !expiresAt.Time.Equal(request.ExpiresAt.Time) {
		t.Fatalf("start: %v, %v", expiresAt, err)
	}
	if again, err := a.core.StartChallenge(ctx, id, request); err != nil || !again.Time.Equal(expiresAt.Time) {
		t.Fatalf("the same request again: %v, %v", again, err)
	}
	for name, change := range map[string]func(*factor.ChallengeRequest){
		"subject": func(r *factor.ChallengeRequest) { r.Subject = "subject-2" },
		"use":     func(r *factor.ChallengeRequest) { r.Use = iamv1.FactorUseSignIn },
		"code":    func(r *factor.ChallengeRequest) { r.Code = "0000" },
		"expiry":  func(r *factor.ChallengeRequest) { r.ExpiresAt = metav1.NewTime(a.now.Add(time.Minute)) },
	} {
		other := request
		change(&other)
		body, _ := json.Marshal(other)
		if status := a.status(http.MethodPut, "/v1/challenges/"+id, string(body)); status != http.StatusConflict {
			t.Errorf("same id with another %s: %d", name, status)
		}
	}
	a.challengeState(id, "subject-1", factor.StatePending)

	status, requests := p.requests()
	if status != http.StatusOK || len(requests) != 1 {
		t.Fatalf("requests: %d %+v", status, requests)
	}
	notification := requests[0].Notify.Notification
	if notification.Title != "Second factor request" || !strings.Contains(notification.Body, "4271") {
		t.Fatalf("notification %+v", notification)
	}
	if requests[0].AuthReqID == id {
		t.Fatal("the phone learns the id of the core")
	}
	if status := p.consent(requests[0].AuthReqID, requests[0].Notify.Data.SignPayload); status != http.StatusOK {
		t.Fatalf("consent: %d", status)
	}
	a.challengeState(id, "subject-1", factor.StateApproved)
	a.challengeState(id, "subject-1", factor.StateApproved)

	if err := a.backend.RevokeDevice(ctx, "subject-1", p.device); err != nil {
		t.Fatal(err)
	}
	a.challengeState(id, "subject-1", factor.StateDenied)
	a.subjectState("subject-1", factor.StatePending)

	a.now = a.now.Add(3 * time.Minute)
	if _, err := a.core.Challenge(ctx, id, "subject-1"); !errors.Is(err, factor.ErrNotFound) {
		t.Fatalf("expired challenge: %v", err)
	}
}

func TestAddonNamesTheUseOfASignIn(t *testing.T) {
	a := startAddon(t)
	p := a.ready("subject-1", "alice")
	if _, err := a.core.StartChallenge(context.Background(), challengeID(1), a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
		t.Fatal(err)
	}
	if _, requests := p.requests(); len(requests) != 1 || requests[0].Notify.Notification.Title != "Sign-in request" {
		t.Fatalf("requests %+v", requests)
	}
}

func TestAddonApprovalNeedsAnApprovedDeviceOfTheSubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	owner := a.ready("subject-1", "alice")
	other := a.ready("subject-2", "bob")
	pending := a.register("alice@example.com", "second-phone", a.enrol("subject-1", "alice", "alice@example.com"))
	id := challengeID(1)
	if _, err := a.core.StartChallenge(ctx, id, a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
		t.Fatal(err)
	}
	_, requests := owner.requests()
	nonce := requests[0].AuthReqID
	if _, seen := other.requests(); len(seen) != 0 {
		t.Fatalf("another subject sees %+v", seen)
	}
	if status := other.consent(nonce, nonce); status != http.StatusForbidden {
		t.Fatalf("consent of another subject: %d", status)
	}
	if status := pending.consent(nonce, nonce); status != http.StatusUnauthorized {
		t.Fatalf("consent of a pending device: %d", status)
	}
	a.challengeState(id, "subject-1", factor.StatePending)
}

func TestAddonCapsLiveChallengesPerSubjectAndUse(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	a.ready("subject-1", "alice")
	for i := range 3 {
		if _, err := a.core.StartChallenge(ctx, challengeID(i), a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.core.StartChallenge(ctx, challengeID(3), a.request(iamv1.FactorUseSignIn, "subject-1")); !errors.Is(err, factor.ErrBusy) {
		t.Fatalf("a fourth sign-in: %v", err)
	}
	if _, err := a.core.StartChallenge(ctx, challengeID(4), a.request(iamv1.FactorUseSecondFactor, "subject-1")); err != nil {
		t.Fatalf("a second factor beside three sign-ins: %v", err)
	}
	a.now = a.now.Add(3 * time.Minute)
	if _, err := a.core.StartChallenge(ctx, challengeID(5), a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
		t.Fatalf("after the expiry: %v", err)
	}
}

func TestAddonRefusesWhatItCannotConfirm(t *testing.T) {
	a := startAddon(t)
	a.ready("subject-1", "alice")
	good, _ := json.Marshal(a.request(iamv1.FactorUseSignIn, "subject-1"))
	unknown, _ := json.Marshal(a.request(iamv1.FactorUseSignIn, "nobody"))
	badUse, _ := json.Marshal(a.request("other", "subject-1"))
	past := a.request(iamv1.FactorUseSignIn, "subject-1")
	past.ExpiresAt = metav1.NewTime(a.now)
	expired, _ := json.Marshal(past)
	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"unknown subject", http.MethodPut, "/v1/challenges/" + challengeID(1), string(unknown), http.StatusNotFound},
		{"short id", http.MethodPut, "/v1/challenges/abc", string(good), http.StatusBadRequest},
		{"unknown use", http.MethodPut, "/v1/challenges/" + challengeID(1), string(badUse), http.StatusBadRequest},
		{"expired", http.MethodPut, "/v1/challenges/" + challengeID(1), string(expired), http.StatusBadRequest},
		{"no JSON", http.MethodPut, "/v1/challenges/" + challengeID(1), "x", http.StatusBadRequest},
		{"too large", http.MethodPut, "/v1/challenges/" + challengeID(1), strings.Repeat(" ", 20<<10) + string(good), http.StatusBadRequest},
		{"unknown challenge", http.MethodGet, "/v1/challenges/" + challengeID(9), "", http.StatusNotFound},
		{"unknown subject to delete", http.MethodDelete, "/v1/subjects/nobody", "", http.StatusNoContent},
		// The core may send fields that this add-on does not know yet.
		{"a new field", http.MethodPut, "/v1/challenges/" + challengeID(2), `{"later":true,` + string(good[1:]), http.StatusOK},
	} {
		if got := a.status(tc.method, tc.path, tc.body); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestAddonReEnrolmentForgetsTheOlderSubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	old := a.ready("subject-1", "alice")
	id := challengeID(1)
	if _, err := a.core.StartChallenge(ctx, id, a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
		t.Fatal(err)
	}
	// The same user name, e-mail address and phone with a new Credential.
	next := a.register("alice@example.com", "phone-of-subject-1", a.enrol("subject-2", "alice", "alice@example.com"))
	a.subjectState("subject-1", "")
	a.subjectState("subject-2", factor.StatePending)
	if _, err := a.core.Challenge(ctx, id, "subject-1"); !errors.Is(err, factor.ErrNotFound) {
		t.Fatalf("challenge of the forgotten subject: %v", err)
	}
	if err := a.backend.ApproveDevice(ctx, "subject-2", next.device, cardAddress); err != nil {
		t.Fatal(err)
	}
	if status, _ := old.requests(); status != http.StatusUnauthorized {
		t.Fatalf("device of the forgotten subject: %d", status)
	}
}

func TestAddonAnotherDeviceKeepsTheSubject(t *testing.T) {
	a := startAddon(t)
	first := a.ready("subject-1", "alice")
	a.enrol("subject-1", "alice", "new@example.com")
	a.subjectState("subject-1", factor.StateReady)
	response, data := a.mobileCall("/api/employees/get-details", first.token, "")
	if response.StatusCode != http.StatusOK || !strings.Contains(string(data), "new@example.com") {
		t.Fatalf("details: %d %s", response.StatusCode, data)
	}
}

func TestAddonKeepsOneInviteOfASubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	for range 3 {
		a.enrol("subject-1", "alice", "alice@example.com")
	}
	if err := a.backend.store.View(ctx, func(s *State) error {
		if len(s.Invites) != 1 {
			t.Errorf("%d invites", len(s.Invites))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAddonEmailAddress(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	p := a.ready("subject-1", "alice")
	enrol := func(email string) error {
		_, err := a.core.Enrol(ctx, "subject-2", factor.EnrolmentRequest{Username: "bob", Email: email})
		return err
	}
	for _, email := range []string{"", "no address"} {
		if err := enrol(email); !errors.Is(err, factor.ErrEmailRequired) {
			t.Fatalf("%q: %v", email, err)
		}
	}
	if err := enrol("Alice@example.com"); !errors.Is(err, factor.ErrEmailTaken) {
		t.Fatalf("taken address: %v", err)
	}
	a.subjectState("subject-1", factor.StateReady)
	// A user who is gone without a removal keeps the address until an
	// administrator revokes the devices.
	if err := a.backend.RevokeDevice(ctx, "subject-1", p.device); err != nil {
		t.Fatal(err)
	}
	if err := enrol("alice@example.com"); err != nil {
		t.Fatalf("address of a revoked device: %v", err)
	}
}

func TestAddonDeleteForgetsTheSubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	p := a.ready("subject-1", "alice")
	id := challengeID(1)
	if _, err := a.core.StartChallenge(ctx, id, a.request(iamv1.FactorUseSignIn, "subject-1")); err != nil {
		t.Fatal(err)
	}
	a.enrol("subject-1", "alice", "alice@example.com")
	if err := a.core.Delete(ctx, "subject-1"); err != nil {
		t.Fatal(err)
	}
	a.subjectState("subject-1", "")
	if status, _ := p.requests(); status != http.StatusUnauthorized {
		t.Fatalf("device after the delete: %d", status)
	}
	if err := a.backend.store.View(ctx, func(s *State) error {
		if len(s.Operators)+len(s.Devices)+len(s.Tokens)+len(s.Invites)+len(s.Challenges) != 0 {
			t.Errorf("state after the delete: %+v", s)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAddonDropsUnapprovedDevicesAfterADay(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	approved := a.ready("subject-1", "alice")
	pending := a.register("alice@example.com", "second-phone", a.enrol("subject-1", "alice", "alice@example.com"))
	a.now = a.now.Add(24 * time.Hour)
	if err := a.backend.ApproveDevice(ctx, "subject-1", pending.device, cardAddress); !errors.Is(err, ErrEnrollmentRejected) {
		t.Fatalf("approval of a day old pending device: %v", err)
	}
	if devices, err := a.backend.Devices(ctx); err != nil || len(devices) != 1 || devices[0].ID != approved.device {
		t.Fatalf("devices %+v, %v", devices, err)
	}
	// The dropped phone can register again.
	a.register("alice@example.com", "second-phone", a.enrol("subject-1", "alice", "alice@example.com"))
}

func (a *addon) view(view func(*State)) {
	a.t.Helper()
	if err := a.backend.store.View(context.Background(), func(s *State) error { view(s); return nil }); err != nil {
		a.t.Fatal(err)
	}
}

func TestAddonKeepsOnePendingDeviceOfASubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	approved := a.ready("subject-1", "alice")
	var last phone
	// The same phone again and then others: every enrolment replaces the last.
	for _, fingerprint := range []string{"new", "new", "other", "third"} {
		last = a.register("alice@example.com", fingerprint, a.enrol("subject-1", "alice", "alice@example.com"))
	}
	devices, err := a.backend.Devices(ctx)
	if err != nil || len(devices) != 2 {
		t.Fatalf("devices %+v, %v", devices, err)
	}
	a.view(func(s *State) {
		if len(s.Tokens) != 2 || s.Devices[approved.device].Fingerprint == "" || s.Devices[last.device].Fingerprint == "" {
			t.Errorf("state %+v", s)
		}
	})
}

func TestAddonLimitsTheDevicesOfASubject(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	var first phone
	for i := range maxDevicesPerSubject {
		p := a.register("alice@example.com", strconv.Itoa(i), a.enrol("subject-1", "alice", "alice@example.com"))
		if err := a.backend.ApproveDevice(ctx, "subject-1", p.device, cardAddress); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = p
		}
	}
	shown := a.enrol("subject-1", "alice", "alice@example.com")
	if response, _ := a.redeem("one-more", shown); response.StatusCode != http.StatusForbidden {
		t.Fatalf("a device over the limit of the subject: %d", response.StatusCode)
	}
	a.ready("subject-2", "bob")
	if err := a.backend.RevokeDevice(ctx, "subject-1", first.device); err != nil {
		t.Fatal(err)
	}
	a.view(func(s *State) {
		if _, ok := s.Devices[first.device]; ok {
			t.Error("the revoked device is still in the state")
		}
	})
	a.register("alice@example.com", "one-more", shown)
}

func TestAddonRefusesValuesThatGrowInTheState(t *testing.T) {
	a := startAddon(t)
	shown := a.enrol("subject-1", "alice", "alice@example.com")
	if response, _ := a.redeem(strings.Repeat("<", 43), shown); response.StatusCode != http.StatusForbidden {
		t.Fatalf("fingerprint over the limit in JSON: %d", response.StatusCode)
	}
	a.register("alice@example.com", strings.Repeat("x", 256), shown)
	_, err := a.core.Enrol(context.Background(), "subject-2",
		factor.EnrolmentRequest{Username: "bob", Email: strings.Repeat("&", 60) + "@example.com"})
	if !errors.Is(err, factor.ErrEmailRequired) {
		t.Fatalf("address over the limit in JSON: %v", err)
	}
}

func TestAddonLimitsTheChallengesThatASubjectHolds(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	p := a.ready("subject-1", "alice")
	start := func(n int) error {
		_, err := a.core.StartChallenge(ctx, challengeID(n), a.request(iamv1.FactorUseSignIn, "subject-1"))
		return err
	}
	for i := range maxChallengesPerSubject {
		if err := start(i); err != nil {
			t.Fatal(err)
		}
		_, requests := p.requests()
		for _, request := range requests {
			if request.Status == "pending" && p.consent(request.AuthReqID, request.Notify.Data.SignPayload) != http.StatusOK {
				t.Fatal("consent")
			}
		}
		// Every other one is also consumed.
		if i%2 == 0 {
			a.challengeState(challengeID(i), "subject-1", factor.StateApproved)
		}
	}
	if err := start(maxChallengesPerSubject); !errors.Is(err, factor.ErrBusy) {
		t.Fatalf("over the limit of the subject: %v", err)
	}
	a.now = a.now.Add(3 * time.Minute)
	if err := start(maxChallengesPerSubject + 1); err != nil {
		t.Fatalf("after the expiry: %v", err)
	}
}

func TestAddonEnrolsWhenSubjectsWithoutADeviceFillTheState(t *testing.T) {
	ctx := context.Background()
	a := startAddon(t)
	a.ready("subject-1", "alice")
	if err := a.backend.store.Update(ctx, func(s *State) error {
		for i := len(s.Operators); i < 128; i++ {
			name := "gone-" + strconv.Itoa(i)
			s.Operators[name] = Operator{Username: name, Email: name + "@example.com", Active: true, UserID: int64(i + 1)}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.subjectState("gone-1", factor.StatePending)
	a.enrol("subject-2", "bob", "bob@example.com")
	a.subjectState("gone-1", "")
	a.subjectState("subject-1", factor.StateReady)
	a.subjectState("subject-2", factor.StatePending)
}

// Every cap at once, with the longest values, still fits: nobody can leave the
// others without room for a challenge or a consent.
func TestAddonStateAtEveryCapFits(t *testing.T) {
	text := func(n int) string { return strings.Repeat("x", n) }
	at := time.Date(2026, 12, 23, 23, 59, 59, 999999999, time.UTC)
	s := State{Operators: map[string]Operator{}, Invites: map[string]StoredInvite{}, Devices: map[string]Device{},
		Tokens: map[string]string{}, Challenges: map[string]StoredChallenge{}, Audit: map[string]ApprovalAudit{}}
	id := func(n int) string { return challengeID(n)[:36] }
	device := func(n int) string { return strconv.Itoa(1<<52 + n) }
	for i := range 128 {
		s.Operators[id(i)] = Operator{Email: text(254), Active: true, UserID: 1 << 52, Username: text(254)}
		s.Invites[challengeID(i)] = StoredInvite{OperatorID: id(i), Payload: challengeID(i), ExpiresAt: at}
	}
	for i := range 256 {
		s.Devices[device(i)] = Device{OperatorID: id(i % 128), PublicKey: cardAddress, DeviceType: "android",
			Fingerprint: text(256), RegisteredAt: at, TokenDigest: challengeID(i), Approved: true}
		s.Tokens[challengeID(i)] = device(i)
		s.Audit[challengeID(i)] = ApprovalAudit{OperatorID: id(i % 128), DeviceID: device(i), ApprovedAt: at, Proof: "0x" + text(130)}
	}
	for i := range 2 * maxChallengesPerUse {
		s.Challenges[challengeID(i)] = StoredChallenge{
			Challenge: Challenge{Nonce: challengeID(i), OperatorID: id(i % 128), BrowserTransactionID: challengeID(i), State: ChallengeApproved, ExpiresAt: at},
			CreatedAt: at, DeviceID: device(i), Use: iamv1.FactorUseSecondFactor, Code: text(16), RequestedExpiry: at,
		}
	}
	encoded, err := json.Marshal(s)
	if err != nil || len(encoded) > maxStateSize {
		t.Fatalf("%d of %d bytes, %v", len(encoded), maxStateSize, err)
	}
	t.Logf("%d of %d bytes", len(encoded), maxStateSize)
}

func TestFactorAPIRefusesOtherCertificates(t *testing.T) {
	a := startAddon(t)
	for name, dir := range map[string]string{
		"none":                  "",
		"another CA":            newTestCA(t).issue(t, coreDNSName, x509.ExtKeyUsageClientAuth),
		"another name":          a.ca.issue(t, "other.bedrock-system.svc", x509.ExtKeyUsageClientAuth),
		"a wildcard":            a.ca.issue(t, "*.bedrock-authn.bedrock-system.svc", x509.ExtKeyUsageClientAuth),
		"a server certificate":  a.ca.issue(t, coreDNSName, x509.ExtKeyUsageServerAuth),
		"no extended key usage": a.ca.issue(t, coreDNSName),
	} {
		if status, err := a.raw(dir, http.MethodGet, "/v1/subjects/subject-1", ""); err == nil {
			t.Errorf("certificate %s: status %d", name, status)
		}
	}
	if status := a.status(http.MethodGet, "/v1/subjects/subject-1", ""); status != http.StatusNotFound {
		t.Fatalf("the certificate of the core: %d", status)
	}
}

func TestFactorAPITakesARenewedCAWithoutARestart(t *testing.T) {
	a := startAddon(t)
	renewed := newTestCA(t).issue(t, coreDNSName, x509.ExtKeyUsageClientAuth)
	ca, err := os.ReadFile(filepath.Join(renewed, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.caFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if status, err := a.raw(renewed, http.MethodGet, "/v1/subjects/subject-1", ""); err != nil || status != http.StatusNotFound {
		t.Fatalf("a certificate of the renewed CA: %d %v", status, err)
	}
	if status, err := a.raw(a.coreDir, http.MethodGet, "/v1/subjects/subject-1", ""); err == nil {
		t.Fatalf("a certificate of the old CA: %d", status)
	}
}

func TestMobileHandlerHasNoFactorPaths(t *testing.T) {
	a := startAddon(t)
	for _, path := range []string{"/v1/subjects/subject-1", "/v1/challenges/" + challengeID(1), "/v1/subjects/subject-1/enrolments", "/healthz", "/"} {
		if response, _ := a.mobileCall(path, "x", ""); response.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", path, response.StatusCode)
		}
	}
}
