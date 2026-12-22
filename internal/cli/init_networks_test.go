package cli

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

func TestCheckInitNetworksRefusesOtherNetworksOnAnInstalledCluster(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	custom := config.Networks{Pod: "172.20.0.0/16", Service: "172.21.0.0/16", Join: "172.22.0.0/16"}
	if err := checkInitNetworks(ctx, empty, custom); err != nil {
		t.Fatalf("without a Cluster any networks are fine: %v", err)
	}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{PodCIDR: custom.Pod, ServiceCIDR: custom.Service, JoinCIDR: custom.Join}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	if err := checkInitNetworks(ctx, c, custom); err != nil {
		t.Fatalf("the same networks: %v", err)
	}
	err := checkInitNetworks(ctx, c, config.DefaultNetworks())
	if err == nil || !strings.Contains(err.Error(), "cannot change") || !strings.Contains(err.Error(), "172.20.0.0/16") {
		t.Fatalf("err %v", err)
	}
	legacy := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{JoinCIDR: config.DefaultJoinCIDR}}
	if err := checkInitNetworks(ctx, fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build(), config.DefaultNetworks()); err != nil {
		t.Fatalf("a Cluster without recorded networks has the defaults: %v", err)
	}
}

func TestCheckK0sNetworksKeepsTheNetworksOfAnInstalledK0s(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "etc", "k0s", "k0s.yaml")
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	if err := os.MkdirAll(filepath.Join(dataDir, "etcd"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := initNetworksConfig()
	cfg.Spec.Network.Fabric.PodCIDR = "172.20.0.0/16"
	cfg.Spec.Network.Fabric.ServiceCIDR = "172.21.0.0/16"
	if err := writeK0sConfig(path, cfg, "", nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pod, service, err := k0s.Networks(raw)
	if err != nil || pod != "172.20.0.0/16" || service != "172.21.0.0/16" {
		t.Fatalf("k0s networks %q %q %v", pod, service, err)
	}
	if err := checkK0sNetworks(path, dataDir, false, config.NetworksOf(cfg)); err != nil {
		t.Fatalf("a rerun with the same networks: %v", err)
	}
	for _, running := range []bool{false, true} {
		err = checkK0sNetworks(path, dataDir, running, config.NetworksOf(initNetworksConfig()))
		if err == nil || !strings.Contains(err.Error(), "cannot change") {
			t.Fatalf("running %v: err %v", running, err)
		}
	}
}

// k0s reset removes the data directory and keeps /etc/k0s/k0s.yaml. A new
// cluster on the reset host may have other networks (3-node lab: init with
// custom networks after bedrock reset stopped at "writing k0s.yaml").
func TestCheckK0sNetworksIgnoresTheK0sYamlOfAResetHost(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "etc", "k0s", "k0s.yaml")
	if err := writeK0sConfig(path, initNetworksConfig(), "", nil); err != nil {
		t.Fatal(err)
	}
	custom := initNetworksConfig()
	custom.Spec.Network.Fabric.PodCIDR = "10.200.0.0/16"
	custom.Spec.Network.Fabric.ServiceCIDR = "10.201.0.0/16"
	if err := checkK0sNetworks(path, filepath.Join(root, "var", "lib", "k0s"), false, config.NetworksOf(custom)); err != nil {
		t.Fatalf("a reset host has no k0s networks to keep: %v", err)
	}
}

func initNetworksConfig() platformv1.ClusterConfig {
	var cfg platformv1.ClusterConfig
	cfg.Spec.API.VIP = "10.0.10.10"
	cfg.Spec.Platform.Host = "cloud.example.com"
	return config.WithDefaults(cfg)
}

// A k0s that is installed but stopped keeps its networks: init refuses other
// networks before it changes the host.
func TestRunInitRefusesOtherNetworksOfAStoppedK0sBeforeItChangesTheHost(t *testing.T) {
	root, e := fakeHost(t)
	custom := strings.Replace(initConfig, "    managementInterface: bond0.10\n", "    managementInterface: bond0.10\n    fabric:\n      podCIDR: 10.200.0.0/16\n      serviceCIDR: 10.201.0.0/16\n", 1)
	configPath := filepath.Join(root, "cluster.yaml")
	if err := os.WriteFile(configPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	if err := os.MkdirAll(filepath.Join(dataDir, "etcd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeK0sConfig(filepath.Join(root, "etc", "k0s", "k0s.yaml"), initNetworksConfig(), "", nil); err != nil {
		t.Fatal(err)
	}
	e.Errors["/usr/local/bin/k0s status --data-dir "+dataDir] = &host.ExitError{Code: 1}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Stat: func(string) (fs.FileInfo, error) { return devInfo{fs.ModeDevice}, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunInit(context.Background(), []string{"-f", configPath, "--release-dir", filepath.Join("..", "release", "testdata", "good"), "--k0s-bin", "/usr/local/bin/k0s", "--data-dir", dataDir, "--timeout", "30s"}, deps, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "cannot change") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if strings.Contains(out.String(), "==> k0s ") || strings.Contains(out.String(), "==> authn bootstrap") {
		t.Fatalf("init changed the host before it refused the networks:\n%s", out.String())
	}
	for _, call := range e.Calls {
		if strings.Contains(call, "ip addr replace") || strings.Contains(call, "k0s install") {
			t.Fatalf("init must stop before it plumbs the VIP or installs k0s, ran %q", call)
		}
	}
}
