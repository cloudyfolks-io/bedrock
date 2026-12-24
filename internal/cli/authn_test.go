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
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestAuthnServeFlags(t *testing.T) {
	defaults, err := parseServeFlags(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if defaults != (serveOptions{listen: ":8443", tlsCert: "/tls/tls.crt", tlsKey: "/tls/tls.key"}) {
		t.Fatalf("defaults %+v", defaults)
	}
	custom, err := parseServeFlags([]string{"--listen", "127.0.0.1:9443", "--tls-cert", "/a.crt", "--tls-key", "/a.key", "--ui-dir", "/srv/ui"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if custom != (serveOptions{listen: "127.0.0.1:9443", tlsCert: "/a.crt", tlsKey: "/a.key", uiDir: "/srv/ui"}) {
		t.Fatalf("custom %+v", custom)
	}
	for _, args := range [][]string{{"--nope"}, {"extra"}, {"--experimental-saxess-state-secret", "card-state"}} {
		if _, err := parseServeFlags(args, io.Discard); err == nil {
			t.Fatalf("args %v must fail", args)
		}
	}
	untouched := AuthnDeps{
		RestConfig: func() (*rest.Config, error) { return nil, errors.New("the API must not be reached") },
		Listen:     func(string, string) (net.Listener, error) { return nil, errors.New("nothing may listen") },
	}
	var stdout, stderr bytes.Buffer
	if code := RunAuthnServe(context.Background(), []string{"--nope"}, untouched, &stdout, &stderr); code != 2 {
		t.Fatalf("bad flag: exit %d", code)
	}
	stderr.Reset()
	missing := filepath.Join(t.TempDir(), "missing")
	if code := RunAuthnServe(context.Background(), []string{"--tls-cert", missing + ".crt", "--tls-key", missing + ".key"}, untouched, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "tls:") {
		t.Fatalf("missing TLS pair: exit %d, stderr %q", code, stderr.String())
	}
}

func TestAuthnServeServesHealthz(t *testing.T) {
	scheme, err := operator.Scheme()
	if err != nil {
		t.Fatal(err)
	}
	cfg := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()[:1]})
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	certFile, keyFile := writeTestCertificate(t)
	addresses := make(chan string, 1)
	deps := AuthnDeps{
		RestConfig: func() (*rest.Config, error) { return cfg, nil },
		Listen: func(network, _ string) (net.Listener, error) {
			listener, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				addresses <- listener.Addr().String()
			}
			return listener, err
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- RunAuthnServe(ctx, []string{"--tls-cert", certFile, "--tls-key", keyFile}, deps, &stdout, &stderr)
	}()
	var address string
	select {
	case address = <-addresses:
	case code := <-done:
		t.Fatalf("serve exited %d: %s", code, stderr.String())
	case <-time.After(60 * time.Second):
		t.Fatal("serve did not listen")
	}
	browser := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	resp, err := browser.Get("https://" + address + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("healthz %d %q %v", resp.StatusCode, body, err)
	}
	var cookieKey corev1.Secret
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: "bedrock-authn-cookie-key"}, &cookieKey); err != nil {
		t.Fatalf("the server must create its cookie key: %v", err)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("shutdown exit %d: %s", code, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop after the context ended")
	}
}

func TestRootListsAuthn(t *testing.T) {
	if _, ok := Commands()["authn"]; !ok {
		t.Fatal("Commands() must hold authn")
	}
	var usage, ignored bytes.Buffer
	if code := Run([]string{"--help"}, &usage, &ignored); code != 0 || !strings.Contains(usage.String(), "  authn\n") {
		t.Fatalf("usage %q", usage.String())
	}
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"authn"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: bedrock authn") {
		t.Fatalf("no subcommand: exit %d, stderr %q", code, stderr.String())
	}
	stderr.Reset()
	if code := Run([]string{"authn", "nope"}, &stdout, &stderr); code != 2 || stderr.String() != "unknown authn command: nope\n" {
		t.Fatalf("unknown subcommand: exit %d, stderr %q", code, stderr.String())
	}
}

func writeTestCertificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "bedrock-authn.bedrock-system.svc"},
		DNSNames:     []string{"bedrock-authn.bedrock-system.svc"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func resetEnv(t *testing.T) (client.Client, func(string) (client.Client, error)) {
	t.Helper()
	c, newClient := startEnv(t)
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	return c, newClient
}

func createTestUser(t *testing.T, c client.Client, spec iamv1.UserSpec) *iamv1.User {
	t.Helper()
	name := iamv1.UserObjectName(spec.Username)
	user := &iamv1.User{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: name, Labels: map[string]string{commonv1.LabelKind: "User", commonv1.LabelName: name}}, Spec: spec}
	if err := c.Create(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	return user
}

func loginObjects(user, seed string) []client.Object {
	now := metav1.Now()
	expires := metav1.NewTime(now.Add(time.Hour))
	token := &iamv1.RefreshToken{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: secret.SHA256Hex("refresh-" + seed), Labels: map[string]string{iamv1.LabelFamily: "family-" + seed}},
		Spec:       iamv1.RefreshTokenSpec{Family: "family-" + seed, UserRef: user, ClientID: "bedrock-cli", Scopes: []string{"openid"}, Audience: []string{"bedrock"}, AMR: []string{"pwd"}, AuthTime: now, Session: secret.SHA256Hex("session-" + seed), ExpiresAt: expires},
	}
	session := &iamv1.Session{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: secret.SHA256Hex("session-" + seed)},
		Spec:       iamv1.SessionSpec{UserRef: user, AMR: []string{"pwd"}, AuthTime: now, UserAgent: "test", ClientIP: "127.0.0.1", ExpiresAt: expires},
	}
	apiToken := &iamv1.APIToken{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: secret.SHA256Hex("api-" + seed)},
		Spec:       iamv1.APITokenSpec{UserRef: user},
	}
	return []client.Object{token, session, apiToken}
}

func loginsOf(t *testing.T, c client.Client, user string) int {
	t.Helper()
	ctx := context.Background()
	var tokens iamv1.RefreshTokenList
	if err := c.List(ctx, &tokens, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": user}); err != nil {
		t.Fatal(err)
	}
	var sessions iamv1.SessionList
	if err := c.List(ctx, &sessions, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": user}); err != nil {
		t.Fatal(err)
	}
	var apiTokens iamv1.APITokenList
	if err := c.List(ctx, &apiTokens, client.InNamespace(release.SystemNamespace), client.MatchingFields{"spec.userRef": user}); err != nil {
		t.Fatal(err)
	}
	return len(tokens.Items) + len(sessions.Items) + len(apiTokens.Items)
}

func TestResetPassword(t *testing.T) {
	c, newClient := resetEnv(t)
	ctx := context.Background()
	alice := createTestUser(t, c, iamv1.UserSpec{Username: "alice", Methods: []string{iamv1.MethodPassword}})
	createTestUser(t, c, iamv1.UserSpec{Username: "bob", Methods: []string{iamv1.MethodPassword}})
	if err := methods.SetPassword(ctx, c, rand.Reader, *alice, "old-password-123"); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(alice), alice); err != nil {
		t.Fatal(err)
	}
	locked := metav1.NewTime(time.Now().Add(time.Hour))
	alice.Status = iamv1.UserStatus{LockedUntil: &locked, FailedAttempts: 5, FailureWindowStart: &locked, Locks: 2}
	if err := c.Status().Update(ctx, alice); err != nil {
		t.Fatal(err)
	}
	for _, obj := range append(loginObjects("alice", "a"), loginObjects("bob", "b")...) {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	var out, errOut bytes.Buffer
	code := RunResetPassword(ctx, []string{" Alice ", "--kubeconfig", "/unused/admin.conf"}, newClient, rand.Reader, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d stderr %s", code, errOut.String())
	}
	match := regexp.MustCompile(`^password: ([0-9A-Za-z]{20})\n$`).FindStringSubmatch(out.String())
	if match == nil {
		t.Fatalf("stdout %q", out.String())
	}
	hash := storedPasswordHash(t, c, "alice")
	if ok, err := secret.Verify(hash, match[1]); err != nil || !ok {
		t.Fatalf("the new password must verify: %v %v", ok, err)
	}
	if ok, _ := secret.Verify(hash, "old-password-123"); ok {
		t.Fatal("the old password must stop working")
	}
	var after iamv1.User
	if err := c.Get(ctx, client.ObjectKeyFromObject(alice), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.LockedUntil != nil || after.Status.FailedAttempts != 0 || after.Status.FailureWindowStart != nil || after.Status.Locks != 0 {
		t.Fatalf("the lock must be cleared: %+v", after.Status)
	}
	if loginsOf(t, c, "alice") != 0 || loginsOf(t, c, "bob") != 3 {
		t.Fatalf("only alice's API tokens, refresh tokens and sessions go: alice %d bob %d", loginsOf(t, c, "alice"), loginsOf(t, c, "bob"))
	}
}

func TestResetPasswordNeverHoldsAOneLetterUserName(t *testing.T) {
	c, newClient := resetEnv(t)
	createTestUser(t, c, iamv1.UserSpec{Username: "a", Methods: []string{iamv1.MethodPassword}})
	for range 8 {
		var out, errOut bytes.Buffer
		if code := RunResetPassword(context.Background(), []string{"a", "--kubeconfig", "/unused/admin.conf"}, newClient, rand.Reader, &out, &errOut); code != 0 {
			t.Fatalf("exit %d stderr %s", code, errOut.String())
		}
		if password := strings.TrimPrefix(out.String(), "password: "); strings.ContainsAny(password, "aA") {
			t.Fatalf("the generated password holds the user name: %q", password)
		}
	}
}

func TestResetPasswordRefusesLDAPUser(t *testing.T) {
	c, newClient := resetEnv(t)
	createTestUser(t, c, iamv1.UserSpec{Username: "t.farahani", Source: "corp-ldap", Methods: []string{iamv1.MethodLDAP}})
	var out, errOut bytes.Buffer
	if code := RunResetPassword(context.Background(), []string{"t.farahani"}, newClient, rand.Reader, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "user t.farahani comes from corp-ldap") || out.Len() != 0 {
		t.Fatalf("stdout %q stderr %q", out.String(), errOut.String())
	}
	var credential iamv1.Credential
	err := c.Get(context.Background(), client.ObjectKey{Namespace: release.SystemNamespace, Name: iamv1.CredentialName("t.farahani", iamv1.MethodPassword)}, &credential)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("no password may be set for an LDAP user: %v", err)
	}
}

func TestResetPasswordUnknownUser(t *testing.T) {
	_, newClient := resetEnv(t)
	var out, errOut bytes.Buffer
	if code := RunResetPassword(context.Background(), []string{"nobody"}, newClient, rand.Reader, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "user nobody not found") {
		t.Fatalf("exit %d stderr %q", code, errOut.String())
	}
	errOut.Reset()
	if code := RunResetPassword(context.Background(), nil, newClient, rand.Reader, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "reset-password <username>") {
		t.Fatalf("exit %d stderr %q", code, errOut.String())
	}
	errOut.Reset()
	if code := RunResetPassword(context.Background(), []string{"a", "b"}, newClient, rand.Reader, &out, &errOut); code != 2 {
		t.Fatalf("two usernames: exit %d", code)
	}
}

func adminPasswordOf(t *testing.T, out string) string {
	t.Helper()
	match := regexp.MustCompile(`^admin password: ([0-9A-Za-z]{20})\n$`).FindStringSubmatch(out)
	if match == nil {
		t.Fatalf("stdout %q", out)
	}
	return match[1]
}

func TestCreateAdmin(t *testing.T) {
	c, newClient := resetEnv(t)
	ctx := context.Background()
	var out, errOut bytes.Buffer
	if code := RunCreateAdmin(ctx, []string{"--kubeconfig", "/unused/admin.conf"}, newClient, rand.Reader, &out, &errOut); code != 0 {
		t.Fatalf("exit %d stderr %s", code, errOut.String())
	}
	password := adminPasswordOf(t, out.String())
	var admin iamv1.User
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: iamv1.UserAdmin}, &admin); err != nil {
		t.Fatal(err)
	}
	if admin.Spec.Username != iamv1.UserAdmin || len(admin.Spec.Groups) != 1 || admin.Spec.Groups[0] != iamv1.GroupAdmins || len(admin.Spec.Methods) != 1 || admin.Spec.Methods[0] != iamv1.MethodPassword {
		t.Fatalf("admin spec %+v", admin.Spec)
	}
	hash := storedPasswordHash(t, c, iamv1.UserAdmin)
	if ok, err := secret.Verify(hash, password); err != nil || !ok {
		t.Fatalf("the printed password must verify: %v %v", ok, err)
	}
	out.Reset()
	if code := RunCreateAdmin(ctx, nil, newClient, rand.Reader, &out, &errOut); code != 0 || out.String() != "admin exists\n" {
		t.Fatalf("a second run prints no password: exit %d stdout %q", code, out.String())
	}
	if storedPasswordHash(t, c, iamv1.UserAdmin) != hash {
		t.Fatal("a second run must keep the password")
	}
}

func TestCreateAdminRepairsAHalfCreatedAdmin(t *testing.T) {
	c, newClient := resetEnv(t)
	createTestUser(t, c, iamv1.UserSpec{Username: iamv1.UserAdmin, Groups: []string{iamv1.GroupAdmins}, Methods: []string{iamv1.MethodPassword}})
	var out, errOut bytes.Buffer
	if code := RunCreateAdmin(context.Background(), nil, newClient, rand.Reader, &out, &errOut); code != 0 {
		t.Fatalf("exit %d stderr %s", code, errOut.String())
	}
	password := adminPasswordOf(t, out.String())
	if ok, err := secret.Verify(storedPasswordHash(t, c, iamv1.UserAdmin), password); err != nil || !ok {
		t.Fatalf("an admin without a credential gets a password: %v %v", ok, err)
	}
}

func TestCreateAdminUsage(t *testing.T) {
	_, newClient := resetEnv(t)
	var out, errOut bytes.Buffer
	if code := RunCreateAdmin(context.Background(), []string{"alice"}, newClient, rand.Reader, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage: bedrock authn create-admin") || out.Len() != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), errOut.String())
	}
}

func TestAuthnHasNoSAxessCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := authnCommand([]string{"saxess", "invite", "operator"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d, want 2", code)
	}
	if got := stderr.String(); got != "unknown authn command: saxess\n" {
		t.Fatalf("stderr %q", got)
	}
}
