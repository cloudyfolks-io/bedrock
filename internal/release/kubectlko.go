package release

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const (
	// KubectlKoBundlePath is kubectl-ko in a bundle.
	KubectlKoBundlePath = "fabric/kubectl-ko"
	// KubectlKoBinary is where Bedrock installs the kubectl plugin of
	// Fabric on every host: kubectl ko nb|sb status|stale|backup ...
	KubectlKoBinary = hostpaths.KubectlKoBinary
	// kubectlKoImagePath is the script in the Fabric image
	// (dist/images/Dockerfile: COPY kubectl-ko /fabric/).
	kubectlKoImagePath = "fabric/kubectl-ko"
	kubectlKoMaxBytes  = 4 << 20
)

// BundleTool is a host tool of a bundle that comes out of a digest-pinned
// image of the release, so the tool has the version of what runs.
type BundleTool struct {
	Image  string `json:"image"`
	SHA256 string `json:"sha256"`
}

// FabricImage returns the digest-pinned Fabric image of the release
// images: the repository named fabric. ok is false without one.
func FabricImage(images []string) (string, bool, error) {
	var found []string
	for _, ref := range images {
		base, _, _ := strings.Cut(ref, "@")
		repository := repositoryOf(base)
		if path.Base(repository) == "fabric" {
			found = append(found, ref)
		}
	}
	switch len(found) {
	case 0:
		return "", false, nil
	case 1:
		if _, err := name.NewDigest(found[0], name.StrictValidation); err != nil {
			return "", false, fmt.Errorf("the Fabric image %s is not pinned by digest: %w", found[0], err)
		}
		return found[0], true, nil
	default:
		return "", false, fmt.Errorf("the release has more than one Fabric image: %s", strings.Join(found, ", "))
	}
}

// KubectlKoFromArchive reads /fabric/kubectl-ko out of the image archive of
// a bundle (a tar of an OCI layout). It checks the chain from the pinned
// digest of ref to the layers, so the script is the one of that image.
func KubectlKoFromArchive(archive, ref, arch string) ([]byte, error) {
	pinned, err := name.NewDigest(ref, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	want, err := v1.NewHash(pinned.DigestStr())
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(archive), ".kubectl-ko-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file, err := os.Open(archive)
	if err != nil {
		return nil, err
	}
	err = extractAll(tar.NewReader(file), dir)
	file.Close()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", archive, err)
	}
	image, err := pinnedImage(layout.Path(dir), want, arch)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	script, err := fileFromLayers(image, kubectlKoImagePath)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	return script, nil
}

func pinnedImage(path layout.Path, want v1.Hash, arch string) (v1.Image, error) {
	root, err := path.ImageIndex()
	if err != nil {
		return nil, err
	}
	top, err := root.IndexManifest()
	if err != nil {
		return nil, err
	}
	var desc *v1.Descriptor
	for i := range top.Manifests {
		if top.Manifests[i].Digest == want {
			desc = &top.Manifests[i]
			break
		}
	}
	if desc == nil {
		return nil, fmt.Errorf("the archive does not hold the pinned digest %s", want)
	}
	if !desc.MediaType.IsIndex() {
		image, err := root.Image(want)
		if err != nil {
			return nil, err
		}
		return image, checkDigest(image.RawManifest, want)
	}
	index, err := root.ImageIndex(want)
	if err != nil {
		return nil, err
	}
	if err := checkDigest(index.RawManifest, want); err != nil {
		return nil, err
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		return nil, err
	}
	child, err := platformManifest(manifest.Manifests, v1.Platform{OS: "linux", Architecture: arch})
	if err != nil {
		return nil, err
	}
	image, err := index.Image(child.Digest)
	if err != nil {
		return nil, err
	}
	return image, checkDigest(image.RawManifest, child.Digest)
}

func checkDigest(raw func() ([]byte, error), want v1.Hash) error {
	body, err := raw()
	if err != nil {
		return err
	}
	if got := sha256.Sum256(body); want.Algorithm != "sha256" || hex.EncodeToString(got[:]) != want.Hex {
		return fmt.Errorf("the manifest does not match its digest %s", want)
	}
	return nil
}

// fileFromLayers returns the file of the top layer that has it, after the
// whiteouts of the layers above. It checks the digest of every layer.
func fileFromLayers(image v1.Image, file string) ([]byte, error) {
	layers, err := image.Layers()
	if err != nil {
		return nil, err
	}
	var content []byte
	found := false
	dir, base := path.Split(file)
	for _, layer := range layers {
		if err := checkLayerDigest(layer); err != nil {
			return nil, err
		}
		reader, err := layer.Uncompressed()
		if err != nil {
			return nil, err
		}
		tr := tar.NewReader(reader)
		for {
			header, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				reader.Close()
				return nil, err
			}
			entry := strings.TrimPrefix(path.Clean("/"+header.Name), "/")
			switch {
			case entry == path.Join(dir, ".wh."+base), entry == path.Join(dir, ".wh..wh..opq"):
				content, found = nil, false
			case entry == file && header.Typeflag == tar.TypeReg:
				if header.Size > kubectlKoMaxBytes {
					reader.Close()
					return nil, fmt.Errorf("%s has %d bytes", file, header.Size)
				}
				content, err = io.ReadAll(tr)
				if err != nil {
					reader.Close()
					return nil, err
				}
				found = true
			case entry == file:
				content, found = nil, false
			}
		}
		reader.Close()
	}
	if !found {
		return nil, fmt.Errorf("the image has no regular file /%s", file)
	}
	return content, nil
}

func checkLayerDigest(layer v1.Layer) error {
	want, err := layer.Digest()
	if err != nil {
		return err
	}
	reader, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer reader.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, reader); err != nil {
		return err
	}
	if want.Algorithm != "sha256" || hex.EncodeToString(hash.Sum(nil)) != want.Hex {
		return fmt.Errorf("layer %s does not match its digest", want)
	}
	return nil
}

// InstallKubectlKo copies kubectl-ko of an unpacked bundle to root's
// /usr/local/bin after it checked the SHA-256 of bundle.yaml. A bundle
// without kubectl-ko installs nothing.
func InstallKubectlKo(bundleDir string, spec BundleSpec, root string) (bool, error) {
	if spec.KubectlKo == nil {
		return false, nil
	}
	return true, InstallVerified(filepath.Join(bundleDir, filepath.FromSlash(KubectlKoBundlePath)), filepath.Join(root, KubectlKoBinary), spec.KubectlKo.SHA256)
}

// InstallVerified copies src to dest, executable, when its SHA-256 is want.
// The copy replaces dest atomically, and a dest that already has the
// checksum is left alone.
func InstallVerified(src, dest, want string) error {
	if got, err := FileSHA256(dest); err == nil && got == want {
		return os.Chmod(dest, 0o755)
	}
	got, err := FileSHA256(src)
	if err != nil {
		return err
	}
	if want == "" || got != want {
		return fmt.Errorf("%s: checksum mismatch", src)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	next := dest + ".new"
	if err := writeExecutable(src, next, want); err != nil {
		os.Remove(next)
		return err
	}
	if err := os.Rename(next, dest); err != nil {
		return err
	}
	return SyncPath(filepath.Dir(dest))
}

func writeExecutable(src, dest, want string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = PacedCopy(out, in)
	if err := errors.Join(err, out.Chmod(0o755), out.Sync(), out.Close()); err != nil {
		return err
	}
	got, err := FileSHA256(dest)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s: checksum mismatch after the copy", dest)
	}
	return nil
}
