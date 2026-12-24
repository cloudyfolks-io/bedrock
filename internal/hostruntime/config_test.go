package hostruntime

import (
	"slices"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestRenderBaseline(t *testing.T) {
	config := Render(platformv1.Cluster{})
	if !slices.Contains(config.Modules, "dm_crypt") || len(config.Modules) != 5 || config.Sysctls["net.ipv4.ip_forward"] != "1" || len(config.ContainerdMirrors) != 0 || len(config.TenantLegs) != 0 {
		t.Fatalf("config %+v", config)
	}
}

func TestRenderMirror(t *testing.T) {
	cluster := platformv1.Cluster{}
	cluster.Spec.Registry.Mirror = "https://m.example"
	config := Render(cluster)
	if len(config.ContainerdMirrors) != 1 || config.ContainerdMirrors[0].Registry != "_default" || config.ContainerdMirrors[0].Endpoint != "https://m.example" {
		t.Fatalf("mirrors %+v", config.ContainerdMirrors)
	}
}

func TestRenderTenantLegs(t *testing.T) {
	cluster := platformv1.Cluster{}
	cluster.Spec.TenantLegs = []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}
	config := Render(cluster)
	if len(config.TenantLegs) != 1 || config.TenantLegs[0].Interface != "br-public.30" || config.TenantLegs[0].AllowSources[0] != "100.65.0.1/32" {
		t.Fatalf("legs %+v", config.TenantLegs)
	}
	config.TenantLegs[0].AllowSources[0] = "changed"
	if cluster.Spec.TenantLegs[0].AllowSources[0] == "changed" {
		t.Fatal("render must not share leg sources with the Cluster")
	}
}

func TestRenderIsPure(t *testing.T) {
	a := Render(platformv1.Cluster{})
	a.Sysctls["x"] = "1"
	a.Modules[0] = "changed"
	b := Render(platformv1.Cluster{})
	if _, ok := b.Sysctls["x"]; ok || b.Modules[0] == "changed" {
		t.Fatal("render must not share maps or slices between calls")
	}
}

func TestHashFollowsTheInput(t *testing.T) {
	cluster := platformv1.Cluster{}
	base := Render(cluster).Hash("v1")
	if base == "" || base != Render(cluster).Hash("v1") {
		t.Fatalf("the hash of one input must not change: %q", base)
	}
	if base == Render(cluster).Hash("v2") {
		t.Fatal("another release of the agent writes other files")
	}
	cluster.Spec.Registry.Mirror = "https://m.example"
	mirrored := Render(cluster).Hash("v1")
	cluster.Spec.TenantLegs = []platformv1.TenantLegSpec{{Interface: "br-public.30"}}
	if base == mirrored || mirrored == Render(cluster).Hash("v1") {
		t.Fatal("the mirror and the tenant legs are input")
	}
}
