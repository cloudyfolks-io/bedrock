package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
const importFixtureRepositoryName = "project/bedrock.seed__image-v1"
const importFixtureRepository = "/v2/" + importFixtureRepositoryName + "/"

func importFixture(t *testing.T, editChild func([]byte) []byte) (layout.Path, name.Digest, v1.IndexManifest) {
	t.Helper()
	shared, err := random.Layer(256, types.OCILayer)
	if err != nil {
		t.Fatal(err)
	}
	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	for _, platform := range []v1.Platform{linuxAMD64, linuxARM64} {
		layer, err := random.Layer(256, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		cfg := &v1.ConfigFile{OS: platform.OS, Architecture: platform.Architecture, Variant: platform.Variant}
		image, err := mutate.ConfigFile(empty.Image, cfg)
		if err != nil {
			t.Fatal(err)
		}
		image, err = mutate.AppendLayers(image, shared, layer)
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
		if i == 0 && editChild != nil {
			raw = editChild(raw)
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
	repo, err := name.NewRepository(importFixtureHost+"/"+importFixtureRepositoryName, name.StrictValidation)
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
	fail      func(*http.Request) error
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
	if w.fail != nil {
		if err := w.fail(req); err != nil {
			return nil, err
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
	source, target, index := importFixture(t, nil)
	ctx := t.Context()
	wire := newImportFixtureWire(t)
	if err := ImportVerifiedOCI(ctx, string(source), target, wire); err != nil {
		t.Fatal(err)
	}
	// All required blobs must precede both exact child manifests and the exact
	// canonical index. The layout wrapper is not an OCI target.
	wantManifests := []string{index.Manifests[0].Digest.String(), index.Manifests[1].Digest.String(), target.DigestStr()}
	wantBlobs := map[string]bool{}
	for _, child := range index.Manifests {
		raw, err := source.Bytes(child.Digest)
		if err != nil {
			t.Fatal(err)
		}
		image, err := v1.ParseManifest(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		wantBlobs[image.Config.Digest.String()] = true
		for _, layer := range image.Layers {
			wantBlobs[layer.Digest.String()] = true
		}
	}
	blobCount := len(wantBlobs)
	if blobCount != 5 || len(wire.writes) != blobCount+len(wantManifests) {
		t.Fatalf("expected five distinct blobs and three manifests, got %v", wire.writes)
	}
	for _, digest := range wire.writes[:blobCount] {
		if !wantBlobs[digest] {
			t.Fatalf("unexpected or repeated blob write %s", digest)
		}
		delete(wantBlobs, digest)
		wire.requireStored(t, source, "blobs", digest, "")
	}
	for i, digest := range wantManifests {
		path := importFixtureRepository + "manifests/" + digest
		if wire.writes[blobCount+i] != path {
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

func TestImportPromotionHandoff(t *testing.T) {
	source := layout.Path(os.Getenv("PROMOTION_TEST_OCI_LAYOUT"))
	if source == "" {
		t.Skip("requires the promotion ZIP fixture from test_ci_release_promotion.py")
	}
	indexDigest, err := v1.NewHash(os.Getenv("PROMOTION_TEST_OCI_DIGEST"))
	if err != nil {
		t.Fatal(err)
	}
	repo, err := name.NewRepository(importFixtureHost+"/"+importFixtureRepositoryName, name.StrictValidation)
	if err != nil {
		t.Fatal(err)
	}
	rawIndex, err := source.Bytes(indexDigest)
	if err != nil {
		t.Fatal(err)
	}
	index, err := v1.ParseIndexManifest(bytes.NewReader(rawIndex))
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := importFixtureRepository + "manifests/"
	var wantBlobs, wantManifests []string
	seen := map[v1.Hash]bool{}
	for _, child := range index.Manifests {
		rawChild, err := source.Bytes(child.Digest)
		if err != nil {
			t.Fatal(err)
		}
		image, err := v1.ParseManifest(bytes.NewReader(rawChild))
		if err != nil {
			t.Fatal(err)
		}
		for _, blob := range append([]v1.Descriptor{image.Config}, image.Layers...) {
			if !seen[blob.Digest] {
				seen[blob.Digest] = true
				wantBlobs = append(wantBlobs, blob.Digest.String())
			}
		}
		wantManifests = append(wantManifests, manifestPath+child.Digest.String())
	}
	wantManifests = append(wantManifests, manifestPath+indexDigest.String())
	wantWrites := slices.Concat(wantBlobs, wantManifests)

	target := repo.Digest(indexDigest.String())
	wire := newImportFixtureWire(t)
	if err := ImportVerifiedOCI(t.Context(), string(source), target, wire); err != nil {
		t.Fatal(err)
	}
	// Each new blob needs an upload session POST and a digest PUT.
	if !slices.Equal(wire.writes, wantWrites) || wire.mutations != len(wantWrites)+len(wantBlobs) {
		t.Fatalf("wanted writes %v, got %v across %d mutations", wantWrites, wire.writes, wire.mutations)
	}
	for _, digest := range wantBlobs {
		wire.requireStored(t, source, "blobs", digest, "")
	}
	for _, child := range index.Manifests {
		wire.requireStored(t, source, "manifests", child.Digest.String(), string(types.OCIManifestSchema1))
	}
	wire.requireStored(t, source, "manifests", indexDigest.String(), string(types.OCIImageIndex))
	wire.writes = nil
	wire.mutations = 0
	if err := ImportVerifiedOCI(t.Context(), string(source), target, wire); err != nil || wire.mutations != 0 || len(wire.writes) != 0 {
		t.Fatalf("identical promotion retry performed %d mutations: %v", wire.mutations, err)
	}
}

func TestImportVerifiedOCIRetryAfterLostCommittedIndexResponse(t *testing.T) {
	source, target, _ := importFixture(t, nil)
	wire := newImportFixtureWire(t)
	indexPath := importFixtureRepository + "manifests/" + target.DigestStr()
	wire.fail = func(req *http.Request) error {
		if req.Method != http.MethodPut || req.URL.Path != indexPath {
			return nil
		}
		rec := httptest.NewRecorder()
		wire.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("fixture did not commit the index: HTTP %d", rec.Code)
		}
		return errors.New("fixture dropped the committed PUT response")
	}
	err := ImportVerifiedOCI(t.Context(), string(source), target, wire)
	if err == nil || !strings.Contains(err.Error(), "registry transport request failed") {
		t.Fatalf("expected a lost response error, got %v", err)
	}
	wire.requireStored(t, source, "manifests", target.DigestStr(), string(types.OCIImageIndex))
	wire.fail = nil
	wire.writes = nil
	wire.mutations = 0
	if err := ImportVerifiedOCI(t.Context(), string(source), target, wire); err != nil || wire.mutations != 0 {
		t.Fatalf("retry rewrote the committed graph: writes %v, error %v", wire.writes, err)
	}
}

func TestImportVerifiedOCIRejectsNoncanonicalDestination(t *testing.T) {
	source, target, _ := importFixture(t, nil)
	for _, path := range []string{
		".", "..", "project/./image", "project/../../other", "/project/image",
		"project//image", "project/image/", "project/.../image",
	} {
		repo, err := name.NewRepository(importFixtureHost+"/"+path, name.StrictValidation)
		if err != nil {
			t.Fatalf("fixture path %q must pass the library parser: %v", path, err)
		}
		wire := newImportFixtureWire(t)
		err = ImportVerifiedOCI(t.Context(), string(source), repo.Digest(target.DigestStr()), wire)
		if err == nil || !strings.Contains(err.Error(), "canonical destination repository path") || wire.requests != 0 {
			t.Errorf("path %q: got %d registry requests and error %v", path, wire.requests, err)
		}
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

func TestImportVerifiedOCIRejectsUnverifiedOrConflictingBytes(t *testing.T) {
	for _, scenario := range []string{"local index unapproved", "local digest mismatch", "local child missing",
		"local arm64 config missing", "local arm64 layer missing", "conflicting remote retry",
		"unsupported digest-only upload", "foreign upload redirect"} {
		t.Run(scenario, func(t *testing.T) {
			source, target, index := importFixture(t, nil)
			wire := newImportFixtureWire(t)
			var want string
			switch scenario {
			case "local index unapproved":
				_, target, _ = importFixture(t, nil)
				want = "does not reference the expected OCI index"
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
				want = "OCI manifest digest or size mismatch"
			case "local child missing":
				path := filepath.Join(string(source), "blobs", "sha256", index.Manifests[0].Digest.Hex)
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				want = "no such file"
			case "local arm64 config missing", "local arm64 layer missing":
				raw, err := source.Bytes(index.Manifests[1].Digest)
				if err != nil {
					t.Fatal(err)
				}
				image, err := v1.ParseManifest(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				missing := image.Config.Digest
				if scenario == "local arm64 layer missing" {
					missing = image.Layers[1].Digest
				}
				if err := os.Remove(filepath.Join(string(source), "blobs", "sha256", missing.Hex)); err != nil {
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
				want = "OCI manifest read-back media type or bytes mismatch"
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
				want = "invalid registry upload location"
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

func TestImportVerifiedOCIUsesSnapshotAfterWorkspaceChanges(t *testing.T) {
	source, target, index := importFixture(t, nil)
	child := index.Manifests[0].Digest
	rawChild, err := source.Bytes(child)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := v1.ParseManifest(bytes.NewReader(rawChild))
	if err != nil {
		t.Fatal(err)
	}
	layer := manifest.Layers[0].Digest
	rawLayer, err := source.Bytes(layer)
	if err != nil {
		t.Fatal(err)
	}
	wire := newImportFixtureWire(t)
	wire.edit = func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet {
			t.Fatal("a mutating request preceded graph preflight")
		}
		// Overwrite the same inodes so holding a workspace fd alone cannot
		// preserve these bytes; also replace the wrapper pathname.
		for digest, raw := range map[v1.Hash][]byte{child: rawChild, layer: rawLayer} {
			loc := filepath.Join(string(source), "blobs", "sha256", digest.Hex)
			edited := bytes.Clone(raw)
			edited[0] ^= 1
			if err := os.WriteFile(loc, edited, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		wrapper := filepath.Join(string(source), "index.json")
		if err := os.Rename(wrapper, wrapper+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(wrapper, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		wire.edit = nil
		return false
	}
	if err := ImportVerifiedOCI(t.Context(), string(source), target, wire); err != nil {
		t.Fatal(err)
	}
	for path, expected := range map[string][]byte{
		"manifests/" + child.String(): rawChild, "blobs/" + layer.String(): rawLayer,
	} {
		rec := httptest.NewRecorder()
		wire.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, importFixtureRepository+path, nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), expected) {
			t.Fatalf("stored %s differs from its verified snapshot", path)
		}
	}
}

type mutateDuringSnapshot struct {
	once func()
}

func (w *mutateDuringSnapshot) Write(data []byte) (int, error) {
	if w.once != nil {
		w.once()
		w.once = nil
	}
	return len(data), nil
}

func TestSnapshotBlobRejectsMutationDuringCopy(t *testing.T) {
	source := t.TempDir()
	raw := bytes.Repeat([]byte("snapshot input"), 1<<16)
	hash, size, err := v1.SHA256(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	blobs := filepath.Join(source, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blobs, hash.Hex)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	mutator := &mutateDuringSnapshot{once: func() {
		file, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteAt([]byte("x"), size-1); err != nil {
			t.Fatal(err)
		}
	}}
	if err := snapshotBlob(root, mutator, v1.Descriptor{Digest: hash, Size: size}); err == nil {
		t.Fatal("copy accepted bytes changed after opening the workspace file")
	}
}

func TestImportVerifiedOCIRejectsAmbiguousOrUnsafeLocalMetadata(t *testing.T) {
	for _, bad := range []string{"case alias", "duplicate key", "oversize index", "FIFO index", "symlink index"} {
		t.Run(bad, func(t *testing.T) {
			var edit func([]byte) []byte
			if bad == "case alias" || bad == "duplicate key" {
				key := "Layers"
				if bad == "duplicate key" {
					key = "layers"
				}
				edit = func(raw []byte) []byte {
					raw = bytes.TrimSpace(raw)
					return append(raw[:len(raw)-1], []byte(`,"`+key+`":[]}`)...)
				}
			}
			source, target, _ := importFixture(t, edit)
			path := filepath.Join(string(source), "index.json")
			if edit == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch bad {
			case "oversize index":
				err = os.WriteFile(path, make([]byte, importMetadataLimit+1), 0o600)
			case "FIFO index":
				err = syscall.Mkfifo(path, 0o600)
			case "symlink index":
				err = os.Symlink("oci-layout", path)
			}
			if err != nil {
				t.Fatal(err)
			}
			wire := newImportFixtureWire(t)
			err = ImportVerifiedOCI(t.Context(), string(source), target, wire)
			if err == nil || wire.requests != 0 {
				t.Fatalf("unsafe layout reached the fixture: requests %d, error %v", wire.requests, err)
			}
		})
	}
}

func TestImportVerifiedOCIRejectsInlineDescriptorDataByPresence(t *testing.T) {
	for _, value := range []string{`""`, `null`, `"eA=="`} {
		t.Run(value, func(t *testing.T) {
			source, target, _ := importFixture(t, func(raw []byte) []byte {
				config := []byte(`"config":{`)
				if !bytes.Contains(raw, config) {
					t.Fatal("fixture manifest has no config descriptor")
				}
				return bytes.Replace(raw, config, []byte(`"config":{"data":`+value+`,`), 1)
			})
			wire := newImportFixtureWire(t)
			err := ImportVerifiedOCI(t.Context(), string(source), target, wire)
			if err == nil || !strings.Contains(err.Error(), "inline OCI descriptor data is not supported") || wire.requests != 0 {
				t.Fatalf("inline descriptor data: requests %d, error %v", wire.requests, err)
			}
		})
	}
}

func TestImportVerifiedOCIBindsUploadSessionWithoutHEAD(t *testing.T) {
	source, target, _ := importFixture(t, nil)
	wire := newImportFixtureWire(t)
	// Real registries may answer HEAD 200 while the exact GET is absent.
	// Preserve the opaque session query and append only the blob's digest.
	const state = "_state=opaque%2Bfixture%3D"
	wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
		switch req.Method {
		case http.MethodHead:
			t.Error("a HEAD optimisation can skip a missing blob")
			w.WriteHeader(http.StatusOK)
			return true
		case http.MethodPost:
			destination := "https://" + importFixtureHost + importFixtureRepository + "blobs/uploads/test-session?" + state
			w.Header().Set("Location", destination)
			w.WriteHeader(http.StatusAccepted)
			return true
		case http.MethodPut:
			if strings.Contains(req.URL.Path, "/blobs/uploads/") {
				query := req.URL.Query()
				digest := query.Get("digest")
				if req.URL.Path != importFixtureRepository+"blobs/uploads/test-session" ||
					req.URL.RawQuery != state+"&digest="+url.QueryEscape(digest) || len(query) != 2 ||
					req.Header.Get("Content-Type") != "application/octet-stream" || req.ContentLength <= 0 {
					t.Fatalf("blob commit did not use exactly the approved session and digest")
				}
			}
		}
		return false
	}
	if err := ImportVerifiedOCI(t.Context(), string(source), target, wire); err != nil || len(wire.writes) != 8 {
		t.Fatalf("expected complete import despite an inconsistent HEAD, writes %v: %v", wire.writes, err)
	}
}

func TestImportVerifiedOCIRefusesRedirectsQueriesAndAuthentication(t *testing.T) {
	const opaque = "opaque-session-value"
	upload := importFixtureRepository + "blobs/uploads/"
	for _, scenario := range []struct {
		name, method, location, want string
		status                       int
	}{
		{"same-host POST redirect", http.MethodPost, upload + "redirect?_state=" + opaque, "registry redirect refused", 307},
		{"same-host PUT redirect", http.MethodPut, upload + "redirect?_state=" + opaque, "registry redirect refused", 307},
		{"tag-shaped upload location", http.MethodPost, importFixtureRepository + "manifests/v1?_state=" + opaque, "invalid registry upload session", 202},
		{"encoded upload subpath", http.MethodPost, upload + "s%2Fescape?_state=" + opaque, "invalid registry upload location", 202},
		{"untrusted query parameter", http.MethodPost, upload + "s?mount=" + opaque, "invalid registry upload query", 202},
		{"server-supplied digest", http.MethodPost, upload + "s?_state=" + opaque + "&digest=sha256:bad", "invalid registry upload query", 202},
		{"duplicate state", http.MethodPost, upload + "s?_state=" + opaque + "&_state=two", "invalid registry upload query", 202},
		{"Bearer challenge", http.MethodGet, "", "requires an approved authenticated transport (HTTP 401)", 401},
		{"transport error", http.MethodPut, "", "registry transport request failed", 0},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			source, target, _ := importFixture(t, nil)
			wire := newImportFixtureWire(t)
			attempts := 0
			wire.edit = func(w http.ResponseWriter, req *http.Request) bool {
				if scenario.status == 0 && req.Method == http.MethodPost {
					w.Header().Set("Location", upload+"original?_state="+opaque)
					w.WriteHeader(http.StatusAccepted)
					return true
				}
				if req.Method != scenario.method {
					return false
				}
				attempts++
				w.Header().Set("Location", scenario.location)
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://fixture.invalid/token?state=`+opaque+`"`)
				w.WriteHeader(scenario.status)
				io.WriteString(w, opaque)
				return true
			}
			if scenario.status == 0 {
				wire.fail = func(req *http.Request) error {
					if req.Method == http.MethodPut {
						attempts++
						return &url.Error{Op: "Put", URL: req.URL.String(), Err: errors.New("fixture transport failed")}
					}
					return nil
				}
			}
			err := ImportVerifiedOCI(t.Context(), string(source), target, wire)
			if attempts != 1 || err == nil || !strings.Contains(err.Error(), scenario.want) ||
				strings.Contains(err.Error(), opaque) || strings.Contains(err.Error(), "fixture.invalid") {
				t.Fatalf("unexpected retry, redirect or error disclosure: attempts %d: %v", attempts, err)
			}
			if scenario.method != http.MethodPut && len(wire.writes) != 0 {
				t.Fatalf("rejected session or challenge reached a digest commit: %v", wire.writes)
			}
		})
	}
}
