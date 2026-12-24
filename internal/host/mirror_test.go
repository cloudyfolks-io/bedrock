package host

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMirrorFiles(t *testing.T) {
	files := MirrorFiles("https://mirror.example.com")
	if !strings.Contains(files["cri-registry.toml"], `config_path = "/etc/k0s/containerd.d/certs.d"`) {
		t.Fatalf("cri-registry.toml %q", files["cri-registry.toml"])
	}
	hosts := files["certs.d/_default/hosts.toml"]
	if !strings.Contains(hosts, `[host."https://mirror.example.com"]`) || !strings.Contains(hosts, `capabilities = ["pull", "resolve"]`) {
		t.Fatalf("hosts.toml %q", hosts)
	}
	if strings.Contains(files["cri-registry.toml"], "version = 2") {
		t.Fatal("drop-in must not pin the v2 format")
	}
}

func TestEnsureMirrorWritesFiles(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirror(root, "https://m.example"); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"etc/k0s/containerd.d/cri-registry.toml", "etc/k0s/containerd.d/certs.d/_default/hosts.toml"} {
		info, err := os.Stat(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("%s mode %o", rel, info.Mode().Perm())
		}
	}
	if err := EnsureMirror(root, "https://m.example"); err != nil {
		t.Fatal("second run must succeed")
	}
}

func TestMirrorFilesForWritesOnePerRegistry(t *testing.T) {
	files := MirrorFilesFor([]Mirror{{Registry: "_default", Endpoint: "https://m.example"}, {Registry: "quay.io", Endpoint: "https://q.example"}})
	if len(files) != 3 {
		t.Fatalf("files %v", files)
	}
	if !strings.Contains(files["certs.d/quay.io/hosts.toml"], `[host."https://q.example"]`) {
		t.Fatalf("quay hosts %q", files["certs.d/quay.io/hosts.toml"])
	}
	if MirrorFiles("https://m.example")["certs.d/_default/hosts.toml"] != files["certs.d/_default/hosts.toml"] {
		t.Fatal("single-mirror form must match the _default entry")
	}
}

func TestMirrorFilesForNoMirrors(t *testing.T) {
	if files := MirrorFilesFor(nil); len(files) != 0 {
		t.Fatalf("no mirrors must give no files, got %v", files)
	}
}

func TestEnsureMirrorsLeavesUnchangedFilesAlone(t *testing.T) {
	root := t.TempDir()
	mirrors := []Mirror{{Registry: "_default", Endpoint: "https://m.example"}}
	if err := EnsureMirrors(root, mirrors); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	paths := []string{filepath.Join(root, "etc/k0s/containerd.d/cri-registry.toml"), filepath.Join(root, "etc/k0s/containerd.d/certs.d/_default/hosts.toml"), filepath.Join(root, "etc/k0s/containerd.d/certs.d/_default", RegistryMarker)}
	for _, path := range paths {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := EnsureMirrors(root, mirrors); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Fatalf("%s was rewritten; k0s reloads containerd on every change in containerd.d", path)
		}
	}
}

func TestEnsureMirrorsRemovesStaleRegistries(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirrors(root, []Mirror{{Registry: "_default", Endpoint: "https://m.example"}, {Registry: "quay.io", Endpoint: "https://q.example"}}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureMirrors(root, []Mirror{{Registry: "_default", Endpoint: "https://m.example"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/k0s/containerd.d/certs.d/quay.io")); !os.IsNotExist(err) {
		t.Fatalf("a removed mirror must be deleted, stat error %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/k0s/containerd.d/certs.d/_default/hosts.toml")); err != nil {
		t.Fatalf("the kept mirror must stay: %v", err)
	}
}

const labOfflineHosts = "server = \"https://127.0.0.1:1\"\n"

func certsDir(root string) string {
	return filepath.Join(root, "etc/k0s/containerd.d/certs.d")
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEnsureMirrorsMarksWhatItWrites(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirrors(root, []Mirror{{Registry: "_default", Endpoint: "https://m.example"}}); err != nil {
		t.Fatal(err)
	}
	marker := readTestFile(t, filepath.Join(certsDir(root), "_default", RegistryMarker))
	if !strings.Contains(marker, `registry = "_default"`) {
		t.Fatalf("marker %q", marker)
	}
}

// Round 7 F1: with no mirror configured the agent deleted the admin's
// air-gap _default block. Directories without the marker are never removed.
func TestEnsureMirrorsLeavesHandWrittenDirsAlone(t *testing.T) {
	for name, mirrors := range map[string][]Mirror{
		"no mirror":    nil,
		"other mirror": {{Registry: "quay.io", Endpoint: "https://q.example"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			writeTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml"), labOfflineHosts)
			writeTestFile(t, filepath.Join(certsDir(root), "registry.corp/ca.crt"), "pem")
			for i := 0; i < 2; i++ {
				if err := EnsureMirrors(root, mirrors); err != nil {
					t.Fatal(err)
				}
			}
			if got := readTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml")); got != labOfflineHosts {
				t.Fatalf("hand-written _default changed: %q", got)
			}
			if got := readTestFile(t, filepath.Join(certsDir(root), "registry.corp/ca.crt")); got != "pem" {
				t.Fatalf("hand-written registry.corp changed: %q", got)
			}
			if _, err := os.Stat(filepath.Join(certsDir(root), "_default", RegistryMarker)); !os.IsNotExist(err) {
				t.Fatalf("a hand-written dir must not be marked: %v", err)
			}
		})
	}
}

func TestEnsureMirrorsReportsHandWrittenConfiguredRegistry(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml"), labOfflineHosts)
	mirrors := []Mirror{{Registry: "_default", Endpoint: "https://m.example"}, {Registry: "quay.io", Endpoint: "https://q.example"}}
	err := EnsureMirrors(root, mirrors)
	var handWritten *HandWrittenRegistriesError
	if !errors.As(err, &handWritten) || len(handWritten.Registries) != 1 || handWritten.Registries[0] != "_default" {
		t.Fatalf("want a hand-written _default report, got %v", err)
	}
	if !strings.Contains(err.Error(), filepath.Join(certsDir(root), "_default")) {
		t.Fatalf("message must name the directory: %v", err)
	}
	if got := readTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml")); got != labOfflineHosts {
		t.Fatalf("hand-written _default changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "quay.io", RegistryMarker)); err != nil {
		t.Fatalf("the other mirror must still be written: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(certsDir(root), "_default")); err != nil {
		t.Fatal(err)
	}
	if err := EnsureMirrors(root, mirrors); err != nil {
		t.Fatalf("after the admin removed the dir: %v", err)
	}
	if got := readTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml")); !strings.Contains(got, "https://m.example") {
		t.Fatalf("_default %q", got)
	}
}

func TestEnsureMirrorsAdoptsMatchingUnmarkedDir(t *testing.T) {
	root := t.TempDir()
	hosts := filepath.Join(certsDir(root), "_default/hosts.toml")
	writeTestFile(t, hosts, MirrorFiles("https://m.example")["certs.d/_default/hosts.toml"])
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(hosts, old, old); err != nil {
		t.Fatal(err)
	}
	if err := EnsureMirror(root, "https://m.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "_default", RegistryMarker)); err != nil {
		t.Fatalf("a matching dir must be adopted: %v", err)
	}
	if info, _ := os.Stat(hosts); !info.ModTime().Equal(old) {
		t.Fatal("adoption must not rewrite hosts.toml")
	}
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "_default")); !os.IsNotExist(err) {
		t.Fatalf("an adopted dir is removed with its mirror: %v", err)
	}
}

func TestEnsureMirrorsDoesNotAdoptDirWithMoreFiles(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml"), MirrorFiles("https://m.example")["certs.d/_default/hosts.toml"])
	writeTestFile(t, filepath.Join(certsDir(root), "_default/ca.crt"), "pem")
	var handWritten *HandWrittenRegistriesError
	if err := EnsureMirror(root, "https://m.example"); !errors.As(err, &handWritten) {
		t.Fatalf("want a hand-written report, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "_default", RegistryMarker)); !os.IsNotExist(err) {
		t.Fatalf("must not be marked: %v", err)
	}
}

func TestEnsureMirrorsChangeAndRemoveOnlyMarked(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(certsDir(root), "docker.io/hosts.toml"), labOfflineHosts)
	if err := EnsureMirror(root, "https://a.example"); err != nil {
		t.Fatal(err)
	}
	// A new agent process sees only the disk: the marker carries ownership.
	if err := EnsureMirror(root, "https://b.example"); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml")); !strings.Contains(got, "https://b.example") || strings.Contains(got, "a.example") {
		t.Fatalf("changed mirror %q", got)
	}
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "_default")); !os.IsNotExist(err) {
		t.Fatalf("Bedrock's dir must be removed with its mirror: %v", err)
	}
	if got := readTestFile(t, filepath.Join(certsDir(root), "docker.io/hosts.toml")); got != labOfflineHosts {
		t.Fatalf("hand-written docker.io changed: %q", got)
	}
}

func TestEnsureMirrorsLeavesDirWhoseMarkerTheAdminRemoved(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirror(root, "https://m.example"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(certsDir(root), "_default")
	if err := os.Remove(filepath.Join(dir, RegistryMarker)); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, "hosts.toml"), labOfflineHosts)
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, filepath.Join(dir, "hosts.toml")); got != labOfflineHosts {
		t.Fatalf("hosts.toml %q", got)
	}
}

func TestEnsureMirrorsTrustsARegistryWithItsCA(t *testing.T) {
	root := t.TempDir()
	trusted := []Mirror{{Registry: "registry.example.com", CA: "pem-1\n"}}
	if err := EnsureMirrors(root, trusted); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(certsDir(root), "registry.example.com")
	if got := readTestFile(t, filepath.Join(dir, "hosts.toml")); got != "server = \"https://registry.example.com\"\nca = \"ca.crt\"\n" {
		t.Fatalf("hosts.toml %q", got)
	}
	if got := readTestFile(t, filepath.Join(dir, "ca.crt")); got != "pem-1\n" {
		t.Fatalf("ca.crt %q", got)
	}
	trusted[0].CA = "pem-2\n"
	if err := EnsureMirrors(root, trusted); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, filepath.Join(dir, "ca.crt")); got != "pem-2\n" {
		t.Fatalf("renewed ca.crt %q", got)
	}
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the entry of a registry no longer configured must go: %v", err)
	}
}

func TestEnsureMirrorsKeepsAHandWrittenEntryOfTheTrustedRegistry(t *testing.T) {
	root := t.TempDir()
	hosts := filepath.Join(certsDir(root), "registry.example.com/hosts.toml")
	writeTestFile(t, hosts, labOfflineHosts)
	var handWritten *HandWrittenRegistriesError
	if err := EnsureMirrors(root, []Mirror{{Registry: "registry.example.com", CA: "pem"}}); !errors.As(err, &handWritten) {
		t.Fatalf("want a hand-written report, got %v", err)
	}
	if got := readTestFile(t, hosts); got != labOfflineHosts {
		t.Fatalf("hand-written entry changed: %q", got)
	}
}

// k0s restarts containerd when a drop-in changes, so the path to certs.d is
// there before the first registry entry.
func TestEnsureMirrorsAlwaysWritesTheRegistryPath(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, filepath.Join(root, "etc/k0s/containerd.d/cri-registry.toml")); got != MirrorFiles("x")["cri-registry.toml"] {
		t.Fatalf("cri-registry.toml %q", got)
	}
}

// init and join write the mirror only; the agent owns the other entries and
// does not apply them again after a second init.
func TestEnsureMirrorKeepsTheOtherEntries(t *testing.T) {
	root := t.TempDir()
	if err := EnsureMirrors(root, []Mirror{{Registry: "registry.example.com", CA: "pem"}}); err != nil {
		t.Fatal(err)
	}
	if err := EnsureMirror(root, "https://m.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "registry.example.com/ca.crt")); err != nil {
		t.Fatal(err)
	}
}

func upstreamMirror() Mirror {
	return Mirror{
		Registry: "docker.io", Endpoint: "https://registry.example.com/v2/mirrors/dockerhub",
		Authorization: "Basic aG9zdHM6cHc=", CA: "pem\n", Fallback: "https://m.example",
	}
}

func TestMirrorOfAnUpstreamComesBeforeTheClusterMirror(t *testing.T) {
	want := `[host."https://registry.example.com/v2/mirrors/dockerhub"]
capabilities = ["pull", "resolve"]
override_path = true
ca = "ca.crt"
dial_timeout = "3s"
[host."https://registry.example.com/v2/mirrors/dockerhub".header]
Authorization = "Basic aG9zdHM6cHc="
[host."https://m.example"]
capabilities = ["pull", "resolve"]
`
	if got := hostsTOML(upstreamMirror()); got != want {
		t.Fatalf("hosts.toml\n%s", got)
	}
	// A public certificate needs no CA, and the upstream itself stays the
	// last one: containerd adds it.
	public := upstreamMirror()
	public.CA, public.Fallback = "", ""
	if got := hostsTOML(public); strings.Contains(got, "ca =") || strings.Contains(got, "server") || strings.Count(got, "capabilities") != 1 {
		t.Fatalf("hosts.toml\n%s", got)
	}
}

func TestOnlyRootReadsThePasswordOfAMirror(t *testing.T) {
	root := t.TempDir()
	mirror := upstreamMirror()
	open := mirror
	open.Authorization = ""
	hosts := filepath.Join(certsDir(root), "docker.io/hosts.toml")
	for _, step := range []struct {
		entry Mirror
		mode  os.FileMode
	}{{open, 0o644}, {mirror, 0o600}, {mirror, 0o600}} {
		if err := EnsureMirrors(root, []Mirror{step.entry}); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(hosts)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != step.mode {
			t.Fatalf("mode %o, want %o", info.Mode().Perm(), step.mode)
		}
	}
	if err := EnsureMirrors(root, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(hosts)); !os.IsNotExist(err) {
		t.Fatalf("the entry of a removed mirror stays: %v", err)
	}
}

// A directory of one upstream takes it away from _default, so a hand-written
// _default, such as the one of a site without internet, keeps every pull.
func TestNoMirrorOfAnUpstreamBesideAHandWrittenDefault(t *testing.T) {
	root := t.TempDir()
	entries := []Mirror{upstreamMirror(), {Registry: "registry.example.com", CA: "pem"}}
	if err := EnsureMirrors(root, entries); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(certsDir(root), "_default/hosts.toml"), labOfflineHosts)
	err := EnsureMirrors(root, entries)
	var handWritten *HandWrittenRegistriesError
	if !errors.As(err, &handWritten) || handWritten.Mirrors() || !strings.Contains(err.Error(), "docker.io") {
		t.Fatalf("want a report, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "docker.io")); !os.IsNotExist(err) {
		t.Fatalf("the mirror shadows the hand-written _default: %v", err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "registry.example.com/ca.crt")); err != nil {
		t.Fatal(err)
	}
	// The _default that Bedrock wrote is no such thing.
	root = t.TempDir()
	if err := EnsureMirrors(root, append(entries, Mirror{Registry: "_default", Endpoint: "https://m.example"})); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(certsDir(root), "docker.io/hosts.toml")); err != nil {
		t.Fatal(err)
	}
}
