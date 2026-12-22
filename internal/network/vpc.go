package network

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const (
	firstVrfID  = 1000
	lastVrfID   = 65535
	defaultCIDR = "0.0.0.0/0"

	egressNone      = "None"
	egressShared    = "Shared"
	egressDedicated = "Dedicated"
	egressPrivate   = "Private"
)

type VpcInput struct {
	Network networkv1.Network
	Config  Config
	VrfID   uint32

	Attached      []string
	AttachedRoute string
	Peers         []PeerLink
	Gateway       bool
	EgressReady   bool
	FIPSources    []string
	LBSources     []LBSource
}

type LBSource struct {
	Protocol  string
	Addresses []string
	Port      int32
}

type External struct {
	Requested bool
	Reason    string
	Message   string
}

func PlanVpc(in VpcInput) (fabric.VpcSpec, External) {
	spec, external := planExternal(in)
	return withRouting(spec, in), external
}

func withRouting(spec fabric.VpcSpec, in VpcInput) fabric.VpcSpec {
	spec.Peerings = vpcPeerings(in.Peers)
	spec.StaticRoutes = vpcStaticRoutes(in)
	if EgressMode(in) == egressShared {
		spec.PolicyRoutes = sharedEgressPolicies(in)
	}
	return spec
}

func EgressMode(in VpcInput) string {
	mode := configuredEgressMode(in)
	if mode == egressShared && (!in.EgressReady || sharedEgressAddress(in) == "") {
		return egressNone
	}
	return mode
}

func configuredEgressMode(in VpcInput) string {
	switch {
	case !in.Network.Spec.EnableExternal:
		return egressNone
	case in.Gateway:
		return egressDedicated
	case in.Network.Spec.InternetAccess == egressPrivate:
		return egressPrivate
	case !in.Config.Egress.Enabled() || len(MissingEgressSettings(in.Config)) != 0 || len(MissingBGPSettings(in.Config)) != 0:
		return egressNone
	case len(sharedEgressRanges(in.Network.Spec)) == 0:
		return egressNone
	default:
		return egressShared
	}
}

func sharedEgressRanges(spec networkv1.NetworkSpec) []string {
	var ranges []string
	for _, cidr := range spec.Ranges() {
		if prefix, err := netip.ParsePrefix(cidr); err == nil && insideAny(prefix, servicesSnatCIDRs) {
			ranges = append(ranges, cidr)
		}
	}
	return ranges
}

func sharedEgressAddress(in VpcInput) string {
	identity, err := netip.ParseAddr(in.Network.Status.ServicesIdentity)
	if err != nil {
		return ""
	}
	address, ok := EgressAddressFor(identity, in.Config)
	if !ok {
		return ""
	}
	return address.String()
}

func transitRouterPort(network, transit string) string {
	return VpcName(network) + "-" + ExternalSubnetName(transit)
}

func sourceMatch(addresses []string) string {
	sorted := slices.Sorted(slices.Values(addresses))
	return "ip4.src == {" + strings.Join(slices.Compact(sorted), ", ") + "}"
}

func sharedEgressPolicies(in VpcInput) []fabric.PolicyRoute {
	var routes []fabric.PolicyRoute
	if len(in.FIPSources) != 0 {
		routes = append(routes, fabric.PolicyRoute{Priority: 30000, Action: "allow", Match: sourceMatch(in.FIPSources)})
	}
	var matches []string
	for _, source := range in.LBSources {
		if len(source.Addresses) != 0 {
			matches = append(matches, fmt.Sprintf("%s && %s.src == %d", sourceMatch(source.Addresses), strings.ToLower(source.Protocol), source.Port))
		}
	}
	slices.Sort(matches)
	for _, match := range slices.Compact(matches) {
		routes = append(routes, fabric.PolicyRoute{Priority: 29000, Action: "allow", Match: match})
	}
	port := transitRouterPort(in.Network.Name, in.Config.BGP.Transit)
	match := fmt.Sprintf(`outport == %q && %s && ip4.dst != {10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10}`, port, sourceMatch(sharedEgressRanges(in.Network.Spec)))
	return append(routes, fabric.PolicyRoute{Priority: 20000, Action: "reroute", Match: match, NextHopIP: in.Config.Egress.RouterAddress.String()})
}

func vpcPeerings(links []PeerLink) []fabric.Peering {
	peerings := make([]fabric.Peering, len(links))
	for i, link := range links {
		peerings[i] = fabric.Peering{RemoteVpc: link.RemoteVpc, LocalConnectIP: link.LocalIP}
	}
	return peerings
}

func vpcStaticRoutes(in VpcInput) []fabric.StaticRoute {
	var routes []fabric.StaticRoute
	add := func(route fabric.StaticRoute) {
		if !slices.ContainsFunc(routes, func(r fabric.StaticRoute) bool { return r.CIDR == route.CIDR }) {
			routes = append(routes, route)
		}
	}
	for _, route := range in.Network.Spec.StaticRoutes {
		add(fabric.StaticRoute{CIDR: route.CIDR, NextHop: route.NextHop})
	}
	for _, link := range in.Peers {
		for _, cidr := range link.RemoteRanges {
			add(fabric.StaticRoute{CIDR: cidr, NextHop: link.RemoteIP})
		}
	}
	return routes
}

func planExternal(in VpcInput) (fabric.VpcSpec, External) {
	if !in.Network.Spec.EnableExternal {
		return fabric.VpcSpec{}, External{}
	}
	if len(in.Config.ProviderNetworks) == 0 {
		return fabric.VpcSpec{}, External{Requested: true, Reason: ReasonNoProviderNetwork, Message: "enableExternal needs a provider network; set network.provider-networks"}
	}
	if in.Config.EIPMode == EIPModeBGP {
		return planBGP(in)
	}
	return planL2(in)
}

func planL2(in VpcInput) (fabric.VpcSpec, External) {
	kept := keptPools(in.Config, in.Attached)
	tenants := unattachedTenantPools(in.Config, kept)
	pools := slices.Concat(kept, tenants)
	if len(pools) == 0 {
		return fabric.VpcSpec{}, External{Requested: true, Reason: ReasonNoProviderNetwork, Message: "enableExternal in l2 mode needs a provider network with the role tenant; set network.provider-networks"}
	}
	nextHop := pools[0].Gateway
	if len(kept) > 0 {
		nextHop = cmp.Or(in.AttachedRoute, nextHop)
	}
	return fabric.VpcSpec{
		EnableExternal:       true,
		ExtraExternalSubnets: composeExternalSubnets(in.Config, kept, tenants),
		DefaultRoute:         &fabric.StaticRoute{CIDR: defaultCIDR, NextHop: nextHop},
	}, connected(in)
}

func connected(in VpcInput) External {
	cfg := in.Config
	if missing := MissingServicesSettings(cfg); len(missing) > 0 {
		return External{Requested: true, Reason: ReasonServicesNotConfigured, Message: "the services plane needs these settings: " + strings.Join(missing, ", ")}
	}
	if cfg.Services.ProviderNetwork == "" && in.Network.Status.ServicesIdentity != "" {
		return External{Requested: true, Reason: ReasonServicesNotConfigured, Message: "network.services.provider-network is empty, and this Network has a services identity; set the Setting to keep the services plane"}
	}
	return External{Requested: true, Reason: ReasonConnected}
}

func composeExternalSubnets(cfg Config, kept, planned []platformv1.ProviderNetworkSpec) []string {
	var subnets []string
	add := func(subnet string) {
		if !slices.Contains(subnets, subnet) {
			subnets = append(subnets, subnet)
		}
	}
	for _, pn := range slices.Concat(kept, planned) {
		add(ExternalSubnetName(pn.Name))
	}
	if services, ok := ServicesSubnet(cfg); ok {
		add(services)
	}
	return subnets
}

func keptPools(cfg Config, attached []string) []platformv1.ProviderNetworkSpec {
	var kept []platformv1.ProviderNetworkSpec
	for _, subnet := range attached {
		if i := slices.IndexFunc(cfg.ProviderNetworks, func(pn platformv1.ProviderNetworkSpec) bool { return ExternalSubnetName(pn.Name) == subnet }); i >= 0 {
			kept = append(kept, cfg.ProviderNetworks[i])
		}
	}
	return kept
}

func unattachedTenantPools(cfg Config, kept []platformv1.ProviderNetworkSpec) []platformv1.ProviderNetworkSpec {
	tenants := slices.DeleteFunc(slices.Clone(cfg.ProviderNetworks), func(pn platformv1.ProviderNetworkSpec) bool {
		return !IsTenantPool(pn) || slices.ContainsFunc(kept, func(k platformv1.ProviderNetworkSpec) bool { return k.Name == pn.Name })
	})
	slices.SortFunc(tenants, func(a, b platformv1.ProviderNetworkSpec) int { return strings.Compare(a.Name, b.Name) })
	return tenants
}

func planBGP(in VpcInput) (fabric.VpcSpec, External) {
	if missing := MissingBGPSettings(in.Config); len(missing) > 0 {
		return fabric.VpcSpec{}, External{Requested: true, Reason: ReasonBGPNotConfigured, Message: "BGP mode needs these settings: " + strings.Join(missing, ", ")}
	}
	transit, _ := ProviderOf(in.Config, in.Config.BGP.Transit)
	subnet := ExternalSubnetName(transit.Name)
	return fabric.VpcSpec{
		EnableExternal:       true,
		EnableBfd:            true,
		ExtraExternalSubnets: composeExternalSubnets(in.Config, keptPools(in.Config, in.Attached), []platformv1.ProviderNetworkSpec{transit}),
		DefaultRoute:         &fabric.StaticRoute{CIDR: defaultCIDR, NextHop: transit.Gateway},
		Dynamic:              &fabric.DynamicRouting{VrfID: in.VrfID, ExternalSubnet: subnet, Redistribute: []string{"nat", "lb"}, LocalOnly: true},
	}, connected(in)
}

func NextVrfID(used []uint32) (uint32, error) {
	for id := uint32(firstVrfID); id <= lastVrfID; id++ {
		if !slices.Contains(used, id) {
			return id, nil
		}
	}
	return 0, fmt.Errorf("all VRF ids from %d to %d are in use", firstVrfID, lastVrfID)
}
