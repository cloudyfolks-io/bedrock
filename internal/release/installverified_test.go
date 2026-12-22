package release

import (
	"os"
	"path/filepath"
	"testing"
)

func installFixture(t *testing.T) (src, dest, sum string) {
	t.Helper()
	src = filepath.Join(t.TempDir(), "src")
	dest = filepath.Join(t.TempDir(), "bin", "tool")
	if err := os.WriteFile(src, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := FileSHA256(src)
	if err != nil {
		t.Fatal(err)
	}
	return src, dest, sum
}

func TestInstallVerifiedReplacesALeftoverOfACutOffRun(t *testing.T) {
	src, dest, sum := installFixture(t)
	os.MkdirAll(filepath.Dir(dest), 0o755)
	os.WriteFile(dest, []byte("old"), 0o755)
	os.WriteFile(dest+".new", []byte("ne"), 0o600)
	if err := InstallVerified(src, dest, sum); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dest)
	info, _ := os.Stat(dest)
	if string(got) != "new" || info.Mode().Perm() != 0o755 {
		t.Fatalf("dest %q mode %v", got, info.Mode())
	}
	if _, err := os.Stat(dest + ".new"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left: %v", err)
	}
}

func TestInstallVerifiedLeavesAnInstalledFile(t *testing.T) {
	src, dest, sum := installFixture(t)
	if err := InstallVerified(src, dest, sum); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(dest)
	if err := InstallVerified(src, dest, sum); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(dest)
	if !os.SameFile(before, after) {
		t.Fatal("a second run must not replace the file")
	}
}

func TestInstallVerifiedRefusesAWrongChecksum(t *testing.T) {
	src, dest, _ := installFixture(t)
	for _, want := range []string{"", "sha256:00"} {
		if err := InstallVerified(src, dest, want); err == nil {
			t.Fatalf("want %q accepted", want)
		}
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest written: %v", err)
	}
}
