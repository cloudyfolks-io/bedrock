package agent

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

type testCA struct {
	cert *x509.Certificate
	key  crypto.Signer
}

func newTestCA(t *testing.T, cn string, notAfter time.Time) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn}, NotBefore: notAfter.Add(-10 * 365 * 24 * time.Hour), NotAfter: notAfter, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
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

func (ca testCA) write(t *testing.T, path string) {
	t.Helper()
	writePEM(t, path, ca.cert.Raw)
}

func (ca testCA) issue(t *testing.T, path, cn string, notAfter time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn}, NotBefore: notAfter.Add(-365 * 24 * time.Hour), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, path, der)
}

func writePEM(t *testing.T, path string, der []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
}

// k0sPKI writes a controller PKI like k0s: three CAs and their leaves.
func k0sPKI(t *testing.T, root string, leavesExpire time.Time) {
	t.Helper()
	pki := filepath.Join(root, "var/lib/k0s/pki")
	caExpiry := leavesExpire.Add(-24 * time.Hour)
	cluster := newTestCA(t, "kubernetes-ca", caExpiry)
	cluster.write(t, filepath.Join(pki, "ca.crt"))
	front := newTestCA(t, "kubernetes-front-proxy-ca", caExpiry)
	front.write(t, filepath.Join(pki, "front-proxy-ca.crt"))
	etcd := newTestCA(t, "etcd-ca", caExpiry)
	etcd.write(t, filepath.Join(pki, "etcd/ca.crt"))
	cluster.issue(t, filepath.Join(pki, "server.crt"), "kube-apiserver", leavesExpire)
	cluster.issue(t, filepath.Join(pki, "admin.crt"), "kubernetes-admin", leavesExpire.Add(time.Hour))
	front.issue(t, filepath.Join(pki, "front-proxy-client.crt"), "front-proxy-client", leavesExpire.Add(2*time.Hour))
	etcd.issue(t, filepath.Join(pki, "etcd/peer.crt"), "etcd-peer", leavesExpire.Add(3*time.Hour))
}

func TestRenewableCertificatesSkipTheCAsAndTheKubelet(t *testing.T) {
	root := t.TempDir()
	leaves := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
	k0sPKI(t, root, leaves)
	writeCertificate(t, filepath.Join(root, "var/lib/kubelet/pki/kubelet-client-current.pem"), leaves.Add(-48*time.Hour))
	other := newTestCA(t, "bedrock-something", leaves.Add(48*time.Hour))
	other.issue(t, filepath.Join(root, "var/lib/k0s/pki/foreign.crt"), "foreign", leaves.Add(-72*time.Hour))
	got := renewableCertificatesNotAfter(root)
	if got == nil || !got.Time.Equal(leaves) {
		t.Fatalf("renewable notAfter %v, want %v: the CAs (one day earlier), the kubelet and a certificate of a foreign CA must not count", got, leaves)
	}
	if all := certificatesNotAfter(root); all == nil || !all.Time.Before(leaves) {
		t.Fatalf("certificatesNotAfter %v must still see every certificate", all)
	}
}

func TestRenewableCertificatesOfAWorker(t *testing.T) {
	root := t.TempDir()
	newTestCA(t, "kubernetes-ca", time.Now().Add(time.Hour)).write(t, filepath.Join(root, "var/lib/k0s/pki/ca.crt"))
	if got := renewableCertificatesNotAfter(root); got != nil {
		t.Fatalf("a worker has only the CA: %v", got)
	}
}

func certRenewHost(role string, grant time.Time) platformv1.Host {
	h := platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "cp-renew", Annotations: map[string]string{platformv1.AnnotationCertificateRenew: grant.UTC().Format(time.RFC3339)}}, Spec: platformv1.HostSpec{Roles: []string{role}}}
	return h
}

func certRenewDeps(t *testing.T, now time.Time) (Deps, *host.FakeExec) {
	t.Helper()
	exec := &host.FakeExec{Responses: map[string]string{restartCall: ""}}
	root := t.TempDir()
	exec.Responses[readyzCall(root)] = "ok"
	exec.Responses[strings.Replace(readyzCall(root), "/readyz", "/readyz/etcd", 1)] = "ok"
	return Deps{Root: root, Exec: exec, Now: func() time.Time { return now }, K0sTimeout: 300 * time.Millisecond, K0sPoll: 10 * time.Millisecond, ProbeTimeout: time.Second}, exec
}

func restartCount(exec *host.FakeExec) int {
	count := 0
	for _, call := range exec.Calls {
		if call == restartCall {
			count++
		}
	}
	return count
}

func TestCertRenewWantedOnlyForAFreshGrantOnAController(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	deps, _ := certRenewDeps(t, now)
	if !certRenewWanted(certRenewHost(platformv1.RoleControlPlane, now.Add(-time.Minute)), deps) {
		t.Fatal("a fresh grant on a controller must restart k0s")
	}
	if certRenewWanted(certRenewHost(platformv1.RoleWorkload, now.Add(-time.Minute)), deps) {
		t.Fatal("a worker has no k0s certificates to renew")
	}
	if certRenewWanted(certRenewHost(platformv1.RoleControlPlane, now.Add(-platformv1.CertificateRenewGrantLifetime-time.Second)), deps) {
		t.Fatal("an expired grant must not restart k0s")
	}
	if certRenewWanted(platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}}, deps) {
		t.Fatal("no grant, no restart")
	}
}

func TestRenewCertificatesRestartsOnceAndWaitsForTheNewCertificates(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	deps, exec := certRenewDeps(t, now)
	k0sPKI(t, deps.Root, now.Add(10*24*time.Hour))
	deps.Exec = restartHost{FakeExec: exec, onRestart: func() { k0sPKI(t, deps.Root, now.Add(365*24*time.Hour)) }}
	own := certRenewHost(platformv1.RoleControlPlane, now.Add(-time.Minute))
	grant := own.Annotations[platformv1.AnnotationCertificateRenew]
	if err := renewCertificates(context.Background(), deps, grant); err != nil {
		t.Fatal(err)
	}
	if restartCount(exec) != 1 {
		t.Fatalf("one restart: %v", exec.Calls)
	}
	if certRenewWanted(own, deps) {
		t.Fatal("the same grant must not restart k0s again")
	}
	last := exec.Calls[len(exec.Calls)-1]
	if !strings.HasSuffix(last, "/readyz/etcd") {
		t.Fatalf("the renewal must wait for the local etcd: %v", exec.Calls)
	}
}

func TestRenewCertificatesFailsWhenK0sKeepsTheOldCertificates(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	deps, exec := certRenewDeps(t, now)
	k0sPKI(t, deps.Root, now.Add(10*24*time.Hour))
	own := certRenewHost(platformv1.RoleControlPlane, now.Add(-time.Minute))
	err := renewCertificates(context.Background(), deps, own.Annotations[platformv1.AnnotationCertificateRenew])
	if err == nil || !strings.Contains(err.Error(), "still expires") {
		t.Fatalf("error %v", err)
	}
	if restartCount(exec) != 1 || certRenewWanted(own, deps) {
		t.Fatalf("a failed renewal must not loop restarts for the same grant: %v", exec.Calls)
	}
}

func TestRenewCertificatesReadsTheGrantOfItsHost(t *testing.T) {
	now := time.Now()
	deps, exec := certRenewDeps(t, now)
	deps.Node = "cp-renew-grant"
	k0sPKI(t, deps.Root, now.Add(10*24*time.Hour))
	deps.Exec = restartHost{FakeExec: exec, onRestart: func() { k0sPKI(t, deps.Root, now.Add(365*24*time.Hour)) }}
	h := hostWithRole(deps.Node, platformv1.RoleControlPlane)
	if err := k8sClient.Create(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), &h) })
	if err := RenewCertificates(context.Background(), k8sClient, deps); err != nil || restartCount(exec) != 0 {
		t.Fatalf("no grant: %v %v", err, exec.Calls)
	}
	h.Annotations = map[string]string{platformv1.AnnotationCertificateRenew: now.UTC().Format(time.RFC3339)}
	if err := k8sClient.Update(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := RenewCertificates(context.Background(), k8sClient, deps); err != nil {
			t.Fatal(err)
		}
	}
	if restartCount(exec) != 1 {
		t.Fatalf("one restart per grant: %v", exec.Calls)
	}
}
