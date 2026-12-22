package cli

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

func writePKIFile(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tokenForCA returns a k0s join token that trusts a new CA, and the
// identity of that CA.
func tokenForCA(t *testing.T) (string, string) {
	t.Helper()
	certPEM, _, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: k0s\n  cluster:\n    server: https://10.0.10.10:9443\n    certificate-authority-data: %s\ncontexts:\n- name: k0s\n  context:\n    cluster: k0s\n    user: join\ncurrent-context: k0s\nusers:\n- name: join\n  user:\n    token: abcdef.0123456789abcdef\n",
		base64.StdEncoding.EncodeToString(certPEM))
	var zipped bytes.Buffer
	writer := gzip.NewWriter(&zipped)
	if _, err := writer.Write([]byte(kubeconfig)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	token := base64.StdEncoding.EncodeToString(zipped.Bytes())
	ca, err := k0s.TokenCA(token)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := k0s.CAIdentity(ca)
	if err != nil || !strings.HasPrefix(identity, "sha256:") {
		t.Fatalf("identity %q %v", identity, err)
	}
	if want, _ := k0s.CAIdentity(certPEM); want != identity {
		t.Fatalf("identity %q, want %q", identity, want)
	}
	return token, identity
}

func TestCAIdentityFollowsTheKeyNotTheRenewal(t *testing.T) {
	certPEM, keyPEM, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := k0s.RenewCA(certPEM, keyPEM, time.Now().Add(time.Hour), 24*time.Hour, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a, _ := k0s.CAIdentity(certPEM)
	b, _ := k0s.CAIdentity(renewed)
	c, _ := k0s.CAIdentity(other)
	if a == "" || a != b || a == c {
		t.Fatalf("identities %q %q %q", a, b, c)
	}
}

// The authn CA that a reset of an older release left behind belongs to no
// recorded cluster: a new init must not take it over.
func TestInitRefusesTheAuthnCAOfAnUnknownCluster(t *testing.T) {
	root := t.TempDir()
	writePKIFile(t, root, "var/lib/bedrock/authn/ca.key", "old")
	var warn bytes.Buffer
	err := guardInitPKI(root, filepath.Join(root, "var/lib/k0s"), false, &warn)
	if err == nil || !strings.Contains(err.Error(), "/var/lib/bedrock/authn") || !strings.Contains(err.Error(), "bedrock reset --yes") {
		t.Fatalf("err %v", err)
	}
}

func TestInitRefusesThePKIOfAFinishedCluster(t *testing.T) {
	root := t.TempDir()
	writePKIFile(t, root, "etc/bedrock/encryption/encryption.yaml", "old key")
	if err := writeClusterIdentity(root, clusterIdentity{K0sCA: "sha256:old"}); err != nil {
		t.Fatal(err)
	}
	err := guardInitPKI(root, filepath.Join(root, "var/lib/k0s"), false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "the cluster with the k0s CA sha256:old") {
		t.Fatalf("err %v", err)
	}
}

func TestInitKeepsAPlacedSecretsKeyWithAWarning(t *testing.T) {
	root := t.TempDir()
	writePKIFile(t, root, "etc/bedrock/encryption/encryption.yaml", "placed key")
	var warn bytes.Buffer
	if err := guardInitPKI(root, filepath.Join(root, "var/lib/k0s"), false, &warn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "WARNING: /etc/bedrock/encryption") {
		t.Fatalf("warning %q", warn.String())
	}
	// A re-run of an init that failed after it started k0s needs the record.
	if record, err := readClusterIdentity(root); err != nil || record == nil || record.K0sCA != "" {
		t.Fatalf("record %+v %v", record, err)
	}
}

// An init marks its PKI as its own before k0s runs, so a re-run after a
// failure takes it again, and records the cluster once the API answers.
func TestInitTakesThePKIOfItsOwnUnfinishedRun(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "var/lib/k0s")
	if err := guardInitPKI(root, dataDir, false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if record, err := readClusterIdentity(root); err != nil || record == nil || record.K0sCA != "" {
		t.Fatalf("record %+v %v", record, err)
	}
	writePKIFile(t, root, "var/lib/bedrock/authn/ca.key", "this init")
	if err := guardInitPKI(root, dataDir, false, &bytes.Buffer{}); err != nil {
		t.Fatalf("a re-run must take its own PKI: %v", err)
	}
	certPEM, _, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	writePKIFile(t, root, "var/lib/k0s/pki/ca.crt", string(certPEM))
	var warn bytes.Buffer
	recordInitIdentity(root, dataDir, &warn)
	want, _ := k0s.CAIdentity(certPEM)
	if record, err := readClusterIdentity(root); err != nil || record.K0sCA != want || warn.Len() != 0 {
		t.Fatalf("record %+v %v %q", record, err, warn.String())
	}
	// On an installed node the check does not apply.
	writePKIFile(t, root, "var/lib/k0s/etcd/member", "x")
	if err := guardInitPKI(root, dataDir, false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "var/lib/k0s/etcd")); err != nil {
		t.Fatal(err)
	}
	if err := guardInitPKI(root, dataDir, false, &bytes.Buffer{}); err == nil {
		t.Fatal("after k0s reset the PKI belongs to the old cluster")
	}
}

func TestJoinTakesOnlyThePKIOfTheClusterOfTheToken(t *testing.T) {
	token, identity := tokenForCA(t)
	other, otherIdentity := tokenForCA(t)
	root := t.TempDir()
	writePKIFile(t, root, "etc/bedrock/backup/host.key", "key")
	notRunning := func() bool { return false }
	if err := writeClusterIdentity(root, clusterIdentity{K0sCA: identity}); err != nil {
		t.Fatal(err)
	}
	if err := guardJoinPKI(root, notRunning, token); err != nil {
		t.Fatalf("a join of the same cluster: %v", err)
	}
	err := guardJoinPKI(root, notRunning, other)
	if err == nil || !strings.Contains(err.Error(), identity) || !strings.Contains(err.Error(), "/etc/bedrock/backup") {
		t.Fatalf("a join of another cluster: %v", err)
	}
	if err := guardJoinPKI(root, func() bool { return true }, other); err != nil {
		t.Fatalf("a running node: %v", err)
	}
	if record, _ := readClusterIdentity(root); record.K0sCA != otherIdentity {
		t.Fatalf("record %+v", record)
	}
	// A fresh host records the cluster of the token.
	fresh := t.TempDir()
	if err := guardJoinPKI(fresh, notRunning, token); err != nil {
		t.Fatal(err)
	}
	if record, _ := readClusterIdentity(fresh); record == nil || record.K0sCA != identity {
		t.Fatalf("record %+v", record)
	}
	if _, err := os.Stat(filepath.Join(fresh, host.ClusterIdentityFile)); err != nil {
		t.Fatal(err)
	}
}
