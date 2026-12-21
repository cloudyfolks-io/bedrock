package release

import (
	"os"
	"path/filepath"
	"testing"
)

func writeInspectBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{
		"bundle.yaml":          "version: v0.2.0\narch: amd64\nk0sVersion: v1.36.3+k0s.0\n",
		"release/release.yaml": "version: v0.2.0\nsupportedOS: [ubuntu-24.04]\n",
		"images/a.tar":         "aaaa",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "bundle.tar.zst")
	if err := PackBundle(dir, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInspectBundleReadsSpecsAndSizesWithoutUnpacking(t *testing.T) {
	path := writeInspectBundle(t)
	before, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	got, err := InspectBundle(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Arch != "amd64" || got.Release.Version != "v0.2.0" || len(got.Release.SupportedOS) != 1 {
		t.Fatalf("contents %+v", got)
	}
	if got.Sizes["images/a.tar"] != 4 || got.Size <= 4 {
		t.Fatalf("sizes %v total %d", got.Sizes, got.Size)
	}
	after, _ := os.ReadDir(filepath.Dir(path))
	if len(after) != len(before) {
		t.Fatalf("inspect wrote files: %v", after)
	}
}

func TestInspectBundleRefusesATruncatedOrForeignArchive(t *testing.T) {
	path := writeInspectBundle(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw[:len(raw)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectBundle(path); err == nil {
		t.Fatal("a cut-off archive must be refused")
	}
	empty := filepath.Join(t.TempDir(), "empty.tar.zst")
	if err := PackBundle(t.TempDir(), empty); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectBundle(empty); err == nil {
		t.Fatal("an archive without bundle.yaml must be refused")
	}
}
