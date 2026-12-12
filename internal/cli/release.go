package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/operator"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const releaseUsage = "usage: bedrock release build --config FILE --version VERSION --image IMAGE --out DIR [--helm helm] [--k0s-version V] [--upgrade-from V1,V2] [--binaries DIR]\n       bedrock release apply --dir DIR [--timeout 10m] [--interval 2s]\n       bedrock release rbac --release DIR --out FILE\n       bedrock release pin-image --release DIR --digest sha256:HEX\n       bedrock release verify-fabric --release DIR (--values FILE | --image IMAGE)"

func releaseCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, releaseUsage)
		return 2
	}
	switch args[0] {
	case "build":
		return releaseBuild(args[1:], stdout, stderr)
	case "apply":
		return releaseApply(args[1:], stdout, stderr)
	case "rbac":
		return releaseRBAC(args[1:], stdout, stderr)
	case "pin-image":
		return releasePinImage(args[1:], stdout, stderr)
	case "verify-fabric":
		return releaseVerifyFabric(args[1:], stdout, stderr)
	}
	fmt.Fprintln(stderr, releaseUsage)
	return 2
}

func releaseVerifyFabric(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release verify-fabric", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("release", "dist/release", "built release directory")
	image := flags.String("image", "", "expected Fabric controller image reference with SHA-256 digest")
	values := flags.String("values", "", "Fabric release values with an explicit pinned image")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if (*image == "") == (*values == "") || *dir == "" || flags.NArg() != 0 {
		fmt.Fprintln(stderr, "release verify-fabric needs a release directory and exactly one of --values or --image")
		return 2
	}
	expected := *image
	if *values != "" {
		raw, err := os.ReadFile(*values)
		if err != nil {
			return fail(stderr, err)
		}
		expected, err = release.FabricImageFromValues(raw)
		if err != nil {
			return fail(stderr, err)
		}
	}
	bundle, err := release.Load(os.DirFS(*dir))
	if err != nil {
		return fail(stderr, err)
	}
	if err := release.VerifyFabricPair(bundle, expected); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "release %s contains the expected Fabric controller and SecurityGroup schema\n", bundle.Spec.Version)
	return 0
}

func releaseBuild(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release build", flag.ContinueOnError)
	flags.SetOutput(stderr)
	config := flags.String("config", "release/components.yaml", "build configuration")
	version := flags.String("version", "", "release version")
	image := flags.String("image", "", "bedrock image reference")
	out := flags.String("out", "dist/release", "output directory")
	helm := flags.String("helm", "helm", "helm binary")
	root := flags.String("root", ".", "repository root the config paths are relative to")
	k0sBaseURL := flags.String("k0s-base-url", release.DefaultK0sBaseURL, "base url for k0s binaries")
	cacheDir := flags.String("cache-dir", "dist/cache", "download cache")
	pin := flags.Bool("pin-digests", false, "rewrite image references to their index digests")
	k0sVersion := flags.String("k0s-version", "", "k0s version, overrides the build configuration")
	upgradeFrom := flags.String("upgrade-from", "", "comma list of versions this release upgrades from, overrides the build configuration")
	binaries := flags.String("binaries", "", "directory with bedrock-<version>-linux-<arch> binaries for bedrockChecksums")
	optional := flags.String("with", "", "comma list of optional product files, such as release/optional/registry-native.yaml")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *version == "" || *image == "" {
		fmt.Fprintln(stderr, "release build: --version and --image are required")
		return 2
	}
	cfg, err := release.LoadBuildConfig(*config)
	if err == nil {
		cfg, err = release.WithOptional(cfg, splitList(*optional)...)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	opts := release.BuildOptions{Version: *version, Image: *image, Out: *out, Helm: *helm, Root: *root, K0sBaseURL: *k0sBaseURL, CacheDir: *cacheDir, PinDigests: *pin, K0sVersion: *k0sVersion, UpgradeFrom: splitList(*upgradeFrom), Binaries: *binaries}
	if err := release.Build(cfg, opts); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "release %s written to %s\n", *version, *out)
	return 0
}

func releaseApply(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release apply", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", "", "release directory")
	timeout := flags.Duration("timeout", 10*time.Minute, "overall timeout")
	interval := flags.Duration("interval", 2*time.Second, "readiness poll interval")
	vip := flags.String("vip", "", "cluster api vip")
	podMTU := flags.Int("pod-mtu", 0, "pod MTU, empty keeps the Fabric detection")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *dir == "" {
		fmt.Fprintln(stderr, "release apply: --dir is required")
		return 2
	}
	if *interval <= 0 {
		fmt.Fprintln(stderr, "release apply: --interval must be positive")
		return 2
	}
	if *podMTU != 0 && (*podMTU < 576 || *podMTU > 9000) {
		fmt.Fprintf(stderr, "release apply: --pod-mtu must be from 576 to 9000, got %d\n", *podMTU)
		return 2
	}
	bundle, err := release.Load(os.DirFS(*dir))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	scheme, err := operator.Scheme()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	vars, err := release.Vars(ctx, c, *vip)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	vars = release.WithPodMTU(vars, int32(*podMTU))
	report := func(group release.Group, err error) {
		if err != nil {
			fmt.Fprintf(stdout, "group %s failed\n", group.Name)
			return
		}
		fmt.Fprintf(stdout, "group %s ready\n", group.Name)
	}
	if err := release.Install(ctx, c, bundle, vars, release.Gates{}, *interval, 0, report); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "release %s applied\n", bundle.Spec.Version)
	return 0
}

func releaseRBAC(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release rbac", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("release", "dist/release", "built release directory")
	out := flags.String("out", "manifests/90-bedrock/operator-rbac.yaml", "file for the operator ClusterRole")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	bundle, err := release.Load(os.DirFS(*dir))
	if err != nil {
		return fail(stderr, err)
	}
	role, err := operator.OperatorRole(bundle)
	if err != nil {
		return fail(stderr, err)
	}
	body, err := operator.RoleYAML(role)
	if err != nil {
		return fail(stderr, err)
	}
	if err := os.WriteFile(*out, body, 0o644); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "wrote %s with %d rules\n", *out, len(role.Rules))
	return 0
}

func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}

func releasePinImage(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("release pin-image", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("release", "dist/release", "release directory")
	digest := flags.String("digest", "", "digest of the pushed bedrock image")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *digest == "" {
		fmt.Fprintln(stderr, "release pin-image: --digest is required")
		return 2
	}
	if err := release.PinOwnImage(*dir, *digest); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "bedrock image pinned to %s\n", *digest)
	return 0
}
