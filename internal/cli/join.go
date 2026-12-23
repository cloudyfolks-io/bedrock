package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/preflight"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

type joinOptions struct {
	token      string
	roles      string
	dataDir    string
	k0sBin     string
	imagesDir  string
	k0sBaseURL string
	bundle     string
	workDir    string
	adopt      string
	kubelet    kubeletValues
}

func joinCommand(args []string, stdout, stderr io.Writer) int {
	deps := InitDeps{Exec: host.RealExec{}, Uid: os.Getuid(), FreeBytes: host.FreeBytes, Stat: os.Stat, Root: "/", NewClient: newClusterClient, NewConfigClient: func(c *rest.Config) (client.Client, error) { return client.New(c, client.Options{}) }, Executable: os.Executable}
	return RunJoin(context.Background(), args, deps, stdout, stderr)
}

func RunJoin(ctx context.Context, args []string, deps InitDeps, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("join", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o joinOptions
	flags.StringVar(&o.token, "token", "", "join token from bedrock token create")
	flags.StringVar(&o.roles, "roles", "", "comma separated roles, default from the token")
	flags.StringVar(&o.dataDir, "data-dir", hostpaths.K0sDataDir, "k0s data directory")
	flags.StringVar(&o.k0sBin, "k0s-bin", k0s.DefaultBinary, "k0s binary path")
	flags.StringVar(&o.imagesDir, "images-dir", "", "directory of image tarballs to preload")
	flags.StringVar(&o.k0sBaseURL, "k0s-base-url", release.DefaultK0sBaseURL, "k0s download base url")
	flags.StringVar(&o.bundle, "bundle", "", "install from this bundle archive")
	flags.StringVar(&o.workDir, "work-dir", hostpaths.StateDir, "directory for extracted bundles")
	flags.StringVar(&o.adopt, "adopt-config", "", "cluster configuration file with spec.storage.adopt, to check this host for the adopted Ceph cluster")
	flags.Var(&o.kubelet, "kubelet-setting", "kubelet setting as key=value, repeatable")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if o.token == "" {
		fmt.Fprintln(stderr, "join: --token is required")
		return 2
	}
	token, err := k0s.DecodeToken(o.token)
	if err != nil {
		return fail(stderr, err)
	}
	kubeletArgs, err := k0s.InstallKubeletArgs(deps.Root, o.kubelet)
	if err != nil {
		return fail(stderr, err)
	}
	nodeRoles := token.Roles
	if o.roles != "" {
		nodeRoles = strings.Split(o.roles, ",")
	}
	for _, role := range nodeRoles {
		if !platformv1.ValidRole(role) {
			return fail(stderr, fmt.Errorf("unknown role %q", role))
		}
	}
	if hasRole(nodeRoles, platformv1.RoleControlPlane) {
		if err := requireEncryptionPath(token.K0sConfig); err != nil {
			return fail(stderr, err)
		}
	}
	var adopt *platformv1.AdoptSpec
	if o.adopt != "" {
		adopt, err = loadAdoptSpec(o.adopt)
		if err != nil {
			return fail(stderr, err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()

	step(stdout, "preflight")
	facts, err := host.Gather(ctx, deps.Exec, deps.Root, deps.FreeBytes, deps.Uid)
	if err != nil {
		return fail(stderr, err)
	}
	if adopt != nil {
		if err := requireOSDRole(*adopt, facts.Hostname, nodeRoles); err != nil {
			return fail(stderr, err)
		}
	}
	vipInterface := joinVIPInterface(token, nodeRoles, facts)
	var cfg platformv1.ClusterConfig
	cfg.Spec.API.VIP = token.VIP
	cfg.Spec.Network.ManagementInterface = vipInterface
	cfg.Spec.Storage.Adopt = adopt
	cfg.Spec.Storage.CephxCipher = token.CephxCipher
	cfg.Spec.Network.Fabric.PodCIDR = token.PodCIDR
	cfg.Spec.Network.Fabric.ServiceCIDR = token.ServiceCIDR
	cfg.Spec.Network.Fabric.JoinCIDR = token.JoinCIDR
	cfg.Spec.Network.TenantLegs = token.TenantLegs
	k0sClient := k0s.Client{Exec: deps.Exec, Binary: o.k0sBin, DataDir: o.dataDir}
	results, err := preflightResults(ctx, deps, k0sClient, preflight.RunJoin, facts, cfg, token.SupportedOS)
	if err != nil {
		return fail(stderr, err)
	}
	results = append(results, cpuManagerResults(ctx, deps, k0sClient, facts, o.kubelet)...)
	fmt.Fprint(stdout, preflight.Format(results))
	if preflight.Blocked(results) {
		return fail(stderr, fmt.Errorf("preflight failed"))
	}
	if k0sClient.Running(ctx) {
		role := k0sWorker
		if hasRole(nodeRoles, platformv1.RoleControlPlane) {
			role = k0sController
		}
		// A token without a CA names no cluster to compare with.
		k0sCA, _ := tokenIdentity(token.K0sToken)
		if err := checkRunningK0s(ctx, k0sClient, deps.Root, role, k0sCA); err != nil {
			return fail(stderr, err)
		}
	}
	if err := guardJoinPKI(deps.Root, func() bool { return k0sClient.Running(ctx) }, token.K0sToken); err != nil {
		return fail(stderr, err)
	}

	bundleDir, err := openBundle(initOptions{bundle: o.bundle, workDir: o.workDir}, "", runtime.GOARCH, token.Version)
	if err != nil {
		return fail(stderr, err)
	}
	if bundleDir != "" {
		step(stdout, "bundle %s", o.bundle)
		o.imagesDir = filepath.Join(bundleDir, "images")
	}

	step(stdout, "k0s %s", token.K0sVersion)
	bundle := release.Bundle{Spec: platformv1.ReleaseSpec{K0sVersion: token.K0sVersion, K0sChecksums: token.K0sChecksums}}
	if err := ensureK0s(ctx, k0sClient, initOptions{k0sBin: o.k0sBin, k0sBaseURL: o.k0sBaseURL, bundleDir: bundleDir}, bundle, facts.Arch); err != nil {
		return fail(stderr, err)
	}
	if o.imagesDir != "" {
		if _, err := release.PreloadImages(o.imagesDir, hostpaths.K0sImagesDir(o.dataDir)); err != nil {
			return fail(stderr, err)
		}
		if bundleDir != "" {
			if err := agent.ArchiveInitBundle(deps.Root, bundleDir); err != nil {
				return fail(stderr, err)
			}
		}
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
	if token.Mirror != "" {
		step(stdout, "registry mirror %s", token.Mirror)
		if err := host.EnsureMirror(deps.Root, token.Mirror); err != nil {
			return fail(stderr, err)
		}
	}

	nodeAddress, err := joinNodeAddress(ctx, deps.Exec, token, hasRole(nodeRoles, platformv1.RoleControlPlane), stderr)
	if err != nil {
		return fail(stderr, err)
	}
	if nodeAddress != "" {
		kubeletArgs = append(kubeletArgs, k0s.NodeIPArg(nodeAddress))
	}

	tokenPath := filepath.Join(deps.Root, hostpaths.JoinTokenFile)
	if err := os.MkdirAll(filepath.Dir(tokenPath), 0o755); err != nil {
		return fail(stderr, err)
	}
	if err := os.WriteFile(tokenPath, []byte(token.K0sToken), 0o600); err != nil {
		return fail(stderr, err)
	}
	defer os.Remove(tokenPath)

	controlPlane := hasRole(nodeRoles, platformv1.RoleControlPlane)
	running := k0sClient.Running(ctx)
	var encryptionFile []byte
	opts := k0s.InstallOptions{Role: "worker", TokenFile: tokenPath, Labels: roles.Labels(nodeRoles), KubeletExtraArgs: kubeletArgs, DataDir: o.dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir}
	if controlPlane {
		if len(token.K0sConfig) == 0 {
			return fail(stderr, fmt.Errorf("join: token has no k0s config for a control-plane join"))
		}
		if err := checkAuthnFiles(token.AuthnFiles); err != nil {
			return fail(stderr, err)
		}
		if !running {
			encryptionFile, err = fetchJoinEncryption(ctx, stdout, deps, token)
			if err != nil {
				return fail(stderr, err)
			}
		}
		configPath := filepath.Join(deps.Root, hostpaths.K0sConfigFile)
		k0sConfig := token.K0sConfig
		if nodeAddress != "" {
			if k0sConfig, err = k0s.WithNodeAddress(k0sConfig, nodeAddress); err != nil {
				return fail(stderr, err)
			}
		}
		if err := os.WriteFile(configPath, k0sConfig, 0o600); err != nil {
			return fail(stderr, err)
		}
		if err := host.EnsureVIPUnit(ctx, deps.Exec, deps.Root, token.VIP, vipInterface); err != nil {
			return fail(stderr, err)
		}
		opts = k0s.InstallOptions{Role: "controller", ConfigPath: configPath, TokenFile: tokenPath, EnableWorker: true, NoTaints: true, DynamicConfig: true, Labels: roles.Labels(nodeRoles), KubeletExtraArgs: kubeletArgs, DataDir: o.dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents}
	}
	step(stdout, "graceful node shutdown")
	if err := host.EnsureGracefulShutdown(ctx, deps.Exec, deps.Root); err != nil {
		return fail(stderr, fmt.Errorf("graceful node shutdown: %w", err))
	}
	step(stdout, "installing k0s %s", opts.Role)
	if !running {
		opts.Force = true
		taint, err := holdWorkloadsForImages(deps.Root, bundleDir, stdout)
		if err != nil {
			return fail(stderr, err)
		}
		if taint {
			opts.Taints = []string{roles.ImagesImportingRegistration}
		}
		if err := k0sClient.Install(ctx, opts); err != nil {
			return fail(stderr, err)
		}
		if controlPlane {
			if err := installAuthnFiles(deps.Root, token.AuthnFiles); err != nil {
				return fail(stderr, err)
			}
			if err := installAuditFiles(deps.Root); err != nil {
				return fail(stderr, err)
			}
			if encryptionFile != nil {
				if err := installEncryptionFile(deps.Root, encryptionFile); err != nil {
					return fail(stderr, err)
				}
			}
		}
		if err := k0sClient.Start(ctx); err != nil {
			return fail(stderr, err)
		}
	}
	if controlPlane {
		step(stdout, "waiting for the api server")
		if err := k0sClient.WaitReady(ctx); err != nil {
			return fail(stderr, err)
		}
		step(stdout, "authn bootstrap")
		c, err := deps.NewClient(hostpaths.AdminKubeconfig(o.dataDir))
		if err != nil {
			return fail(stderr, err)
		}
		if err := syncAuthnBootstrap(ctx, c, filepath.Join(deps.Root, authnBootstrapDir)); err != nil {
			return fail(stderr, err)
		}
	}
	step(stdout, "agent unit")
	if err := installAgent(ctx, deps, o.dataDir); err != nil {
		return fail(stderr, err)
	}
	if err := installKubectlKo(deps.Root, bundleDir, stdout); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "joined as %s\n", strings.Join(nodeRoles, ","))
	removeBundleDir(bundleDir)
	return 0
}

// holdWorkloadsForImages records the images of the bundle for the agent and
// asks for the taint that keeps workloads off the new node until k0s has
// imported them. Without it the first pods of a joined host sat in
// ImagePullBackOff for minutes on an air-gapped cluster.
func holdWorkloadsForImages(root, bundleDir string, stdout io.Writer) (bool, error) {
	if bundleDir == "" {
		return false, nil
	}
	spec, err := release.LoadBundleSpec(bundleDir)
	if err != nil {
		return false, err
	}
	if len(spec.Images) == 0 {
		return false, nil
	}
	images := host.JoinImages{Missing: len(spec.Images)}
	for _, image := range spec.Images {
		images.Images = append(images.Images, image.Ref)
	}
	if err := host.WriteJoinImages(root, images); err != nil {
		return false, err
	}
	fmt.Fprintf(stdout, "    the node has the taint %s until its %d bundle images are imported\n", roles.ImagesImportingTaint, len(images.Images))
	return true, nil
}

// joinVIPInterface names the interface for the boot-time VIP of a joining
// controller. kube-vip uses the interface of the cluster on every controller,
// so the VIP unit and the preflight use it too. A worker, or a token of an
// older release, keeps the interface of the default route.
func joinVIPInterface(token k0s.Token, nodeRoles []string, facts host.Facts) string {
	if hasRole(nodeRoles, platformv1.RoleControlPlane) && token.ManagementInterface != "" {
		return token.ManagementInterface
	}
	return facts.DefaultInterface
}

// joinNodeAddress returns the address of the host on the management network
// of the cluster: the kubelet, and on a controller the API server and etcd,
// advertise it. A token of an older release names no management interface:
// the host then keeps the addresses that k0s and the kubelet pick. A worker
// without the interface keeps them too, with a warning; a controller without
// it fails, as kube-vip needs it.
func joinNodeAddress(ctx context.Context, e host.Exec, token k0s.Token, controlPlane bool, stderr io.Writer) (string, error) {
	if token.ManagementInterface == "" {
		return "", nil
	}
	address, err := host.InterfaceAddress(ctx, e, token.ManagementInterface, token.ManagementCIDR)
	if err == nil {
		return address, nil
	}
	if controlPlane {
		return "", fmt.Errorf("management address: %w", err)
	}
	fmt.Fprintf(stderr, "WARNING: no management address on %s (%v): the kubelet advertises the address that the host name resolves to\n", token.ManagementInterface, err)
	return "", nil
}

func requireOSDRole(adopt platformv1.AdoptSpec, hostname string, nodeRoles []string) error {
	listed := slices.ContainsFunc(adopt.Hosts, func(h platformv1.AdoptHost) bool { return h.Node == hostname })
	if listed && !hasRole(nodeRoles, platformv1.RoleCephOSD) {
		return fmt.Errorf("join: %s is in storage.adopt.hosts, the token has no %s role, create a token with bedrock token create --roles %s", hostname, platformv1.RoleCephOSD, platformv1.RoleCephOSD)
	}
	return nil
}

func checkAuthnFiles(files map[string][]byte) error {
	for name := range files {
		if !slices.Contains(apiserver.FileNames(), name) {
			return fmt.Errorf("join: token carries an unexpected authn file %q", name)
		}
	}
	for _, name := range apiserver.FileNames() {
		if len(files[name]) == 0 {
			return fmt.Errorf("join: token has no %s for a control-plane join, create a new one with bedrock token create", name)
		}
	}
	return nil
}
