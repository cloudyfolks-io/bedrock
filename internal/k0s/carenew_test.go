package k0s

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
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

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var caBorn = time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)

// k0sStyleCA is a CA like the one k0s creates through cfssl initca: RSA 2048,
// a PKCS #1 key, 10 years.
func k0sStyleCA(t *testing.T, cn string) ([]byte, []byte, *x509.Certificate, crypto.Signer) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: cn}, NotBefore: caBorn, NotAfter: caBorn.Add(CAValidity), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), cert, key
}

func leafOf(t *testing.T, ca *x509.Certificate, caKey crypto.Signer, notBefore, notAfter time.Time) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "kube-apiserver"}, DNSNames: []string{"kubernetes"}, NotBefore: notBefore, NotAfter: notAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	return leaf
}

func verifies(leaf, root *x509.Certificate, at time.Time) error {
	pool := x509.NewCertPool()
	pool.AddCert(root)
	_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: at, DNSName: "kubernetes"})
	return err
}

func mustParse(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	cert, err := parseCertificate(certPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestRenewCAKeepsTheIdentityAndMovesTheDates(t *testing.T) {
	certPEM, keyPEM, old, _ := k0sStyleCA(t, "kubernetes-ca")
	now := caBorn.Add(9 * 365 * 24 * time.Hour)
	renewedPEM, err := RenewCA(certPEM, keyPEM, now, CAValidity, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	renewed := mustParse(t, renewedPEM)
	if !bytes.Equal(renewed.RawSubject, old.RawSubject) || !bytes.Equal(renewed.SubjectKeyId, old.SubjectKeyId) || !SamePublicKey(renewed.PublicKey, old.PublicKey) {
		t.Fatal("the renewed CA must keep subject, subject key ID and key")
	}
	if !renewed.IsCA || renewed.KeyUsage != old.KeyUsage || renewed.SerialNumber.Cmp(old.SerialNumber) == 0 {
		t.Fatalf("renewed CA %+v", renewed)
	}
	if !renewed.NotAfter.Equal(now.Add(CAValidity)) || !renewed.NotBefore.Before(now) {
		t.Fatalf("dates %s - %s", renewed.NotBefore, renewed.NotAfter)
	}
	if err := renewed.CheckSignatureFrom(renewed); err != nil {
		t.Fatalf("self-signed: %v", err)
	}
}

func TestOldLeavesVerifyAgainstTheRenewedCAAfterTheOldOneExpires(t *testing.T) {
	certPEM, keyPEM, old, key := k0sStyleCA(t, "kubernetes-ca")
	oldEnd := old.NotAfter
	leaf := leafOf(t, old, key, oldEnd.Add(-300*24*time.Hour), oldEnd.Add(60*24*time.Hour))
	renewed := mustParse(t, must(t)(RenewCA(certPEM, keyPEM, oldEnd.Add(-90*24*time.Hour), CAValidity, rand.Reader)))
	after := oldEnd.Add(24 * time.Hour)
	if err := verifies(leaf, old, after); err == nil {
		t.Fatal("with the old CA the leaf must fail once the CA expired: the test would prove nothing")
	}
	if err := verifies(leaf, renewed, after); err != nil {
		t.Fatalf("a leaf of the old CA certificate must verify against the renewed one: %v", err)
	}
}

func TestNewLeavesVerifyAgainstTheOldCAWhileItIsValid(t *testing.T) {
	certPEM, keyPEM, old, key := k0sStyleCA(t, "etcd-ca")
	now := old.NotAfter.Add(-90 * 24 * time.Hour)
	renewed := mustParse(t, must(t)(RenewCA(certPEM, keyPEM, now, CAValidity, rand.Reader)))
	leaf := leafOf(t, renewed, key, now, now.Add(365*24*time.Hour))
	if err := verifies(leaf, old, now.Add(time.Hour)); err != nil {
		t.Fatalf("a client that still has the old CA must accept a leaf of the renewed one: %v", err)
	}
}

func TestRenewCARefusesAnotherKeyAndALeaf(t *testing.T) {
	certPEM, _, old, key := k0sStyleCA(t, "kubernetes-ca")
	_, otherKey, _, _ := k0sStyleCA(t, "kubernetes-ca")
	if _, err := RenewCA(certPEM, otherKey, caBorn, CAValidity, rand.Reader); err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Fatalf("another key: %v", err)
	}
	leaf := leafOf(t, old, key, caBorn, caBorn.Add(time.Hour))
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(ecKey)
	if _, err := RenewCA(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), caBorn, CAValidity, rand.Reader); err == nil || !strings.Contains(err.Error(), "not a CA") {
		t.Fatalf("a leaf: %v", err)
	}
}

// bedrock-ca is an ECDSA CA with a PKCS #8 key (internal/authn/apiserver).
func TestRenewCAWithAnECDSAKey(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Bedrock CA"}, NotBefore: caBorn, NotAfter: caBorn.Add(CAValidity), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, _ := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	old, _ := x509.ParseCertificate(der)
	renewedPEM, err := RenewCA(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), old.NotAfter.Add(-time.Hour), CAValidity, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := leafOf(t, old, key, caBorn, old.NotAfter.Add(time.Hour))
	if err := verifies(leaf, mustParse(t, renewedPEM), old.NotAfter.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func must(t *testing.T) func([]byte, error) []byte {
	return func(out []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func controllerPKI(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, ca := range []struct{ name, cn string }{{"ca", "kubernetes-ca"}, {"front-proxy-ca", "kubernetes-front-proxy-ca"}, {"etcd/ca", "etcd-ca"}} {
		certPEM, keyPEM, _, _ := k0sStyleCA(t, ca.cn)
		writeTestFile(t, filepath.Join(dir, ca.name+".crt"), certPEM)
		writeTestFile(t, filepath.Join(dir, ca.name+".key"), keyPEM)
	}
	return dir
}

func TestRenewK0sCAsReplacesTheCertificatesAndKeepsTheKeys(t *testing.T) {
	pki := controllerPKI(t)
	backup := filepath.Join(t.TempDir(), "backup")
	keyBefore, _ := os.ReadFile(filepath.Join(pki, "etcd/ca.key"))
	certBefore, _ := os.ReadFile(filepath.Join(pki, "etcd/ca.crt"))
	now := caBorn.Add(9 * 365 * 24 * time.Hour)
	renewed, err := RenewK0sCAs(pki, backup, now, CAValidity)
	if err != nil {
		t.Fatal(err)
	}
	if len(renewed) != 3 {
		t.Fatalf("renewed %+v", renewed)
	}
	for _, ca := range renewed {
		if !ca.NewUntil.Equal(now.Add(CAValidity)) || !ca.OldUntil.Equal(caBorn.Add(CAValidity)) {
			t.Errorf("%s: %+v", ca.Name, ca)
		}
	}
	keyAfter, _ := os.ReadFile(filepath.Join(pki, "etcd/ca.key"))
	certAfter, _ := os.ReadFile(filepath.Join(pki, "etcd/ca.crt"))
	saved, _ := os.ReadFile(filepath.Join(backup, "etcd/ca.crt"))
	if !bytes.Equal(keyBefore, keyAfter) || bytes.Equal(certBefore, certAfter) || !bytes.Equal(saved, certBefore) {
		t.Fatal("the key stays, the certificate changes and the old one is in the backup")
	}
}

func TestRenewK0sCAsChangesNothingWithoutAKey(t *testing.T) {
	pki := controllerPKI(t)
	if err := os.Remove(filepath.Join(pki, "etcd/ca.key")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(pki, "ca.crt"))
	if _, err := RenewK0sCAs(pki, t.TempDir(), caBorn, CAValidity); err == nil || !strings.Contains(err.Error(), "run this on a controller") {
		t.Fatalf("error %v", err)
	}
	after, _ := os.ReadFile(filepath.Join(pki, "ca.crt"))
	if !bytes.Equal(before, after) {
		t.Fatal("a missing key must stop the renewal before any write")
	}
}

func kubeconfigWithCA(t *testing.T, path string, caPEM []byte) {
	t.Helper()
	config := clientcmdapi.NewConfig()
	config.Clusters["local"] = &clientcmdapi.Cluster{Server: "https://localhost:6443", CertificateAuthorityData: caPEM}
	config.AuthInfos["kubelet"] = &clientcmdapi.AuthInfo{ClientCertificate: "/var/lib/kubelet/pki/kubelet-client-current.pem"}
	config.Contexts["default"] = &clientcmdapi.Context{Cluster: "local", AuthInfo: "kubelet"}
	config.CurrentContext = "default"
	raw, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, raw)
}

func TestInstallCAUpdatesTheCAFileAndTheKubeletKubeconfig(t *testing.T) {
	certPEM, keyPEM, _, _ := k0sStyleCA(t, "kubernetes-ca")
	host := t.TempDir()
	writeTestFile(t, filepath.Join(host, "pki/ca.crt"), certPEM)
	kubeconfigWithCA(t, filepath.Join(host, "kubelet.conf"), certPEM)
	renewed := must(t)(RenewCA(certPEM, keyPEM, caBorn.Add(9*365*24*time.Hour), CAValidity, rand.Reader))
	backup := filepath.Join(t.TempDir(), "backup")
	changed, err := InstallCA(renewed, filepath.Join(host, "pki/ca.crt"), []string{filepath.Join(host, "kubelet.conf"), filepath.Join(host, "missing.conf")}, backup)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 2 {
		t.Fatalf("changed %v", changed)
	}
	config, err := clientcmd.LoadFromFile(filepath.Join(host, "kubelet.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(config.Clusters["local"].CertificateAuthorityData, renewed) || config.AuthInfos["kubelet"].ClientCertificate == "" {
		t.Fatalf("kubeconfig %+v", config.Clusters["local"])
	}
	if saved, _ := os.ReadFile(filepath.Join(backup, "ca.crt")); !bytes.Equal(saved, certPEM) {
		t.Fatal("the old CA must be in the backup")
	}
	again, err := InstallCA(renewed, filepath.Join(host, "pki/ca.crt"), []string{filepath.Join(host, "kubelet.conf")}, backup)
	if err != nil || len(again) != 0 {
		t.Fatalf("a second run changes nothing: %v %v", again, err)
	}
}

func TestInstallCARefusesACAWithAnotherKey(t *testing.T) {
	certPEM, _, _, _ := k0sStyleCA(t, "kubernetes-ca")
	otherPEM, _, _, _ := k0sStyleCA(t, "kubernetes-ca")
	host := t.TempDir()
	writeTestFile(t, filepath.Join(host, "pki/ca.crt"), certPEM)
	if _, err := InstallCA(otherPEM, filepath.Join(host, "pki/ca.crt"), nil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a renewal") {
		t.Fatalf("error %v", err)
	}
	if current, _ := os.ReadFile(filepath.Join(host, "pki/ca.crt")); !bytes.Equal(current, certPEM) {
		t.Fatal("the CA file must stay")
	}
}
