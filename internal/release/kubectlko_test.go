package release

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func tarLayer(t *testing.T, files map[string]string) v1.Layer {
	t.Helper()
	var buffer bytes.Buffer
	tw := tar.NewWriter(&buffer)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buffer.Bytes()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

func fabricImageWith(t *testing.T, platform v1.Platform, layers ...v1.Layer) v1.Image {
	t.Helper()
	image, err := mutate.AppendLayers(imageFor(t, platform), layers...)
	if err != nil {
		t.Fatal(err)
	}
	return image
}

// fabricArchive writes a bundle image archive of a two-platform Fabric
// index and returns it with its digest-pinned reference.
func fabricArchive(t *testing.T, amd64 v1.Image) (string, string) {
	t.Helper()
	arm := fabricImageWith(t, linuxARM64, tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\necho arm64\n"}))
	index := indexOf(platformEntry(amd64, linuxAMD64), platformEntry(arm, linuxARM64))
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := layout.Write(dir, mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: index})); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "fabric.tar")
	if err := tarDirectory(dir, archive); err != nil {
		t.Fatal(err)
	}
	return archive, "ghcr.io/cloudyfolks-io/fabric:v1.2.7@" + digest.String()
}

func TestKubectlKoComesFromTheTopLayerOfThePinnedImage(t *testing.T) {
	image := fabricImageWith(t, linuxAMD64,
		tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\necho old\n", "fabric/start-db.sh": "x"}),
		tarLayer(t, map[string]string{"./fabric/kubectl-ko": "#!/bin/bash\necho v1.2.7\n"}))
	archive, ref := fabricArchive(t, image)
	script, err := KubectlKoFromArchive(archive, ref, "amd64")
	if err != nil || string(script) != "#!/bin/bash\necho v1.2.7\n" {
		t.Fatalf("script %q err %v", script, err)
	}
	if script, err := KubectlKoFromArchive(archive, ref, "arm64"); err != nil || !strings.Contains(string(script), "arm64") {
		t.Fatalf("arm64 script %q err %v", script, err)
	}
	other := "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + strings.Repeat("a", 64)
	if _, err := KubectlKoFromArchive(archive, other, "amd64"); err == nil || !strings.Contains(err.Error(), "does not hold the pinned digest") {
		t.Fatalf("another digest must fail: %v", err)
	}
}

func TestKubectlKoHonoursAWhiteoutAndAMissingScript(t *testing.T) {
	image := fabricImageWith(t, linuxAMD64,
		tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\n"}),
		tarLayer(t, map[string]string{"fabric/.wh.kubectl-ko": ""}))
	archive, ref := fabricArchive(t, image)
	if _, err := KubectlKoFromArchive(archive, ref, "amd64"); err == nil || !strings.Contains(err.Error(), "no regular file /fabric/kubectl-ko") {
		t.Fatalf("a removed script must fail: %v", err)
	}
}

func TestKubectlKoRejectsATamperedLayer(t *testing.T) {
	image := fabricImageWith(t, linuxAMD64, tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\necho good\n"}))
	archive, ref := fabricArchive(t, image)
	layers, err := image.Layers()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := layers[len(layers)-1].Digest()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	file, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := extractAll(tar.NewReader(file), dir); err != nil {
		t.Fatal(err)
	}
	file.Close()
	blob := filepath.Join(dir, "blobs", "sha256", digest.Hex)
	evil := tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\necho evil\n"})
	raw, err := evil.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(raw)
	if err := os.WriteFile(blob, body, 0o644); err != nil {
		t.Fatal(err)
	}
	tampered := filepath.Join(t.TempDir(), "fabric.tar")
	if err := tarDirectory(dir, tampered); err != nil {
		t.Fatal(err)
	}
	if _, err := KubectlKoFromArchive(tampered, ref, "amd64"); err == nil || !strings.Contains(err.Error(), "does not match its digest") {
		t.Fatalf("a tampered layer must fail: %v", err)
	}
}

func TestFabricImageIsTheOnePinnedFabricRepository(t *testing.T) {
	pinned := "ghcr.io/cloudyfolks-io/fabric:v1.2.7@sha256:" + strings.Repeat("d", 64)
	if ref, ok, err := FabricImage([]string{"quay.io/a/b:1", pinned, "ghcr.io/cloudyfolks-io/fabric-ui:v1"}); err != nil || !ok || ref != pinned {
		t.Fatalf("ref %q ok %v err %v", ref, ok, err)
	}
	if _, ok, err := FabricImage([]string{"quay.io/a/b:1"}); ok || err != nil {
		t.Fatalf("no Fabric image: ok %v err %v", ok, err)
	}
	if _, _, err := FabricImage([]string{"ghcr.io/cloudyfolks-io/fabric:v1.2.7"}); err == nil {
		t.Fatal("an unpinned Fabric image must fail")
	}
}

// The 3-node lab had no kubectl-ko on the hosts; the runbooks need it.
// The bundle carries it from the pinned Fabric image, and init and join
// install it.
func TestBuildBundleShipsKubectlKoOfTheFabricImage(t *testing.T) {
	image := fabricImageWith(t, linuxAMD64, tarLayer(t, map[string]string{"fabric/kubectl-ko": "#!/bin/bash\necho fabric\n"}))
	archive, ref := fabricArchive(t, image)
	releaseDir := t.TempDir()
	writeReleaseFixture(t, releaseDir, []string{ref, "ghcr.io/cloudyfolks-io/bedrock:v0.1.0"})
	k0s := filepath.Join(t.TempDir(), "k0s-bin")
	airgap := filepath.Join(t.TempDir(), "airgap.tar")
	os.WriteFile(k0s, []byte("k0s"), 0o755)
	os.WriteFile(airgap, []byte("airgap"), 0o644)
	var calls []string
	fake := fakePull(&calls)
	pull := func(ctx context.Context, pulled, dest string) (string, error) {
		if pulled == ref {
			_, digest, _ := strings.Cut(ref, "@")
			return digest, CopyFile(archive, dest)
		}
		return fake(ctx, pulled, dest)
	}
	work := t.TempDir()
	spec, err := BuildBundle(context.Background(), BundleInputs{ReleaseDir: releaseDir, Arch: "amd64", K0sBinary: k0s, BedrockBinary: writeBedrockBinary(t, "bedrock"), K0sAirgap: airgap, Pull: pull}, work)
	if err != nil {
		t.Fatal(err)
	}
	if spec.KubectlKo == nil || spec.KubectlKo.Image != ref {
		t.Fatalf("kubectlKo %+v", spec.KubectlKo)
	}
	loaded, err := LoadBundleSpec(work)
	if err != nil || loaded.KubectlKo == nil || loaded.KubectlKo.SHA256 != spec.KubectlKo.SHA256 {
		t.Fatalf("bundle.yaml %+v err %v", loaded.KubectlKo, err)
	}
	root := t.TempDir()
	if installed, err := InstallKubectlKo(work, loaded, root); err != nil || !installed {
		t.Fatalf("installed %v err %v", installed, err)
	}
	got, err := os.ReadFile(filepath.Join(root, KubectlKoBinary))
	info, statErr := os.Stat(filepath.Join(root, KubectlKoBinary))
	if err != nil || statErr != nil || string(got) != "#!/bin/bash\necho fabric\n" || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed %q %v %v", got, err, statErr)
	}
	loaded.KubectlKo.SHA256 = "sha256:" + strings.Repeat("0", 64)
	if _, err := InstallKubectlKo(work, loaded, root); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("a wrong checksum must fail: %v", err)
	}
	if installed, err := InstallKubectlKo(work, BundleSpec{}, root); installed || err != nil {
		t.Fatalf("an old bundle installs nothing: %v %v", installed, err)
	}
}
