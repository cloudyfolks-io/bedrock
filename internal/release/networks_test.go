package release

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
)

func TestWithNetworksSetsTheFabricVariables(t *testing.T) {
	vars := WithNetworks(map[string]string{VarVIP: "10.0.10.10"}, config.Networks{Pod: "172.20.0.0/16", Service: "172.21.0.0/20", Join: "172.22.0.0/22"})
	want := map[string]string{VarVIP: "10.0.10.10", VarPodCIDR: "172.20.0.0/16", VarPodGateway: "172.20.0.1", VarServiceCIDR: "172.21.0.0/20", VarJoinCIDR: "172.22.0.0/22"}
	for key, value := range want {
		if vars[key] != value {
			t.Errorf("%s = %q, want %q", key, vars[key], value)
		}
	}
	defaults := WithNetworks(nil, config.DefaultNetworks())
	if defaults[VarPodCIDR] != "10.16.0.0/16" || defaults[VarPodGateway] != "10.16.0.1" || defaults[VarServiceCIDR] != "10.96.0.0/12" || defaults[VarJoinCIDR] != "100.64.0.0/16" {
		t.Fatalf("defaults %v", defaults)
	}
}

func TestVarsTakeTheNetworksOfTheCluster(t *testing.T) {
	c, _ := startTestEnv(t)
	ctx := context.Background()
	before, err := Vars(ctx, c, "10.0.10.10")
	if err != nil {
		t.Fatal(err)
	}
	if before[VarPodCIDR] != config.DefaultPodCIDR || before[VarServiceCIDR] != config.DefaultServiceCIDR || before[VarJoinCIDR] != config.DefaultJoinCIDR {
		t.Fatalf("without a Cluster the networks are the defaults: %v", before)
	}
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{
		DesiredVersion: "v1.0.0", API: v1alpha1.APISpec{VIP: "10.0.10.10"},
		PodCIDR: "172.20.0.0/16", ServiceCIDR: "172.21.0.0/16", JoinCIDR: "172.22.0.0/16",
	}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	vars, err := Vars(ctx, c, "10.0.10.10")
	if err != nil {
		t.Fatal(err)
	}
	if vars[VarPodCIDR] != "172.20.0.0/16" || vars[VarPodGateway] != "172.20.0.1" || vars[VarServiceCIDR] != "172.21.0.0/16" || vars[VarJoinCIDR] != "172.22.0.0/16" {
		t.Fatalf("vars %v", vars)
	}
}

func TestClusterNetworksAreImmutable(t *testing.T) {
	c, _ := startTestEnv(t)
	ctx := context.Background()
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{DesiredVersion: "v1.0.0", API: v1alpha1.APISpec{VIP: "10.0.10.10"}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Spec.PodCIDR != config.DefaultPodCIDR || cluster.Spec.ServiceCIDR != config.DefaultServiceCIDR || cluster.Spec.JoinCIDR != config.DefaultJoinCIDR {
		t.Fatalf("a Cluster without networks has the defaults: %+v", cluster.Spec)
	}
	for field, mutate := range map[string]func(*v1alpha1.ClusterSpec){
		"podCIDR":     func(s *v1alpha1.ClusterSpec) { s.PodCIDR = "172.20.0.0/16" },
		"serviceCIDR": func(s *v1alpha1.ClusterSpec) { s.ServiceCIDR = "172.21.0.0/16" },
		"joinCIDR":    func(s *v1alpha1.ClusterSpec) { s.JoinCIDR = "172.22.0.0/16" },
	} {
		changed := cluster.DeepCopy()
		mutate(&changed.Spec)
		err := c.Update(ctx, changed)
		if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "immutable") {
			t.Errorf("%s: %v", field, err)
		}
	}
}
