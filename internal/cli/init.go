package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/encryption"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
	"github.com/cloudyfolks-io/bedrock/internal/preflight"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	initFieldOwner       = "bedrock-init"
	monitoringStackGroup = "kube-prometheus-stack"
)

var authnBootstrapDir = hostpaths.Rel(hostpaths.AuthnBootstrapDir)

const (
	bootstrapCACert         = "ca.crt"
	bootstrapCAKey          = "ca.key"
	bootstrapBearer         = "webhook-token"
	generatedPasswordLength = 20
)

type InitDeps struct {
	Exec            host.Exec
	Uid             int
	FreeBytes       func(string) (uint64, error)
	Stat            func(string) (fs.FileInfo, error)
	Root            string
	FromImage       func(ctx context.Context, ref, arch, dest string) error
	NewClient       func(kubeconfig string) (client.Client, error)
	NewConfigClient func(*rest.Config) (client.Client, error)
	Executable      func() (string, error)
	// PollEvery replaces the usual pause between two looks at the cluster.
	PollEvery time.Duration
}

func (d InitDeps) pause(usual time.Duration) time.Duration {
	if d.PollEvery > 0 {
		return d.PollEvery
	}
	return usual
}

type initOptions struct {
	configPath string
	releaseDir string
	image      string
	imagesDir  string
	dataDir    string
	k0sBin     string
	k0sBaseURL string
	timeout    time.Duration
	bundle     string
	workDir    string
	bundleDir  string
	kubelet    kubeletValues
}

func parseInitFlags(args []string, stderr io.Writer) (initOptions, error) {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o initOptions
	flags.StringVar(&o.configPath, "f", "", "cluster configuration file")
	flags.StringVar(&o.releaseDir, "release-dir", "", "release directory, default is extracted from the image")
	flags.StringVar(&o.image, "image", "ghcr.io/cloudyfolks-io/bedrock:"+Version, "bedrock image")
	flags.StringVar(&o.imagesDir, "images-dir", "", "directory of image tarballs to preload")
	flags.StringVar(&o.dataDir, "data-dir", hostpaths.K0sDataDir, "k0s data directory")
	flags.StringVar(&o.k0sBin, "k0s-bin", k0s.DefaultBinary, "k0s binary path")
	flags.StringVar(&o.k0sBaseURL, "k0s-base-url", release.DefaultK0sBaseURL, "k0s download base url")
	flags.StringVar(&o.bundle, "bundle", "", "install from this bundle archive")
	flags.StringVar(&o.workDir, "work-dir", hostpaths.StateDir, "directory for extracted bundles")
	flags.DurationVar(&o.timeout, "timeout", 30*time.Minute, "overall timeout")
	flags.Var(&o.kubelet, "kubelet-setting", "kubelet setting as key=value, repeatable")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if o.configPath == "" {
		return o, fmt.Errorf("init: -f is required")
	}
	return o, nil
}

func initCommand(args []string, stdout, stderr io.Writer) int {
	deps := InitDeps{Exec: host.RealExec{}, Uid: os.Getuid(), FreeBytes: host.FreeBytes, Stat: os.Stat, Root: "/", FromImage: release.FromImage, NewClient: newClusterClient, NewConfigClient: func(c *rest.Config) (client.Client, error) { return client.New(c, client.Options{}) }, Executable: os.Executable}
	return RunInit(context.Background(), args, deps, stdout, stderr)
}

func newClusterClient(kubeconfig string) (client.Client, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, err
	}
	scheme, err := operator.Scheme()
	if err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

func RunInit(ctx context.Context, args []string, deps InitDeps, stdout, stderr io.Writer) int {
	o, err := parseInitFlags(args, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	step(stdout, "loading %s", o.configPath)
	cfg, err := config.Load(o.configPath)
	if err != nil {
		return fail(stderr, err)
	}
	kubeletArgs, err := k0s.InstallKubeletArgs(deps.Root, o.kubelet)
	if err != nil {
		return fail(stderr, err)
	}

	k0sClient := k0s.Client{Exec: deps.Exec, Binary: o.k0sBin, DataDir: o.dataDir}
	adopt := cfg.Spec.Storage.Adopt
	var rookSecret *corev1.Secret
	if adopt != nil && !k0sClient.Running(ctx) {
		step(stdout, "adopt key file %s", adopt.KeyFile)
		rookSecret, err = loadRookMonSecret(*adopt)
		if err != nil {
			return fail(stderr, err)
		}
	}

	bundlePath := o.bundle
	if bundlePath == "" {
		bundlePath = cfg.Spec.Registry.Bundle
	}
	bundleDir, err := openBundle(o, cfg.Spec.Registry.Bundle, runtime.GOARCH, cfg.Spec.Version)
	if err != nil {
		return fail(stderr, err)
	}
	if bundleDir != "" {
		o.releaseDir = filepath.Join(bundleDir, "release")
		o.imagesDir = filepath.Join(bundleDir, "images")
		o.bundleDir = bundleDir
		step(stdout, "bundle %s", bundlePath)
	}

	step(stdout, "loading release")
	bundle, cleanupBundle, err := loadBundle(ctx, o, deps)
	defer cleanupBundle()
	if err != nil {
		return fail(stderr, err)
	}
	if cfg.Spec.Version != bundle.Spec.Version {
		return fail(stderr, fmt.Errorf("config version %s does not match release %s", cfg.Spec.Version, bundle.Spec.Version))
	}
	for _, name := range []string{addons.CNPG, addons.PerconaPS, addons.Registry} {
		if _, included := bundle.Addons[name]; cfg.Spec.Addons[name] && !included {
			return fail(stderr, fmt.Errorf("config enables add-on %s, which is not included in release %s", name, bundle.Spec.Version))
		}
	}
	usesOVNTLS := release.Uses(bundle, release.VarFabricEnableSSL)
	if cfg.Spec.Network.Fabric.OVNTLS != nil && !usesOVNTLS {
		return fail(stderr, fmt.Errorf("this release does not support configuring OVN TLS during init"))
	}

	step(stdout, "preflight")
	facts, err := host.Gather(ctx, deps.Exec, deps.Root, deps.FreeBytes, deps.Uid)
	if err != nil {
		return fail(stderr, err)
	}
	cfg = config.WithCephxCipher(cfg, facts.Kernel)
	results, err := preflightResults(ctx, deps, k0sClient, preflight.Run, facts, cfg, bundle.Spec.SupportedOS)
	if err != nil {
		return fail(stderr, err)
	}
	results = append(results, vipNetworkResult(ctx, deps.Exec, &cfg))
	results = append(results, cpuManagerResults(ctx, deps, k0sClient, facts, o.kubelet)...)
	fmt.Fprint(stdout, preflight.Format(results))
	if preflight.Blocked(results) {
		return fail(stderr, fmt.Errorf("preflight failed"))
	}

	bootstrapDir := filepath.Join(deps.Root, authnBootstrapDir)
	running := k0sClient.Running(ctx)
	if running {
		if err := checkRunningK0s(ctx, k0sClient, deps.Root, k0sController, ""); err != nil {
			return fail(stderr, err)
		}
		if err := checkRunningInit(ctx, k0sClient, deps.NewClient, o.dataDir, bootstrapDir, bundle.Spec.Version, config.NetworksOf(cfg)); err != nil {
			return fail(stderr, err)
		}
	}

	configPath := filepath.Join(deps.Root, hostpaths.K0sConfigFile)
	if err := checkK0sNetworks(configPath, o.dataDir, running, config.NetworksOf(cfg)); err != nil {
		return fail(stderr, err)
	}

	step(stdout, "k0s %s", bundle.Spec.K0sVersion)
	if err := ensureK0s(ctx, k0sClient, o, bundle, facts.Arch); err != nil {
		return fail(stderr, err)
	}

	if err := guardInitPKI(deps.Root, o.dataDir, running, stderr); err != nil {
		return fail(stderr, err)
	}
	step(stdout, "authn bootstrap")
	authnInputs, caKey, err := loadOrBootstrapAuthn(bootstrapDir, rand.Reader, time.Now(), cfg.Spec.Platform.Host)
	if err != nil {
		return fail(stderr, err)
	}

	encryptionInput, err := readEncryptionFacts(deps.Root, configPath, o.dataDir, running)
	if err != nil {
		return fail(stderr, err)
	}
	encryptionFile, err := chooseEncryption(encryptionInput, func() ([]byte, error) {
		return encryption.NewConfig(rand.Reader, cfg.Spec.Encryption.KMS)
	})
	if err != nil {
		return fail(stderr, err)
	}
	if encryptionFile != nil {
		if err := requireEncryptionSockets(deps.Stat, deps.Root, encryptionFile); err != nil {
			return fail(stderr, err)
		}
	}

	if cfg.Spec.Network.ManagementCIDR == "" {
		cfg.Spec.Network.ManagementCIDR, err = host.InterfaceCIDR(ctx, deps.Exec, cfg.Spec.Network.ManagementInterface)
		if err != nil {
			return fail(stderr, fmt.Errorf("management network: %w", err))
		}
	}
	if err := config.VIPInManagementNetwork(cfg.Spec.API.VIP, cfg.Spec.Network.ManagementCIDR); err != nil {
		return fail(stderr, err)
	}
	if err := config.NetworksOf(cfg).Overlap("management network", cfg.Spec.Network.ManagementCIDR); err != nil {
		return fail(stderr, err)
	}

	nodeAddress, err := host.InterfaceAddress(ctx, deps.Exec, cfg.Spec.Network.ManagementInterface, cfg.Spec.Network.ManagementCIDR)
	if err != nil {
		return fail(stderr, fmt.Errorf("management address: %w", err))
	}
	kubeletArgs = append(kubeletArgs, k0s.NodeIPArg(nodeAddress))

	step(stdout, "vip %s on %s", cfg.Spec.API.VIP, cfg.Spec.Network.ManagementInterface)
	if err := host.EnsureAddress(ctx, deps.Exec, cfg.Spec.API.VIP, cfg.Spec.Network.ManagementInterface); err != nil {
		return fail(stderr, err)
	}
	if err := host.EnsureVIPUnit(ctx, deps.Exec, deps.Root, cfg.Spec.API.VIP, cfg.Spec.Network.ManagementInterface); err != nil {
		return fail(stderr, err)
	}

	step(stdout, "kernel limits")
	if err := host.EnsureBaseSysctls(ctx, deps.Exec, deps.Root); err != nil {
		return fail(stderr, err)
	}

	step(stdout, "containerd device ownership")
	if err := host.EnsureDeviceOwnership(deps.Root); err != nil {
		return fail(stderr, err)
	}
	if err := ensureLVMFilter(stdout, deps.Root); err != nil {
		return fail(stderr, err)
	}
	step(stdout, "containerd apparmor profile")
	if _, err := host.EnsureContainerdAppArmor(ctx, deps.Exec, deps.Root); err != nil {
		return fail(stderr, err)
	}
	if err := host.EnsureRegistryConfig(deps.Root); err != nil {
		return fail(stderr, err)
	}
	if mirror := cfg.Spec.Registry.Mirror; mirror != "" {
		step(stdout, "registry mirror %s", mirror)
		if err := host.EnsureMirror(deps.Root, mirror); err != nil {
			return fail(stderr, err)
		}
	}

	step(stdout, "writing k0s.yaml")
	var encryptionArgs map[string]string
	if encryptionFile != nil {
		encryptionArgs = encryption.Args()
	}
	if err := writeK0sConfig(configPath, cfg, nodeAddress, encryptionArgs); err != nil {
		return fail(stderr, err)
	}

	if o.imagesDir != "" {
		step(stdout, "preloading images from %s", o.imagesDir)
		n, err := release.PreloadImages(o.imagesDir, hostpaths.K0sImagesDir(o.dataDir))
		if err != nil {
			return fail(stderr, err)
		}
		fmt.Fprintf(stdout, "%d image archives copied\n", n)
		if o.bundleDir != "" {
			if err := agent.ArchiveInitBundle(deps.Root, o.bundleDir); err != nil {
				return fail(stderr, err)
			}
		}
	}

	step(stdout, "graceful node shutdown")
	if err := host.EnsureGracefulShutdown(ctx, deps.Exec, deps.Root); err != nil {
		return fail(stderr, fmt.Errorf("graceful node shutdown: %w", err))
	}
	step(stdout, "installing k0s controller")
	if !running {
		if err := k0sClient.Install(ctx, k0s.InstallOptions{
			Role: "controller", Force: true, ConfigPath: configPath, EnableWorker: true, NoTaints: true, DynamicConfig: true,
			Labels: roles.Labels(cfg.Spec.Roles), KubeletExtraArgs: kubeletArgs, DataDir: o.dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents,
		}); err != nil {
			return fail(stderr, err)
		}
	}
	step(stdout, "writing authn and audit files")
	if err := writeAuthnFiles(deps.Root, authnFileInputs(cfg.Spec.Platform.TLSMode, authnInputs)); err != nil {
		return fail(stderr, err)
	}
	if err := installAuditFiles(deps.Root); err != nil {
		return fail(stderr, err)
	}
	if encryptionFile != nil {
		step(stdout, "secrets encryption %s", encryption.File)
		if err := installEncryptionFile(deps.Root, encryptionFile); err != nil {
			return fail(stderr, err)
		}
	}
	if !running {
		if err := k0sClient.Start(ctx); err != nil {
			return fail(stderr, err)
		}
	}
	step(stdout, "waiting for the api server")
	readyCtx, cancelReady := context.WithTimeout(ctx, 10*time.Minute)
	err = k0sClient.WaitReady(readyCtx)
	cancelReady()
	if err != nil {
		return fail(stderr, err)
	}

	c, err := deps.NewClient(hostpaths.AdminKubeconfig(o.dataDir))
	if err != nil {
		return fail(stderr, err)
	}
	if err := checkInitVersion(ctx, c, bundle.Spec.Version); err != nil {
		return fail(stderr, err)
	}
	installed, err := clusterInstalled(ctx, c)
	if err != nil {
		return fail(stderr, err)
	}
	recordInitIdentity(deps.Root, o.dataDir, stderr)

	step(stdout, "agent unit")
	if err := installAgent(ctx, deps, o.dataDir); err != nil {
		return fail(stderr, err)
	}
	if err := installKubectlKo(deps.Root, o.bundleDir, stdout); err != nil {
		return fail(stderr, err)
	}

	if !installed {
		step(stdout, "configuring kube-vip")
		if err := applyKubeVIPConfig(ctx, c, cfg.Spec.API.VIP, cfg.Spec.Network.ManagementInterface); err != nil {
			return fail(stderr, err)
		}
	}

	step(stdout, "authn secrets")
	if err := createAuthnSecrets(ctx, c, authnInputs.CA, caKey, authnInputs.Bearer); err != nil {
		return fail(stderr, err)
	}
	if encryptionFile != nil {
		if err := ensureEncryptionSecret(ctx, c, encryptionFile); err != nil {
			return fail(stderr, err)
		}
	}

	nodeName, err := k0sClient.NodeName(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	settingValues := config.SettingValues(cfg)
	if installed {
		step(stdout, "cluster %s is installed: keeping its release, Settings and objects", bundle.Spec.Version)
		if err := completeInstalled(ctx, c, cfg, nodeName, rookSecret); err != nil {
			return fail(stderr, err)
		}
	} else if err := installRelease(ctx, c, deps, o, bundle, cfg, nodeName, settingValues, rookSecret, stdout); err != nil {
		return fail(stderr, err)
	}

	step(stdout, "bootstrap admin")
	password, err := createAdmin(ctx, c, rand.Reader)
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout, adminLine(password))

	step(stdout, "waiting for the operator")
	if err := waitClusterVersion(ctx, c, bundle.Spec.Version, deps.pause(5*time.Second)); err != nil {
		return fail(stderr, err)
	}
	for _, name := range requiredAddons {
		if len(bundle.AddonVersions(name)) == 0 {
			continue
		}
		step(stdout, "waiting for the addon %s", name)
		addonCtx, cancel := context.WithTimeout(ctx, addonInstallTimeout)
		defer cancel()
		if err := waitAddonVersion(addonCtx, c, name, deps.pause(5*time.Second)); err != nil {
			return fail(stderr, err)
		}
		if name != addons.Rook {
			continue
		}
		step(stdout, "waiting for the storage")
		if err := waitStorage(ctx, c, deps.pause(5*time.Second)); err != nil {
			return fail(stderr, err)
		}
	}
	fmt.Fprintf(stdout, "cluster %s ready\n", bundle.Spec.Version)
	fmt.Fprintf(stdout, "kubeconfig: %s\n", hostpaths.AdminKubeconfig(o.dataDir))
	fmt.Fprintf(stdout, "join nodes with: bedrock token create --roles %s\n", strings.Join(cfg.Spec.Roles, ","))
	if !installed {
		printOperationalWarnings(stdout, settingValues)
	}
	removeBundleDir(bundleDir)
	return 0
}

// installRelease applies the release of the image and the objects of the
// config to a cluster that is not installed yet. It records the OVN TLS mode
// it chooses in settingValues.
func installRelease(ctx context.Context, c client.Client, deps InitDeps, o initOptions, bundle release.Bundle, cfg platformv1.ClusterConfig, nodeName string, settingValues map[string]string, rookSecret *corev1.Secret, stdout io.Writer) error {
	usesOVNTLS := release.Uses(bundle, release.VarFabricEnableSSL)
	step(stdout, "installing release %s", bundle.Spec.Version)
	report := func(group release.Group, err error) {
		if err != nil {
			fmt.Fprintf(stdout, "group %s failed\n", group.Name)
			return
		}
		fmt.Fprintf(stdout, "group %s ready\n", group.Name)
	}
	vars, err := clusterVars(ctx, c, bundle, cfg.Spec.API.VIP)
	if err != nil {
		return err
	}
	vars = release.WithNetworks(release.WithPodMTU(vars, cfg.Spec.Network.PodMTU), config.NetworksOf(cfg))
	if usesOVNTLS {
		mode, err := initOVNTLSMode(ctx, c, settingValues[initOVNTLSSetting], time.Now())
		if err != nil {
			return err
		}
		settingValues[initOVNTLSSetting] = mode
	}
	maps.Copy(vars, release.SettingVars(settingValues, cfg.Spec.API.VIP, config.NetworksOf(cfg)))
	grafanaHook := grafanaAdminHook(c, rand.Reader)
	beforeGroup := grafanaHook
	if o.bundleDir != "" {
		beforeGroup = func(ctx context.Context, group release.Group) error {
			images := release.ImagesOf([]release.Group{group})
			if err := agent.WaitForImages(ctx, deps.Exec, o.k0sBin, images, deps.pause(2*time.Second)); err != nil {
				return err
			}
			return grafanaHook(ctx, group)
		}
	}
	// The identity is there before anything starts the Rook operator.
	if adopt := cfg.Spec.Storage.Adopt; adopt != nil {
		if err := ensureRookIdentity(ctx, c, *adopt, rookSecret); err != nil {
			return err
		}
	}
	if err := release.InstallGroups(ctx, c, bundle, vars, release.Gates{}, deps.pause(2*time.Second), 30*time.Minute, report, beforeGroup, release.SkipHook); err != nil {
		return err
	}
	if o.bundleDir != "" {
		for _, name := range requiredAddons {
			images, err := defaultAddonImages(bundle, name)
			if err != nil {
				return err
			}
			if err := agent.WaitForImages(ctx, deps.Exec, o.k0sBin, images, deps.pause(2*time.Second)); err != nil {
				return err
			}
		}
	}

	step(stdout, "creating cluster objects")
	if settingValues[initOVNTLSSetting] == "true" && cfg.Spec.Network.Fabric.OVNTLS == nil {
		if err := recordInstalledOVNTLS(ctx, c); err != nil {
			return err
		}
	}
	if err := recordFreshInstallHealthCheck(ctx, c); err != nil {
		return err
	}
	return createObjects(ctx, c, cfg, nodeName, o.kubelet)
}

// completeInstalled is what a second init adds to an installed cluster: only
// what is missing. The operator and the admin own the rest, so the config file
// must not replace it.
func completeInstalled(ctx context.Context, c client.Client, cfg platformv1.ClusterConfig, nodeName string, rookSecret *corev1.Secret) error {
	if adopt := cfg.Spec.Storage.Adopt; adopt != nil {
		if err := ensureRookIdentity(ctx, c, *adopt, rookSecret); err != nil {
			return err
		}
	}
	h := config.ToHost(cfg, nodeName)
	return client.IgnoreAlreadyExists(c.Create(ctx, &h))
}

// A cluster that records its version is installed.
func clusterInstalled(ctx context.Context, c client.Client) (bool, error) {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if err := client.IgnoreNotFound(err); err != nil && !meta.IsNoMatchError(err) {
		return false, err
	}
	return cluster.Status.Version != "", nil
}

func grafanaAdminHook(c client.Client, random io.Reader) func(context.Context, release.Group) error {
	return func(ctx context.Context, group release.Group) error {
		if group.Name != monitoringStackGroup {
			return nil
		}
		if err := addons.EnsureMonitoringNamespace(ctx, c); err != nil {
			return err
		}
		return addons.EnsureGrafanaAdmin(ctx, c, random)
	}
}

// installKubectlKo installs kubectl-ko of the bundle, the kubectl plugin
// of the Fabric version that the cluster runs. An install without a bundle
// has none.
func installKubectlKo(root, bundleDir string, stdout io.Writer) error {
	if bundleDir == "" {
		return nil
	}
	spec, err := release.LoadBundleSpec(bundleDir)
	if err != nil {
		return err
	}
	installed, err := release.InstallKubectlKo(bundleDir, spec, root)
	if err != nil {
		return fmt.Errorf("kubectl-ko: %w", err)
	}
	if installed {
		step(stdout, "kubectl-ko of %s installed to %s", spec.KubectlKo.Image, release.KubectlKoBinary)
	}
	return nil
}

func installAgent(ctx context.Context, deps InitDeps, dataDir string) error {
	self, err := deps.Executable()
	if err != nil {
		return err
	}
	if err := host.InstallBinary(self, filepath.Join(deps.Root, host.DefaultAgentBinary)); err != nil {
		return err
	}
	return host.EnsureAgentUnit(ctx, deps.Exec, deps.Root, host.DefaultAgentBinary, hostpaths.KubeletKubeconfig(dataDir))
}

func clusterVars(ctx context.Context, c client.Client, bundle release.Bundle, vip string) (map[string]string, error) {
	if !release.Uses(bundle, release.VarMasterIPs) {
		return release.Vars(ctx, c, vip)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	return release.WaitVars(waitCtx, c, vip, 2*time.Second)
}

func loadBundle(ctx context.Context, o initOptions, deps InitDeps) (release.Bundle, func(), error) {
	dir := o.releaseDir
	cleanup := func() {}
	if dir == "" {
		tmp, err := os.MkdirTemp("", "bedrock-release-")
		if err != nil {
			return release.Bundle{}, cleanup, err
		}
		cleanup = func() { _ = os.RemoveAll(tmp) }
		if err := deps.FromImage(ctx, o.image, runtime.GOARCH, tmp); err != nil {
			return release.Bundle{}, cleanup, err
		}
		dir = tmp
	}
	bundle, err := release.Load(os.DirFS(dir))
	return bundle, cleanup, err
}

func probeDevices(ctx context.Context, deps InitDeps, paths []string) ([]host.Device, error) {
	devices := make([]host.Device, 0, len(paths))
	for _, path := range paths {
		device, err := host.ProbeDevice(ctx, deps.Exec, deps.Stat, path)
		if err != nil {
			return nil, fmt.Errorf("probe %s: %w", path, err)
		}
		devices = append(devices, device)
	}
	return devices, nil
}

// vipNetworkResult resolves the management network and refuses a VIP outside
// it during preflight, before init installs k0s or writes any host state.
// kube-vip announces the VIP with ARP on the management interface.
func vipNetworkResult(ctx context.Context, e host.Exec, cfg *platformv1.ClusterConfig) preflight.Result {
	const name = "vip-network"
	if cfg.Spec.Network.ManagementCIDR == "" {
		cidr, err := host.InterfaceCIDR(ctx, e, cfg.Spec.Network.ManagementInterface)
		if err != nil {
			return preflight.Result{Name: name, Fatal: true, Message: fmt.Sprintf("management network: %v", err)}
		}
		cfg.Spec.Network.ManagementCIDR = cidr
	}
	if err := config.VIPInManagementNetwork(cfg.Spec.API.VIP, cfg.Spec.Network.ManagementCIDR); err != nil {
		return preflight.Result{Name: name, Fatal: true, Message: err.Error()}
	}
	return preflight.Result{Name: name, Fatal: true, OK: true}
}

func ensureK0s(ctx context.Context, k0sClient k0s.Client, o initOptions, bundle release.Bundle, arch string) error {
	version, err := k0sClient.Version(ctx)
	if err == nil && strings.Contains(version, bundle.Spec.K0sVersion) {
		return nil
	}
	sum, ok := bundle.Spec.K0sChecksums[arch]
	if !ok {
		return fmt.Errorf("release has no k0s checksum for %s", arch)
	}
	if o.bundleDir != "" {
		return installK0sFromBundle(filepath.Join(o.bundleDir, "k0s", "k0s"), o.k0sBin, sum)
	}
	return k0s.Download(ctx, release.K0sBinaryURL(o.k0sBaseURL, bundle.Spec.K0sVersion, arch), o.k0sBin, sum)
}

func installK0sFromBundle(src, bin, wantSum string) error {
	got, err := release.FileSHA256(src)
	if err != nil {
		return fmt.Errorf("bundle k0s: %w", err)
	}
	if got != wantSum {
		return fmt.Errorf("bundle k0s: checksum mismatch")
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	if err := release.CopyFile(src, bin); err != nil {
		return err
	}
	return os.Chmod(bin, 0o755)
}

func openBundle(o initOptions, configured, arch, version string) (string, error) {
	path := o.bundle
	if path == "" {
		path = configured
	}
	if path == "" {
		return "", nil
	}
	dir := filepath.Join(o.workDir, "bundle")
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	spec, err := release.OpenBundle(path, dir)
	if err != nil {
		return "", fmt.Errorf("bundle %s: %w", path, err)
	}
	if err := checkBundle(spec, arch, version); err != nil {
		return "", fmt.Errorf("bundle %s: %w", path, err)
	}
	return dir, nil
}

func checkBundle(spec release.BundleSpec, arch, version string) error {
	if spec.Arch != arch {
		return fmt.Errorf("bundle is for %s, this host is %s", spec.Arch, arch)
	}
	if spec.Version != version {
		return fmt.Errorf("bundle is version %s, want %s", spec.Version, version)
	}
	return nil
}

func removeBundleDir(dir string) {
	if dir != "" {
		os.RemoveAll(dir)
	}
}

func writeK0sConfig(path string, cfg platformv1.ClusterConfig, address string, extra map[string]string) error {
	sans := []string{cfg.Spec.API.VIP, "api." + cfg.Spec.Platform.Host}
	networks := config.NetworksOf(cfg)
	raw, err := k0s.RenderConfig(k0s.Config{VIP: cfg.Spec.API.VIP, Address: address, SANs: sans, PodCIDR: networks.Pod, ServiceCIDR: networks.Service, APIExtraArgs: apiExtraArgs(extra), NodePortAddresses: nodePortAddresses(cfg.Spec.Network.ManagementCIDR)})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

// checkK0sNetworks refuses to rewrite the k0s.yaml of an installed k0s with
// other pod or service networks: k0s keeps the networks it started with. It
// runs before init changes the host. k0s reset keeps /etc/k0s/k0s.yaml but
// removes the data directory, so the k0s.yaml of a reset host belongs to no
// cluster and a new init may choose other networks.
func checkK0sNetworks(path, dataDir string, running bool, networks config.Networks) error {
	installed, err := dirExists(hostpaths.EtcdDataDir(dataDir))
	if err != nil {
		return err
	}
	if !running && !installed {
		return nil
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	pod, service, err := k0s.Networks(raw)
	if err != nil {
		return err
	}
	if (pod != "" && pod != networks.Pod) || (service != "" && service != networks.Service) {
		return fmt.Errorf("%s has the pod network %s and the service network %s from an earlier init, the config asks for %s and %s; the cluster networks are set at install and cannot change", path, pod, service, networks.Pod, networks.Service)
	}
	return nil
}

func nodePortAddresses(managementCIDR string) []string {
	if managementCIDR == "" {
		return nil
	}
	return []string{managementCIDR}
}

func apiExtraArgs(extra map[string]string) map[string]string {
	args := map[string]string{}
	maps.Copy(args, apiserver.Args())
	maps.Copy(args, audit.Args())
	maps.Copy(args, extra)
	return args
}

func hasRole(list []string, role string) bool {
	for _, r := range list {
		if r == role {
			return true
		}
	}
	return false
}

func kubeVIPData(vip, iface string) map[string]string {
	return map[string]string{
		"address": vip, "vip_interface": iface, "vip_subnet": "32", "cp_enable": "true", "svc_enable": "true", "vip_arp": "true",
		"vip_leaderelection": "true", "port": "6443",
	}
}

func applyKubeVIPConfig(ctx context.Context, c client.Client, vip, iface string) error {
	cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-vip", Labels: map[string]string{commonv1.LabelKind: "KubeVIPConfig", commonv1.LabelName: "kube-vip"}}, Data: kubeVIPData(vip, iface)}
	return ssa.Apply(ctx, c, cm, initFieldOwner)
}

func createObjects(ctx context.Context, c client.Client, cfg platformv1.ClusterConfig, nodeName string, kubelet map[string]string) error {
	for _, setting := range slices.Concat(config.ToSettings(cfg), kubeletSettingObjects(kubelet)) {
		s := setting
		s.TypeMeta = metav1.TypeMeta{APIVersion: platformv1.GroupVersion.String(), Kind: "Setting"}
		if err := ssa.Apply(ctx, c, &s, initFieldOwner); err != nil {
			return err
		}
	}
	cluster := config.ToCluster(cfg)
	if err := createOrUpdateSpec(ctx, c, &cluster, func(existing *platformv1.Cluster) { existing.Spec = cluster.Spec }); err != nil {
		return err
	}
	host := config.ToHost(cfg, nodeName)
	return createOrUpdateSpec(ctx, c, &host, func(existing *platformv1.Host) { existing.Spec = host.Spec })
}

func createOrUpdateSpec[O any, T interface {
	*O
	client.Object
}](ctx context.Context, c client.Client, desired T, setSpec func(T)) error {
	err := c.Create(ctx, desired)
	if err == nil || !errors.IsAlreadyExists(err) {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		existing := T(new(O))
		if err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
			return err
		}
		setSpec(existing)
		return c.Update(ctx, existing)
	})
}

func waitClusterVersion(ctx context.Context, c client.Client, version string, pause time.Duration) error {
	ticker := time.NewTicker(pause)
	defer ticker.Stop()
	for {
		var cluster platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err == nil && cluster.Status.Version == version {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("cluster did not reach %s: %w", version, ctx.Err())
		case <-ticker.C:
		}
	}
}

func bootstrapAuthn(random io.Reader, now time.Time, host string) (apiserver.Inputs, []byte, error) {
	certPEM, keyPEM, err := apiserver.NewCA(random, now)
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	bearer, err := operator.NewWebhookToken(random)
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	return apiserver.Inputs{Host: host, CA: certPEM, Bearer: bearer}, keyPEM, nil
}

func loadOrBootstrapAuthn(dir string, random io.Reader, now time.Time, host string) (apiserver.Inputs, []byte, error) {
	missing, err := missingBootstrapFiles(dir)
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	switch len(missing) {
	case 0:
		return readAuthnBootstrap(dir, host)
	case len(bootstrapFiles()):
		fresh, key, err := bootstrapAuthn(random, now, host)
		if err != nil {
			return apiserver.Inputs{}, nil, err
		}
		if err := saveAuthnBootstrap(dir, fresh, key); err != nil {
			return apiserver.Inputs{}, nil, err
		}
		return fresh, key, nil
	default:
		return apiserver.Inputs{}, nil, fmt.Errorf("authn bootstrap %s lacks %s, restore it from Secrets %s/%s and %s/%s", dir, strings.Join(missing, ", "), apiserver.CASecretNamespace, apiserver.CASecretName, release.SystemNamespace, apiserver.TokenSecretName)
	}
}

func bootstrapFiles() []string {
	return []string{bootstrapCACert, bootstrapCAKey, bootstrapBearer}
}

func missingBootstrapFiles(dir string) ([]string, error) {
	var missing []string
	for _, name := range bootstrapFiles() {
		_, err := os.Stat(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			missing = append(missing, name)
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

func readAuthnBootstrap(dir, host string) (apiserver.Inputs, []byte, error) {
	cert, err := os.ReadFile(filepath.Join(dir, bootstrapCACert))
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	key, err := os.ReadFile(filepath.Join(dir, bootstrapCAKey))
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	bearer, err := os.ReadFile(filepath.Join(dir, bootstrapBearer))
	if err != nil {
		return apiserver.Inputs{}, nil, err
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return apiserver.Inputs{}, nil, fmt.Errorf("authn bootstrap %s: %s does not match %s: %w", dir, bootstrapCAKey, bootstrapCACert, err)
	}
	if len(bearer) == 0 {
		return apiserver.Inputs{}, nil, fmt.Errorf("authn bootstrap %s: %s is empty", dir, bootstrapBearer)
	}
	return apiserver.Inputs{Host: host, CA: cert, Bearer: string(bearer)}, key, nil
}

func saveAuthnBootstrap(dir string, in apiserver.Inputs, key []byte) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(parent, "."+filepath.Base(dir)+".")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	for name, content := range map[string][]byte{bootstrapCACert: in.CA, bootstrapCAKey: key, bootstrapBearer: []byte(in.Bearer)} {
		if err := writeSyncedFile(filepath.Join(staging, name), content); err != nil {
			return err
		}
	}
	if err := syncDir(staging); err != nil {
		return err
	}
	if err := os.Rename(staging, dir); err != nil {
		return err
	}
	return syncDir(parent)
}

func writeSyncedFile(path string, content []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func syncDir(dir string) error {
	opened, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer opened.Close()
	return opened.Sync()
}

func authnFileInputs(mode string, in apiserver.Inputs) apiserver.Inputs {
	if mode == "SelfSigned" {
		return in
	}
	return apiserver.Inputs{Host: in.Host, Bearer: in.Bearer}
}

func writeAuthnFiles(root string, in apiserver.Inputs) error {
	authentication, err := apiserver.AuthenticationConfig(in)
	if err != nil {
		return err
	}
	webhook, err := apiserver.WebhookKubeconfig(in)
	if err != nil {
		return err
	}
	return installAuthnFiles(root, map[string][]byte{apiserver.AuthenticationFile: authentication, apiserver.TokenFile: []byte(in.Bearer), apiserver.WebhookFile: webhook})
}

func installAuthnFiles(root string, files map[string][]byte) error {
	_, err := apiserver.WriteFiles(filepath.Join(root, apiserver.Dir), files, apiserver.APIServerOwner())
	return err
}

func installAuditFiles(root string) error {
	owner := apiserver.APIServerOwner()
	if _, err := apiserver.WriteFiles(filepath.Join(root, audit.LogDir), nil, owner); err != nil {
		return err
	}
	policyPath := filepath.Join(root, audit.Dir, audit.PolicyFile)
	if _, err := os.Stat(policyPath); err == nil {
		return nil
	}
	level, _ := settings.Lookup("audit.level")
	policy, err := audit.Policy(level.Default)
	if err != nil {
		return err
	}
	_, err = apiserver.WriteFiles(filepath.Join(root, audit.Dir), map[string][]byte{audit.PolicyFile: policy}, owner)
	return err
}

func createAuthnSecrets(ctx context.Context, c client.Client, caCert, caKey []byte, bearer string) error {
	for _, name := range []string{apiserver.CASecretNamespace, release.SystemNamespace} {
		if err := client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, client.FieldOwner(initFieldOwner))); err != nil {
			return err
		}
	}
	for _, desired := range authnSecrets(caCert, caKey, bearer) {
		if err := ensureAuthnSecret(ctx, c, desired); err != nil {
			return err
		}
	}
	return nil
}

func authnSecrets(caCert, caKey []byte, bearer string) []*corev1.Secret {
	return []*corev1.Secret{apiserver.CASecret(caCert, caKey), operator.WebhookTokenSecret(bearer)}
}

func ensureAuthnSecret(ctx context.Context, c client.Client, desired *corev1.Secret) error {
	err := c.Create(ctx, desired.DeepCopy(), client.FieldOwner(iamv1.AuthnFieldManager))
	if !errors.IsAlreadyExists(err) {
		return err
	}
	return compareAuthnSecrets(ctx, c, []*corev1.Secret{desired})
}

func compareAuthnSecrets(ctx context.Context, c client.Client, desired []*corev1.Secret) error {
	for _, want := range desired {
		var existing corev1.Secret
		err := c.Get(ctx, client.ObjectKeyFromObject(want), &existing)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		for key, value := range want.Data {
			if !bytes.Equal(existing.Data[key], value) {
				return fmt.Errorf("secret %s/%s holds other authn material than %s, restore that directory from the Secret", want.Namespace, want.Name, filepath.Join("/", authnBootstrapDir))
			}
		}
	}
	return nil
}

func checkRunningInit(ctx context.Context, k0sClient k0s.Client, newClient func(string) (client.Client, error), dataDir, dir, version string, networks config.Networks) error {
	readyCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := k0sClient.WaitReady(readyCtx); err != nil {
		return err
	}
	c, err := newClient(hostpaths.AdminKubeconfig(dataDir))
	if err != nil {
		return err
	}
	if err := checkInitVersion(readyCtx, c, version); err != nil {
		return err
	}
	if err := checkInitNetworks(readyCtx, c, networks); err != nil {
		return err
	}
	return syncAuthnBootstrap(ctx, c, dir)
}

// checkInitNetworks refuses a second init whose networks differ from those
// of the installed cluster. The networks are fixed at install.
func checkInitNetworks(ctx context.Context, c client.Client, networks config.Networks) error {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return networks.ChangedFrom(config.ClusterNetworksOf(cluster.Spec))
}

func checkInitVersion(ctx context.Context, c client.Client, version string) error {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if err := client.IgnoreNotFound(err); err != nil && !meta.IsNoMatchError(err) {
		return err
	}
	if current := cluster.Status.Version; current != "" && current != version {
		return fmt.Errorf("init cannot apply release %s to a cluster at %s", version, current)
	}
	return nil
}

func syncAuthnBootstrap(ctx context.Context, c client.Client, dir string) error {
	missing, err := missingBootstrapFiles(dir)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		if err := adoptClusterBearer(ctx, c, dir); err != nil {
			return err
		}
		in, key, err := readAuthnBootstrap(dir, "")
		if err != nil {
			return err
		}
		return compareAuthnSecrets(ctx, c, authnSecrets(in.CA, key, in.Bearer))
	}
	found, err := clusterAuthnSecrets(ctx, c)
	if err != nil {
		return err
	}
	switch {
	case len(found) == 0:
		return nil
	case len(missing) == len(bootstrapFiles()) && len(found) == len(authnSecrets(nil, nil, "")):
		return restoreAuthnBootstrap(dir, found[0], found[1])
	}
	return fmt.Errorf("authn bootstrap %s lacks %s while Secret %s/%s exists, restore that directory from the Secrets", filepath.Join("/", authnBootstrapDir), strings.Join(missing, ", "), found[0].Namespace, found[0].Name)
}

// adoptClusterBearer takes the webhook bearer of the cluster: the operator
// changes it after the install.
func adoptClusterBearer(ctx context.Context, c client.Client, dir string) error {
	var stored corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: apiserver.TokenSecretName}, &stored)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	bearer := stored.Data[operator.WebhookTokenKey]
	if len(bearer) == 0 {
		return nil
	}
	_, err = apiserver.WriteFiles(dir, map[string][]byte{bootstrapBearer: bearer}, apiserver.KeepOwner)
	return err
}

func clusterAuthnSecrets(ctx context.Context, c client.Client) ([]corev1.Secret, error) {
	var found []corev1.Secret
	for _, want := range authnSecrets(nil, nil, "") {
		var existing corev1.Secret
		err := c.Get(ctx, client.ObjectKeyFromObject(want), &existing)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = append(found, existing)
	}
	return found, nil
}

func restoreAuthnBootstrap(dir string, ca, token corev1.Secret) error {
	cert, key, bearer := ca.Data[corev1.TLSCertKey], ca.Data[corev1.TLSPrivateKeyKey], string(token.Data[operator.WebhookTokenKey])
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return fmt.Errorf("secret %s/%s holds no usable CA: %w", ca.Namespace, ca.Name, err)
	}
	if bearer == "" {
		return fmt.Errorf("secret %s/%s holds no %s", token.Namespace, token.Name, operator.WebhookTokenKey)
	}
	return saveAuthnBootstrap(dir, apiserver.Inputs{CA: cert, Bearer: bearer}, key)
}

func createAdmin(ctx context.Context, c client.Client, random io.Reader) (string, error) {
	name := iamv1.UserObjectName(iamv1.UserAdmin)
	admin := iamv1.User{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: name, Labels: map[string]string{commonv1.LabelKind: "User", commonv1.LabelName: name}},
		Spec:       iamv1.UserSpec{Username: iamv1.UserAdmin, DisplayName: "Administrator", Groups: []string{iamv1.GroupAdmins}, Methods: []string{iamv1.MethodPassword}},
	}
	createErr := c.Create(ctx, &admin, client.FieldOwner(iamv1.AuthnFieldManager))
	if createErr != nil && !errors.IsAlreadyExists(createErr) {
		return "", createErr
	}
	if errors.IsAlreadyExists(createErr) {
		if err := c.Get(ctx, client.ObjectKeyFromObject(&admin), &admin); err != nil {
			return "", err
		}
		hasCredential, err := adminHasCredential(ctx, c, name)
		if err != nil {
			return "", err
		}
		if hasCredential {
			return "", nil
		}
	}
	password, err := generatedPassword(random, admin)
	if err != nil {
		return "", err
	}
	if err := methods.SetPassword(ctx, c, random, admin, password); err != nil {
		return "", fmt.Errorf("admin created without a password, run bedrock authn reset-password admin: %w", err)
	}
	return password, nil
}

func adminLine(password string) string {
	if password == "" {
		return "admin exists"
	}
	return "admin password: " + password
}

func adminHasCredential(ctx context.Context, c client.Client, name string) (bool, error) {
	var credential iamv1.Credential
	err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: iamv1.CredentialName(name, iamv1.MethodPassword)}, &credential)
	switch {
	case err == nil:
		return true, nil
	case errors.IsNotFound(err):
		return false, nil
	default:
		return false, err
	}
}

// generatedPassword draws again when the random text happens to hold a short
// user name.
func generatedPassword(random io.Reader, user iamv1.User) (string, error) {
	for {
		password, err := secret.Base62(random, generatedPasswordLength)
		if err != nil || methods.CheckPassword(user, password) == nil {
			return password, err
		}
	}
}
