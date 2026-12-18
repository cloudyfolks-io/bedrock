package release

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const (
	importMetadataLimit = 1 << 20
	importSnapshotLimit = 3 << 30
	importObjectLimit   = 4096
)

func snapshotImport(source string, expected v1.Hash) ([]importObject, *os.File, error) {
	return snapshotWith(source, func(root *os.Root, spool io.Writer) ([]importObject, error) {
		return snapshotImportObjects(root, spool, expected)
	})
}

// snapshotWith copies the blobs that walk selects into a private file and
// returns a read-only handle to it after the file has lost its name.
func snapshotWith(source string, walk func(*os.Root, io.Writer) ([]importObject, error)) ([]importObject, *os.File, error) {
	root, err := os.OpenRoot(source)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	dir, err := os.MkdirTemp(filepath.Dir(source), ".oci-import-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	spool, err := os.CreateTemp(dir, "blobs-")
	if err != nil {
		return nil, nil, err
	}
	defer spool.Close()
	objects, err := walk(root, spool)
	if err != nil {
		return nil, nil, err
	}
	saved, err := spool.Stat()
	if err != nil {
		return nil, nil, err
	}
	if err := spool.Close(); err != nil {
		return nil, nil, err
	}
	// Keep only a read-only descriptor to an unlinked private snapshot.
	reader, err := os.Open(spool.Name())
	if err != nil {
		return nil, nil, err
	}
	opened, err := reader.Stat()
	if err != nil || !os.SameFile(saved, opened) || os.Remove(spool.Name()) != nil {
		reader.Close()
		return nil, nil, fmt.Errorf("could not seal the private OCI snapshot")
	}
	return objects, reader, nil
}

func snapshotImportObjects(root *os.Root, spool io.Writer, expected v1.Hash) ([]importObject, error) {
	var marker struct {
		Version string `json:"imageLayoutVersion"`
	}
	if _, err := importJSON(root, "oci-layout", nil, &marker); err != nil {
		return nil, err
	}
	if marker.Version != "1.0.0" {
		return nil, fmt.Errorf("expected OCI layout version 1.0.0")
	}
	var wrapper v1.IndexManifest
	if _, err := importJSON(root, "index.json", nil, &wrapper); err != nil {
		return nil, err
	}
	if wrapper.SchemaVersion != 2 || wrapper.MediaType != types.OCIImageIndex || wrapper.Subject != nil ||
		len(wrapper.Manifests) != 1 || wrapper.Manifests[0].Digest != expected {
		return nil, fmt.Errorf("Buildx layout does not reference the expected OCI index %s", expected)
	}
	top := wrapper.Manifests[0]
	var doc v1.IndexManifest
	rawIndex, err := importManifest(root, top, types.OCIImageIndex, &doc)
	if err != nil {
		return nil, err
	}
	if doc.SchemaVersion != 2 || doc.MediaType != types.OCIImageIndex || doc.Subject != nil || len(doc.Manifests) != 2 {
		return nil, fmt.Errorf("invalid canonical OCI index %s", expected)
	}

	var blobs, manifests []importObject
	architectures := map[string]bool{"amd64": true, "arm64": true}
	seen := map[v1.Hash]v1.Descriptor{}
	var offset int64
	for _, child := range doc.Manifests {
		platform := child.Platform
		if platform == nil || !architectures[platform.Architecture] ||
			!platformMatches(*platform, v1.Platform{OS: "linux", Architecture: platform.Architecture}) {
			return nil, fmt.Errorf("invalid staged OCI platform descriptor %s", child.Digest)
		}
		delete(architectures, platform.Architecture)
		var image v1.Manifest
		raw, err := importManifest(root, child, types.OCIManifestSchema1, &image)
		if err != nil {
			return nil, err
		}
		if image.SchemaVersion != 2 || image.MediaType != types.OCIManifestSchema1 || image.Subject != nil ||
			!importDescriptor(image.Config, types.OCIConfigJSON, importMetadataLimit) ||
			len(image.Layers) == 0 || len(image.Layers) > importObjectLimit {
			return nil, fmt.Errorf("invalid staged OCI image manifest %s", child.Digest)
		}
		for _, layer := range image.Layers {
			if !importDescriptor(layer, types.OCILayer, importSnapshotLimit) {
				return nil, fmt.Errorf("invalid staged OCI layer descriptor %s", layer.Digest)
			}
		}
		for _, desc := range append([]v1.Descriptor{image.Config}, image.Layers...) {
			if previous, ok := seen[desc.Digest]; ok {
				if previous.Size != desc.Size || previous.MediaType != desc.MediaType {
					return nil, fmt.Errorf("conflicting OCI blob descriptor %s", desc.Digest)
				}
				continue
			}
			if desc.Size > importSnapshotLimit-offset || len(seen) >= importObjectLimit {
				return nil, fmt.Errorf("OCI snapshot exceeds its byte or object limit")
			}
			if err := snapshotBlob(root, spool, desc); err != nil {
				return nil, err
			}
			seen[desc.Digest] = desc
			blobs = append(blobs, importObject{desc: desc, offset: offset})
			offset += desc.Size
		}
		manifests = append(manifests, importObject{desc: child, raw: raw})
	}
	return append(append(blobs, manifests...), importObject{desc: top, raw: rawIndex}), nil
}

func importDescriptor(desc v1.Descriptor, media types.MediaType, cap int64) bool {
	return desc.Digest.Algorithm == "sha256" && validImageDigest(desc.Digest.Hex) &&
		desc.MediaType == media && desc.Size > 0 && desc.Size <= cap && len(desc.URLs) == 0
}

func decodeImportDescriptor(raw []byte, desc *v1.Descriptor) error {
	var wire struct {
		v1.Descriptor
		// Raw JSON preserves explicit null separately from an omitted member.
		Data jsontext.Value `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire, json.RejectUnknownMembers(true)); err != nil {
		return err
	}
	if wire.Data != nil {
		return fmt.Errorf("inline OCI descriptor data is not supported")
	}
	*desc = wire.Descriptor
	return nil
}

func openImportFile(root *os.Root, path string, cap int64) (*os.File, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > cap {
		return nil, fmt.Errorf("invalid OCI file type or size: %s", path)
	}
	// A replacement FIFO must not block between the regular-file check and open.
	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Size() != info.Size() {
		file.Close()
		return nil, fmt.Errorf("OCI file changed while opening: %s", path)
	}
	return file, nil
}

// readImportJSON returns bounded metadata bytes that match desc, if given.
func readImportJSON(root *os.Root, path string, desc *v1.Descriptor) ([]byte, error) {
	file, err := openImportFile(root, path, importMetadataLimit)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, importMetadataLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > importMetadataLimit {
		return nil, fmt.Errorf("cannot read bounded OCI metadata: %s", path)
	}
	if desc != nil {
		digest, size, err := v1.SHA256(bytes.NewReader(raw))
		if err != nil || digest != desc.Digest || size != desc.Size {
			return nil, fmt.Errorf("OCI manifest digest or size mismatch: %s", desc.Digest)
		}
	}
	return raw, nil
}

func importJSON(root *os.Root, path string, desc *v1.Descriptor, out any) ([]byte, error) {
	raw, err := readImportJSON(root, path, desc)
	if err != nil {
		return nil, err
	}
	// json/v2 matches struct keys case-sensitively and rejects duplicate names.
	// Reject unknown members so aliases such as "Layers" cannot reach a registry.
	if err := json.Unmarshal(raw, out, json.RejectUnknownMembers(true),
		json.WithUnmarshalers(json.UnmarshalFunc(decodeImportDescriptor))); err != nil {
		return nil, fmt.Errorf("invalid exact OCI metadata in %s: %w", path, err)
	}
	return raw, nil
}

func importManifest(root *os.Root, desc v1.Descriptor, media types.MediaType, out any) ([]byte, error) {
	if !importDescriptor(desc, media, importMetadataLimit) {
		return nil, fmt.Errorf("invalid OCI manifest descriptor %s", desc.Digest)
	}
	return importJSON(root, "blobs/sha256/"+desc.Digest.Hex, &desc, out)
}

func snapshotBlob(root *os.Root, dest io.Writer, desc v1.Descriptor) error {
	file, err := openImportFile(root, "blobs/sha256/"+desc.Digest.Hex, desc.Size)
	if err != nil {
		return err
	}
	defer file.Close()
	// The hash reads exactly the bytes copied into the snapshot, even if the
	// workspace file is overwritten in place while the descriptor is open.
	digest, size, err := v1.SHA256(io.TeeReader(io.LimitReader(file, desc.Size+1), dest))
	if err != nil || digest != desc.Digest || size != desc.Size {
		return fmt.Errorf("could not snapshot exact OCI blob %s", desc.Digest)
	}
	return nil
}
