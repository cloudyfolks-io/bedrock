package release

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const (
	seedDefaultBytes = 16 << 30
	seedMaxDepth     = 2
)

// SeedOptions bounds one import. Zero values take the defaults.
type SeedOptions struct {
	// MaxBytes is the most blob bytes that one image graph may hold. The
	// import needs this much free space next to the layout for its snapshot.
	MaxBytes int64
}

// SeedReport counts the objects of the graph and those that were uploaded.
type SeedReport struct {
	Blobs, Manifests, Uploaded int
}

// SeedVerifiedOCI copies one image graph from a local OCI layout to a
// registry repository, by digest and without any upstream access. The target
// digest names an image index, a manifest list or a single image manifest in
// the layout. Every manifest and blob that the graph reaches must be in the
// layout and must match its digest and size. Nothing is tagged.
//
// Blobs go first and the root manifest goes last, so an interrupted import
// leaves no pullable root, and a repeated import uploads only what is missing.
// The function checks content integrity. Whether the digest is the right one
// is the caller's decision.
func SeedVerifiedOCI(ctx context.Context, source string, target name.Digest, wire http.RoundTripper, opts SeedOptions) (SeedReport, error) {
	expected, err := v1.NewHash(target.DigestStr())
	if err != nil || expected.Algorithm != "sha256" || wire == nil {
		return SeedReport{}, fmt.Errorf("OCI seed requires a SHA-256 destination and an explicit transport")
	}
	repo := target.Context()
	if repo.RegistryStr() == "" {
		return SeedReport{}, fmt.Errorf("OCI seed requires an explicit destination registry")
	}
	for component := range strings.SplitSeq(repo.RepositoryStr(), "/") {
		if !importRepositoryComponent.MatchString(component) {
			return SeedReport{}, fmt.Errorf("OCI seed requires a canonical destination repository path")
		}
	}
	limit := opts.MaxBytes
	if limit <= 0 {
		limit = seedDefaultBytes
	}
	objects, snapshot, err := snapshotWith(source, func(root *os.Root, spool io.Writer) ([]importObject, error) {
		walk := seedWalk{root: root, spool: spool, limit: limit, seen: map[v1.Hash]v1.Descriptor{}}
		return walk.layout(expected)
	})
	if err != nil {
		return SeedReport{}, err
	}
	defer snapshot.Close()
	report := SeedReport{}
	for _, object := range objects {
		if object.raw == nil {
			report.Blobs++
		} else {
			report.Manifests++
		}
	}
	report.Uploaded, err = pushImport(ctx, repo, objects, snapshot, wire)
	return report, err
}

type seedWalk struct {
	root      *os.Root
	spool     io.Writer
	limit     int64
	offset    int64
	seen      map[v1.Hash]v1.Descriptor
	blobs     []importObject
	manifests []importObject
}

func seedIndexType(media types.MediaType) bool {
	return media == types.OCIImageIndex || media == types.DockerManifestList
}

func seedImageType(media types.MediaType) bool {
	return media == types.OCIManifestSchema1 || media == types.DockerManifestSchema2
}

// seedDescriptor accepts any media type for a config or a layer: an image can
// carry zstd layers, attestations or other artifacts.
func seedDescriptor(desc v1.Descriptor, cap int64) bool {
	media := string(desc.MediaType)
	return desc.Digest.Algorithm == "sha256" && validImageDigest(desc.Digest.Hex) &&
		media != "" && len(media) <= 255 && !strings.ContainsFunc(media, func(c rune) bool { return c <= ' ' || c > '~' }) &&
		desc.Size > 0 && desc.Size <= cap && len(desc.URLs) == 0
}

func (w *seedWalk) layout(expected v1.Hash) ([]importObject, error) {
	var marker struct {
		Version string `json:"imageLayoutVersion"`
	}
	if _, err := importJSON(w.root, "oci-layout", nil, &marker); err != nil {
		return nil, err
	}
	if marker.Version != "1.0.0" {
		return nil, fmt.Errorf("expected OCI layout version 1.0.0")
	}
	var wrapper v1.IndexManifest
	if _, err := seedJSON(w.root, "index.json", nil, &wrapper); err != nil {
		return nil, err
	}
	var top *v1.Descriptor
	for i := range wrapper.Manifests {
		if wrapper.Manifests[i].Digest != expected {
			continue
		}
		// Two entries can name one digest with different tags.
		if top != nil && (top.MediaType != wrapper.Manifests[i].MediaType || top.Size != wrapper.Manifests[i].Size) {
			return nil, fmt.Errorf("the OCI layout describes %s in two ways", expected)
		}
		top = &wrapper.Manifests[i]
	}
	if top == nil {
		return nil, fmt.Errorf("the OCI layout does not hold the expected digest %s", expected)
	}
	if err := w.manifest(*top, 0); err != nil {
		return nil, err
	}
	return append(w.blobs, w.manifests...), nil
}

// manifest records the graph under desc in upload order: every blob and
// every child manifest stands before the manifest that names it.
func (w *seedWalk) manifest(desc v1.Descriptor, depth int) error {
	if !seedDescriptor(desc, importMetadataLimit) {
		return fmt.Errorf("invalid OCI manifest descriptor %s", desc.Digest)
	}
	if previous, ok := w.seen[desc.Digest]; ok {
		if previous.Size != desc.Size || previous.MediaType != desc.MediaType {
			return fmt.Errorf("conflicting OCI descriptor %s", desc.Digest)
		}
		return nil
	}
	if len(w.seen) >= importObjectLimit {
		return fmt.Errorf("OCI seed exceeds its object limit")
	}
	path := "blobs/sha256/" + desc.Digest.Hex
	var raw []byte
	switch {
	case seedIndexType(desc.MediaType):
		if depth >= seedMaxDepth {
			return fmt.Errorf("OCI index %s is nested too deep", desc.Digest)
		}
		var index v1.IndexManifest
		var err error
		if raw, err = seedJSON(w.root, path, &desc, &index); err != nil {
			return err
		}
		if index.SchemaVersion != 2 || (index.MediaType != "" && index.MediaType != desc.MediaType) || index.Subject != nil ||
			len(index.Manifests) == 0 || len(index.Manifests) > importObjectLimit {
			return fmt.Errorf("invalid OCI index %s", desc.Digest)
		}
		w.seen[desc.Digest] = desc
		for _, child := range index.Manifests {
			if !seedIndexType(child.MediaType) && !seedImageType(child.MediaType) {
				return fmt.Errorf("OCI index %s names the unsupported manifest type %q", desc.Digest, child.MediaType)
			}
			if err := w.manifest(child, depth+1); err != nil {
				return err
			}
		}
	case seedImageType(desc.MediaType):
		var image v1.Manifest
		var err error
		if raw, err = seedJSON(w.root, path, &desc, &image); err != nil {
			return err
		}
		if image.SchemaVersion != 2 || (image.MediaType != "" && image.MediaType != desc.MediaType) || image.Subject != nil ||
			len(image.Layers) > importObjectLimit {
			return fmt.Errorf("invalid OCI image manifest %s", desc.Digest)
		}
		w.seen[desc.Digest] = desc
		if !seedDescriptor(image.Config, importMetadataLimit) {
			return fmt.Errorf("invalid OCI config descriptor %s", image.Config.Digest)
		}
		for _, blob := range append([]v1.Descriptor{image.Config}, image.Layers...) {
			if err := w.blob(blob); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported OCI manifest type %q for %s", desc.MediaType, desc.Digest)
	}
	w.manifests = append(w.manifests, importObject{desc: desc, raw: raw})
	return nil
}

func (w *seedWalk) blob(desc v1.Descriptor) error {
	if !seedDescriptor(desc, math.MaxInt64) {
		return fmt.Errorf("invalid OCI blob descriptor %s", desc.Digest)
	}
	if previous, ok := w.seen[desc.Digest]; ok {
		// The registry stores one object per digest. A digest that is both a
		// manifest and a layer, or has two sizes, is not an image.
		if previous.Size != desc.Size || seedIndexType(previous.MediaType) || seedImageType(previous.MediaType) {
			return fmt.Errorf("conflicting OCI blob descriptor %s", desc.Digest)
		}
		return nil
	}
	if desc.Size > w.limit-w.offset || len(w.seen) >= importObjectLimit {
		return fmt.Errorf("OCI seed exceeds its byte or object limit")
	}
	if err := snapshotBlob(w.root, w.spool, desc); err != nil {
		return err
	}
	w.seen[desc.Digest] = desc
	w.blobs = append(w.blobs, importObject{desc: desc, offset: w.offset})
	w.offset += desc.Size
	return nil
}

// seedJSON reads a manifest that may hold members this code does not know,
// such as annotations of a later specification. It still refuses a document
// in which two parsers could find different graphs: json/v2 rejects a repeated
// name, and seedMembers rejects a name that differs from another name, or
// from a name of the specification, only in case.
func seedJSON(root *os.Root, path string, desc *v1.Descriptor, out any) ([]byte, error) {
	raw, err := readImportJSON(root, path, desc)
	if err != nil {
		return nil, err
	}
	if err := seedMembers(raw, 0); err != nil {
		return nil, fmt.Errorf("ambiguous OCI metadata in %s: %w", path, err)
	}
	if err := json.Unmarshal(raw, out, json.WithUnmarshalers(json.UnmarshalFunc(decodeSeedDescriptor))); err != nil {
		return nil, fmt.Errorf("invalid OCI metadata in %s: %w", path, err)
	}
	return raw, nil
}

func decodeSeedDescriptor(raw []byte, desc *v1.Descriptor) error {
	var wire struct {
		v1.Descriptor
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.Data != nil {
		return fmt.Errorf("inline OCI descriptor data is not supported")
	}
	*desc = wire.Descriptor
	return nil
}

var seedMemberNames = func() map[string]string {
	names := map[string]string{}
	for _, name := range []string{
		"schemaVersion", "mediaType", "artifactType", "config", "layers", "manifests", "subject", "annotations",
		"digest", "size", "urls", "data", "platform", "architecture", "os", "os.version", "os.features", "variant", "features",
	} {
		names[strings.ToLower(name)] = name
	}
	return names
}()

func seedMembers(raw []byte, depth int) error {
	if depth > 8 {
		return fmt.Errorf("the document is nested too deep")
	}
	value := jsontext.Value(raw)
	switch value.Kind() {
	case '{':
		var members map[string]jsontext.Value
		if err := json.Unmarshal(raw, &members); err != nil {
			return err
		}
		folded := map[string]bool{}
		for name, member := range members {
			lower := strings.ToLower(name)
			if folded[lower] {
				return fmt.Errorf("two members are named %q", lower)
			}
			folded[lower] = true
			if exact, known := seedMemberNames[lower]; known && exact != name {
				return fmt.Errorf("the member %q must be spelled %q", name, exact)
			}
			// Annotation keys are free text.
			if lower == "annotations" {
				continue
			}
			if err := seedMembers(member, depth+1); err != nil {
				return err
			}
		}
	case '[':
		var items []jsontext.Value
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := seedMembers(item, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}
