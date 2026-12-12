package host

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeHostFile(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func TestBackUpBedrockPKICopiesWithPrivateModesAndRemoves(t *testing.T) {
	root := t.TempDir()
	writeHostFile(t, root, "var/lib/bedrock/authn/ca.key", "old authn CA key", 0o600)
	writeHostFile(t, root, "var/lib/bedrock/authn/ca.crt", "old authn CA", 0o644)
	writeHostFile(t, root, "etc/bedrock/encryption/encryption.yaml", "old Secrets key", 0o600)
	writeHostFile(t, root, "etc/bedrock/backup/host.key", "old host key", 0o600)
	writeHostFile(t, root, ClusterIdentityFile, `{"k0sCA":"sha256:old"}`, 0o600)
	writeHostFile(t, root, "var/lib/bedrock/backups/etcd-1.tar.gz.age", "snapshot", 0o600)
	writeHostFile(t, root, "etc/bedrock/tenant-legs.nft", "table inet bedrock_legs", 0o644)
	now := time.Date(2026, 12, 11, 7, 30, 0, 0, time.FixedZone("x", 3600))
	backup, moved, err := BackUpBedrockPKI(root, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, ResetBackupDir, "20261211T063000Z"); backup != want {
		t.Fatalf("backup %s, want %s", backup, want)
	}
	want := []string{ClusterIdentityFile, "etc/bedrock/encryption", "etc/bedrock/backup", "var/lib/bedrock/authn"}
	if !slices.Equal(moved, want) {
		t.Fatalf("moved %v, want %v", moved, want)
	}
	for _, dir := range []string{filepath.Join(root, ResetBackupDir), backup} {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: mode %v %v, want 0700", dir, info.Mode(), err)
		}
	}
	for rel, mode := range map[string]os.FileMode{"var/lib/bedrock/authn/ca.key": 0o600, "var/lib/bedrock/authn/ca.crt": 0o644, "etc/bedrock/encryption/encryption.yaml": 0o600} {
		info, err := os.Stat(filepath.Join(backup, rel))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("copy of %s: %v %v", rel, info, err)
		}
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("%s must be removed: %v", rel, err)
		}
	}
	for _, kept := range []string{"var/lib/bedrock/backups/etcd-1.tar.gz.age", "etc/bedrock/tenant-legs.nft"} {
		if _, err := os.Stat(filepath.Join(root, kept)); err != nil {
			t.Fatalf("%s must stay: %v", kept, err)
		}
	}
	// A second reset in the same second gets its own directory, and a host
	// without PKI gets none.
	writeHostFile(t, root, "etc/bedrock/audit/policy.yaml", "policy", 0o644)
	second, _, err := BackUpBedrockPKI(root, now)
	if err != nil || second == backup || filepath.Dir(second) != filepath.Dir(backup) {
		t.Fatalf("second backup %s %v", second, err)
	}
	if empty, moved, err := BackUpBedrockPKI(root, now); err != nil || empty != "" || len(moved) != 0 {
		t.Fatalf("nothing to back up: %q %v %v", empty, moved, err)
	}
}

func TestRemoveBedrockClusterStateKeepsTheSnapshotsAndTheDepot(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"var/lib/bedrock/restore.json", "var/lib/bedrock/etcd-ship.json", "var/lib/bedrock/staged/v1/bundle.tar", "var/lib/bedrock/previous/k0s", "var/lib/bedrock/image-unnamed", "var/lib/bedrock/backups/etcd-1.tar.gz.age", "var/lib/bedrock/depot/v1/amd64/bundle.json"} {
		writeHostFile(t, root, rel, "x", 0o600)
	}
	removed, err := RemoveBedrockClusterState(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"var/lib/bedrock/restore.json", "var/lib/bedrock/etcd-ship.json", "var/lib/bedrock/image-unnamed", "var/lib/bedrock/staged", "var/lib/bedrock/previous"}; !slices.Equal(removed, want) {
		t.Fatalf("removed %v, want %v", removed, want)
	}
	for _, kept := range []string{"var/lib/bedrock/backups/etcd-1.tar.gz.age", "var/lib/bedrock/depot/v1/amd64/bundle.json"} {
		if _, err := os.Stat(filepath.Join(root, kept)); err != nil {
			t.Fatalf("%s must stay: %v", kept, err)
		}
	}
}
