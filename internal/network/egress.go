package network

import (
	"net/netip"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const (
	EgressVpcName             = "bedrock-egress"
	EgressManagedSubnetName   = "bedrock-egress-managed"
	EgressAttachmentNamespace = "kube-system"
	EgressAttachmentName      = "egress-managed"
)

func EgressObjects(cfg Config) []*unstructured.Unstructured {
	objects, _ := egressObjects(cfg, DefaultClusterRanges())
	return objects
}

func egressObjects(cfg Config, cluster ClusterRanges) ([]*unstructured.Unstructured, []string) {
	e := cfg.Egress
	if !e.Enabled() {
		return nil, nil
	}
	if missing := MissingEgressSettings(cfg); len(missing) > 0 {
		return nil, missing
	}
	transit, found := ProviderOf(cfg, cfg.BGP.Transit)
	if !found || transit.Name == e.ProviderNetwork || transit.Name == cfg.Services.ProviderNetwork {
		return nil, []string{keyBGPTransit + " must name a separate transit provider network"}
	}
	services := ExternalSubnetName(cfg.Services.ProviderNetwork)
	transitSubnet := ExternalSubnetName(transit.Name)
	provider := ExternalSubnetName(e.ProviderNetwork)
	objects := []*unstructured.Unstructured{
		fabric.OvnEipLRPAt(underlayMeta("OvnEip", ServicesPortName(EgressVpcName, services)), services, e.RouterAddress.String()),
		fabric.Vpc(underlayMeta("Vpc", EgressVpcName), fabric.VpcSpec{
			EnableExternal:       true,
			EnableBfd:            true,
			ExtraExternalSubnets: []string{services, transitSubnet},
			DefaultRoute:         &fabric.StaticRoute{CIDR: defaultCIDR, NextHop: transit.Gateway},
			Dynamic:              &fabric.DynamicRouting{VrfID: e.VrfID, ExternalSubnet: transitSubnet, Redistribute: []string{"nat"}, LocalOnly: true},
			PolicyRoutes:         egressPolicies(cfg),
		}),
	}
	eips := make(map[netip.Addr]string, len(e.Addresses))
	for i, addr := range e.Addresses {
		name := EgressVpcName + "-" + strconv.Itoa(i)
		eips[addr] = name
		objects = append(objects, fabric.OvnEip(underlayMeta("OvnEip", name), provider, addr.String()))
	}
	identityRange, _ := netip.ParsePrefix(cfg.Services.IdentityRange)
	for i, block := range EgressBlocks(identityRange, e.BlockPrefix, e.Addresses) {
		name := EgressVpcName + "-snat-" + strconv.Itoa(i)
		objects = append(objects, fabric.OvnSnatRule(underlayMeta("OvnSnatRule", name), eips[block.Address], EgressVpcName, block.CIDR.String()))
	}
	managedEip := eips[e.Addresses[0]]
	if e.ManagedAddress.IsValid() {
		managedEip = EgressManagedSubnetName
		objects = append(objects, fabric.OvnEip(underlayMeta("OvnEip", managedEip), provider, e.ManagedAddress.String()))
	}
	subnet := fabric.Subnet(underlayMeta("Subnet", EgressManagedSubnetName), fabric.SubnetSpec{
		Vpc:      EgressVpcName,
		CIDR:     e.ManagedCIDR.Masked().String(),
		Gateway:  firstHost(e.ManagedCIDR),
		Provider: SubnetProvider(EgressAttachmentNamespace, EgressAttachmentName),
		MTU:      cfg.MTU,
		ACLs:     workloadACLs(e.ManagedCIDR, PlatformRanges(cfg, cluster), cluster.Service),
	})
	snat := fabric.OvnSnatRuleForSubnet(underlayMeta("OvnSnatRule", EgressManagedSubnetName+"-snat"), managedEip, EgressManagedSubnetName)
	return append(objects, subnet, EgressAttachment(cfg), snat), nil
}

func egressPolicies(cfg Config) []fabric.PolicyRoute {
	if len(cfg.Egress.BlockedPorts) == 0 {
		return nil
	}
	ports := make([]string, len(cfg.Egress.BlockedPorts))
	for i, port := range cfg.Egress.BlockedPorts {
		ports[i] = strconv.Itoa(port)
	}
	sources := addressSet(cfg.Services.IdentityRange, cfg.Egress.ManagedCIDR.String())
	return []fabric.PolicyRoute{{Priority: 31000, Action: "drop", Match: "ip4.src == " + sources + " && tcp.dst == " + addressSet(ports...)}}
}
