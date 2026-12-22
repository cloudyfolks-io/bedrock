package operator

import (
	"context"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
)

func TestTenantLegsRejectAnyAddressSource(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	legs := func(source string) []platformv1.TenantLegSpec {
		return []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{source}}}
	}
	for _, source := range []string{"0.0.0.0/0", "::/0"} {
		cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "legs-cluster"}, Spec: platformv1.ClusterSpec{TenantLegs: legs(source)}}
		if err := c.Create(ctx, cluster); err == nil {
			t.Fatalf("Cluster must reject %s", source)
		}
	}
	ok := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}, TenantLegs: legs("100.65.0.1/32")}}
	if err := c.Create(ctx, ok); err != nil {
		t.Fatal(err)
	}
}

func TestClusterConfigValidatesTheUnderlayFields(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	base, err := config.Load(filepath.Join("..", "config", "testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*platformv1.ClusterConfig){
		"management cidr": func(cfg *platformv1.ClusterConfig) { cfg.Spec.Network.ManagementCIDR = "10.0.10.1" },
		"leg source": func(cfg *platformv1.ClusterConfig) {
			cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0", AllowSources: []string{"nope"}}}
		},
		"any source": func(cfg *platformv1.ClusterConfig) {
			cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0", AllowSources: []string{"0.0.0.0/0"}}}
		},
		"duplicate leg": func(cfg *platformv1.ClusterConfig) {
			cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0"}, {Interface: "leg0"}}
		},
		"leg name": func(cfg *platformv1.ClusterConfig) {
			cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "a b"}}
		},
	}
	for name, mutate := range cases {
		cfg := base.DeepCopy()
		cfg.ObjectMeta = metav1.ObjectMeta{Name: "cfg"}
		mutate(cfg)
		if err := c.Create(ctx, cfg); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
	}
	good := base.DeepCopy()
	good.ObjectMeta = metav1.ObjectMeta{Name: "cfg"}
	good.Spec.Network.ManagementCIDR = "10.0.10.0/24"
	good.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}
	if err := c.Create(ctx, good); err != nil {
		t.Fatal(err)
	}
}
