package release

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const importFixtureHost = "fixture.invalid"
const importFixtureRepository = "/v2/bedrock/"

func importFixture(t *testing.T) (layout.Path, name.Digest, v1.IndexManifest) {
	t.Helper()
	layer, err := random.Layer(256, types.OCILayer)
	if err != nil {
		t.Fatal(err)
	}
	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, platform := range []v1.Platform{linuxAMD64, linuxARM64} {
		cfg := &v1.ConfigFile{OS: platform.OS, Architecture: platform.Architecture, Variant: platform.Variant}
		image, err := mutate.ConfigFile(empty.Image, cfg)
		if err != nil {
			t.Fatal(err)
		}
		image, err = mutate.AppendLayers(image, layer)
		if err != nil {
			t.Fatal(err)
		}
		image = mutate.ConfigMediaType(mutate.MediaType(image, types.OCIManifestSchema1), types.OCIConfigJSON)
		index = mutate.AppendManifests(index, platformEntry(image, platform))
	}
	dir := t.TempDir()
	container, err := layout.Write(dir, indexOf(mutate.IndexAddendum{Add: index}))
	if err != nil {
		t.Fatal(err)
	}
	root, err := container.ImageIndex()
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := root.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := index.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	// Preserve deliberately non-canonical whitespace on the wire. Re-encoding
	// or uploading the Buildx wrapper would produce a different digest.
	for i := range doc.Manifests {
		child := &doc.Manifests[i]
		raw, err := container.Bytes(child.Digest)
		if err != nil {
			t.Fatal(err)
		}
		replaceImportFixtureBlob(t, container, child, raw)
	}
	canonical, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	replaceImportFixtureBlob(t, container, &wrapper.Manifests[0], canonical)
	outer, err := json.Marshal(wrapper)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), outer, 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := name.NewRepository(importFixtureHost+"/bedrock", name.StrictValidation)
	if err != nil {
		t.Fatal(err)
	}
	return container, repo.Digest(wrapper.Manifests[0].Digest.String()), *doc
}

func replaceImportFixtureBlob(t *testing.T, dir layout.Path, desc *v1.Descriptor, raw []byte) {
	t.Helper()
	if err := os.Remove(filepath.Join(string(dir), "blobs", "sha256", desc.Digest.Hex)); err != nil {
		t.Fatal(err)
	}
	raw = append(append([]byte("\n  "), raw...), '\n')
	digest, size, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(dir), "blobs", "sha256", digest.Hex), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	desc.Digest, desc.Size = digest, size
}

type importFixtureWire struct {
	t         *testing.T
	handler   http.Handler
	writes    []string
	edit      func(http.ResponseWriter, *http.Request) bool
	requests  int
	mutations int
}

func (w *importFixtureWire) RoundTrip(req *http.Request) (*http.Response, error) {
	w.t.Helper()
	w.requests++
	if req.URL.Host != importFixtureHost || req.Header.Get("Authorization") != "" {
		w.t.Errorf("unexpected host or credential on fixture request: %v", req.URL)
	}
	rec := httptest.NewRecorder()
	clientRequest := req
	req = req.Clone(req.Context())
	if req.Body != nil {
		defer req.Body.Close()
	} else {
		req.Body = http.NoBody
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.mutations++
	}
	if req.Method == http.MethodPut {
		if digest := req.URL.Query().Get("digest"); digest != "" {
			w.writes = append(w.writes, digest)
		} else {
			w.writes = append(w.writes, req.URL.Path)
		}
	}
	if w.edit == nil || !w.edit(rec, req) {
		w.handler.ServeHTTP(rec, req)
	}
	resp := rec.Result()
	resp.Request = clientRequest
	return resp, nil
}

func newImportFixtureWire(t *testing.T) *importFixtureWire {
	t.Helper()
	return &importFixtureWire{t: t, handler: registry.New(registry.Logger(log.New(io.Discard, "", 0)))}
}

func TestImportVerifiedOCIExactGraphAndRetry(t *testing.T) {
	source, target, index := importFixture(t)
	ctx := t.Context()
	wire := newImportFixtureWire(t)
	if err := ImportVerifiedOCI(ctx, string(source), target, wire); err != nil {
		t.Fatal(err)
	}
	// Two configs and one shared layer must precede both exact child manifests
	// and the exact canonical index. The layout wrapper is not an OCI target.
	wantManifests := []string{index.Manifests[0].Digest.String(), index.Manifests[1].Digest.String(), target.DigestStr()}
	if len(wire.writes) != 6 || len(mapUnique(wire.writes[:3])) != 3 {
		t.Fatalf("expected three distinct blobs and three manifests, got %v", wire.writes)
	}
	for _, digest := range wire.writes[:3] {
		wire.requireStored(t, source, "blobs", digest, "")
	}
	for i, digest := range wantManifests {
		path := importFixtureRepository + "manifests/" + digest
		if wire.writes[3+i] != path {
			t.Fatalf("digest-only manifest order: %v", wire.writes)
		}
		media := types.OCIManifestSchema1
		if digest == target.DigestStr() {
			media = types.OCIImageIndex
		}
		wire.requireStored(t, source, "manifests", digest, string(media))
	}
	wire.writes = nil
	wire.mutations = 0
	if err := ImportVerifiedOCI(ctx, string(source), target, wire); err != nil || wire.mutations != 0 {
		t.Fatalf("equal complete retry unexpectedly wrote %v: %v", wire.writes, err)
	}

	missingPath := importFixtureRepository + "manifests/" + wantManifests[1]
	rec := httptest.NewRecorder()
	wire.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, missingPath, nil))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("fixture child removal failed: %d", rec.Code)
	}
	if err := ImportVerifiedOCI(ctx, string(source), target, wire); err != nil ||
		len(wire.writes) != 1 || wire.writes[0] != missingPath {
		t.Fatalf("retry did not repair only its missing child: writes %v, error %v", wire.writes, err)
	}
}

func (w *importFixtureWire) requireStored(t *testing.T, source layout.Path, kind, digest, media string) {
	t.Helper()
	rec := httptest.NewRecorder()
	path := importFixtureRepository + kind + "/" + digest
	w.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	local, err := os.ReadFile(filepath.Join(string(source), "blobs", "sha256", strings.TrimPrefix(digest, "sha256:")))
	if err != nil || rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), local) ||
		(media != "" && rec.Header().Get("Content-Type") != media) {
		t.Fatalf("stored OCI %s differs from original %s, status %d: %v", kind, digest, rec.Code, err)
	}
}

func mapUnique(values []string) map[string]bool {
	unique := make(map[string]bool, len(values))
	for _, value := range values {
		unique[value] = true
	}
	return unique
}

func TestImportVerifiedOCIRejectsUnverifiedOrConflictingBytes(t *testing.T) {
	for _, scenario := range []string{"local digest mismatch", "local child missing", "conflicting remote retry",
		"unsupported digest-only upload", "foreign upload redirect"} {
		t.Run(scenario, func(t *testing.T) {
			source, target, index := importFixture(t)
			wire := newImportFixtureWire(t)
			var want string
			switch scenario {
			case "local digest mismatch":
				path := filepath.Join(string(source), "blobs", "sha256", target.DigestStr()[len("sha256:"):])
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				raw[0] = ' '
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				want = "invalid canonical OCI index"
			case "local child missing":
				path := filepath.Join(string(source), "blobs", "sha256", index.Manifests[0].Digest.Hex)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				want = "no such file"
			case "conflicting remote retry":
				wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, target.DigestStr()) {
						return false
					}
					w.Header().Set("Docker-Content-Digest", target.DigestStr())
					w.Header().Set("Content-Type", string(types.OCIImageIndex))
					io.WriteString(w, `{}`)
					return true
				}
				want = "does not match requested digest"
			case "unsupported digest-only upload":
				wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodPut || !strings.HasSuffix(req.URL.Path, target.DigestStr()) {
						return false
					}
					w.WriteHeader(http.StatusMethodNotAllowed)
					return true
				}
				want = "405"
			case "foreign upload redirect":
				wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodPost {
						return false
					}
					w.Header().Set("Location", "https://outside.invalid/upload")
					w.WriteHeader(http.StatusAccepted)
					return true
				}
				want = "outside anonymous digest-only OCI import"
			}
			err := ImportVerifiedOCI(t.Context(), string(source), target, wire)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q, got %v", want, err)
			}
			if strings.HasPrefix(scenario, "local ") && wire.requests != 0 {
				t.Fatalf("bad layout reached the registry fixture")
			}
			if scenario != "unsupported digest-only upload" && len(wire.writes) != 0 {
				t.Fatalf("unexpected writes on refusal: %v", wire.writes)
			}
			if scenario == "unsupported digest-only upload" &&
				(len(wire.writes) == 0 || wire.writes[len(wire.writes)-1] != importFixtureRepository+"manifests/"+target.DigestStr()) {
				t.Fatalf("digest-only refusal attempted another reference: %v", wire.writes)
			}
		})
	}
}
