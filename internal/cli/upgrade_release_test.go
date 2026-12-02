package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

const airgapRelease = "version: v0.3.0\nimage: ghcr.io/cloudyfolks-io/bedrock:v0.3.0\nk0sVersion: v1.36.3+k0s.0\nk0sAirgapChecksums:\n  amd64: sha256:aa\n"

func releaseCRD(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "manifests", "00-crds", "bedrock.cloudyfolks.io_releases.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// staleReleaseCRD is the Release CRD of a release before k0sAirgapChecksums.
func staleReleaseCRD(t *testing.T) []byte {
	t.Helper()
	var crd map[string]any
	if err := sigyaml.Unmarshal(releaseCRD(t), &crd); err != nil {
		t.Fatal(err)
	}
	for _, version := range crd["spec"].(map[string]any)["versions"].([]any) {
		schema := version.(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
		spec := schema["properties"].(map[string]any)["spec"].(map[string]any)["properties"].(map[string]any)
		if _, ok := spec["k0sAirgapChecksums"]; !ok {
			t.Fatal("the Release CRD has no k0sAirgapChecksums")
		}
		delete(spec, "k0sAirgapChecksums")
	}
	raw, err := sigyaml.Marshal(crd)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func writeReleaseDir(t *testing.T, crd []byte) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string][]byte{
		"release.yaml":                    []byte(airgapRelease),
		"images.txt":                      []byte("quay.io/a/b:1\n"),
		"manifests/00-crds/releases.yaml": crd,
	}
	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestEnsureReleaseAppliesTheReleaseCRDBeforeTheRelease(t *testing.T) {
	crds := t.TempDir()
	if err := os.WriteFile(filepath.Join(crds, "releases.yaml"), staleReleaseCRD(t), 0o644); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{CRDDirectoryPaths: []string{crds}, ErrorIfCRDPathMissing: true}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	refusing := interceptor.NewClient(c, interceptor.Funcs{Delete: func(ctx context.Context, inner client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		var options client.DeleteOptions
		options.ApplyOptions(opts)
		if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != obj.GetUID() {
			t.Errorf("the pruned Release must be deleted with a UID precondition, got %+v", options.Preconditions)
		}
		return errors.New("delete refused")
	}})
	err = ensureRelease(ctx, refusing, writeReleaseDir(t, staleReleaseCRD(t)), "", "v0.3.0", 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "k0sAirgapChecksums") || !strings.Contains(err.Error(), "delete refused") {
		t.Fatalf("a failed delete of the pruned Release must be reported, got %v", err)
	}
	if err := c.Delete(ctx, &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "v0.3.0"}}); err != nil {
		t.Fatal(err)
	}

	err = ensureRelease(ctx, c, writeReleaseDir(t, staleReleaseCRD(t)), "", "v0.3.0", 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "k0sAirgapChecksums") {
		t.Fatalf("a Release the API server prunes must fail and name the field, got %v", err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "v0.3.0"}, &v1alpha1.Release{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the pruned Release must not stay, got %v", err)
	}

	if err := ensureRelease(ctx, c, writeReleaseDir(t, releaseCRD(t)), "", "v0.3.0", 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var stored v1alpha1.Release
	if err := c.Get(ctx, client.ObjectKey{Name: "v0.3.0"}, &stored); err != nil {
		t.Fatal(err)
	}
	if got := stored.Spec.K0sAirgapChecksums["amd64"]; got != "sha256:aa" {
		t.Fatalf("stored k0sAirgapChecksums %v", stored.Spec.K0sAirgapChecksums)
	}
}

func TestEnsureReleaseNamesTheDriftOfAnExistingRelease(t *testing.T) {
	c := upgradeClient(t, "v0.2.0", "amd64")
	pruned := &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: "v0.3.0"}, Spec: v1alpha1.ReleaseSpec{Version: "v0.3.0", Image: "ghcr.io/cloudyfolks-io/bedrock:v0.3.0", K0sVersion: "v1.36.3+k0s.0"}}
	if err := c.Create(context.Background(), pruned); err != nil {
		t.Fatal(err)
	}
	err := ensureRelease(context.Background(), c, writeReleaseDir(t, releaseCRD(t)), "", "v0.3.0", 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "exists with a different spec (k0sAirgapChecksums)") {
		t.Fatalf("got %v", err)
	}
}
