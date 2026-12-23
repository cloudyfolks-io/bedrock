package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var (
	installedStateDir = hostpaths.Rel(hostpaths.StateDir)
	unitFileDir       = hostpaths.Rel(hostpaths.SystemdUnitDir)
)

const (
	bundleInstallUsage = "usage: bedrock bundle install <file> [--images-only]"
	controllerUnit     = hostpaths.ControllerUnit
	workerUnit         = hostpaths.WorkerUnit
	airgapTarball      = "k0s-airgap.tar"
)

type bundleInstallOptions struct {
	file       string
	imagesOnly bool
}

type BundleInstallDeps struct {
	Exec      host.Exec
	Root      string
	Uid       int
	Arch      string
	DiskSpace func(string) (host.Space, error)
}

func parseBundleInstallFlags(args []string, stderr io.Writer) (bundleInstallOptions, error) {
	var o bundleInstallOptions
	flags := flag.NewFlagSet("bundle install", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.BoolVar(&o.imagesOnly, "images-only", false, "only put the images on this host, install no binary")
	var positional []string
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return o, err
		}
		args = flags.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, bundleInstallUsage)
		return o, errors.New("one bundle file is required")
	}
	o.file = positional[0]
	return o, nil
}

func bundleInstall(args []string, stdout, stderr io.Writer) int {
	o, err := parseBundleInstallFlags(args, stderr)
	if err != nil {
		return 2
	}
	deps := BundleInstallDeps{Exec: host.RealExec{}, Root: "/", Uid: os.Getuid(), Arch: runtime.GOARCH, DiskSpace: host.DiskSpace}
	return runBundleInstall(context.Background(), o, deps, stdout, stderr)
}

func runBundleInstall(ctx context.Context, o bundleInstallOptions, deps BundleInstallDeps, stdout, stderr io.Writer) int {
	if err := installBundle(ctx, o, deps, stdout); err != nil {
		return fail(stderr, fmt.Errorf("bundle install: %w", err))
	}
	return 0
}

func installBundle(ctx context.Context, o bundleInstallOptions, deps BundleInstallDeps, stdout io.Writer) error {
	if deps.Uid != 0 {
		return errors.New("run this as root on the host")
	}
	controller, err := installedRole(deps.Root)
	if err != nil {
		return err
	}
	unlock, err := lockInstall(deps.Root)
	if err != nil {
		return err
	}
	defer unlock()
	step(stdout, "reading %s", o.file)
	contents, err := release.InspectBundle(o.file)
	if err != nil {
		return err
	}
	if err := checkInstallable(ctx, contents, deps); err != nil {
		return err
	}
	if controller {
		if err := checkAddons(ctx, contents.Release, o.imagesOnly, deps, stdout); err != nil {
			return err
		}
	}
	unpacked := filepath.Join(deps.Root, installedStateDir, "bundle")
	if err := os.RemoveAll(unpacked); err != nil {
		return err
	}
	if err := checkSpace(contents, o.imagesOnly, deps); err != nil {
		return err
	}
	defer os.RemoveAll(unpacked)
	step(stdout, "unpacking the bundle")
	spec, err := release.OpenBundle(o.file, unpacked)
	if err != nil {
		return err
	}
	bundle, err := release.Load(os.DirFS(filepath.Join(unpacked, "release")))
	if err != nil {
		return err
	}
	binaries, err := verifiedBinaries(unpacked, spec, bundle, deps)
	if err != nil {
		return err
	}
	step(stdout, "archiving %d images of %s", len(spec.Images)+1, spec.Version)
	if err := agent.ArchiveBundle(deps.Root, unpacked); err != nil {
		return err
	}
	if o.imagesOnly {
		fmt.Fprintf(stdout, "images of %s are on this host, no binary changed\n", spec.Version)
		return nil
	}
	if controller {
		step(stdout, "keeping the release directory")
		if err := keepReleaseDir(filepath.Join(unpacked, "release"), filepath.Join(deps.Root, agent.ReleaseDir, spec.Version)); err != nil {
			return err
		}
	}
	for _, binary := range binaries {
		step(stdout, "installing %s", binary.dest)
		if err := release.InstallVerified(binary.src, filepath.Join(deps.Root, binary.dest), binary.sum); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "%s is installed and nothing was restarted; restart with: bedrock restart-k0s\n", spec.Version)
	return nil
}

// lockInstall keeps a second run away from the unpacked bundle and the
// temporary files of the first one. The lock ends with the process.
func lockInstall(root string) (func(), error) {
	path := filepath.Join(root, installedStateDir)
	if err := os.MkdirAll(path, 0o755); err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		err = errors.New("another bundle install runs on this host")
	}
	if err != nil {
		dir.Close()
		return nil, err
	}
	return func() { dir.Close() }, nil
}

func installedRole(root string) (controller bool, err error) {
	has := func(unit string) bool {
		_, err := os.Stat(filepath.Join(root, unitFileDir, unit))
		return err == nil
	}
	if !has(hostpaths.AgentUnit) || !has(controllerUnit) && !has(workerUnit) {
		return false, errors.New("Bedrock did not install this host (no " + hostpaths.AgentUnitName + " and k0s service); use bedrock init or bedrock join")
	}
	return has(controllerUnit), nil
}

func checkInstallable(ctx context.Context, contents release.BundleContents, deps BundleInstallDeps) error {
	spec, target := contents.Spec, contents.Release
	if spec.Arch != deps.Arch {
		return fmt.Errorf("bundle is for %s, this host is %s", spec.Arch, deps.Arch)
	}
	if _, err := version.ParseSemantic(spec.Version); err != nil || spec.Version != target.Version || spec.K0sVersion != target.K0sVersion || filepath.Base(spec.Version) != spec.Version {
		return fmt.Errorf("bundle.yaml (%s, k0s %s) and release.yaml (%s, k0s %s) do not describe one release", spec.Version, spec.K0sVersion, target.Version, target.K0sVersion)
	}
	files := []string{airgapTarball}
	for _, image := range spec.Images {
		if path.Base(image.File) != image.File || !strings.HasSuffix(image.File, ".tar") {
			return fmt.Errorf("bundle.yaml names the image file %q", image.File)
		}
		files = append(files, image.File)
	}
	for _, file := range files {
		if _, found := contents.Sizes[path.Join("images", file)]; !found {
			return fmt.Errorf("the bundle has no images/%s", file)
		}
	}
	id, versionID, err := host.ReadOSRelease(filepath.Join(deps.Root, "etc", "os-release"))
	if err != nil {
		return err
	}
	if key := host.OSKey(id, versionID); !slices.Contains(target.SupportedOS, key) {
		return fmt.Errorf("%s is not in the supported list %v of %s", key, target.SupportedOS, target.Version)
	}
	if err := checkNotOlder(ctx, deps.Exec, spec.Version); err != nil {
		return err
	}
	return checkK0sSkew(ctx, deps.Exec, spec.K0sVersion)
}

// checkAddons only warns when the add-ons cannot be moved to another version
// any more: once the upgrade has started they wait for its end, and a newer
// release may be what repairs it. A controller that is repaired has no API.
func checkAddons(ctx context.Context, target platformv1.ReleaseSpec, imagesOnly bool, deps BundleInstallDeps, stdout io.Writer) error {
	installed, err := installedRelease(ctx, deps.Exec)
	if err != nil {
		return err
	}
	addons, started, err := readAddons(ctx, installed, deps)
	if err != nil {
		fmt.Fprintf(stdout, "warning: cannot read the add-ons, so nothing checks that %s has their versions: %v\n", target.Version, err)
		return nil
	}
	err = release.CheckInstalledAddons(target, addons)
	if err != nil && (imagesOnly || started) {
		fmt.Fprintf(stdout, "warning: %v\n", err)
		return nil
	}
	return err
}

// readAddons also says whether an upgrade has started: a host or the cluster
// is not at the release of this host.
func readAddons(ctx context.Context, installed string, deps BundleInstallDeps) (addons []platformv1.Addon, started bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	get := func(kind string, list any) error {
		out, err := deps.Exec.Run(ctx, k0s.DefaultBinary, "kubectl", "--kubeconfig", filepath.Join(deps.Root, hostpaths.Rel(hostpaths.AdminKubeconfig(hostpaths.K0sDataDir))),
			"--request-timeout=10s", "get", kind+".platform.cloudyfolks.io", "-o", "json")
		if err != nil {
			return err
		}
		return json.Unmarshal([]byte(out), list)
	}
	var (
		found    platformv1.AddonList
		hosts    platformv1.HostList
		clusters platformv1.ClusterList
	)
	if err := errors.Join(get("addons", &found), get("hosts", &hosts), get("clusters", &clusters)); err != nil {
		return nil, false, err
	}
	for _, host := range hosts.Items {
		started = started || host.Status.AgentVersion != installed
	}
	for _, cluster := range clusters.Items {
		started = started || cluster.Status.Version != installed
	}
	return found.Items, started, nil
}

func installedRelease(ctx context.Context, e host.Exec) (string, error) {
	out, err := e.Run(ctx, host.DefaultAgentBinary, "version")
	if err != nil {
		return "", fmt.Errorf("cannot read the installed release: %w", err)
	}
	return strings.TrimPrefix(strings.TrimSpace(out), "bedrock "), nil
}

func checkNotOlder(ctx context.Context, e host.Exec, bundle string) error {
	installed, err := installedRelease(ctx, e)
	if err != nil {
		return err
	}
	if _, err := version.ParseSemantic(installed); err != nil {
		return fmt.Errorf("cannot compare the installed release %q with %s: %w", installed, bundle, err)
	}
	if release.IsDowngrade(installed, bundle) {
		return fmt.Errorf("%s is older than the installed release %s", bundle, installed)
	}
	return nil
}

// checkK0sSkew compares with the k0s that runs, so two installs without a
// restart cannot skip a minor version. A stopped k0s leaves only the binary.
func checkK0sSkew(ctx context.Context, e host.Exec, bundle string) error {
	current := agent.RunningK0sVersion(ctx, e)
	if current == "" {
		out, err := e.Run(ctx, k0s.DefaultBinary, "version")
		if err != nil {
			return fmt.Errorf("cannot read the k0s version of this host: %w", err)
		}
		current = strings.TrimSpace(out)
	}
	from, err := version.ParseSemantic(current)
	if err != nil {
		return fmt.Errorf("cannot read the k0s version of this host: %w", err)
	}
	to, err := version.ParseSemantic(bundle)
	if err != nil {
		return fmt.Errorf("k0s version of the bundle: %w", err)
	}
	if to.Major() != from.Major() || to.Minor() > from.Minor()+1 {
		return fmt.Errorf("k0s %s of the bundle is more than one minor version newer than k0s %s of this host; install the releases in between first", bundle, current)
	}
	return nil
}

// checkSpace leaves the file systems above the eviction threshold of the
// image file system (15%): under disk pressure the kubelet evicts pods, also
// those of VMs. Unpacking alone can cause it, also with every image here.
func checkSpace(contents release.BundleContents, imagesOnly bool, deps BundleInstallDeps) error {
	var newImages int64
	for name, size := range contents.Sizes {
		file, isImage := strings.CutPrefix(name, "images/")
		if !isImage {
			continue
		}
		info, err := os.Stat(filepath.Join(deps.Root, hostpaths.ImageArchiveDir, contents.Spec.Version, contents.Spec.Arch, file))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err != nil || info.Size() != size {
			newImages += size
		}
	}
	// containerd keeps the content and the unpacked layers of an image.
	imported := 2 * newImages
	binaries := contents.Sizes["k0s/k0s"] + contents.Sizes["bedrock/bedrock"] + contents.Sizes[release.KubectlKoBundlePath]
	if imagesOnly {
		binaries = 0
	}
	for _, need := range []struct {
		dir   string
		bytes int64
	}{{installedStateDir, contents.Size + imported + binaries}, {hostpaths.Rel(hostpaths.K0sDataDir), imported}, {hostpaths.Rel(hostpaths.BinDir), binaries}} {
		if need.bytes == 0 {
			continue
		}
		space, err := deps.DiskSpace(filepath.Join(deps.Root, need.dir))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		want := uint64(need.bytes) + space.SizeBytes*15/100
		if space.FreeBytes < want {
			return fmt.Errorf("not enough free space on /%s: %d MiB free, %d MiB needed (15%% of the file system stays free)", need.dir, space.FreeBytes>>20, want>>20)
		}
	}
	return nil
}

type verifiedBinary struct{ src, dest, sum string }

func verifiedBinaries(unpacked string, spec release.BundleSpec, bundle release.Bundle, deps BundleInstallDeps) ([]verifiedBinary, error) {
	binaries := []verifiedBinary{{filepath.Join(unpacked, "k0s", "k0s"), k0s.DefaultBinary, bundle.Spec.K0sChecksums[deps.Arch]}}
	if spec.KubectlKo != nil {
		binaries = append(binaries, verifiedBinary{filepath.Join(unpacked, filepath.FromSlash(release.KubectlKoBundlePath)), release.KubectlKoBinary, spec.KubectlKo.SHA256})
	}
	// bedrock is last: its version is what a later run takes as installed.
	binaries = append(binaries, verifiedBinary{filepath.Join(unpacked, "bedrock", "bedrock"), host.DefaultAgentBinary, bundle.Spec.BedrockChecksums[deps.Arch]})
	checked := binaries
	if sum := bundle.Spec.K0sAirgapChecksums[deps.Arch]; sum != "" {
		checked = append(slices.Clone(binaries), verifiedBinary{src: filepath.Join(unpacked, "images", airgapTarball), sum: sum})
	}
	for _, file := range checked {
		got, err := release.FileSHA256(file.src)
		if err != nil {
			return nil, err
		}
		if file.sum == "" || got != file.sum {
			return nil, fmt.Errorf("%s: checksum mismatch", strings.TrimPrefix(file.src, unpacked+"/"))
		}
	}
	return binaries, nil
}

func keepReleaseDir(src, dest string) error {
	same, err := sameTree(src, dest)
	if err != nil || same {
		return err
	}
	err = filepath.WalkDir(src, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return release.SyncPath(path)
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.Rename(src, dest); err != nil {
		return err
	}
	return release.SyncPath(filepath.Dir(dest))
}

func sameTree(a, b string) (bool, error) {
	left, err := treeSums(a)
	if err != nil {
		return false, err
	}
	right, err := treeSums(b)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return maps.Equal(left, right), err
}

func treeSums(root string) (map[string]string, error) {
	sums := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		sums[rel], err = release.FileSHA256(path)
		return err
	})
	return sums, err
}
