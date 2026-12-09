package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

func TestCheckInitNetworksRefusesOtherNetworksOnAnInstalledCluster(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	custom := config.Networks{Pod: "172.20.0.0/16", Service: "172.21.0.0/16", Join: "172.22.0.0/16"}
	if err := checkInitNetworks(ctx, empty, custom); err != nil {
		t.Fatalf("without a Cluster any networks are fine: %v", err)
	}
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{PodCIDR: custom.Pod, ServiceCIDR: custom.Service, JoinCIDR: custom.Join}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).Build()
	if err := checkInitNetworks(ctx, c, custom); err != nil {
		t.Fatalf("the same networks: %v", err)
	}
	err := checkInitNetworks(ctx, c, config.DefaultNetworks())
	if err == nil || !strings.Contains(err.Error(), "cannot change") || !strings.Contains(err.Error(), "172.20.0.0/16") {
		t.Fatalf("err %v", err)
	}
	legacy := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{JoinCIDR: config.DefaultJoinCIDR}}
	if err := checkInitNetworks(ctx, fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).Build(), config.DefaultNetworks()); err != nil {
		t.Fatalf("a Cluster without recorded networks has the defaults: %v", err)
	}
}

func TestWriteK0sConfigKeepsTheNetworksOfAnEarlierInit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "k0s", "k0s.yaml")
	cfg := initNetworksConfig()
	cfg.Spec.Network.Fabric.PodCIDR = "172.20.0.0/16"
	cfg.Spec.Network.Fabric.ServiceCIDR = "172.21.0.0/16"
	if err := writeK0sConfig(path, cfg, nil); err != nil {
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
	if err := writeK0sConfig(path, cfg, nil); err != nil {
		t.Fatalf("a rerun with the same networks: %v", err)
	}
	other := initNetworksConfig()
	err = writeK0sConfig(path, other, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("err %v", err)
	}
	if again, _ := os.ReadFile(path); string(again) != string(raw) {
		t.Fatal("a refused init must not rewrite k0s.yaml")
	}
}

func initNetworksConfig() v1alpha1.ClusterConfig {
	var cfg v1alpha1.ClusterConfig
	cfg.Spec.API.VIP = "10.0.10.10"
	cfg.Spec.Platform.Host = "cloud.example.com"
	return config.WithDefaults(cfg)
}
