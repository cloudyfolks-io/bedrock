package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/depot"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func preload(ctx context.Context, env StepEnv) (Outcome, error) {
	deps := env.Deps
	staged := filepath.Join(deps.Root, stagedDir, env.Upgrade.Spec.Version)
	binaries := []struct{ path, dest, checksum string }{
		{"k0s/k0s", filepath.Join(staged, "k0s"), env.Target.Spec.K0sChecksums[runtime.GOARCH]},
		{"bedrock/bedrock", filepath.Join(staged, "bedrock"), env.Target.Spec.BedrockChecksums[runtime.GOARCH]},
	}
	for _, binary := range binaries {
		if err := fetchVerified(ctx, deps, env.Upgrade.Spec.Depot+"/"+binary.path, binary.dest, binary.checksum); err != nil {
			return Outcome{}, err
		}
	}
	if err := stageKubectlKo(ctx, deps, env.Upgrade.Spec.Depot, staged, env.Target.Spec); err != nil {
		return Outcome{}, err
	}
	if err := keepPrevious(deps.Root); err != nil {
		return Outcome{}, err
	}
	if !runsContainers(deps.Root) {
		return Outcome{Message: "k0s and bedrock staged"}, nil
	}
	count, err := preloadImages(ctx, deps, env.Upgrade.Spec.Depot, filepath.Join(staged, "images"), env.Target.Spec)
	if err != nil {
		return Outcome{}, err
	}
	return Outcome{Message: fmt.Sprintf("k0s, bedrock and %d images staged", count)}, nil
}

// stageKubectlKo stages kubectl-ko of the new bundle, the kubectl plugin
// of its Fabric, with the bundle.yaml that pins it. The agent update step
// installs it. A bundle without kubectl-ko stages nothing.
func stageKubectlKo(ctx context.Context, deps Deps, bundleURL, staged string, target v1alpha1.ReleaseSpec) error {
	manifest := filepath.Join(staged, release.BundleFileName)
	if err := depot.Download(ctx, deps.HTTP, bundleURL+"/"+release.BundleFileName, manifest); err != nil {
		return err
	}
	spec, err := readBundleSpec(manifest)
	if err != nil {
		return err
	}
	tool, err := kubectlKoOf(spec, target)
	if err != nil || tool == nil {
		return err
	}
	return fetchVerified(ctx, deps, bundleURL+"/"+release.KubectlKoBundlePath, filepath.Join(staged, kubectlKoStaged), tool.SHA256)
}

const kubectlKoStaged = "kubectl-ko"

// kubectlKoOf returns the kubectl-ko of a bundle when it comes from a
// Fabric image of the target release.
func kubectlKoOf(spec release.BundleSpec, target v1alpha1.ReleaseSpec) (*release.BundleTool, error) {
	if spec.Version != target.Version {
		return nil, fmt.Errorf("%s: version %q, want %q", release.BundleFileName, spec.Version, target.Version)
	}
	if spec.KubectlKo == nil {
		return nil, nil
	}
	if !slices.Contains(target.Images, spec.KubectlKo.Image) {
		return nil, fmt.Errorf("%s: kubectl-ko comes from %q, which is not an image of release %s", release.BundleFileName, spec.KubectlKo.Image, target.Version)
	}
	return spec.KubectlKo, nil
}

func fetchVerified(ctx context.Context, deps Deps, url, dest, checksum string) error {
	if _, err := os.Stat(dest); err == nil && depot.Verify(dest, checksum) == nil {
		return nil
	}
	if err := depot.Download(ctx, deps.HTTP, url, dest); err != nil {
		return err
	}
	if err := depot.Verify(dest, checksum); err != nil {
		return err
	}
	return os.Chmod(dest, 0o755)
}

func keepPrevious(root string) error {
	dest := filepath.Join(root, previousK0s)
	if _, err := os.Stat(dest); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := release.CopyFile(filepath.Join(root, k0s.DefaultBinary), dest); err != nil {
		return err
	}
	return os.Chmod(dest, 0o755)
}

func runsContainers(root string) bool {
	_, err := os.Stat(filepath.Join(root, containerdSocket))
	return err == nil
}

func preloadImages(ctx context.Context, deps Deps, bundleURL, dir string, target v1alpha1.ReleaseSpec) (int, error) {
	manifest := filepath.Join(dir, release.BundleFileName)
	if err := depot.Download(ctx, deps.HTTP, bundleURL+"/"+release.BundleFileName, manifest); err != nil {
		return 0, err
	}
	spec, err := readBundleSpec(manifest)
	if err != nil {
		return 0, err
	}
	if err := checkDepotBundle(spec, target); err != nil {
		return 0, err
	}
	present, err := containerdImages(ctx, deps.Exec)
	if err != nil {
		return 0, err
	}
	files := []string{airgapFile}
	refs := map[string]string{}
	for _, image := range spec.Images {
		refs[image.File] = image.Ref
		names, err := release.ContainerdNames(image.Ref)
		if err != nil {
			return 0, err
		}
		if !containsAll(present, names) {
			files = append(files, image.File)
		}
	}
	archive := archiveVersionDir(deps.Root, spec.Version)
	for _, file := range files {
		staged := filepath.Join(dir, file)
		if err := depot.Download(ctx, deps.HTTP, bundleURL+"/images/"+file, staged); err != nil {
			return 0, err
		}
		if file == airgapFile {
			if err := depot.Verify(staged, target.K0sAirgapChecksums[runtime.GOARCH]); err != nil {
				return 0, err
			}
		} else if err := checkTarballNames(staged, refs[file]); err != nil {
			return 0, err
		}
		if _, err := deps.Exec.Run(ctx, k0s.DefaultBinary, "ctr", "--namespace", "k8s.io", "images", "import", staged); err != nil {
			return 0, err
		}
		if err := keepTarball(staged, filepath.Join(archive, file)); err != nil {
			return 0, err
		}
	}
	if err := keepTarball(manifest, filepath.Join(archive, release.BundleFileName)); err != nil {
		return 0, err
	}
	if err := os.RemoveAll(dir); err != nil {
		return 0, err
	}
	if err := requireImages(ctx, deps.Exec, k0s.DefaultBinary, target.Images); err != nil {
		return 0, err
	}
	return len(target.Images), syncHostImages(ctx, deps)
}

// checkDepotBundle accepts only the version and images of the target release, because the depot is served over plain HTTP.
func checkDepotBundle(spec release.BundleSpec, target v1alpha1.ReleaseSpec) error {
	if spec.Version != target.Version {
		return fmt.Errorf("%s: version %q, want %q", release.BundleFileName, spec.Version, target.Version)
	}
	for _, image := range spec.Images {
		if !slices.Contains(target.Images, image.Ref) && image.Ref != target.Image {
			return fmt.Errorf("%s: image %q is not in release %s", release.BundleFileName, image.Ref, target.Version)
		}
		if image.File != release.ImageFileName(image.Ref) {
			return fmt.Errorf("%s: image %q has file %q, want %q", release.BundleFileName, image.Ref, image.File, release.ImageFileName(image.Ref))
		}
	}
	return nil
}

// checkTarballNames accepts a tarball only when it names no image but ref, because ctr imports every name a tarball holds.
func checkTarballNames(file, ref string) error {
	want, err := release.ContainerdNames(ref)
	if err != nil {
		return err
	}
	names, err := tarballImageNames(file)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return fmt.Errorf("%s: names no image, want %v", filepath.Base(file), want)
	}
	for _, name := range names {
		if !slices.Contains(want, name) {
			return fmt.Errorf("%s: names image %q, want only %v", filepath.Base(file), name, want)
		}
	}
	return nil
}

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
