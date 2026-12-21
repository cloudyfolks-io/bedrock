package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

// bedrock reset copies the PKI of the old cluster away and removes it before
// k0s reset, so that the next init makes a new authn CA and Secrets key.
func TestResetBacksUpAndRemovesTheBedrockPKI(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{
		"var/lib/bedrock/authn/ca.key":               "old authn CA key",
		"etc/bedrock/encryption/encryption.yaml":     "old Secrets key",
		"etc/bedrock/authn/webhook.kubeconfig":       "old bearer",
		"var/lib/bedrock/depot/v1/amd64/bundle.yaml": "version: v1",
		"var/lib/bedrock/backups/etcd-1.tar.age":     "snapshot",
		host.ClusterIdentityFile:                     `{"k0sCA":"sha256:old"}`,
	} {
		writePKIFile(t, root, rel, content)
	}
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o := resetOptions{yes: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	backups, err := os.ReadDir(filepath.Join(root, host.ResetBackupDir))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups %v %v", backups, err)
	}
	backup := filepath.Join(root, host.ResetBackupDir, backups[0].Name())
	for _, rel := range []string{"var/lib/bedrock/authn/ca.key", "etc/bedrock/encryption/encryption.yaml", "etc/bedrock/authn/webhook.kubeconfig", host.ClusterIdentityFile} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("%s must be removed: %v", rel, err)
		}
		if _, err := os.Stat(filepath.Join(backup, rel)); err != nil {
			t.Fatalf("%s must be in the backup: %v", rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/bedrock/depot")); !os.IsNotExist(err) {
		t.Fatalf("the depot of older releases must be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "var/lib/bedrock/backups/etcd-1.tar.age")); err != nil {
		t.Fatalf("the etcd snapshots must stay: %v", err)
	}
	pki, reset := strings.Index(out.String(), "Bedrock PKI"), strings.Index(out.String(), "k0s reset")
	if pki < 0 || reset < 0 || pki > reset {
		t.Fatalf("the PKI must go before k0s reset:\n%s", out.String())
	}
	// The next init on the host starts clean.
	if err := guardInitPKI(root, filepath.Join(root, "var/lib/k0s"), false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}
