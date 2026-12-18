package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

type seedFixture struct {
	dir    layout.Path
	index  v1.Hash // three platforms, one nested index
	single v1.Hash // a Docker schema 2 image without an index
	other  v1.Hash // a second root in the same layout
	blobs  int
}

func seedImage(t *testing.T, platform v1.Platform, media types.MediaType, layerMedia types.MediaType, shared v1.Layer) v1.Image {
	t.Helper()
	layer, err := random.Layer(128, layerMedia)
	if err != nil {
		t.Fatal(err)
	}
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: platform.OS, Architecture: platform.Architecture})
	if err != nil {
		t.Fatal(err)
	}
	if image, err = mutate.AppendLayers(image, shared, layer); err != nil {
		t.Fatal(err)
	}
	return mutate.MediaType(image, media)
}

func newSeedFixture(t *testing.T) seedFixture {
	t.Helper()
	shared, err := random.Layer(128, types.OCILayer)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := layout.Write(t.TempDir(), empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	// The layout is the unsigned, tagged kind that skopeo or crane write.
	inner := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	inner = mutate.AppendManifests(inner, mutate.IndexAddendum{
		Add:        seedImage(t, v1.Platform{OS: "linux", Architecture: "riscv64"}, types.OCIManifestSchema1, types.OCILayerZStd, shared),
		Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "riscv64"}},
	})
	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, arch := range []string{"amd64", "arm64"} {
		platform := v1.Platform{OS: "linux", Architecture: arch}
		index = mutate.AppendManifests(index, mutate.IndexAddendum{
			Add: seedImage(t, platform, types.OCIManifestSchema1, types.OCILayer, shared), Descriptor: v1.Descriptor{Platform: &platform},
		})
	}
	index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: inner})
	if err := dir.AppendIndex(index, layout.WithAnnotations(map[string]string{"org.opencontainers.image.ref.name": "v1"})); err != nil {
		t.Fatal(err)
	}
	single := seedImage(t, v1.Platform{OS: "linux", Architecture: "amd64"}, types.DockerManifestSchema2, types.DockerLayer, shared)
	if err := dir.AppendImage(single); err != nil {
		t.Fatal(err)
	}
	other := seedImage(t, v1.Platform{OS: "linux", Architecture: "amd64"}, types.OCIManifestSchema1, types.OCILayer, shared)
	if err := dir.AppendImage(other); err != nil {
		t.Fatal(err)
	}
	fixture := seedFixture{dir: dir, blobs: 1 + 3*2}
	if fixture.index, err = index.Digest(); err != nil {
		t.Fatal(err)
	}
	if fixture.single, err = single.Digest(); err != nil {
		t.Fatal(err)
	}
	if fixture.other, err = other.Digest(); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func seedTarget(t *testing.T, digest v1.Hash) name.Digest {
	t.Helper()
	repo, err := name.NewRepository(importFixtureHost+"/"+importFixtureRepositoryName, name.StrictValidation)
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(digest.String())
}

func TestSeedVerifiedOCIWalksTheWholeGraphAndNothingElse(t *testing.T) {
	fixture := newSeedFixture(t)
	wire := newImportFixtureWire(t)
	report, err := SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, fixture.index), wire, SeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// One shared layer, three configs and three own layers; three images and two indexes.
	if report != (SeedReport{Blobs: 7, Manifests: 5, Uploaded: 12}) || len(wire.writes) != 12 {
		t.Fatalf("report %+v, writes %v", report, wire.writes)
	}
	for _, write := range wire.writes[:7] {
		if !strings.HasPrefix(write, "sha256:") {
			t.Fatalf("a manifest was written before every blob: %v", wire.writes)
		}
	}
	manifestPath := importFixtureRepository + "manifests/"
	if wire.writes[11] != manifestPath+fixture.index.String() {
		t.Fatalf("the root must be the last write: %v", wire.writes)
	}
	for _, write := range wire.writes {
		if strings.Contains(write, fixture.single.String()) || strings.Contains(write, fixture.other.String()) || !strings.Contains(write, "sha256:") {
			t.Fatalf("the import wrote another root or a tag: %s", write)
		}
	}
	// A child index stands before its parent and after its own image.
	nested := slices.IndexFunc(wire.writes[7:11], func(write string) bool {
		raw, err := fixture.dir.Bytes(v1.Hash{Algorithm: "sha256", Hex: strings.TrimPrefix(write, manifestPath+"sha256:")})
		return err == nil && bytes.Contains(raw, []byte(`"riscv64"`)) && bytes.Contains(raw, []byte(`"manifests"`))
	})
	if nested < 1 {
		t.Fatalf("the nested index was written at %d of %v", nested, wire.writes[7:11])
	}
	wire.requireStored(t, fixture.dir, "manifests", fixture.index.String(), string(types.OCIImageIndex))

	// The same import again changes nothing.
	wire.writes, wire.mutations = nil, 0
	report, err = SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, fixture.index), wire, SeedOptions{})
	if err != nil || report.Uploaded != 0 || wire.mutations != 0 {
		t.Fatalf("a repeated seed made %d mutations: %+v %v", wire.mutations, report, err)
	}

	// A Docker image without an index shares the layer that is already there.
	report, err = SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, fixture.single), wire, SeedOptions{})
	if err != nil || report != (SeedReport{Blobs: 3, Manifests: 1, Uploaded: 3}) {
		t.Fatalf("single image report %+v: %v", report, err)
	}
	wire.requireStored(t, fixture.dir, "manifests", fixture.single.String(), string(types.DockerManifestSchema2))
}

func TestSeedVerifiedOCIResumesAfterAFailure(t *testing.T) {
	fixture := newSeedFixture(t)
	wire := newImportFixtureWire(t)
	puts := 0
	wire.fail = func(req *http.Request) error {
		if req.Method == http.MethodPut {
			if puts++; puts == 9 {
				return errors.New("fixture lost the connection")
			}
		}
		return nil
	}
	target := seedTarget(t, fixture.index)
	report, err := SeedVerifiedOCI(t.Context(), string(fixture.dir), target, wire, SeedOptions{})
	if err == nil || report.Uploaded != 8 {
		t.Fatalf("report %+v: %v", report, err)
	}
	// No root exists until everything below it is stored.
	probe, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+importFixtureHost+importFixtureRepository+"manifests/"+fixture.index.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	probe.Header.Set("Accept", string(types.OCIImageIndex))
	response, err := wire.RoundTrip(probe)
	if err != nil || response.StatusCode != http.StatusNotFound {
		t.Fatalf("the root is pullable after a failed import: %v %v", response, err)
	}
	wire.fail = nil
	report, err = SeedVerifiedOCI(t.Context(), string(fixture.dir), target, wire, SeedOptions{})
	if err != nil || report.Uploaded != 4 {
		t.Fatalf("the retry uploaded %d objects: %v", report.Uploaded, err)
	}
}

func TestSeedVerifiedOCIRefusesBadInputBeforeAnyRequest(t *testing.T) {
	blobPath := func(dir layout.Path, digest v1.Hash) string {
		return filepath.Join(string(dir), "blobs", "sha256", digest.Hex)
	}
	firstChild := func(t *testing.T, fixture seedFixture) (v1.Descriptor, v1.Manifest) {
		t.Helper()
		raw, err := fixture.dir.Bytes(fixture.index)
		if err != nil {
			t.Fatal(err)
		}
		index, err := v1.ParseIndexManifest(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		raw, err = fixture.dir.Bytes(index.Manifests[0].Digest)
		if err != nil {
			t.Fatal(err)
		}
		image, err := v1.ParseManifest(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return index.Manifests[0], *image
	}
	// rewriteRoot replaces the root manifest and returns its new digest.
	rewriteRoot := func(t *testing.T, fixture seedFixture, root v1.Hash, edit func(map[string]any)) v1.Hash {
		t.Helper()
		raw, err := fixture.dir.Bytes(root)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		edit(doc)
		if raw, err = json.Marshal(doc); err != nil {
			t.Fatal(err)
		}
		digest, size, err := v1.SHA256(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blobPath(fixture.dir, digest), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		wrapper, err := os.ReadFile(filepath.Join(string(fixture.dir), "index.json"))
		if err != nil {
			t.Fatal(err)
		}
		var top v1.IndexManifest
		if err := json.Unmarshal(wrapper, &top); err != nil {
			t.Fatal(err)
		}
		for i := range top.Manifests {
			if top.Manifests[i].Digest == root {
				top.Manifests[i].Digest, top.Manifests[i].Size = digest, size
			}
		}
		if wrapper, err = json.Marshal(top); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(string(fixture.dir), "index.json"), wrapper, 0o600); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	for name, tt := range map[string]struct {
		break_ func(*testing.T, seedFixture) v1.Hash
		opts   SeedOptions
		want   string
	}{
		"digest not in the layout": {
			break_: func(*testing.T, seedFixture) v1.Hash {
				return v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("0", 64)}
			},
			want: "does not hold the expected digest",
		},
		"layer bytes changed": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				_, image := firstChild(t, f)
				path := blobPath(f.dir, image.Layers[1].Digest)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				raw[0] ^= 0xff
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				return f.index
			},
			want: "could not snapshot exact OCI blob",
		},
		"child manifest bytes changed": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				child, _ := firstChild(t, f)
				path := blobPath(f.dir, child.Digest)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, append(raw, ' '), 0o600); err != nil {
					t.Fatal(err)
				}
				return f.index
			},
			want: "digest or size mismatch",
		},
		"config missing": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				_, image := firstChild(t, f)
				if err := os.Remove(blobPath(f.dir, image.Config.Digest)); err != nil {
					t.Fatal(err)
				}
				return f.index
			},
			want: "no such file",
		},
		"layer is a symlink out of the layout": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				_, image := firstChild(t, f)
				path := blobPath(f.dir, image.Layers[1].Digest)
				outside := filepath.Join(t.TempDir(), "outside")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(outside, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
				return f.index
			},
			want: "invalid OCI file type",
		},
		"over the byte limit": {
			break_: func(_ *testing.T, f seedFixture) v1.Hash { return f.index },
			opts:   SeedOptions{MaxBytes: 300},
			want:   "byte or object limit",
		},
		"foreign layer URL": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				return rewriteRoot(t, f, f.other, func(doc map[string]any) {
					doc["layers"].([]any)[0].(map[string]any)["urls"] = []any{"https://example.com/layer"}
				})
			},
			want: "invalid OCI blob descriptor",
		},
		"member that differs only in case": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				return rewriteRoot(t, f, f.other, func(doc map[string]any) { doc["Layers"] = []any{} })
			},
			want: "ambiguous OCI metadata",
		},
		"alias of a known member alone": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				return rewriteRoot(t, f, f.other, func(doc map[string]any) {
					doc["Layers"] = doc["layers"]
					delete(doc, "layers")
				})
			},
			want: `must be spelled "layers"`,
		},
		"referrer subject": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				return rewriteRoot(t, f, f.other, func(doc map[string]any) { doc["subject"] = doc["config"] })
			},
			want: "invalid OCI image manifest",
		},
		"inline descriptor data": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				return rewriteRoot(t, f, f.other, func(doc map[string]any) { doc["config"].(map[string]any)["data"] = "e30=" })
			},
			want: "inline OCI descriptor data",
		},
		"index three levels deep": {
			break_: func(t *testing.T, f seedFixture) v1.Hash {
				raw, err := f.dir.Bytes(f.index)
				if err != nil {
					t.Fatal(err)
				}
				return rewriteRoot(t, f, f.index, func(doc map[string]any) {
					doc["manifests"] = []any{map[string]any{"mediaType": string(types.OCIImageIndex), "digest": f.index.String(), "size": len(raw)}}
				})
			},
			want: "nested too deep",
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSeedFixture(t)
			digest := tt.break_(t, fixture)
			wire := newImportFixtureWire(t)
			_, err := SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, digest), wire, tt.opts)
			if err == nil || !strings.Contains(err.Error(), tt.want) || wire.requests != 0 {
				t.Fatalf("want %q before any request, got %d requests and %v", tt.want, wire.requests, err)
			}
		})
	}

	fixture := newSeedFixture(t)
	for _, path := range []string{"project/../other", "project//image", "/project/image", "."} {
		repo, err := name.NewRepository(importFixtureHost+"/"+path, name.StrictValidation)
		if err != nil {
			t.Fatal(err)
		}
		wire := newImportFixtureWire(t)
		_, err = SeedVerifiedOCI(t.Context(), string(fixture.dir), repo.Digest(fixture.index.String()), wire, SeedOptions{})
		if err == nil || !strings.Contains(err.Error(), "canonical destination repository path") || wire.requests != 0 {
			t.Errorf("path %q: %d requests, %v", path, wire.requests, err)
		}
	}
	if _, err := SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, fixture.index), nil, SeedOptions{}); err == nil {
		t.Fatal("a seed without a transport ran")
	}
}

func TestSeedVerifiedOCIRefusesARegistryThatReturnsOtherBytes(t *testing.T) {
	fixture := newSeedFixture(t)
	wire := newImportFixtureWire(t)
	wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, "/blobs/sha256:") {
			return false
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not the blob"))
		return true
	}
	_, err := SeedVerifiedOCI(t.Context(), string(fixture.dir), seedTarget(t, fixture.single), wire, SeedOptions{})
	if err == nil || !strings.Contains(err.Error(), "read-back size or digest mismatch") || wire.mutations != 0 {
		t.Fatalf("%d mutations, %v", wire.mutations, err)
	}
}
