package network

import (
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const bgpConfName = "bedrock"

func underlayMeta(kind, name string) fabric.Meta {
	labels := ObjectLabels(kind, name, "", "")
	labels[LabelComponent] = ComponentUnderlay
	return fabric.Meta{Name: name, Labels: labels}
}

func gatewayNodes() map[string]string {
	return map[string]string{fabric.LabelExternalGateway: "true"}
}

type vlanKey struct {
	iface string
	id    int32
}

func interfaceOf(pn *unstructured.Unstructured) string {
	return nestedStringOf(pn, "spec", "defaultInterface")
}

func nestedStringOf(u *unstructured.Unstructured, path ...string) string {
	value, _, _ := unstructured.NestedString(u.Object, path...)
	return value
}

func providerReady(pn *unstructured.Unstructured) bool {
	nodes, _, _ := unstructured.NestedStringSlice(pn.Object, "status", "readyNodes")
	return len(nodes) > 0
}

func lowestName(pns []platformv1.ProviderNetworkSpec, keep func(platformv1.ProviderNetworkSpec) bool) string {
	names := []string{}
	for _, pn := range pns {
		if keep(pn) {
			names = append(names, pn.Name)
		}
	}
	return slices.Min(names)
}

func explicitCarrier(iface string, pns []platformv1.ProviderNetworkSpec) string {
	for _, pn := range pns {
		if pn.Interface == iface && pn.ProviderName != "" {
			return pn.ProviderName
		}
	}
	return ""
}

func carrierFor(iface string, pns []platformv1.ProviderNetworkSpec, existing []*unstructured.Unstructured) string {
	owners := slices.DeleteFunc(slices.Clone(existing), func(o *unstructured.Unstructured) bool {
		return o.GetKind() != "ProviderNetwork" || interfaceOf(o) != iface
	})
	if len(owners) == 0 {
		if named := explicitCarrier(iface, pns); named != "" {
			return named
		}
		return lowestName(pns, func(pn platformv1.ProviderNetworkSpec) bool { return pn.Interface == iface })
	}
	slices.SortFunc(owners, func(x, y *unstructured.Unstructured) int {
		if providerReady(x) != providerReady(y) {
			if providerReady(x) {
				return -1
			}
			return 1
		}
		return strings.Compare(x.GetName(), y.GetName())
	})
	return owners[0].GetName()
}

type vlanChoice struct {
	name     string
	provider string
}

func vlanFor(pn platformv1.ProviderNetworkSpec, carrier string, pns []platformv1.ProviderNetworkSpec, existing []*unstructured.Unstructured) vlanChoice {
	onInterface := map[string]bool{}
	for _, o := range existing {
		if o.GetKind() == "ProviderNetwork" && interfaceOf(o) == pn.Interface {
			onInterface[o.GetName()] = true
		}
	}
	matches := slices.DeleteFunc(slices.Clone(existing), func(o *unstructured.Unstructured) bool {
		id, _, _ := unstructured.NestedInt64(o.Object, "spec", "id")
		return o.GetKind() != "Vlan" || id != int64(pn.Vlan) || !onInterface[nestedStringOf(o, "spec", "provider")]
	})
	if len(matches) == 0 {
		name := lowestName(pns, func(other platformv1.ProviderNetworkSpec) bool {
			return other.Interface == pn.Interface && other.Vlan == pn.Vlan
		})
		return vlanChoice{name: name, provider: carrier}
	}
	slices.SortFunc(matches, func(x, y *unstructured.Unstructured) int {
		xc, yc := nestedStringOf(x, "spec", "provider") == carrier, nestedStringOf(y, "spec", "provider") == carrier
		if xc != yc {
			if xc {
				return -1
			}
			return 1
		}
		return strings.Compare(x.GetName(), y.GetName())
	})
	return vlanChoice{name: matches[0].GetName(), provider: nestedStringOf(matches[0], "spec", "provider")}
}

func providerObjects(cfg Config, pns []platformv1.ProviderNetworkSpec, existing []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	var objects []*unstructured.Unstructured
	carriers := map[string]string{}
	emitted := map[string]bool{}
	vlans := map[vlanKey]vlanChoice{}
	emitProvider := func(name, iface string) {
		if !emitted[name] {
			emitted[name] = true
			objects = append(objects, fabric.ProviderNetwork(underlayMeta("ProviderNetwork", name), iface, gatewayNodes()))
		}
	}
	for _, pn := range pns {
		carrier, known := carriers[pn.Interface]
		if !known {
			carrier = carrierFor(pn.Interface, pns, existing)
			carriers[pn.Interface] = carrier
			emitProvider(carrier, pn.Interface)
		}
		key := vlanKey{pn.Interface, pn.Vlan}
		vlan, known := vlans[key]
		if !known {
			vlan = vlanFor(pn, carrier, pns, existing)
			vlans[key] = vlan
			emitProvider(vlan.provider, pn.Interface)
			objects = append(objects, fabric.Vlan(underlayMeta("Vlan", vlan.name), int(pn.Vlan), vlan.provider))
		}
		subnet, err := externalVlanSubnet(cfg, pn, vlan.name)
		if err != nil {
			return nil, err
		}
		objects = append(objects, subnet)
	}
	return objects, nil
}

func poolMeta(pn platformv1.ProviderNetworkSpec) fabric.Meta {
	meta := underlayMeta("Subnet", ExternalSubnetName(pn.Name))
	meta.Labels[LabelUsability] = Usability(pn.Role)
	return meta
}

func externalVlanSubnet(cfg Config, pn platformv1.ProviderNetworkSpec, vlan string) (*unstructured.Unstructured, error) {
	acls, err := servicesACLs(cfg, pn)
	if err != nil {
		return nil, err
	}
	return fabric.Subnet(poolMeta(pn), fabric.SubnetSpec{CIDR: pn.CIDR, Gateway: pn.Gateway, Vlan: vlan, ExcludeIPs: pn.ExcludeIPs, ACLs: acls}), nil
}

func externalOverlaySubnet(pn platformv1.ProviderNetworkSpec) *unstructured.Unstructured {
	return fabric.Subnet(poolMeta(pn), fabric.SubnetSpec{CIDR: pn.CIDR, Gateway: pn.Gateway, ExcludeIPs: pn.ExcludeIPs})
}

func bgpConf(cfg Config) *unstructured.Unstructured {
	peers := make([]fabric.BgpPeer, len(cfg.BGP.Peers))
	for i, p := range cfg.BGP.Peers {
		peers[i] = fabric.BgpPeer{Address: p.Address, ASN: p.ASN, BFD: cfg.BGP.BFD}
	}
	return fabric.BgpConf(underlayMeta("BgpConf", bgpConfName), fabric.BgpConfSpec{
		LocalASN: cfg.BGP.LocalASN, Peers: peers, NodeSelector: gatewayNodes(),
		HoldTime: cfg.BGP.HoldTime, KeepaliveTime: cfg.BGP.KeepaliveTime, GracefulRestart: cfg.BGP.GracefulRestart,
		AdvertiseFilter: FilterWithout(cfg.BGP.AdvertiseFilter, cfg.LoadBalancer.CIDR), RedistributeTables: cfg.BGP.RedistributeTables,
		BFD: bfdTimers(cfg.BGP), Password: string(cfg.BGP.Password),
	})
}

// bfdTimers are rendered only when the peers have BFD.
func bfdTimers(bgp BGP) fabric.BFDTimers {
	if !bgp.BFD {
		return fabric.BFDTimers{}
	}
	return bgp.BFDTimers
}

func RenderUnderlay(cfg Config) ([]*unstructured.Unstructured, []string) {
	objects, warnings, err := RenderUnderlayOver(cfg, nil)
	if err != nil {
		return nil, []string{err.Error()}
	}
	return objects, warnings
}

func RenderUnderlayOver(cfg Config, existing []*unstructured.Unstructured) ([]*unstructured.Unstructured, []string, error) {
	if cfg.EIPMode != EIPModeBGP {
		objects, err := providerObjects(cfg, cfg.ProviderNetworks, existing)
		return objects, nil, err
	}
	return renderBGP(cfg, existing)
}

func renderBGP(cfg Config, existing []*unstructured.Unstructured) ([]*unstructured.Unstructured, []string, error) {
	var underlay []platformv1.ProviderNetworkSpec
	var overlay []*unstructured.Unstructured
	for _, pn := range cfg.ProviderNetworks {
		switch {
		case pn.Name == cfg.BGP.Transit:
			pn.Role = platformv1.ProviderRoleTransit
			underlay = append(underlay, pn)
		case isServicesPool(pn):
			underlay = append(underlay, pn)
		default:
			overlay = append(overlay, externalOverlaySubnet(pn))
		}
	}
	rendered, err := providerObjects(cfg, underlay, existing)
	if err != nil {
		return nil, nil, err
	}
	objects := append(rendered, overlay...)
	if missing := MissingBGPSettings(cfg); len(missing) > 0 {
		return objects, []string{fmt.Sprintf("BGP mode needs these settings before the BgpConf is rendered: %s", strings.Join(missing, ", "))}, nil
	}
	if cfg.BGP.PasswordProblem != "" {
		return objects, []string{cfg.BGP.PasswordProblem + "; the BgpConf stays as it is"}, nil
	}
	return append(objects, bgpConf(cfg)), transitGatewayWarnings(cfg), nil
}

// transitGatewayWarnings warns when the gateway of the transit network is
// the address of one BGP peer. The VPCs learn no route from the peers: their
// default route goes to that gateway, so the loss of that one ToR cuts the
// traffic of every elastic IP until it returns, while BGP and BFD move the
// inbound routes to the other ToR.
func transitGatewayWarnings(cfg Config) []string {
	transit, ok := ProviderOf(cfg, cfg.BGP.Transit)
	if !ok || len(cfg.BGP.Peers) < 2 {
		return nil
	}
	for _, peer := range cfg.BGP.Peers {
		if peer.Address == transit.Gateway {
			return []string{fmt.Sprintf("the gateway %s of the transit network %s is the BGP peer %s: the default route of every VPC goes through that one switch and its loss cuts the elastic IPs; set the gateway to the redundant gateway (VRRP or anycast) of the switch pair", transit.Gateway, transit.Name, peer.Address)}
		}
	}
	return nil
}
