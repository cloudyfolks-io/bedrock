package host

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestRemoveOVNDatabasesKeepsTheRaftHeaders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc", "origin", "ovn")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ovnnb_db.db", "ovnsb_db.db", "ovnnb_db.hdr", "ovnsb_db.hdr", "ovnnb_local_config.db"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := RemoveOVNDatabases(root)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{filepath.Join(dir, "ovnnb_db.db"), filepath.Join(dir, "ovnsb_db.db")}) {
		t.Fatalf("removed %v", removed)
	}
	left, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range left {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{"ovnnb_db.hdr", "ovnnb_local_config.db", "ovnsb_db.hdr"}) {
		t.Fatalf("left %v", names)
	}
	if removed, err := RemoveOVNDatabases(t.TempDir()); err != nil || len(removed) != 0 {
		t.Fatalf("a host without OVN: %v %v", removed, err)
	}
}

func TestRemoveOVSDatabaseKeepsTheSystemID(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc", "origin", "openvswitch")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"conf.db", ".conf.db.~lock~", "system-id.conf"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := RemoveOVSDatabase(root)
	if err != nil || len(removed) != 2 {
		t.Fatalf("removed %v, %v", removed, err)
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 1 || left[0].Name() != "system-id.conf" {
		t.Fatalf("left %v, %v", left, err)
	}
	if removed, err := RemoveOVSDatabase(t.TempDir()); err != nil || len(removed) != 0 {
		t.Fatalf("a host without OVS: %v %v", removed, err)
	}
}

func TestRemoveCNIConfigRemovesMultusAndFabric(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"etc/cni/net.d/00-multus.conf", "etc/cni/net.d/multus.d/daemon-config.json", "etc/cni/net.d/01-fabric.conflist", "etc/cni/net.d/10-other.conflist", "etc/cni/multus/net.d/multus.kubeconfig"} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := RemoveCNIConfig(root)
	if err != nil || len(removed) != 4 {
		t.Fatalf("removed %v, %v", removed, err)
	}
	left, err := os.ReadDir(filepath.Join(root, "etc", "cni", "net.d"))
	if err != nil || len(left) != 1 || left[0].Name() != "10-other.conflist" {
		t.Fatalf("left %v, %v", left, err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "cni", "multus")); !os.IsNotExist(err) {
		t.Fatalf("/etc/cni/multus must be gone: %v", err)
	}
}

func TestRemoveRookStateRemovesTheMonitorStores(t *testing.T) {
	root := t.TempDir()
	store := filepath.Join(root, "var", "lib", "rook", "mon-a", "data", "store.db")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	if removed, err := RemoveRookState(root); err != nil || !removed {
		t.Fatalf("removed %v, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(root, "var", "lib", "rook")); !os.IsNotExist(err) {
		t.Fatalf("/var/lib/rook must be gone: %v", err)
	}
	if removed, err := RemoveRookState(root); err != nil || removed {
		t.Fatalf("a host without Rook: %v, %v", removed, err)
	}
}

func TestRemoveImageArchiveKeepsTheBackups(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"var/lib/bedrock/images/dev/amd64/k0s-airgap.tar", "var/lib/bedrock/join-images.json", "var/lib/bedrock/backups/etcd-1.tar.gz.age"} {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := RemoveImageArchive(root)
	if err != nil || len(removed) != 2 {
		t.Fatalf("removed %v, %v", removed, err)
	}
	left, err := os.ReadDir(filepath.Join(root, "var", "lib", "bedrock"))
	if err != nil || len(left) != 1 || left[0].Name() != "backups" {
		t.Fatalf("left %v, %v", left, err)
	}
}
