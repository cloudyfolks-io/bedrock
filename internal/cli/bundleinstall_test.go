package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type installBundleFixture struct {
	version string
	arch    string
	os      string
	k0s     string
	k0sData string
	missing string
	rook    []string
}

func defaultInstallBundle() installBundleFixture {
	return installBundleFixture{version: "v0.2.0", arch: runtime.GOARCH, os: "ubuntu-24.04", k0s: "v1.37.1+k0s.0", k0sData: "new-k0s"}
}

func contentSum(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "content")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := release.FileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func buildInstallBundle(t *testing.T, f installBundleFixture) string {
	t.Helper()
	images := []release.BundleImage{{Ref: "quay.io/a/b:2", File: "b.tar"}}
	if f.missing != "" {
		images = append(images, release.BundleImage{Ref: "quay.io/a/c:2", File: f.missing})
	}
	spec, err := sigyaml.Marshal(release.BundleSpec{
		Version: f.version, Arch: f.arch, K0sVersion: f.k0s,
		Images:    images,
		KubectlKo: &release.BundleTool{SHA256: contentSum(t, "new-ko")},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	addons := ""
	if f.rook != nil {
		addons = "addons:\n  - name: rook-ceph\n    versions:\n"
	}
	for _, version := range f.rook {
		addons += fmt.Sprintf("      - version: %q\n", version)
		writeTree(t, dir, map[string]string{
			"release/manifests/addons/rook-ceph/" + version + "/10-app.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: rook\n",
		})
	}
	writeTree(t, dir, map[string]string{
		"bundle.yaml": string(spec),
		"release/release.yaml": fmt.Sprintf("version: %s\nimage: ghcr.io/cloudyfolks-io/bedrock:%s\nk0sVersion: %s\nsupportedOS: [%s]\nk0sChecksums:\n  %s: %s\nbedrockChecksums:\n  %s: %s\n",
			f.version, f.version, f.k0s, f.os, f.arch, contentSum(t, "new-k0s"), f.arch, contentSum(t, "new-bedrock")) + addons,
		"release/images.txt":                  "quay.io/a/b:2\n",
		"release/manifests/00-crds/crds.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n",
		"k0s/k0s":                             f.k0sData,
		"bedrock/bedrock":                     "new-bedrock",
		"fabric/kubectl-ko":                   "new-ko",
		"images/b.tar":                        "image-b",
		"images/k0s-airgap.tar":               "airgap",
	})
	out := filepath.Join(t.TempDir(), "bundle.tar.zst")
	if err := release.PackBundle(dir, out); err != nil {
		t.Fatal(err)
	}
	return out
}

type installHost struct {
	root string
	exec *host.FakeExec
	free uint64
	full string
}

func newInstallHost(t *testing.T, controller bool) *installHost {
	t.Helper()
	unit := "k0sworker.service"
	if controller {
		unit = "k0scontroller.service"
	}
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"etc/os-release": "ID=ubuntu\nVERSION_ID=\"24.04\"\n",
		"etc/systemd/system/bedrock-agent.service": "[Unit]\n",
		"etc/systemd/system/" + unit:               "[Unit]\n",
		"usr/local/bin/k0s":                        "old-k0s",
		"usr/local/bin/bedrock":                    "old-bedrock",
	})
	return &installHost{root: root, free: 100 << 30, exec: &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/bedrock version":    "bedrock v0.1.0\n",
		"/usr/local/bin/k0s status -o json": `{"Version":"v1.36.3+k0s.0"}`,
		"/usr/local/bin/k0s version":        "v1.36.3+k0s.0\n",
	}}}
}

func (h *installHost) install(t *testing.T, bundle string, imagesOnly bool) (int, string, string) {
	t.Helper()
	deps := BundleInstallDeps{Exec: h.exec, Root: h.root, Arch: runtime.GOARCH, DiskSpace: func(path string) (host.Space, error) {
		if h.full != "" && strings.HasSuffix(path, h.full) {
			return host.Space{SizeBytes: 100 << 30}, nil
		}
		return host.Space{FreeBytes: h.free, SizeBytes: 100 << 30}, nil
	}}
	var stdout, stderr bytes.Buffer
	code := runBundleInstall(context.Background(), bundleInstallOptions{file: bundle, imagesOnly: imagesOnly}, deps, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func (h *installHost) files(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(h.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		rel, _ := filepath.Rel(h.root, path)
		files[rel] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func archived(name string) string {
	return filepath.Join("var/lib/bedrock/images/v0.2.0", runtime.GOARCH, name)
}

func assertInstalled(t *testing.T, h *installHost, controller bool) {
	t.Helper()
	files := h.files(t)
	for path, want := range map[string]string{
		archived("b.tar"):          "image-b",
		archived("k0s-airgap.tar"): "airgap",
		"usr/local/bin/k0s":        "new-k0s",
		"usr/local/bin/bedrock":    "new-bedrock",
		"usr/local/bin/kubectl-ko": "new-ko",
	} {
		if files[path] != want {
			t.Errorf("%s = %q, want %q", path, files[path], want)
		}
	}
	if files[archived("bundle.yaml")] == "" {
		t.Error("bundle.yaml is not archived")
	}
	_, kept := files["var/lib/bedrock/release/v0.2.0/manifests/00-crds/crds.yaml"]
	if kept != controller {
		t.Errorf("release directory kept %v, controller %v", kept, controller)
	}
	for path := range files {
		if strings.HasPrefix(path, "var/lib/bedrock/bundle/") || strings.HasSuffix(path, ".part") || strings.HasSuffix(path, ".new") {
			t.Errorf("temporary file left: %s", path)
		}
	}
	for _, call := range h.exec.Calls {
		if strings.Contains(call, "systemctl") {
			t.Errorf("install must restart nothing: %s", call)
		}
	}
}

func TestBundleInstallOnAControllerAndAWorker(t *testing.T) {
	bundle := buildInstallBundle(t, defaultInstallBundle())
	for _, controller := range []bool{true, false} {
		h := newInstallHost(t, controller)
		if code, _, stderr := h.install(t, bundle, false); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
		assertInstalled(t, h, controller)
	}
}

func TestBundleInstallImagesOnlyLeavesTheBinaries(t *testing.T) {
	h := newInstallHost(t, true)
	if code, _, stderr := h.install(t, buildInstallBundle(t, defaultInstallBundle()), true); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	files := h.files(t)
	if files[archived("b.tar")] != "image-b" || files["usr/local/bin/k0s"] != "old-k0s" || files["usr/local/bin/bedrock"] != "old-bedrock" {
		t.Fatalf("files %v", files)
	}
	if _, ok := files["var/lib/bedrock/release/v0.2.0/release.yaml"]; ok {
		t.Fatal("--images-only must not keep the release directory")
	}
}

func TestBundleInstallImagesOnlyNeedsNoRoomForTheBinaries(t *testing.T) {
	h := newInstallHost(t, true)
	h.full = "usr/local/bin"
	if code, _, stderr := h.install(t, buildInstallBundle(t, defaultInstallBundle()), true); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
}

func TestBundleInstallTwiceChangesNothing(t *testing.T) {
	h := newInstallHost(t, true)
	bundle := buildInstallBundle(t, defaultInstallBundle())
	if code, _, stderr := h.install(t, bundle, false); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	paths := []string{archived("b.tar"), archived("bundle.yaml"), "usr/local/bin/k0s", "usr/local/bin/bedrock", "var/lib/bedrock/release/v0.2.0/release.yaml"}
	stat := func() []os.FileInfo {
		infos := make([]os.FileInfo, 0, len(paths))
		for _, path := range paths {
			info, err := os.Stat(filepath.Join(h.root, path))
			if err != nil {
				t.Fatal(err)
			}
			infos = append(infos, info)
		}
		return infos
	}
	before := stat()
	h.exec.Responses["/usr/local/bin/bedrock version"] = "bedrock v0.2.0\n"
	h.exec.Responses["/usr/local/bin/k0s version"] = "v1.37.1+k0s.0\n"
	if code, _, stderr := h.install(t, bundle, false); code != 0 {
		t.Fatalf("second run exit %d: %s", code, stderr)
	}
	for i, info := range stat() {
		if !os.SameFile(before[i], info) {
			t.Errorf("%s was replaced by the second run", paths[i])
		}
	}
	assertInstalled(t, h, true)
}

func TestBundleInstallRepeatsAfterEachCutOff(t *testing.T) {
	bundle := buildInstallBundle(t, defaultInstallBundle())
	cuts := map[string]map[string]string{
		"while unpacking":          {"var/lib/bedrock/bundle/images/b.tar": "ima", "var/lib/bedrock/bundle/bundle.yaml": "vers"},
		"while copying an image":   {archived("b.tar.part"): "ima"},
		"an image without a sync":  {archived("b.tar"): "ima"},
		"before bundle.yaml":       {archived("b.tar"): "image-b", archived("k0s-airgap.tar"): "airgap"},
		"in the release directory": {"var/lib/bedrock/release/v0.2.0.part/release.yaml": "vers"},
		"a changed release":        {"var/lib/bedrock/release/v0.2.0/stale.yaml": "stale"},
		"while writing k0s":        {"usr/local/bin/k0s.new": "new"},
		"after k0s":                {"usr/local/bin/k0s": "new-k0s"},
		"while writing bedrock":    {"usr/local/bin/k0s": "new-k0s", "usr/local/bin/kubectl-ko": "new-ko", "usr/local/bin/bedrock.new": "new"},
	}
	for name, state := range cuts {
		t.Run(name, func(t *testing.T) {
			h := newInstallHost(t, true)
			writeTree(t, h.root, state)
			if code, _, stderr := h.install(t, bundle, false); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			assertInstalled(t, h, true)
			if _, ok := h.files(t)["var/lib/bedrock/release/v0.2.0/stale.yaml"]; ok {
				t.Error("the release directory keeps a file that the bundle does not have")
			}
		})
	}
}

func TestBundleInstallRefusesBeforeAnyChange(t *testing.T) {
	cases := map[string]struct {
		bundle  func(*installBundleFixture)
		host    func(*testing.T, *installHost)
		message string
	}{
		"architecture": {bundle: func(f *installBundleFixture) { f.arch = "riscv64" }, message: "bundle is for riscv64"},
		"not installed by Bedrock": {host: func(t *testing.T, h *installHost) {
			os.Remove(filepath.Join(h.root, "etc/systemd/system/bedrock-agent.service"))
		}, message: "Bedrock did not install this host"},
		"no k0s service": {host: func(t *testing.T, h *installHost) {
			os.Remove(filepath.Join(h.root, "etc/systemd/system/k0scontroller.service"))
		}, message: "Bedrock did not install this host"},
		"operating system": {bundle: func(f *installBundleFixture) { f.os = "debian-13" }, message: "ubuntu-24.04 is not in the supported list"},
		"older release": {host: func(_ *testing.T, h *installHost) {
			h.exec.Responses["/usr/local/bin/bedrock version"] = "bedrock v0.3.0\n"
		}, message: "older than the installed release v0.3.0"},
		"unknown installed release": {host: func(_ *testing.T, h *installHost) {
			h.exec.Responses["/usr/local/bin/bedrock version"] = "bedrock dev\n"
		}, message: "cannot compare"},
		"two k0s minors": {bundle: func(f *installBundleFixture) { f.k0s = "v1.38.0+k0s.0" }, message: "more than one minor version"},
		"k0s stopped, two minors": {bundle: func(f *installBundleFixture) { f.k0s = "v1.38.0+k0s.0" }, host: func(_ *testing.T, h *installHost) {
			h.exec.Errors = map[string]error{"/usr/local/bin/k0s status -o json": errors.New("not running")}
		}, message: "more than one minor version"},
		"no k0s version": {host: func(_ *testing.T, h *installHost) {
			h.exec.Errors = map[string]error{"/usr/local/bin/k0s status -o json": errors.New("not running"), "/usr/local/bin/k0s version": errors.New("no such file")}
		}, message: "cannot read the k0s version"},
		"disk space": {host: func(_ *testing.T, h *installHost) { h.free = 15 << 30 }, message: "not enough free space"},
		"disk space with the images already here": {host: func(t *testing.T, h *installHost) {
			h.free = 15 << 30
			writeTree(t, h.root, map[string]string{archived("b.tar"): "image-b", archived("k0s-airgap.tar"): "airgap"})
		}, message: "not enough free space on /var/lib/bedrock"},
		"disk space for the binaries": {host: func(_ *testing.T, h *installHost) { h.full = "usr/local/bin" }, message: "not enough free space on /usr/local/bin"},
		"an image is missing":         {bundle: func(f *installBundleFixture) { f.missing = "c.tar" }, message: "the bundle has no images/c.tar"},
		"another install runs": {host: func(t *testing.T, h *installHost) {
			unlock, err := lockInstall(h.root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}, message: "another bundle install runs"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fixture := defaultInstallBundle()
			if c.bundle != nil {
				c.bundle(&fixture)
			}
			bundle := buildInstallBundle(t, fixture)
			h := newInstallHost(t, true)
			if c.host != nil {
				c.host(t, h)
			}
			before := h.files(t)
			code, _, stderr := h.install(t, bundle, false)
			if code == 0 || !strings.Contains(stderr, c.message) {
				t.Fatalf("exit %d stderr %q, want %q", code, stderr, c.message)
			}
			after := h.files(t)
			if fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("the host changed: %v", after)
			}
		})
	}
}

func TestBundleInstallRefusesACorruptBinaryBeforeAnyChange(t *testing.T) {
	fixture := defaultInstallBundle()
	fixture.k0sData = "damaged"
	h := newInstallHost(t, true)
	before := h.files(t)
	code, _, stderr := h.install(t, buildInstallBundle(t, fixture), false)
	if code == 0 || !strings.Contains(stderr, "checksum mismatch") {
		t.Fatalf("exit %d stderr %q", code, stderr)
	}
	if after := h.files(t); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("the host changed: %v", after)
	}
}

func TestBundleInstallNeedsRoot(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runBundleInstall(context.Background(), bundleInstallOptions{file: "x"}, BundleInstallDeps{Uid: 1000, Root: t.TempDir()}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "as root") {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}

func TestBundleInstallArguments(t *testing.T) {
	for _, args := range [][]string{{"b.tar.zst", "--images-only"}, {"--images-only", "b.tar.zst"}} {
		o, err := parseBundleInstallFlags(args, &bytes.Buffer{})
		if err != nil || o.file != "b.tar.zst" || !o.imagesOnly {
			t.Fatalf("%v: %+v %v", args, o, err)
		}
	}
	for _, args := range [][]string{{}, {"a", "b"}} {
		if _, err := parseBundleInstallFlags(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	var stderr bytes.Buffer
	if code := bundleCommand(nil, &bytes.Buffer{}, &stderr); code != 2 || !slices.Contains(strings.Fields(stderr.String()), "build|pull|install") {
		t.Fatalf("usage %q", stderr.String())
	}
}

const hostKubectl = "/usr/local/bin/k0s kubectl"

func (h *installHost) answer(kind, items string) {
	h.exec.Responses["/usr/local/bin/k0s kubectl --kubeconfig "+filepath.Join(h.root, "var/lib/k0s/pki/admin.conf")+" --request-timeout=10s get "+kind+".platform.cloudyfolks.io -o json"] = `{"items":[` + items + `]}`
}

// hostRunningRook is a host of a cluster at v0.1.0 before an upgrade.
func hostRunningRook(t *testing.T, controller bool) *installHost {
	h := newInstallHost(t, controller)
	h.answer("addons", `{"metadata":{"name":"rook-ceph"},"status":{"version":"1.20"}}`)
	h.answer("hosts", `{"status":{"agentVersion":"v0.1.0"}},{"status":{"agentVersion":"v0.1.0"}}`)
	h.answer("clusters", `{"status":{"version":"v0.1.0"}}`)
	return h
}

const rookRefused = "add-on rook-ceph runs version 1.20"

func TestBundleInstallRefusesAReleaseWithoutAnInstalledAddonVersion(t *testing.T) {
	fixture := defaultInstallBundle()
	fixture.rook = []string{"1.21", "1.22"}
	bundle := buildInstallBundle(t, fixture)

	h := hostRunningRook(t, true)
	before := h.files(t)
	code, _, stderr := h.install(t, bundle, false)
	if code == 0 || !strings.Contains(stderr, rookRefused) {
		t.Fatalf("exit %d stderr %q", code, stderr)
	}
	if after := h.files(t); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("the host changed: %v", after)
	}

	h = hostRunningRook(t, true)
	code, stdout, stderr := h.install(t, bundle, true)
	if code != 0 || !strings.Contains(stdout, "warning: "+rookRefused) {
		t.Fatalf("--images-only: exit %d stdout %q stderr %q", code, stdout, stderr)
	}

	h = hostRunningRook(t, false)
	if code, _, stderr := h.install(t, bundle, false); code != 0 {
		t.Fatalf("worker: exit %d stderr %q", code, stderr)
	}
	for _, call := range h.exec.Calls {
		if strings.Contains(call, "kubectl") {
			t.Fatalf("a worker has no kubeconfig: %s", call)
		}
	}
}

// The add-ons wait for the end of an upgrade, so nobody could follow a refusal.
func TestBundleInstallOnlyWarnsAfterTheUpgradeHasStarted(t *testing.T) {
	fixture := defaultInstallBundle()
	fixture.rook = []string{"1.21"}
	bundle := buildInstallBundle(t, fixture)
	for name, start := range map[string]func(*installHost){
		"another host is upgraded": func(h *installHost) {
			h.answer("hosts", `{"status":{"agentVersion":"v0.1.0"}},{"status":{"agentVersion":"v0.2.0"}}`)
		},
		"this host runs a release that is not applied": func(h *installHost) {
			h.answer("clusters", `{"status":{"version":"v0.0.9"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := hostRunningRook(t, true)
			start(h)
			code, stdout, stderr := h.install(t, bundle, false)
			if code != 0 || !strings.Contains(stdout, "warning: "+rookRefused) {
				t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
			}
			assertInstalled(t, h, true)
		})
	}
}

func TestBundleInstallTakesAReleaseWithTheInstalledAddonVersion(t *testing.T) {
	fixture := defaultInstallBundle()
	fixture.rook = []string{"1.20", "1.21"}
	h := hostRunningRook(t, true)
	code, stdout, stderr := h.install(t, buildInstallBundle(t, fixture), false)
	if code != 0 || strings.Contains(stdout, "warning") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	assertInstalled(t, h, true)
}

// A controller that is repaired has no API server.
func TestBundleInstallGoesOnWithoutAnAPIServer(t *testing.T) {
	h := newInstallHost(t, true)
	h.exec.ErrorPrefixes = map[string]error{hostKubectl: errors.New("connection refused")}
	code, stdout, stderr := h.install(t, buildInstallBundle(t, defaultInstallBundle()), false)
	if code != 0 || !strings.Contains(stdout, "warning: cannot read the add-ons") || !strings.Contains(stdout, "connection refused") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	assertInstalled(t, h, true)
}
