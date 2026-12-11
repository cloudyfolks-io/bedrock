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
