package network

import (
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

func vpcInput(t *testing.T, external bool, values map[string]string, vrf uint32) VpcInput {
	t.Helper()
	return VpcInput{
		Network: networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "acme"}, Spec: networkv1.NetworkSpec{TenantRef: "acme", CIDR: "10.100.0.0/16", EnableExternal: external}},
		Config:  configOf(t, values),
		VrfID:   vrf,
	}
}

func TestPlanVpcPrivate(t *testing.T) {
	spec, ext := PlanVpc(vpcInput(t, false, map[string]string{"network.provider-networks": publicNetworks}, 0))
	if spec.EnableExternal || len(spec.ExtraExternalSubnets) != 0 || spec.DefaultRoute != nil || spec.Dynamic != nil || ext.Requested {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
}

func TestPlanVpcL2External(t *testing.T) {
	networks := `[{"name":"public","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1"},{"name":"backup","interface":"b","cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`
	spec, ext := PlanVpc(vpcInput(t, true, map[string]string{"network.provider-networks": networks}, 0))
	if !spec.EnableExternal || !slices.Equal(spec.ExtraExternalSubnets, []string{"provider-backup", "provider-public"}) {
		t.Fatalf("spec %+v", spec)
	}
	if spec.DefaultRoute == nil || spec.DefaultRoute.CIDR != "0.0.0.0/0" || spec.DefaultRoute.NextHop != "198.51.100.1" || spec.Dynamic != nil {
		t.Fatalf("route %+v", spec.DefaultRoute)
	}
	if spec.EnableBfd {
		t.Fatal("an L2 plan must not enable BFD")
	}
	if !ext.Requested || ext.Reason != ReasonConnected {
		t.Fatalf("ext %+v", ext)
	}
}

const rolePools = `[
{"name":"zulu","interface":"b","cidr":"203.0.113.0/24","gateway":"203.0.113.1"},
{"name":"alpha","role":"platform","interface":"b","cidr":"192.0.2.0/24","gateway":"192.0.2.1"},
{"name":"bravo","role":"tenant","interface":"b","cidr":"198.51.100.0/24","gateway":"198.51.100.1"},
{"name":"charlie","role":"services","interface":"b","cidr":"100.100.0.0/24","gateway":"100.100.0.1"},
{"name":"delta","role":"transit","interface":"b","cidr":"100.101.0.0/24","gateway":"100.101.0.1"}]`

func TestPlanVpcL2AttachesTenantPoolsOnly(t *testing.T) {
	spec, ext := PlanVpc(vpcInput(t, true, map[string]string{"network.provider-networks": rolePools}, 0))
	if !slices.Equal(spec.ExtraExternalSubnets, []string{"provider-bravo", "provider-zulu"}) || ext.Reason != ReasonConnected {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
	if spec.DefaultRoute == nil || spec.DefaultRoute.NextHop != "198.51.100.1" {
		t.Fatalf("the default route must follow the first tenant pool by name: %+v", spec.DefaultRoute)
	}
}

func TestPlanVpcL2WithoutATenantPool(t *testing.T) {
	pools := `[{"name":"alpha","role":"platform","interface":"b","cidr":"192.0.2.0/24","gateway":"192.0.2.1"}]`
	spec, ext := PlanVpc(vpcInput(t, true, map[string]string{"network.provider-networks": pools}, 0))
	if spec.EnableExternal || ext.Reason != ReasonNoProviderNetwork || !strings.Contains(ext.Message, "tenant") {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
}

func TestPlanVpcL2KeepsTheAttachmentsOfAnExistingVpc(t *testing.T) {
	in := vpcInput(t, true, map[string]string{"network.provider-networks": rolePools}, 0)
	in.Attached = []string{"provider-zulu", "provider-alpha", "provider-gone"}
	in.AttachedRoute = "203.0.113.1"
	spec, _ := PlanVpc(in)
	if !slices.Equal(spec.ExtraExternalSubnets, []string{"provider-zulu", "provider-alpha", "provider-bravo"}) {
		t.Fatalf("subnets %v", spec.ExtraExternalSubnets)
	}
	if spec.DefaultRoute == nil || spec.DefaultRoute.NextHop != "203.0.113.1" {
		t.Fatalf("route %+v", spec.DefaultRoute)
	}
}

func TestPlanVpcL2DropsTheRouteOfAnExistingVpcWhenNoAttachmentIsConfigured(t *testing.T) {
	in := vpcInput(t, true, map[string]string{"network.provider-networks": rolePools}, 0)
	in.Attached = []string{"provider-gone"}
	in.AttachedRoute = "203.0.113.99"
	spec, _ := PlanVpc(in)
	if spec.DefaultRoute == nil || spec.DefaultRoute.NextHop != "198.51.100.1" || !slices.Equal(spec.ExtraExternalSubnets, []string{"provider-bravo", "provider-zulu"}) {
		t.Fatalf("spec %+v", spec)
	}
}

func TestPlanVpcNoProviderNetwork(t *testing.T) {
	spec, ext := PlanVpc(vpcInput(t, true, map[string]string{}, 0))
	if spec.EnableExternal || !ext.Requested || ext.Reason != ReasonNoProviderNetwork || ext.Message == "" {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
}

func TestPlanVpcBGP(t *testing.T) {
	spec, ext := PlanVpc(vpcInput(t, true, bgpValues(nil), 1000))
	if !spec.EnableExternal || !slices.Equal(spec.ExtraExternalSubnets, []string{"provider-transit"}) || ext.Reason != ReasonConnected {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
	want := fabric.DynamicRouting{VrfID: 1000, ExternalSubnet: "provider-transit", Redistribute: []string{"nat", "lb"}, LocalOnly: true}
	if spec.Dynamic == nil || spec.Dynamic.VrfID != want.VrfID || spec.Dynamic.ExternalSubnet != want.ExternalSubnet || !slices.Equal(spec.Dynamic.Redistribute, want.Redistribute) || spec.Dynamic.LocalOnly != want.LocalOnly {
		t.Fatalf("dynamic %+v", spec.Dynamic)
	}
	if !spec.EnableBfd {
		t.Fatal("a BGP plan must enable BFD")
	}
}

func TestPlanVpcBGPIncomplete(t *testing.T) {
	spec, ext := PlanVpc(vpcInput(t, true, bgpValues(map[string]string{"network.bgp.peers": ""}), 1000))
	if spec.EnableExternal || ext.Reason != ReasonBGPNotConfigured || !strings.Contains(ext.Message, "network.bgp.peers") {
		t.Fatalf("spec %+v ext %+v", spec, ext)
	}
}

func networkEgressValues() map[string]string {
	pools := strings.Replace(servicesBGPPools, `"gateway":"91.246.31.1"`, `"gateway":"91.246.31.1","excludeIPs":["91.246.31.2..91.246.31.10"]`, 1)
	return servicesValues(pools, map[string]string{
		"network.services.identity-range": "100.67.0.0/24",
		"network.egress.addresses":        "91.246.31.9,91.246.31.2",
		"network.egress.provider-network": "public",
		"network.egress.router-address":   "100.66.0.2",
		"network.egress.vrf-id":           "40000",
	})
}

func sharedVpcInput(t *testing.T) VpcInput {
	t.Helper()
	in := vpcInput(t, true, bgpValues(networkEgressValues()), 1000)
	in.EgressReady = true
	in.Network.Status.ServicesIdentity = "100.67.0.65"
	return in
}

func TestVpcTransitRouterPort(t *testing.T) {
	if got := transitRouterPort("3-acme", "wan-east"); got != "v-3-acme-provider-wan-east" {
		t.Fatalf("transit router port %q", got)
	}
}

func TestPlanVpcSharedEgress(t *testing.T) {
	in := sharedVpcInput(t)
	in.Network.Spec.CIDR = ""
	in.Network.Spec.CIDRs = []string{"172.20.0.0/16", "10.100.0.0/16"}
	reroute := fabric.PolicyRoute{
		Priority: 20000, Action: "reroute", NextHopIP: "100.66.0.2",
		Match: `outport == "acme-provider-transit" && ip4.src == {10.100.0.0/16, 172.20.0.0/16} && ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10}`,
	}
	check := func(want ...fabric.PolicyRoute) {
		t.Helper()
		spec, ext := PlanVpc(in)
		if ext.Reason != ReasonConnected || spec.DefaultRoute == nil || *spec.DefaultRoute != (fabric.StaticRoute{CIDR: "0.0.0.0/0", NextHop: "100.65.0.1"}) {
			t.Fatalf("default route %+v, external %+v", spec.DefaultRoute, ext)
		}
		if !slices.Equal(spec.PolicyRoutes, want) {
			t.Fatalf("policies %+v, want %+v", spec.PolicyRoutes, want)
		}
	}
	check(reroute)
	in.FIPSources = []string{"10.100.1.8", "10.100.1.8", "10.100.1.3"}
	in.LBSources = []LBSource{
		{Protocol: "UDP", Addresses: []string{"10.100.1.9"}, Port: 5353},
		{Protocol: "TCP", Addresses: []string{"10.100.1.6", "10.100.1.5", "10.100.1.6"}, Port: 8080},
		{Protocol: "TCP", Addresses: []string{"10.100.1.5", "10.100.1.6"}, Port: 8080},
		{Protocol: "TCP", Port: 8443},
	}
	want := []fabric.PolicyRoute{
		{Priority: 30000, Action: "allow", Match: "ip4.src == {10.100.1.3, 10.100.1.8}"},
		{Priority: 29000, Action: "allow", Match: "ip4.src == {10.100.1.5, 10.100.1.6} && tcp.src == 8080"},
		{Priority: 29000, Action: "allow", Match: "ip4.src == {10.100.1.9} && udp.src == 5353"},
		reroute,
	}
	check(want...)
	slices.Reverse(in.Network.Spec.CIDRs)
	slices.Reverse(in.FIPSources)
	slices.Reverse(in.LBSources)
	check(want...)
}

func TestSharedEgressOnlyReroutesServicesSNATRanges(t *testing.T) {
	in := sharedVpcInput(t)
	in.Network.Spec.CIDR = ""
	in.Network.Spec.CIDRs = []string{"192.0.2.0/24", "10.0.0.0/7", "172.32.0.0/16", "100.64.0.0/10"}
	in.FIPSources = []string{"192.0.2.1"}
	if spec, _ := PlanVpc(in); EgressMode(in) != "None" || len(spec.PolicyRoutes) != 0 {
		t.Fatalf("uncovered ranges got %s and %+v", EgressMode(in), spec.PolicyRoutes)
	}
	in.FIPSources = nil
	in.Network.Spec.CIDRs = append(in.Network.Spec.CIDRs, "192.168.1.0/24", "172.16.0.0/12", "10.0.0.0/8")
	want := `outport == "acme-provider-transit" && ip4.src == {10.0.0.0/8, 172.16.0.0/12, 192.168.1.0/24} && ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10}`
	if spec, _ := PlanVpc(in); EgressMode(in) != "Shared" || len(spec.PolicyRoutes) != 1 || spec.PolicyRoutes[0].Match != want {
		t.Fatalf("mixed ranges got %s and %+v", EgressMode(in), spec.PolicyRoutes)
	}
}

func TestEgressMode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*VpcInput)
		want   string
	}{
		{"default", func(in *VpcInput) {}, "Shared"},
		{"shared", func(in *VpcInput) { in.Network.Spec.InternetAccess = "Shared" }, "Shared"},
		{"private", func(in *VpcInput) { in.Network.Spec.InternetAccess = "Private" }, "Private"},
		{"gateway", func(in *VpcInput) { in.Gateway = true }, "Dedicated"},
		{"gateway with private", func(in *VpcInput) {
			in.Gateway = true
			in.Network.Spec.InternetAccess = "Private"
		}, "Dedicated"},
		{"disabled", func(in *VpcInput) { in.Config.Egress.Addresses = nil }, "None"},
		{"incomplete", func(in *VpcInput) { in.Config.Egress.VrfID = 0 }, "None"},
		{"incomplete bgp", func(in *VpcInput) { in.Config.BGP.Transit = "" }, "None"},
		{"l2", func(in *VpcInput) { in.Config.EIPMode = EIPModeL2 }, "None"},
		{"router not ready", func(in *VpcInput) { in.EgressReady = false }, "None"},
		{"no identity", func(in *VpcInput) { in.Network.Status.ServicesIdentity = "" }, "None"},
		{"unmapped identity", func(in *VpcInput) { in.Network.Status.ServicesIdentity = "100.68.0.1" }, "None"},
		{"no external", func(in *VpcInput) { in.Network.Spec.EnableExternal = false }, "None"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := sharedVpcInput(t)
			in.FIPSources = []string{"10.100.1.3"}
			tc.change(&in)
			if got := EgressMode(in); got != tc.want {
				t.Fatalf("egress %q, want %q", got, tc.want)
			}
			spec, _ := PlanVpc(in)
			if (len(spec.PolicyRoutes) > 0) != (tc.want == "Shared") {
				t.Fatalf("policies for %s: %+v", tc.want, spec.PolicyRoutes)
			}
		})
	}
}

func TestNextVrfIDStartsAt1000(t *testing.T) {
	if id, err := NextVrfID(nil); err != nil || id != 1000 {
		t.Fatal(id, err)
	}
}

func TestNextVrfIDSkipsUsedIDs(t *testing.T) {
	if id, err := NextVrfID([]uint32{1000, 1001, 1003, 5}); err != nil || id != 1002 {
		t.Fatal(id, err)
	}
}

func TestNextVrfIDFailsWhenExhausted(t *testing.T) {
	used := make([]uint32, 0, 65536)
	for id := uint32(1000); id <= 65535; id++ {
		used = append(used, id)
	}
	if _, err := NextVrfID(used); err == nil {
		t.Fatal("no free id must fail")
	}
}
