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
