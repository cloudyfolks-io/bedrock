package network

import (
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

type SubnetInput struct {
	Subnet            networkv1.Subnet
	Network           networkv1.Network
	Tenant            string
	Project           string
	DefaultMTU        int
	DefaultDNSServers []string
}

func DHCPv4Options(mtu int, dnsServers []string) string {
	var options []string
	if mtu > 0 {
		options = append(options, "mtu="+strconv.Itoa(mtu))
	}
	if len(dnsServers) > 0 {
		options = append(options, "dns_server="+strings.Join(dnsServers, ";"))
	}
	return strings.Join(options, ",")
}

func gatewayOf(subnet networkv1.Subnet) string {
	if subnet.Spec.Gateway != "" {
		// Fabric compares the gateway with excludeIPs as text, so write its canonical form.
		if addr, err := netip.ParseAddr(subnet.Spec.Gateway); err == nil {
			return addr.String()
		}
		return subnet.Spec.Gateway
	}
	gateway, _ := DefaultGateway(subnet.Spec.CIDR)
	return gateway
}

// fabricExcludeIPs writes excludeIPs in the form Fabric stores, so Fabric does not rewrite them on every apply.
// Like formatExcludeIPRanges of Fabric v1.2.7, it merges overlapping entries but keeps adjacent ones apart.
func fabricExcludeIPs(subnet networkv1.Subnet) []string {
	if len(subnet.Spec.ExcludeIPs) == 0 {
		return nil
	}
	ranges := make([][2]netip.Addr, 0, len(subnet.Spec.ExcludeIPs))
	for _, entry := range subnet.Spec.ExcludeIPs {
		first, last, _ := settings.ParseAddressRange(entry)
		ranges = append(ranges, [2]netip.Addr{first, last})
	}
	slices.SortFunc(ranges, func(a, b [2]netip.Addr) int { return a[0].Compare(b[0]) })
	merged := ranges[:1]
	for _, r := range ranges[1:] {
		if top := &merged[len(merged)-1]; !top[1].Less(r[0]) {
			if top[1].Less(r[1]) {
				top[1] = r[1]
			}
			continue
		}
		merged = append(merged, r)
	}
	out := make([]string, 0, len(merged)+1)
	for _, r := range merged {
		if r[0] == r[1] {
			out = append(out, r[0].String())
		} else {
			out = append(out, r[0].String()+".."+r[1].String())
		}
	}
	gateway := gatewayOf(subnet)
	if addr, err := netip.ParseAddr(gateway); err == nil && !excluded(subnet.Spec.ExcludeIPs, addr) {
		out = append(out, gateway)
	}
	sort.Strings(out)
	return out
}

func mtuOf(subnet networkv1.Subnet, fallback int) int {
	if subnet.Spec.MTU != nil {
		return int(*subnet.Spec.MTU)
	}
	return fallback
}

func dnsServersOf(subnet networkv1.Subnet, fallback []string) []string {
	if len(subnet.Spec.DNSServers) > 0 {
		return subnet.Spec.DNSServers
	}
	return fallback
}

func DesiredFabricSubnet(in SubnetInput) *unstructured.Unstructured {
	subnet := in.Subnet
	mtu := mtuOf(subnet, in.DefaultMTU)
	options := ""
	if subnet.Spec.DHCP {
		options = DHCPv4Options(mtu, dnsServersOf(subnet, in.DefaultDNSServers))
	}
	return fabric.Subnet(
		fabric.Meta{
			Name:        FabricName(subnet.Namespace, subnet.Name),
			Labels:      ObjectLabels("Subnet", subnet.Name, in.Tenant, in.Project),
			Annotations: OwnerAnnotations(&subnet),
		},
		fabric.SubnetSpec{
			Vpc:         VpcName(in.Network.Name),
			CIDR:        subnet.Spec.CIDR,
			Gateway:     gatewayOf(subnet),
			Provider:    SubnetProvider(subnet.Namespace, subnet.Name),
			ExcludeIPs:  fabricExcludeIPs(subnet),
			DHCP:        subnet.Spec.DHCP,
			DHCPOptions: options,
			MTU:         mtu,
		},
	)
}

func DesiredAttachment(in SubnetInput) *unstructured.Unstructured {
	subnet := in.Subnet
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"config": AttachmentConfig(subnet.Namespace, subnet.Name)}}}
	u.SetAPIVersion("k8s.cni.cncf.io/v1")
	u.SetKind("NetworkAttachmentDefinition")
	u.SetNamespace(subnet.Namespace)
	u.SetName(subnet.Name)
	u.SetLabels(ObjectLabels("Subnet", subnet.Name, in.Tenant, in.Project))
	u.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion:         networkv1.GroupVersion.String(),
		Kind:               "Subnet",
		Name:               subnet.Name,
		UID:                subnet.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}})
	return u
}
