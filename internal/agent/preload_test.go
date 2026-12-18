package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/depot"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type fakeContainerd struct {
	calls    []string
	images   map[string][]string
	present  []string
	targets  map[string]string
	failures map[string]error
}

func imageListing(names []string, targets map[string]string) string {
	lines := []string{"REF TYPE DIGEST SIZE PLATFORMS LABELS"}
	for _, name := range names {
		target, overridden := targets[name]
		if !overridden {
			target = pinnedDigest(name, names)
		}
		if target == "" {
			target = "sha256:" + strings.Repeat("0", 64)
		}
		lines = append(lines, name+" application/vnd.oci.image.index.v1+json "+target+" 1.2 MiB linux/amd64 -")
	}
	return strings.Join(lines, "\n") + "\n"
}

// pinnedDigest returns the digest a name resolves to when imported from its pinned ref: its own, or its repository's digest name's.
func pinnedDigest(name string, names []string) string {
	if _, digest, pinned := strings.Cut(name, "@"); pinned {
		return digest
	}
	repository := name[:strings.LastIndex(name, ":")]
	for _, other := range names {
		if digestName, digest, pinned := strings.Cut(other, "@"); pinned && digestName == repository {
			return digest
		}
	}
	return ""
}

func (f *fakeContainerd) Run(_ context.Context, name string, args ...string) (string, error) {
	call := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.calls = append(f.calls, call)
	if err, ok := f.failures[call]; ok {
		return "", err
	}
	switch {
	case call == "/usr/local/bin/k0s ctr --namespace k8s.io images ls --quiet":
		return strings.Join(f.present, "\n") + "\n", nil
	case call == "/usr/local/bin/k0s ctr --namespace k8s.io images ls":
		return imageListing(f.present, f.targets), nil
	case strings.HasPrefix(call, "/usr/local/bin/k0s ctr --namespace k8s.io images label "):
		return "", nil
	case strings.HasPrefix(call, "/usr/local/bin/k0s ctr --namespace k8s.io images import "):
		f.present = append(f.present, f.images[filepath.Base(strings.TrimPrefix(call, "/usr/local/bin/k0s ctr --namespace k8s.io images import "))]...)
		return "", nil
	}
	return "", fmt.Errorf("no fake response for %q", call)
}

type preloadFixture struct {
	env       StepEnv
	depotRoot string
	nodeRoot  string
	server    *httptest.Server
	container *fakeContainerd
}

const pinnedImage = "quay.io/a/b:1@sha256:1111111111111111111111111111111111111111111111111111111111111111"

func newPreloadFixture(t *testing.T) preloadFixture {
	t.Helper()
	depotRoot := t.TempDir()
	bundle := depot.BundleDir(depotRoot, "v0.3.0", runtime.GOARCH)
	imageFile := release.ImageFileName(pinnedImage)
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{"k0s/k0s": "new k0s", "bedrock/bedrock": "new bedrock", "images/" + imageFile: imageLayout(t, names...), "images/k0s-airgap.tar": "airgap"} {
		writeFixtureFile(t, filepath.Join(bundle, path), content)
	}
	spec, err := sigyaml.Marshal(release.BundleSpec{Version: "v0.3.0", Arch: runtime.GOARCH, Images: []release.BundleImage{{Ref: pinnedImage, File: imageFile}}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(bundle, release.BundleFileName), string(spec))
	server := httptest.NewServer(depot.Handler(depotRoot))
	t.Cleanup(server.Close)
	k0sSum, _ := release.FileSHA256(filepath.Join(bundle, "k0s/k0s"))
	bedrockSum, _ := release.FileSHA256(filepath.Join(bundle, "bedrock/bedrock"))
	airgapSum, _ := release.FileSHA256(filepath.Join(bundle, "images/k0s-airgap.tar"))
	nodeRoot := t.TempDir()
	writeFixtureFile(t, filepath.Join(nodeRoot, "usr/local/bin/k0s"), "old k0s")
	container := &fakeContainerd{images: map[string][]string{imageFile: names, "k0s-airgap.tar": {"docker.io/k0sproject/pause:3.10"}}}
	deps := newDeps(nil, metav1.Now().Time)
	deps.Exec = container
	deps.Root = nodeRoot
	deps.HTTP = server.Client()
	target := v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "v0.3.0"}, Spec: v1alpha1.ReleaseSpec{Version: "v0.3.0", K0sChecksums: map[string]string{runtime.GOARCH: k0sSum}, BedrockChecksums: map[string]string{runtime.GOARCH: bedrockSum}, K0sAirgapChecksums: map[string]string{runtime.GOARCH: airgapSum}, Images: []string{pinnedImage}}}
	upgrade := v1alpha1.NodeUpgrade{Spec: v1alpha1.NodeUpgradeSpec{Node: "node-a", Version: "v0.3.0", From: "v0.2.0", Depot: depot.BundleURL(server.URL, "v0.3.0", runtime.GOARCH), Attempt: 1}}
	return preloadFixture{env: StepEnv{Deps: deps, Upgrade: upgrade, Target: target}, depotRoot: depotRoot, nodeRoot: nodeRoot, server: server, container: container}
}

// imageLayout is an image tarball whose index.json names the given images, as release.PullLayout writes it.
func imageLayout(t *testing.T, names ...string) string {
	t.Helper()
	var manifests []string
	for _, name := range names {
		manifests = append(manifests, fmt.Sprintf(`{"annotations":{"io.containerd.image.name":%q,"org.opencontainers.image.ref.name":%q}}`, name, name))
	}
	return string(tarWith(t, "index.json", `{"manifests":[`+strings.Join(manifests, ",")+`]}`))
}

func writeFixtureFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFixtureFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPreloadStagesBinariesAndImages(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	outcome, err := preload(context.Background(), fixture.env)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(fixture.nodeRoot, "var/lib/bedrock/staged/v0.3.0")
	if readFixtureFile(t, filepath.Join(staged, "k0s")) != "new k0s" || readFixtureFile(t, filepath.Join(staged, "bedrock")) != "new bedrock" {
		t.Fatal("binaries not staged")
	}
	info, err := os.Stat(filepath.Join(staged, "bedrock"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("staged bedrock must be executable: %v", err)
	}
	if readFixtureFile(t, filepath.Join(fixture.nodeRoot, "var/lib/bedrock/previous/k0s")) != "old k0s" {
		t.Fatal("the running k0s must be kept as previous/k0s")
	}
	imports := 0
	for _, call := range fixture.container.calls {
		if strings.Contains(call, " images import ") {
			imports++
		}
	}
	if imports != 2 {
		t.Fatalf("expected the image and the k0s airgap tarball to be imported: %v", fixture.container.calls)
	}
	if entries, _ := os.ReadDir(filepath.Join(staged, "images")); len(entries) != 0 {
		t.Fatalf("imported tarballs must be removed, left %v", entries)
	}
	if outcome.Message != "k0s, bedrock and 1 images staged" {
		t.Fatalf("message %q", outcome.Message)
	}
}

func TestPreloadSkipsImagesAlreadyPresent(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	names, _ := release.ContainerdNames(pinnedImage)
	fixture.container.present = names
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	for _, call := range fixture.container.calls {
		if strings.HasSuffix(call, release.ImageFileName(pinnedImage)) {
			t.Fatalf("a present image must not be imported again: %v", fixture.container.calls)
		}
	}
}

func TestPreloadKeepsTheFirstPrevious(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "var/lib/bedrock/previous/k0s"), "k0s before the upgrade")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	if got := readFixtureFile(t, filepath.Join(fixture.nodeRoot, "var/lib/bedrock/previous/k0s")); got != "k0s before the upgrade" {
		t.Fatalf("previous/k0s must never be overwritten, got %q", got)
	}
}

func TestPreloadWithoutContainersStagesBinariesOnly(t *testing.T) {
	fixture := newPreloadFixture(t)
	outcome, err := preload(context.Background(), fixture.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.container.calls) != 0 || outcome.Message != "k0s and bedrock staged" {
		t.Fatalf("calls %v message %q", fixture.container.calls, outcome.Message)
	}
}

func TestPreloadRejectsABadChecksum(t *testing.T) {
	fixture := newPreloadFixture(t)
	fixture.env.Target.Spec.K0sChecksums[runtime.GOARCH] = "sha256:" + strings.Repeat("0", 64)
	_, err := preload(context.Background(), fixture.env)
	if err == nil || !strings.Contains(err.Error(), "sha256:"+strings.Repeat("0", 64)) {
		t.Fatalf("error %v must name the wanted digest", err)
	}
	if _, err := os.Stat(filepath.Join(fixture.nodeRoot, "var/lib/bedrock/staged/v0.3.0/k0s")); !os.IsNotExist(err) {
		t.Fatal("a k0s binary with a wrong checksum must not stay staged")
	}
}

func TestPreloadRejectsATamperedAirgap(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	fixture.env.Target.Spec.K0sAirgapChecksums[runtime.GOARCH] = "sha256:" + strings.Repeat("0", 64)
	if _, err := preload(context.Background(), fixture.env); err == nil || !strings.Contains(err.Error(), "sha256:"+strings.Repeat("0", 64)) {
		t.Fatalf("error %v must name the wanted airgap digest", err)
	}
	for _, call := range fixture.container.calls {
		if strings.Contains(call, " images import ") {
			t.Fatalf("nothing may be imported after a bad airgap checksum: %v", fixture.container.calls)
		}
	}
}

func TestPreloadRejectsADepotImageOutsideTheRelease(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	fixture.env.Target.Spec.Images = []string{"quay.io/a/other:1"}
	if _, err := preload(context.Background(), fixture.env); err == nil || !strings.Contains(err.Error(), "is not in release") {
		t.Fatalf("error %v must reject the image the release does not name", err)
	}
	for _, call := range fixture.container.calls {
		if strings.Contains(call, " images ") {
			t.Fatalf("no image may be listed or imported from a rejected bundle.yaml: %v", fixture.container.calls)
		}
	}
}

func TestPreloadRejectsATarballThatNamesAnotherImage(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	poisoned := imageLayout(t, append(names, "registry.k8s.io/pause:3.10")...)
	writeFixtureFile(t, filepath.Join(depot.BundleDir(fixture.depotRoot, "v0.3.0", runtime.GOARCH), "images", release.ImageFileName(pinnedImage)), poisoned)
	if _, err := preload(context.Background(), fixture.env); err == nil || !strings.Contains(err.Error(), `names image "registry.k8s.io/pause:3.10"`) {
		t.Fatalf("error %v must name the image the release does not list", err)
	}
	for _, call := range fixture.container.calls {
		if strings.Contains(call, " images import ") && strings.Contains(call, release.ImageFileName(pinnedImage)) {
			t.Fatalf("a tarball that names another image must not be imported: %v", fixture.container.calls)
		}
	}
}

func TestPreloadFailsWhenAnImageStaysMissing(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	fixture.container.images[release.ImageFileName(pinnedImage)] = nil
	_, err := preload(context.Background(), fixture.env)
	if err == nil || !strings.Contains(err.Error(), "quay.io/a/b@sha256:1111") {
		t.Fatalf("error %v must name the missing image", err)
	}
}

func TestPreloadFailsWhenAnImageHasAnotherDigest(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	other := "sha256:" + strings.Repeat("9", 64)
	fixture.container.targets = map[string]string{"quay.io/a/b@sha256:" + strings.Repeat("1", 64): other}
	_, err := preload(context.Background(), fixture.env)
	if err == nil || !strings.Contains(err.Error(), pinnedImage) || !strings.Contains(err.Error(), other) {
		t.Fatalf("error %v must name the image and the digest containerd holds", err)
	}
}

func TestPreloadArchivesTargetTarballsOutsideK0s(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	imageFile := release.ImageFileName(pinnedImage)
	names, _ := release.ContainerdNames(pinnedImage)
	if readFixtureFile(t, archiveFile(fixture.nodeRoot, "v0.3.0", imageFile)) != imageLayout(t, names...) {
		t.Fatal("the target image tarball must be kept in the archive")
	}
	if readFixtureFile(t, archiveFile(fixture.nodeRoot, "v0.3.0", "k0s-airgap.tar")) != "airgap" {
		t.Fatal("the target airgap tarball must be kept in the archive")
	}
	if !exists(archiveFile(fixture.nodeRoot, "v0.3.0", release.BundleFileName)) {
		t.Fatal("the bundle manifest must be kept in the archive")
	}
	if exists(filepath.Join(fixture.nodeRoot, k0sImagesDir)) {
		t.Fatal("preload must not write into the k0s images directory")
	}
}

func TestPreloadPinsTheImportedImages(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	want := "/usr/local/bin/k0s ctr --namespace k8s.io images label quay.io/a/b@sha256:" + strings.Repeat("1", 64) + " io.cri-containerd.pinned=pinned"
	if !slices.Contains(fixture.container.calls, want) {
		t.Fatalf("the imported image must be pinned: %v", fixture.container.calls)
	}
}

type imageListingExec func(context.Context, string, ...string) (string, error)

func (execute imageListingExec) Run(ctx context.Context, name string, args ...string) (string, error) {
	return execute(ctx, name, args...)
}

func TestWaitForImagesRequiresImportedDigests(t *testing.T) {
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	replies := []string{
		imageListing(names[:1], nil),
		imageListing(names, map[string]string{names[1]: "sha256:" + strings.Repeat("2", 64)}),
		imageListing(names, nil),
	}
	calls := 0
	execute := imageListingExec(func(_ context.Context, binary string, args ...string) (string, error) {
		if binary != "/custom/k0s" || !slices.Equal(args, []string{"ctr", "--namespace", "k8s.io", "images", "ls"}) {
			t.Fatalf("unexpected command %s %v", binary, args)
		}
		if calls >= len(replies) {
			t.Fatal("the wait continued after the expected image was present")
		}
		reply := replies[calls]
		calls++
		return reply, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := WaitForImages(ctx, execute, "/custom/k0s", []string{pinnedImage}, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if calls != len(replies) {
		t.Fatalf("image listing checks %d, want %d", calls, len(replies))
	}
}

func TestRequireImagesRejectsATagPointingAtOtherContent(t *testing.T) {
	names, err := release.ContainerdNames(pinnedImage)
	if err != nil {
		t.Fatal(err)
	}
	listing := imageListing(names, map[string]string{names[0]: "sha256:" + strings.Repeat("2", 64)})
	execute := imageListingExec(func(context.Context, string, ...string) (string, error) { return listing, nil })
	err = requireImages(context.Background(), execute, "/custom/k0s", []string{pinnedImage})
	if err == nil || !strings.Contains(err.Error(), names[0]+" points to") {
		t.Fatalf("a tag pointing at other content must fail the check, got %v", err)
	}
}

func TestWaitForImagesReportsMissingImagesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	execute := imageListingExec(func(_ context.Context, _ string, _ ...string) (string, error) {
		cancel()
		return imageListing(nil, nil), nil
	})
	err := WaitForImages(ctx, execute, "/custom/k0s", []string{pinnedImage}, time.Millisecond)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), pinnedImage) {
		t.Fatalf("wait error %v", err)
	}
}

func TestPreloadArchivingTwiceIsANoOp(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(archiveFile(fixture.nodeRoot, "v0.3.0", "x")))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("archive has %d entries, want 3 (image, airgap, manifest)", len(entries))
	}
}

func TestPreloadKeepsAnExistingArchivedTarball(t *testing.T) {
	fixture := newPreloadFixture(t)
	writeFixtureFile(t, filepath.Join(fixture.nodeRoot, "run/k0s/containerd.sock"), "")
	imageFile := release.ImageFileName(pinnedImage)
	writeFixtureFile(t, archiveFile(fixture.nodeRoot, "v0.3.0", imageFile), "already there")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	if got := readFixtureFile(t, archiveFile(fixture.nodeRoot, "v0.3.0", imageFile)); got != "already there" {
		t.Fatalf("an existing tarball with the same name must be kept, got %q", got)
	}
}

func TestPreloadIsRegistered(t *testing.T) {
	if _, ok := Steps()[v1alpha1.StepPreload]; !ok {
		t.Fatal("Steps must include Preload")
	}
	if !slices.Contains([]string{"amd64", "arm64"}, runtime.GOARCH) {
		t.Skip("bundles exist for amd64 and arm64 only")
	}
}

// withKubectlKo adds kubectl-ko of the pinned image to the depot bundle.
func withKubectlKo(t *testing.T, fixture preloadFixture, image, content string) string {
	t.Helper()
	bundle := depot.BundleDir(fixture.depotRoot, "v0.3.0", runtime.GOARCH)
	writeFixtureFile(t, filepath.Join(bundle, release.KubectlKoBundlePath), content)
	sum, err := release.FileSHA256(filepath.Join(bundle, release.KubectlKoBundlePath))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(bundle, release.BundleFileName))
	if err != nil {
		t.Fatal(err)
	}
	var spec release.BundleSpec
	if err := sigyaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	spec.KubectlKo = &release.BundleTool{Image: image, SHA256: sum}
	raw, err = sigyaml.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(bundle, release.BundleFileName), string(raw))
	return sum
}

// The lab hosts had no kubectl-ko. An upgrade stages the one of the new
// Fabric and the agent update installs it, also on a current agent.
func TestPreloadStagesKubectlKoAndTheAgentUpdateInstallsIt(t *testing.T) {
	fixture := newPreloadFixture(t)
	withKubectlKo(t, fixture, pinnedImage, "#!/bin/bash\necho ko\n")
	if _, err := preload(context.Background(), fixture.env); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(fixture.nodeRoot, "var/lib/bedrock/staged/v0.3.0")
	if readFixtureFile(t, filepath.Join(staged, "kubectl-ko")) != "#!/bin/bash\necho ko\n" {
		t.Fatal("kubectl-ko not staged")
	}
	env := fixture.env
	env.Deps.Version = "v0.3.0"
	if _, err := agentUpdate(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(fixture.nodeRoot, release.KubectlKoBinary)
	if info, err := os.Stat(installed); err != nil || info.Mode().Perm() != 0o755 || readFixtureFile(t, installed) != "#!/bin/bash\necho ko\n" {
		t.Fatalf("kubectl-ko not installed: %v", err)
	}
	writeFixtureFile(t, filepath.Join(staged, "kubectl-ko"), "tampered")
	if _, err := agentUpdate(context.Background(), env); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a tampered staged kubectl-ko must fail: %v", err)
	}
}

func TestPreloadRefusesKubectlKoOfAnotherImage(t *testing.T) {
	fixture := newPreloadFixture(t)
	withKubectlKo(t, fixture, "evil.example/fabric:v9@sha256:"+strings.Repeat("9", 64), "#!/bin/bash\n")
	if _, err := preload(context.Background(), fixture.env); err == nil || !strings.Contains(err.Error(), "not an image of release") {
		t.Fatalf("error %v", err)
	}
}
