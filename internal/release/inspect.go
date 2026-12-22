package release

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/klauspost/compress/zstd"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const maxSpecBytes = 4 << 20

// BundleContents is what a bundle archive holds, read without unpacking it.
type BundleContents struct {
	Spec    BundleSpec
	Release platformv1.ReleaseSpec
	Size    int64
	Sizes   map[string]int64
}

func InspectBundle(file string) (BundleContents, error) {
	in, err := os.Open(file)
	if err != nil {
		return BundleContents{}, err
	}
	defer in.Close()
	zr, err := zstd.NewReader(in)
	if err != nil {
		return BundleContents{}, err
	}
	defer zr.Close()
	contents := BundleContents{Sizes: map[string]int64{}}
	specs := map[string]any{BundleFileName: &contents.Spec, path.Join(bundleReleaseDir, releaseFile): &contents.Release}
	tr := tar.NewReader(zr)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return BundleContents{}, err
		}
		name := path.Clean(header.Name)
		contents.Size += header.Size
		contents.Sizes[name] = header.Size
		into, wanted := specs[name]
		if !wanted {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(tr, maxSpecBytes))
		if err != nil {
			return BundleContents{}, err
		}
		if err := sigyaml.Unmarshal(raw, into); err != nil {
			return BundleContents{}, fmt.Errorf("%s: %w", name, err)
		}
	}
	for name := range specs {
		if _, found := contents.Sizes[name]; !found {
			return BundleContents{}, fmt.Errorf("the archive has no %s, it is not a Bedrock bundle", name)
		}
	}
	return contents, nil
}
