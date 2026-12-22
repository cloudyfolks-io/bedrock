package network

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

func configOf(t *testing.T, values map[string]string) Config {
	t.Helper()
	cfg, err := ParseConfig(values)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func byKindAndName(objects []*unstructured.Unstructured) map[string]*unstructured.Unstructured {
	out := map[string]*unstructured.Unstructured{}
	for _, o := range objects {
		out[o.GetKind()+"/"+o.GetName()] = o
	}
	return out
}

func nestedString(t *testing.T, u *unstructured.Unstructured, path ...string) string {
	t.Helper()
	value, _, _ := unstructured.NestedString(u.Object, path...)
	return value
}

func TestRenderUnderlayL2(t *testing.T) {
	cfg := configOf(t, map[string]string{"network.provider-networks": publicNetworks})
	objects, warnings := RenderUnderlay(cfg)
	if len(warnings) != 0 || len(objects) != 3 {
		t.Fatalf("objects %d warnings %v", len(objects), warnings)
	}
	got := byKindAndName(objects)
	pn, vlan, subnet := got["ProviderNetwork/public"], got["Vlan/public"], got["Subnet/provider-public"]
	if pn == nil || vlan == nil || subnet == nil {
		t.Fatalf("missing objects: %v", slices.Collect(func(yield func(string) bool) {
			for k := range got {
				if !yield(k) {
					return
				}
			}
		}))
	}
	if nestedString(t, pn, "spec", "defaultInterface") != "bond0" {
		t.Fatal("interface")
	}
	if id, _, _ := unstructured.NestedInt64(vlan.Object, "spec", "id"); id != 100 || nestedString(t, vlan, "spec", "provider") != "public" {
		t.Fatalf("vlan %v", vlan.Object["spec"])
	}
	if nestedString(t, subnet, "spec", "vlan") != "public" || nestedString(t, subnet, "spec", "cidrBlock") != "91.246.31.0/24" || nestedString(t, subnet, "spec", "gateway") != "91.246.31.1" {
		t.Fatalf("subnet %v", subnet.Object["spec"])
	}
	for _, o := range objects {
		labels := o.GetLabels()
		if labels[LabelComponent] != ComponentUnderlay || labels[LabelManaged] != "true" || labels[commonv1.LabelKind] != o.GetKind() || labels[commonv1.LabelName] != o.GetName() {
			t.Fatalf("labels of %s: %v", o.GetKind(), labels)
		}
	}
}

func TestRenderUnderlayLabelsPoolsByRole(t *testing.T) {
	roles := map[string]string{"": "public", "tenant": "public", "platform": "private", "transit": "transit", "services": "services"}
	for role, want := range roles {
		pn := `{"name":"pool","interface":"bond0","cidr":"198.51.100.0/24","gateway":"198.51.100.1"`
		if role != "" {
			pn += `,"role":"` + role + `"`
		}
		objects, _ := RenderUnderlay(configOf(t, map[string]string{"network.provider-networks": "[" + pn + "}]"}))
		subnet := byKindAndName(objects)["Subnet/provider-pool"]
		if got := subnet.GetLabels()["usability"]; got != want {
			t.Fatalf("role %q: usability %q, want %q", role, got, want)
		}
	}
}

func TestRenderUnderlayBGPLabelsTheTransitPoolAsTransit(t *testing.T) {
	for _, role := range []string{"", "tenant", "platform"} {
		pools := twoNetworks
		if role != "" {
			pools = strings.Replace(pools, `"gateway":"192.0.2.1"`, `"gateway":"192.0.2.1","role":"`+role+`"`, 1)
		}
		objects, _ := RenderUnderlay(configOf(t, bgpValues(map[string]string{"network.provider-networks": pools})))
		got := byKindAndName(objects)
		if label := got["Subnet/provider-transit"].GetLabels()["usability"]; label != "transit" {
			t.Fatalf("role %q: transit pool usability %q", role, label)
		}
		if label := got["Subnet/provider-pool"].GetLabels()["usability"]; label != "public" {
			t.Fatalf("role %q: tenant pool usability %q", role, label)
		}
	}
}

func TestRenderUnderlayL2KeepsTheRoleOfAPoolNamedLikeTheTransit(t *testing.T) {
	objects, _ := RenderUnderlay(configOf(t, map[string]string{"network.provider-networks": twoNetworks, "network.bgp.transit-network": "transit"}))
	if label := byKindAndName(objects)["Subnet/provider-transit"].GetLabels()["usability"]; label != "public" {
		t.Fatalf("usability %q", label)
	}
}

func TestRenderUnderlayLabelsOnlyTheSubnetWithUsability(t *testing.T) {
	objects, _ := RenderUnderlay(configOf(t, map[string]string{"network.provider-networks": publicNetworks}))
	for _, o := range objects {
		if _, found := o.GetLabels()["usability"]; found != (o.GetKind() == "Subnet") {
			t.Fatalf("%s has the usability label: %v", o.GetKind(), found)
		}
	}
}

func TestRenderUnderlayVlanZero(t *testing.T) {
	cfg := configOf(t, map[string]string{"network.provider-networks": `[{"name":"flat","interface":"eth1","cidr":"192.0.2.0/24","gateway":"192.0.2.1"}]`})
	objects, _ := RenderUnderlay(cfg)
	vlan := byKindAndName(objects)["Vlan/flat"]
	id, found, _ := unstructured.NestedInt64(vlan.Object, "spec", "id")
	if !found || id != 0 {
		t.Fatalf("vlan id %d found %v", id, found)
	}
}

func TestRenderUnderlayExcludeIPs(t *testing.T) {
	objects, _ := RenderUnderlay(configOf(t, map[string]string{"network.provider-networks": publicNetworks}))
	excludes, _, _ := unstructured.NestedStringSlice(byKindAndName(objects)["Subnet/provider-public"].Object, "spec", "excludeIps")
	if !slices.Equal(excludes, []string{"91.246.31.2..91.246.31.10"}) {
		t.Fatalf("excludeIps %v", excludes)
	}
}

func TestRenderUnderlayNoNetworks(t *testing.T) {
	objects, warnings := RenderUnderlay(configOf(t, map[string]string{}))
	if len(objects) != 0 || len(warnings) != 0 {
		t.Fatalf("objects %d warnings %v", len(objects), warnings)
	}
}

const twoNetworks = `[{"name":"transit","interface":"bond0","vlan":10,"cidr":"192.0.2.0/24","gateway":"192.0.2.1"},{"name":"pool","interface":"bond0","vlan":20,"cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`

func bgpValues(extra map[string]string) map[string]string {
	values := map[string]string{
		"network.eip-mode": "bgp", "network.provider-networks": twoNetworks, "network.bgp.local-asn": "65001",
		"network.bgp.peers": "10.0.0.1@65000,10.0.0.2@65001", "network.bgp.transit-network": "transit",
	}
	for k, v := range extra {
		values[k] = v
	}
	return values
}

func TestRenderUnderlayBGPSplitsTransitAndPools(t *testing.T) {
	objects, warnings := RenderUnderlay(configOf(t, bgpValues(nil)))
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	got := byKindAndName(objects)
	for _, want := range []string{"ProviderNetwork/transit", "Vlan/transit", "Subnet/provider-transit", "Subnet/provider-pool", "BgpConf/bedrock"} {
		if got[want] == nil {
			t.Fatalf("missing %s", want)
		}
	}
	if got["ProviderNetwork/pool"] != nil || got["Vlan/pool"] != nil {
		t.Fatal("a pool network has no provider network and no vlan")
	}
	if _, found, _ := unstructured.NestedString(got["Subnet/provider-pool"].Object, "spec", "vlan"); found {
		t.Fatal("a pool Subnet has no vlan")
	}
	if nestedString(t, got["Subnet/provider-transit"], "spec", "vlan") != "transit" {
		t.Fatal("the transit Subnet needs its vlan")
	}
}

// TestRenderUnderlayBGPWarnsOfATransitGatewayOnOnePeer is the regression test
// of the S1-B ToR loss in bgp mode: the transit gateway was the address of
// ToR-A, the default route of the VPCs went only there, and the elastic IPs
// were cut for the whole time ToR-A was down although BGP moved the inbound
// routes to ToR-B in under a second.
func TestRenderUnderlayBGPWarnsOfATransitGatewayOnOnePeer(t *testing.T) {
	onPeer := `[{"name":"transit","interface":"bond0","vlan":10,"cidr":"10.0.0.0/24","gateway":"10.0.0.1"},{"name":"pool","interface":"bond0","vlan":20,"cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`
	objects, warnings := RenderUnderlay(configOf(t, bgpValues(map[string]string{"network.provider-networks": onPeer})))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "the gateway 10.0.0.1 of the transit network transit is the BGP peer 10.0.0.1") {
		t.Fatalf("warnings %v", warnings)
	}
	if byKindAndName(objects)["BgpConf/bedrock"] == nil {
		t.Fatal("the warning must not hold back the BgpConf")
	}
	if _, warnings := RenderUnderlay(configOf(t, bgpValues(map[string]string{"network.provider-networks": onPeer, "network.bgp.peers": "10.0.0.1@65000"}))); len(warnings) != 0 {
		t.Fatalf("one peer has no switch pair to fail over to: %v", warnings)
	}
}

func TestRenderUnderlayBGPConf(t *testing.T) {
	objects, _ := RenderUnderlay(configOf(t, bgpValues(nil)))
	spec, _, _ := unstructured.NestedMap(byKindAndName(objects)["BgpConf/bedrock"].Object, "spec")
	peers, _ := spec["peers"].([]any)
	neighbours, _ := spec["neighbours"].([]any)
	if len(peers) != 2 || len(neighbours) != 0 || spec["peerASN"] != int64(65000) || spec["localASN"] != int64(65001) || spec["routerId"] != nil {
		t.Fatalf("spec %v", spec)
	}
}

func bgpConfSpecOf(t *testing.T, values map[string]string) map[string]any {
	t.Helper()
	objects, warnings := RenderUnderlay(configOf(t, bgpValues(values)))
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	spec, _, _ := unstructured.NestedMap(byKindAndName(objects)["BgpConf/bedrock"].Object, "spec")
	return spec
}

func peerBFD(spec map[string]any) []any {
	peers, _ := spec["peers"].([]any)
	flags := make([]any, len(peers))
	for i, peer := range peers {
		flags[i] = peer.(map[string]any)["bfd"]
	}
	return flags
}

func TestRenderUnderlayBGPConfSessionDefaults(t *testing.T) {
	spec := bgpConfSpecOf(t, nil)
	if !reflect.DeepEqual(peerBFD(spec), []any{true, true}) || spec["holdTime"] != "9s" || spec["keepaliveTime"] != "3s" || spec["gracefulRestart"] != true {
		t.Fatalf("spec %v", spec)
	}
	if !reflect.DeepEqual(advertisedFilter(t, spec), []string{"0.0.0.0/32"}) {
		t.Fatalf("an empty filter must render the single entry that matches no route: %v", spec)
	}
	if _, found := spec["redistributeTables"]; found {
		t.Fatalf("redistributeTables must be absent by default: %v", spec)
	}
}

func advertisedFilter(t *testing.T, spec map[string]any) []string {
	t.Helper()
	items, _ := spec["advertiseFilter"].([]any)
	filter := make([]string, len(items))
	for i, item := range items {
		filter[i] = item.(string)
	}
	return filter
}

func TestRenderUnderlayBGPConfAdvertisesNothingWithAnEmptyFilterAndNoElasticIP(t *testing.T) {
	filter := advertisedFilter(t, bgpConfSpecOf(t, nil))
	if len(filter) == 0 {
		t.Fatal("an empty filter makes Fabric advertise every route")
	}
	for _, route := range sampleRoutes {
		if filterMatches(t, filter, netip.MustParsePrefix(route)) {
			t.Fatalf("%s must not match %v", route, filter)
		}
	}
}

func TestRenderUnderlayBGPConfKeepsTheElasticIPRoutesWithAnEmptyFilter(t *testing.T) {
	elasticIPRoutes := []string{"91.246.31.0/24 ge 32 le 32"}
	fabricMerged := append(advertisedFilter(t, bgpConfSpecOf(t, nil)), elasticIPRoutes...)
	for _, route := range sampleRoutes {
		prefix := netip.MustParsePrefix(route)
		if filterMatches(t, fabricMerged, prefix) != filterMatches(t, elasticIPRoutes, prefix) {
			t.Fatalf("%s: the merged filter %v differs from the elastic IP routes", route, fabricMerged)
		}
	}
}

func TestRenderUnderlayBGPConfDeniesTheLoadBalancerPlaneWithACustomFilter(t *testing.T) {
	filter := advertisedFilter(t, bgpConfSpecOf(t, map[string]string{"network.bgp.advertise-filter": "100.64.0.0/10 ge 32 le 32,91.246.31.0/24 ge 32 le 32"}))
	for route, want := range map[string]bool{"100.69.0.5/32": false, "100.69.0.200/32": false, "100.69.1.5/32": true, "100.70.0.9/32": true, "91.246.31.20/32": true, "10.20.0.0/16": false} {
		if got := filterMatches(t, filter, netip.MustParsePrefix(route)); got != want {
			t.Fatalf("%s advertised=%v want %v in %v", route, got, want, filter)
		}
	}
}

func TestRenderUnderlayBGPConfDeniesTheConfiguredLoadBalancerPlane(t *testing.T) {
	filter := advertisedFilter(t, bgpConfSpecOf(t, map[string]string{"network.load-balancer.cidr": "100.70.0.0/16", "network.load-balancer.gateway": "100.70.0.1", "network.bgp.advertise-filter": "100.64.0.0/10 ge 32 le 32"}))
	for route, want := range map[string]bool{"100.70.3.5/32": false, "100.69.0.5/32": true} {
		if got := filterMatches(t, filter, netip.MustParsePrefix(route)); got != want {
			t.Fatalf("%s advertised=%v want %v in %v", route, got, want, filter)
		}
	}
}

func TestRenderUnderlayBGPConfFollowsEachSessionSetting(t *testing.T) {
	cases := map[string]struct {
		key, value string
		check      func(map[string]any) bool
	}{
		"bfd off": {"network.bgp.bfd", "false", func(s map[string]any) bool {
			return reflect.DeepEqual(peerBFD(s), []any{nil, nil}) && s["holdTime"] == "9s"
		}},
		"hold time":      {"network.bgp.hold-time", "30s", func(s map[string]any) bool { return s["holdTime"] == "30s" && s["keepaliveTime"] == "3s" }},
		"keepalive time": {"network.bgp.keepalive-time", "10s", func(s map[string]any) bool { return s["keepaliveTime"] == "10s" && s["holdTime"] == "9s" }},
		"graceful restart off": {"network.bgp.graceful-restart", "false", func(s map[string]any) bool {
			_, found := s["gracefulRestart"]
			return !found && s["holdTime"] == "9s"
		}},
		"advertise filter": {"network.bgp.advertise-filter", "91.246.31.0/24 ge 32 le 32", func(s map[string]any) bool {
			return reflect.DeepEqual(s["advertiseFilter"], []any{"91.246.31.0/24 ge 32 le 32"})
		}},
		"redistribute tables": {"network.bgp.redistribute-tables", "198,200", func(s map[string]any) bool {
			return reflect.DeepEqual(s["redistributeTables"], []any{int64(198), int64(200)})
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spec := bgpConfSpecOf(t, map[string]string{tc.key: tc.value})
			if !tc.check(spec) {
				t.Fatalf("spec %v", spec)
			}
		})
	}
}

func TestRenderUnderlayBGPIncompleteRendersNoBgpConf(t *testing.T) {
	objects, warnings := RenderUnderlay(configOf(t, bgpValues(map[string]string{"network.bgp.local-asn": ""})))
	if byKindAndName(objects)["BgpConf/bedrock"] != nil || byKindAndName(objects)["Subnet/provider-transit"] == nil {
		t.Fatal("the Subnets stay and the BgpConf is skipped")
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "network.bgp.local-asn") {
		t.Fatalf("warnings %v", warnings)
	}
}

func TestRenderUnderlayBGPUnknownTransit(t *testing.T) {
	objects, warnings := RenderUnderlay(configOf(t, bgpValues(map[string]string{"network.bgp.transit-network": "ghost"})))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "ghost") {
		t.Fatalf("warnings %v", warnings)
	}
	if byKindAndName(objects)["BgpConf/bedrock"] != nil {
		t.Fatal("no BgpConf without a transit network")
	}
}

// F-1bond: one bond carries the management VLAN and the provider VLANs. The
// management VLAN interface bond0.10 must stay a kernel device with its
// address: the kernel delivers VLAN 10 to it before the OVS bridge of bond0.
// Fabric moved the address of an interface in spec.vlanInterfaces to an OVS
// internal port that never got a frame, and the host lost its management
// network (simnet O-S1-01). So the ProviderNetwork names no VLAN interface.
func TestRenderUnderlayLeavesTheHostVlanInterfacesToTheKernel(t *testing.T) {
	networks := `[{"name":"public","interface":"bond0","vlan":100,"cidr":"192.0.2.0/24","gateway":"192.0.2.1","vlanInterfaces":["bond0.10"]},` +
		`{"name":"services","interface":"bond0","vlan":200,"cidr":"203.0.112.0/22","gateway":"203.0.112.1","role":"services","vlanInterfaces":["bond0.20","bond0.10"]},` +
		`{"name":"other","interface":"bond1","vlan":300,"cidr":"198.51.100.0/24","gateway":"198.51.100.1"}]`
	cfg := configOf(t, map[string]string{"network.provider-networks": networks})
	objects, warnings := RenderUnderlay(cfg)
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	got := byKindAndName(objects)
	for _, name := range []string{"ProviderNetwork/public", "ProviderNetwork/other"} {
		pn := got[name]
		if pn == nil {
			t.Fatalf("no %s: %v", name, got)
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(pn.Object, "spec", "vlanInterfaces"); found {
			t.Fatalf("%s sets spec.vlanInterfaces: %v", name, pn.Object["spec"])
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(pn.Object, "spec", "preserveVlanInterfaces"); found {
			t.Fatalf("%s sets spec.preserveVlanInterfaces: %v", name, pn.Object["spec"])
		}
	}
	if iface, _, _ := unstructured.NestedString(got["ProviderNetwork/public"].Object, "spec", "defaultInterface"); iface != "bond0" {
		t.Fatalf("defaultInterface %q", iface)
	}
}

// P6: the BFD timers of the peers were always the FRR defaults (3 x 300 ms).
// The Settings render to spec.bfd of the BgpConf, the field of the Fabric
// agent (detectMultiplier, receiveIntervalMs, transmitIntervalMs).
func TestRenderUnderlayBGPConfCarriesTheBFDTimers(t *testing.T) {
	spec := bgpConfSpecOf(t, nil)
	if _, found := spec["bfd"]; found {
		t.Fatalf("no timer Setting must leave spec.bfd out (FRR defaults): %v", spec)
	}
	spec = bgpConfSpecOf(t, map[string]string{"network.bgp.bfd-detect-multiplier": "4", "network.bgp.bfd-receive-interval-ms": "150", "network.bgp.bfd-transmit-interval-ms": "200"})
	want := map[string]any{"detectMultiplier": int64(4), "receiveIntervalMs": int64(150), "transmitIntervalMs": int64(200)}
	if !reflect.DeepEqual(spec["bfd"], want) {
		t.Fatalf("spec.bfd %v, want %v", spec["bfd"], want)
	}
	spec = bgpConfSpecOf(t, map[string]string{"network.bgp.bfd-receive-interval-ms": "100"})
	if !reflect.DeepEqual(spec["bfd"], map[string]any{"receiveIntervalMs": int64(100)}) {
		t.Fatalf("a timer left empty keeps the FRR default: %v", spec["bfd"])
	}
	spec = bgpConfSpecOf(t, map[string]string{"network.bgp.bfd": "false", "network.bgp.bfd-detect-multiplier": "4"})
	if _, found := spec["bfd"]; found {
		t.Fatalf("timers without BFD on the peers: %v", spec)
	}
}

// P5: a router id in the BgpConf was the id of every gateway node. Even a
// value left in the Setting store from before is not rendered.
func TestRenderUnderlayBGPConfHasNoClusterWideRouterID(t *testing.T) {
	cfg := configOf(t, bgpValues(map[string]string{"network.bgp.router-id": "10.0.0.9"}))
	objects, _ := RenderUnderlay(cfg)
	if spec, _, _ := unstructured.NestedMap(byKindAndName(objects)["BgpConf/bedrock"].Object, "spec"); spec["routerId"] != nil {
		t.Fatalf("spec.routerId %v", spec["routerId"])
	}
}
