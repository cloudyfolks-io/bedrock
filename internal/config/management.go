package config

import (
	"fmt"
	"slices"
	"strings"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// VlanInterfacesOf returns the sorted host VLAN interfaces that the provider
// networks on iface declare (the one-bond layout). They stay kernel VLAN
// devices with their addresses: the kernel delivers their VLAN before the
// OVS bridge of iface, so they keep working while iface is a bridge port.
func VlanInterfacesOf(iface string, pns []platformv1.ProviderNetworkSpec) []string {
	var out []string
	for _, pn := range pns {
		if pn.Interface == iface {
			out = append(out, pn.VlanInterfaces...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ManagementProviderConflict refuses a management interface that Fabric
// would take into the OVS bridge of a provider network: the provider
// interface itself, a VLAN interface or member of it, or its own VLAN parent
// or bond. Each ovs-ovn restart (every Fabric upgrade) would then cut the
// management network, etcd and Ceph of the host. The one exception is the
// one-bond layout: the management interface is a VLAN interface <p>.<id> of
// the provider interface p and is named in vlanInterfaces of p. It stays a
// kernel VLAN device with the management address, and the kernel takes its
// VLAN before OVS, so neither the bridge nor an ovs-ovn restart touches it.
//
// lowers maps an interface to the devices under it (the parent of a VLAN
// interface, the members of a bond), from /sys/class/net/<name>/lower_*;
// it may be nil. The parent of a name with a dot always counts.
func ManagementProviderConflict(management string, pns []platformv1.ProviderNetworkSpec, lowers map[string][]string) error {
	if management == "" {
		return nil
	}
	below := func(name string) []string {
		seen := map[string]bool{}
		var walk func(string)
		walk = func(n string) {
			next := slices.Clone(lowers[n])
			if parent, _, isVlan := strings.Cut(n, "."); isVlan {
				next = append(next, parent)
			}
			for _, lower := range next {
				if !seen[lower] {
					seen[lower] = true
					walk(lower)
				}
			}
		}
		walk(name)
		return slices.Sorted(func(yield func(string) bool) {
			for n := range seen {
				if !yield(n) {
					return
				}
			}
		})
	}
	const fix = "use a separate interface or bond for the provider networks (two bonds), or the one-bond layout: the management network on a VLAN interface <bond>.<id> of the provider bond, named in vlanInterfaces of its provider networks; see docs/network-reference.md"
	checked := map[string]bool{}
	for _, pn := range pns {
		p := pn.Interface
		if checked[p] {
			continue
		}
		checked[p] = true
		switch {
		case management == p:
			return fmt.Errorf("spec.network.managementInterface %s is the interface of provider network %s: Fabric puts it into an OVS bridge on the gateway hosts, and every ovs-ovn restart (each upgrade) cuts the management network, etcd and Ceph of the host; %s", management, pn.Name, fix)
		case slices.Contains(below(management), p):
			if strings.HasPrefix(management, p+".") && slices.Contains(VlanInterfacesOf(p, pns), management) {
				continue
			}
			if strings.HasPrefix(management, p+".") {
				return fmt.Errorf("spec.network.managementInterface %s is a VLAN interface of %s, the interface of provider network %s, and is not in its vlanInterfaces: Fabric takes %s into an OVS bridge and the management network stops; add %s to vlanInterfaces of the provider networks on %s (one-bond layout), or use a separate interface or bond for the provider networks (two bonds); see docs/network-reference.md", management, p, pn.Name, p, management, p)
			}
			return fmt.Errorf("spec.network.managementInterface %s sits on %s, the interface of provider network %s: Fabric takes %s into an OVS bridge on the gateway hosts, and every ovs-ovn restart cuts the management network, etcd and Ceph of the host; %s", management, p, pn.Name, p, fix)
		case slices.Contains(below(p), management):
			return fmt.Errorf("spec.network.managementInterface %s is under %s (its VLAN parent or a bond member), the interface of provider network %s: Fabric takes %s into an OVS bridge on the gateway hosts, and every ovs-ovn restart cuts the management network, etcd and Ceph of the host; %s", management, p, pn.Name, p, fix)
		}
	}
	return nil
}
