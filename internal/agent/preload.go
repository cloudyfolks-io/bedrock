package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func ArchiveInitBundle(root, bundleDir string) error {
	manifest := filepath.Join(bundleDir, release.BundleFileName)
	spec, err := readBundleSpec(manifest)
	if err != nil {
		return err
	}
	archive := archiveVersionDir(root, spec.Version)
	if err := keepTarball(filepath.Join(bundleDir, bundleImagesDir, airgapFile), filepath.Join(archive, airgapFile)); err != nil {
		return err
	}
	return keepTarball(manifest, filepath.Join(archive, release.BundleFileName))
}

func keepTarball(staged, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.Link(staged, dest); err != nil {
		if errors.Is(err, syscall.EXDEV) {
			return release.CopyFile(staged, dest)
		}
		return err
	}
	return nil
}

func readBundleSpec(path string) (release.BundleSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return release.BundleSpec{}, err
	}
	var spec release.BundleSpec
	if err := sigyaml.Unmarshal(raw, &spec); err != nil {
		return release.BundleSpec{}, fmt.Errorf("%s: %w", release.BundleFileName, err)
	}
	return spec, nil
}

func containerdImages(ctx context.Context, e host.Exec) ([]string, error) {
	out, err := e.Run(ctx, k0s.DefaultBinary, "ctr", "--namespace", "k8s.io", "images", "ls", "--quiet")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

func requireImages(ctx context.Context, e host.Exec, binary string, wanted []string) error {
	targets, err := containerdTargets(ctx, e, binary)
	if err != nil {
		return err
	}
	for _, image := range wanted {
		names, err := release.ContainerdNames(image)
		if err != nil {
			return err
		}
		// Every name of a pinned ref must resolve to its digest, or a tampered tarball could point the tag elsewhere.
		_, digest, pinned := strings.Cut(image, "@")
		for _, name := range names {
			target, present := targets[name]
			switch {
			case !present:
				return fmt.Errorf("image %s missing after import, want names %v", image, names)
			case pinned && target != digest:
				return fmt.Errorf("image %s: %s points to %s after import, want %s", image, name, target, digest)
			}
		}
	}
	return nil
}

func WaitForImages(ctx context.Context, e host.Exec, binary string, wanted []string, interval time.Duration) error {
	if len(wanted) == 0 {
		return nil
	}
	var lastErr error
	err := wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		checkCtx, cancel := context.WithTimeout(ctx, ctrCallTimeout)
		defer cancel()
		lastErr = requireImages(checkCtx, e, binary, wanted)
		return lastErr == nil, nil
	})
	if err != nil {
		return fmt.Errorf("wait for offline images: %w", errors.Join(err, lastErr))
	}
	return nil
}

func containerdTargets(ctx context.Context, e host.Exec, binary string) (map[string]string, error) {
	out, err := e.Run(ctx, binary, "ctr", "--namespace", "k8s.io", "images", "ls")
	if err != nil {
		return nil, err
	}
	targets := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] == "REF" {
			continue
		}
		targets[fields[0]] = fields[2]
	}
	return targets, nil
}

func containsAll(present, names []string) bool {
	for _, name := range names {
		if !slices.Contains(present, name) {
			return false
		}
	}
	return true
}

// ArchiveBundle puts every image of an unpacked bundle into the archive of
// its version, from where the agent imports and pins them. bundle.yaml comes
// last, so an archive that has it is complete.
func ArchiveBundle(root, bundleDir string) error {
	manifest := filepath.Join(bundleDir, release.BundleFileName)
	spec, err := readBundleSpec(manifest)
	if err != nil {
		return err
	}
	archive := archiveVersionDir(root, spec.Version)
	files := []string{airgapFile}
	for _, image := range spec.Images {
		files = append(files, image.File)
	}
	for _, file := range files {
		if err := placeDurably(filepath.Join(bundleDir, bundleImagesDir, file), filepath.Join(archive, file)); err != nil {
			return err
		}
	}
	return placeDurably(manifest, filepath.Join(archive, release.BundleFileName))
}

// placeDurably gives dest the content of src, so that dest is complete
// whenever it exists, also after a power cut.
func placeDurably(src, dest string) error {
	same, err := sameContent(src, dest)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if same {
		return nil
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	part := dest + ".part"
	if err := removeIfPresent(part); err != nil {
		return err
	}
	if err := release.SyncPath(src); err != nil {
		return err
	}
	if err := keepTarball(src, part); err != nil {
		return err
	}
	if err := release.SyncPath(part); err != nil {
		return err
	}
	if err := os.Rename(part, dest); err != nil {
		return err
	}
	for _, parent := range []string{dir, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir))} {
		if err := release.SyncPath(parent); err != nil {
			return err
		}
	}
	return nil
}
