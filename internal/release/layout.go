package release

import (
	"archive/tar"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

const (
	annotationRefName   = "org.opencontainers.image.ref.name"
	annotationImageName = "io.containerd.image.name"
)

var pullBackoff = remote.Backoff{Duration: time.Second, Factor: 3, Jitter: 0.1, Steps: 5}

func PullLayout(ctx context.Context, ref, dest, cacheDir, arch string) (string, error) {
	return pullLayout(ctx, blobCache{dir: cacheDir, next: downloadTransport, idle: blobIdleTimeout, pause: blobPauseBase}, ref, dest, v1.Platform{OS: "linux", Architecture: arch})
}

func pullLayout(ctx context.Context, transport http.RoundTripper, ref, dest string, platform v1.Platform) (string, error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return "", err
	}
	desc, err := remote.Get(parsed, remote.WithContext(ctx), remote.WithTransport(transport), remote.WithRetryBackoff(pullBackoff))
	if err != nil {
		return "", fmt.Errorf("pull %s: %w", ref, err)
	}
	if err := packLayout(ref, dest, func(path layout.Path) (v1.Descriptor, error) {
		return writePlatform(path, desc, platform)
	}); err != nil {
		return "", fmt.Errorf("write layout %s: %w", ref, err)
	}
	return desc.Digest.String(), nil
}

// PackLocalIndex preserves the pinned index and packs only the chosen platform.
func PackLocalIndex(source, ref, dest, arch string) (string, error) {
	parsed, err := name.NewDigest(ref, name.StrictValidation)
	if err != nil {
		return "", fmt.Errorf("the local Bedrock image requires a digest-pinned reference: %w", err)
	}
	expected, err := v1.NewHash(parsed.DigestStr())
	if err != nil {
		return "", err
	}
	if err := requireOCILayout(source); err != nil {
		return "", err
	}
	root, err := layout.ImageIndexFromPath(source)
	if err != nil {
		return "", err
	}
	outer, err := root.IndexManifest()
	if err != nil {
		return "", err
	}
	var declared v1.Descriptor
	for _, descriptor := range outer.Manifests {
		if descriptor.Digest == expected {
			if declared.Size != 0 || !descriptor.MediaType.IsIndex() || descriptor.Size <= 0 {
				return "", fmt.Errorf("invalid or duplicate local OCI index descriptor for %s", expected)
			}
			declared = descriptor
		}
	}
	index, err := root.ImageIndex(expected)
	if err != nil {
		return "", err
	}
	top, err := describe(index)
	if err != nil {
		return "", err
	}
	if top.Digest != expected || top.Size != declared.Size {
		return "", fmt.Errorf("local index differs from its pinned descriptor for %s", expected)
	}
	platform := v1.Platform{OS: "linux", Architecture: arch}
	manifest, err := index.IndexManifest()
	if err != nil {
		return "", err
	}
	child, err := platformManifest(manifest.Manifests, platform)
	if err != nil {
		return "", err
	}
	matches := 0
	for _, candidate := range manifest.Manifests {
		if candidate.MediaType.IsImage() && candidate.Platform != nil && platformMatches(*candidate.Platform, platform) {
			matches++
		}
	}
	if matches != 1 {
		return "", fmt.Errorf("local index has multiple %s manifests", platform)
	}
	image, err := index.Image(child.Digest)
	if err != nil {
		return "", err
	}
	actual, err := describe(image)
	if err != nil {
		return "", err
	}
	if actual.Digest != child.Digest || actual.Size != child.Size {
		return "", fmt.Errorf("local %s manifest differs from its index descriptor", platform)
	}
	if err := packLayout(ref, dest, func(path layout.Path) (v1.Descriptor, error) {
		if err := writeIndexPlatform(path, index, platform); err != nil {
			return v1.Descriptor{}, err
		}
		return top, checkLocalBlobs(string(path), image, platform, top, child)
	}); err != nil {
		return "", fmt.Errorf("pack local %s image: %w", platform, err)
	}
	return expected.String(), nil
}

func requireOCILayout(source string) error {
	file := filepath.Join(source, "oci-layout")
	info, err := os.Lstat(file)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > 1024 {
		return fmt.Errorf("invalid OCI image layout marker")
	}
	marker, err := os.Open(file)
	if err != nil {
		return err
	}
	defer marker.Close()
	raw, err := io.ReadAll(io.LimitReader(marker, 1025))
	if err != nil {
		return err
	}
	var version struct {
		ImageLayoutVersion string `json:"imageLayoutVersion"`
	}
	if len(raw) > 1024 || json.Unmarshal(raw, &version) != nil || version.ImageLayoutVersion != "1.0.0" {
		return fmt.Errorf("expected an OCI image layout version 1.0.0")
	}
	return nil
}

func checkLocalBlobs(source string, image v1.Image, platform v1.Platform, descriptors ...v1.Descriptor) error {
	manifest, err := image.Manifest()
	if err != nil {
		return err
	}
	for _, blob := range append(append(descriptors, manifest.Config), manifest.Layers...) {
		if blob.Digest.Algorithm != "sha256" || !validImageDigest(blob.Digest.Hex) {
			return fmt.Errorf("invalid local OCI blob digest %s", blob.Digest)
		}
		file := filepath.Join(source, "blobs", "sha256", blob.Digest.Hex)
		info, err := os.Lstat(file)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != blob.Size {
			return fmt.Errorf("invalid local OCI blob type or size: %s", blob.Digest)
		}
		digest, err := FileSHA256(file)
		if err != nil {
			return err
		}
		if digest != blob.Digest.String() {
			return fmt.Errorf("local OCI blob checksum mismatch: %s", blob.Digest)
		}
	}
	copiedConfig, err := os.Open(filepath.Join(source, "blobs", "sha256", manifest.Config.Digest.Hex))
	if err != nil {
		return err
	}
	defer copiedConfig.Close()
	return checkLocalPlatform(copiedConfig, platform)
}

func checkLocalPlatform(copiedConfig io.Reader, platform v1.Platform) error {
	var config v1.ConfigFile
	decoder := json.NewDecoder(copiedConfig)
	if err := decoder.Decode(&config); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("unexpected trailing data in local image config")
	}
	have := v1.Platform{OS: config.OS, Architecture: config.Architecture, Variant: config.Variant}
	if !platformMatches(have, platform) {
		return fmt.Errorf("the local image config is %s, the bundle is for %s", have, platform)
	}
	return nil
}

func packLayout(ref, dest string, write func(layout.Path) (v1.Descriptor, error)) error {
	names, err := ContainerdNames(ref)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(dest), ".layout-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path, err := layout.Write(dir, empty.Index)
	if err != nil {
		return err
	}
	top, err := write(path)
	if err != nil {
		return err
	}
	for _, named := range names {
		if err := path.AppendDescriptor(withRefName(top, named)); err != nil {
			return err
		}
	}
	return tarDirectory(dir, dest)
}

func withRefName(desc v1.Descriptor, ref string) v1.Descriptor {
	annotations := map[string]string{}
	maps.Copy(annotations, desc.Annotations)
	maps.Copy(annotations, map[string]string{annotationRefName: ref, annotationImageName: ref})
	desc.Annotations = annotations
	return desc
}

func ContainerdNames(ref string) ([]string, error) {
	base, digest, pinned := strings.Cut(ref, "@")
	if !pinned {
		named, err := containerdName(ref)
		return []string{named}, err
	}
	byDigest, err := containerdName(repositoryOf(base) + "@" + digest)
	if err != nil {
		return nil, err
	}
	if !hasTag(base) {
		return []string{byDigest}, nil
	}
	byTag, err := containerdName(base)
	if err != nil {
		return nil, err
	}
	return []string{byTag, byDigest}, nil
}

func hasTag(ref string) bool {
	return strings.LastIndex(ref, ":") > strings.LastIndex(ref, "/")
}

func repositoryOf(ref string) string {
	if !hasTag(ref) {
		return ref
	}
	return ref[:strings.LastIndex(ref, ":")]
}

func containerdName(ref string) (string, error) {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return "", err
	}
	registry := parsed.Context().RegistryStr()
	if registry == name.DefaultRegistry {
		registry = "docker.io"
	}
	repository := registry + "/" + parsed.Context().RepositoryStr()
	if digest, ok := parsed.(name.Digest); ok {
		return repository + "@" + digest.DigestStr(), nil
	}
	return repository + ":" + parsed.Identifier(), nil
}

func tarDirectory(dir, dest string) error {
	scratch, err := os.MkdirTemp(filepath.Dir(dest), ".layout-tar-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	part := filepath.Join(scratch, "image.tar")
	file, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(file)
	writeErr := writeTarEntries(tw, dir)
	closeErr := firstError(writeErr, tw.Close(), file.Close())
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(part, dest)
}

func writeTarEntries(tw *tar.Writer, dir string) error {
	return filepath.WalkDir(dir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if entry.IsDir() {
			header.Name += "/"
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		src, err := os.Open(path)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(tw, src)
		return err
	})
}
