//go:build e2e

package authn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const auditMarker = "audit-export-e2e"

// auditReceiver listens on the host for the export pod and says whether the
// event of the marker arrived with the token.
func auditReceiver(t *testing.T, ip net.IP) (url, ca string, seen *atomic.Bool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{ip}, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp", net.JoinHostPort(ip.String(), "0"), &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	seen = &atomic.Bool{}
	server := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var list struct {
			Items []struct {
				ObjectRef struct{ Name string } `json:"objectRef"`
			} `json:"items"`
		}
		if err != nil || json.Unmarshal(body, &list) != nil || r.Header.Get("Authorization") != "Bearer "+auditMarker {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, item := range list.Items {
			if item.ObjectRef.Name == auditMarker {
				seen.Store(true)
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "https://" + listener.Addr().String() + "/audit", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), seen
}

func nodeIP(t *testing.T, e env) net.IP {
	t.Helper()
	var nodes corev1.NodeList
	if err := e.k8s.List(context.Background(), &nodes); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes.Items {
		for _, address := range node.Status.Addresses {
			if address.Type == corev1.NodeInternalIP {
				return net.ParseIP(address.Address)
			}
		}
	}
	t.Fatal("no node address")
	return nil
}

func setPlatformSetting(t *testing.T, e env, name, value string) {
	t.Helper()
	var setting platformv1.Setting
	if err := e.k8s.Get(context.Background(), client.ObjectKey{Name: name}, &setting); err != nil {
		t.Fatal(err)
	}
	patch := client.MergeFrom(setting.DeepCopy())
	setting.Spec.Value = value
	if err := e.k8s.Patch(context.Background(), &setting, patch); err != nil {
		t.Fatal(err)
	}
}

func apiServerPID(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("pgrep", "-x", "kube-apiserver").Output()
	if err != nil {
		t.Fatalf("find kube-apiserver: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func testAuditExport(t *testing.T, e env) {
	ctx := context.Background()
	before := apiServerPID(t)
	url, ca, seen := auditReceiver(t, nodeIP(t, e))
	token := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "bedrock-audit-export"}, StringData: map[string]string{"token": auditMarker}}
	if err := e.k8s.Create(ctx, token); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		setPlatformSetting(t, e, "audit.export-url", "")
		setPlatformSetting(t, e, "audit.export-ca", "")
		_ = e.k8s.Delete(ctx, token)
	})
	setPlatformSetting(t, e, "audit.export-ca", ca)
	setPlatformSetting(t, e, "audit.export-url", url)

	marker := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: auditMarker}}
	if err := e.k8s.Create(ctx, marker); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.k8s.Delete(ctx, marker) })
	eventually(t, "the event arrives", seen.Load)

	setPlatformSetting(t, e, "audit.export-url", "")
	eventually(t, "the DaemonSet goes", func() bool {
		var set appsv1.DaemonSet
		return apierrors.IsNotFound(e.k8s.Get(ctx, client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-audit-forward"}, &set))
	})
	if after := apiServerPID(t); after != before {
		t.Fatalf("kube-apiserver restarted: process %s became %s", before, after)
	}
}
