package cli

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

func writeCAPair(t *testing.T, dir, name, cn string, notAfter time.Time) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: notAfter.Add(-87600 * time.Hour), NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".key"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCertRenewCAThenInstallCAOnAnotherHost(t *testing.T) {
	now := time.Date(2035, 6, 1, 0, 0, 0, 0, time.UTC)
	controller := t.TempDir()
	pki := filepath.Join(controller, "pki")
	writeCAPair(t, pki, "ca", "kubernetes-ca", now.Add(90*24*time.Hour))
	writeCAPair(t, pki, "front-proxy-ca", "kubernetes-front-proxy-ca", now.Add(90*24*time.Hour))
	writeCAPair(t, pki, "etcd/ca", "etcd-ca", now.Add(90*24*time.Hour))
	oldCA, _ := os.ReadFile(filepath.Join(pki, "ca.crt"))
	worker := t.TempDir()
	if err := os.MkdirAll(filepath.Join(worker, "pki"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worker, "pki/ca.crt"), oldCA, 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := certRenewCA([]string{"--pki-dir", pki, "--k0s-dir", controller, "--backup-dir", filepath.Join(controller, "backup")}, now, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("renew-ca: %d %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ca: valid until 2045-05-29") || !strings.Contains(stdout.String(), "bedrock cert install-ca") {
		t.Fatalf("stdout %s", stdout.String())
	}
	stdout.Reset()
	code = certInstallCA([]string{"--from", pki, "--pki-dir", filepath.Join(worker, "pki"), "--k0s-dir", worker, "--backup-dir", filepath.Join(worker, "backup")}, now, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("install-ca: %d %s", code, stderr.String())
	}
	renewed, _ := os.ReadFile(filepath.Join(pki, "ca.crt"))
	installed, _ := os.ReadFile(filepath.Join(worker, "pki/ca.crt"))
	if !bytes.Equal(renewed, installed) || bytes.Equal(renewed, oldCA) {
		t.Fatal("the worker must get the renewed CA")
	}
	stdout.Reset()
	if code := certInstallCA([]string{"--from", pki, "--pki-dir", filepath.Join(worker, "pki"), "--k0s-dir", worker, "--backup-dir", filepath.Join(worker, "backup")}, now, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "nothing to change") {
		t.Fatalf("second install: %d %s", code, stdout.String())
	}
}

func TestCertCommandUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := certCommand(nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "renew-ca") {
		t.Fatalf("%d %s", code, stderr.String())
	}
	if code := certRenewCA([]string{"--cert", "x"}, time.Now(), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "go together") {
		t.Fatalf("%d %s", code, stderr.String())
	}
}

// k0s gives a joining controller the cluster and etcd CAs, but the
// controller makes its own front proxy CA. On the 3-node lab install-ca
// refused that CA on e2e-1 and e2e-2 and never reached etcd/ca.
func TestCertInstallCAOnAnotherControllerKeepsItsOwnFrontProxyCA(t *testing.T) {
	now := time.Date(2035, 6, 1, 0, 0, 0, 0, time.UTC)
	first := filepath.Join(t.TempDir(), "pki")
	writeCAPair(t, first, "ca", "kubernetes-ca", now.Add(90*24*time.Hour))
	writeCAPair(t, first, "front-proxy-ca", "kubernetes-front-proxy-ca", now.Add(90*24*time.Hour))
	writeCAPair(t, first, "etcd/ca", "etcd-ca", now.Add(90*24*time.Hour))
	second := t.TempDir()
	pki := filepath.Join(second, "pki")
	for _, name := range []string{"ca", "etcd/ca"} {
		for _, ext := range []string{".crt", ".key"} {
			content, _ := os.ReadFile(filepath.Join(first, name+ext))
			if err := os.MkdirAll(filepath.Dir(filepath.Join(pki, name+ext)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pki, name+ext), content, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeCAPair(t, pki, "front-proxy-ca", "kubernetes-front-proxy-ca", now.Add(91*24*time.Hour))
	ownKey, _ := os.ReadFile(filepath.Join(pki, "front-proxy-ca.key"))
	var stdout, stderr bytes.Buffer
	if code := certRenewCA([]string{"--pki-dir", first, "--k0s-dir", filepath.Dir(first), "--backup-dir", t.TempDir()}, now, &stdout, &stderr); code != 0 {
		t.Fatalf("renew-ca: %d %s", code, stderr.String())
	}
	stdout.Reset()
	install := func() int {
		return certInstallCA([]string{"--from", first, "--pki-dir", pki, "--k0s-dir", second, "--backup-dir", filepath.Join(second, "backup")}, now, &stdout, &stderr)
	}
	if code := install(); code != 0 {
		t.Fatalf("install-ca: %d %s %s", code, stdout.String(), stderr.String())
	}
	for _, name := range []string{"ca", "etcd/ca"} {
		want, _ := os.ReadFile(filepath.Join(first, name+".crt"))
		got, _ := os.ReadFile(filepath.Join(pki, name+".crt"))
		if !bytes.Equal(want, got) {
			t.Errorf("%s: the controller must get the renewed CA", name)
		}
	}
	shared, _ := os.ReadFile(filepath.Join(first, "front-proxy-ca.crt"))
	own, _ := os.ReadFile(filepath.Join(pki, "front-proxy-ca.crt"))
	sharedCert, ownCert := parsePEMCert(t, shared), parsePEMCert(t, own)
	key, err := k0s.ParsePrivateKey(ownKey)
	if err != nil {
		t.Fatal(err)
	}
	if !k0s.SamePublicKey(ownCert.PublicKey, key.Public()) || !ownCert.NotAfter.Equal(sharedCert.NotAfter) {
		t.Fatalf("own front proxy CA until %s, want its own key until %s", ownCert.NotAfter, sharedCert.NotAfter)
	}
	if !strings.Contains(stdout.String(), "its own front-proxy-ca") {
		t.Fatalf("stdout %s", stdout.String())
	}
	stdout.Reset()
	if code := install(); code != 0 || !strings.Contains(stdout.String(), "nothing to change") {
		t.Fatalf("second install: %d %s %s", code, stdout.String(), stderr.String())
	}
	again, _ := os.ReadFile(filepath.Join(pki, "front-proxy-ca.crt"))
	if !bytes.Equal(again, own) {
		t.Fatal("a second run must not renew the own CA again")
	}
}

func parsePEMCert(t *testing.T, content []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(content)
	if block == nil {
		t.Fatal("no PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}
