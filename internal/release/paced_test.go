package release

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Staging a bundle syncs its large files to disk in steps, so their writeback
// does not stall the fsyncs of etcd on the same disk.
func TestExtractAllSyncsLargeFilesInSteps(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 5<<20)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	if err := tw.WriteHeader(&tar.Header{Name: "images/big.tar", Mode: 0o644, Size: int64(len(payload)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	oldEvery, oldSync := pacedSyncEvery, pacedSync
	t.Cleanup(func() { pacedSyncEvery, pacedSync = oldEvery, oldSync })
	pacedSyncEvery = 1 << 20
	syncs := 0
	pacedSync = func(f *os.File) error { syncs++; return f.Sync() }
	dest := t.TempDir()
	if err := extractAll(tar.NewReader(&archive), dest); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "images", "big.tar")); len(got) != len(payload) {
		t.Fatalf("extracted %d bytes, want %d", len(got), len(payload))
	}
	if syncs < 5 {
		t.Fatalf("%d syncs for 5 MiB with a 1 MiB step; want at least 5", syncs)
	}
}

// A bundle holds many files below one step; unsynced, they add up to the
// same burst.
func TestExtractAllSyncsEveryFile(t *testing.T) {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, name := range []string{"images/a.tar", "images/b.tar", "images/c.tar"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 4, Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte("data")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	oldSync := pacedSync
	t.Cleanup(func() { pacedSync = oldSync })
	syncs := 0
	pacedSync = func(f *os.File) error { syncs++; return f.Sync() }
	if err := extractAll(tar.NewReader(&archive), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if syncs != 3 {
		t.Fatalf("%d syncs for 3 files", syncs)
	}
}
