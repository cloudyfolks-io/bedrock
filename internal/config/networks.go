package config

import (
	"cmp"
	"fmt"
	"net/netip"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// Networks are the pod, service and join networks of the cluster. They are
// chosen at install in spec.network.fabric of the init config and never
// change: k0s, Fabric, the operator and every join use the same values.
type Networks struct {
	Pod     string
	Service string
	Join    string
}

// NamedNetwork is one of the cluster networks with the name used in messages.
type NamedNetwork struct {
	Name  string
	Field string
	CIDR  string
}

// Prefix lengths a cluster network may have. The API server refuses a
// service network larger than /12, and the cluster DNS Service takes the
// tenth address of it. The pod network holds every pod of the cluster, and
// the join network one address per node.
const (
	minPodBits     = 8
	maxPodBits     = 22
	minServiceBits = 12
	maxServiceBits = 28
	minJoinBits    = 8
	maxJoinBits    = 24
)

var specialNetworks = []NamedNetwork{
	{Name: "this-host", CIDR: "0.0.0.0/8"},
	{Name: "loopback", CIDR: "127.0.0.0/8"},
	{Name: "link-local", CIDR: "169.254.0.0/16"},
	{Name: "multicast and reserved", CIDR: "224.0.0.0/3"},
}

// planeSettings are the platform ranges whose defaults apply on a new
// cluster. A cluster network must leave them free, or the first Network or
// the tenant management Subnets are refused later.
var planeSettings = []string{
	"network.load-balancer.cidr",
	"network.tenant-management.workload-cidr",
	"network.tenant-management.managed-cidr",
}

func DefaultNetworks() Networks {
	return Networks{Pod: DefaultPodCIDR, Service: DefaultServiceCIDR, Join: DefaultJoinCIDR}
}

// NetworksOf returns the networks of an init config. An empty field keeps
// the default.
func NetworksOf(cfg platformv1.ClusterConfig) Networks {
	fabric := cfg.Spec.Network.Fabric
	return Networks{
		Pod:     cmp.Or(fabric.PodCIDR, DefaultPodCIDR),
		Service: cmp.Or(fabric.ServiceCIDR, DefaultServiceCIDR),
		Join:    cmp.Or(fabric.JoinCIDR, DefaultJoinCIDR),
	}
}

// ClusterNetworksOf returns the networks recorded in the Cluster. A cluster
// installed before the networks were recorded has the defaults.
func ClusterNetworksOf(spec platformv1.ClusterSpec) Networks {
	return Networks{
		Pod:     cmp.Or(spec.PodCIDR, DefaultPodCIDR),
		Service: cmp.Or(spec.ServiceCIDR, DefaultServiceCIDR),
		Join:    cmp.Or(spec.JoinCIDR, DefaultJoinCIDR),
	}
}

// Named lists the networks in the order pod, service, join.
func (n Networks) Named() []NamedNetwork {
	return []NamedNetwork{
		{Name: "pod", Field: "spec.network.fabric.podCIDR", CIDR: n.Pod},
		{Name: "service", Field: "spec.network.fabric.serviceCIDR", CIDR: n.Service},
		{Name: "join", Field: "spec.network.fabric.joinCIDR", CIDR: n.Join},
	}
}

// List returns the pod, service and join networks.
func (n Networks) List() []string {
	return []string{n.Pod, n.Service, n.Join}
}

func (n Networks) String() string {
	return fmt.Sprintf("pod %s, service %s and join %s", n.Pod, n.Service, n.Join)
}

// PodGateway is the gateway of the default pod Subnet: the first host
// address of the pod network.
func (n Networks) PodGateway() string {
	prefix, err := netip.ParsePrefix(n.Pod)
	if err != nil {
		return ""
	}
	return prefix.Masked().Addr().Next().String()
}

// Validate checks each network on its own and refuses overlaps between them.
func (n Networks) Validate() error {
	limits := map[string][2]int{"pod": {minPodBits, maxPodBits}, "service": {minServiceBits, maxServiceBits}, "join": {minJoinBits, maxJoinBits}}
	named := n.Named()
	prefixes := make([]netip.Prefix, len(named))
	for i, network := range named {
		prefix, err := netip.ParsePrefix(network.CIDR)
		if err != nil {
			return fmt.Errorf("%s %q: %w", network.Field, network.CIDR, err)
		}
		if !prefix.Addr().Is4() {
			return fmt.Errorf("%s %s: must be an IPv4 network", network.Field, network.CIDR)
		}
		if prefix.Masked() != prefix {
			return fmt.Errorf("%s %s: host bits are set, use %s", network.Field, network.CIDR, prefix.Masked())
		}
		limit := limits[network.Name]
		if prefix.Bits() < limit[0] || prefix.Bits() > limit[1] {
			return fmt.Errorf("%s %s: the prefix length must be from /%d to /%d", network.Field, network.CIDR, limit[0], limit[1])
		}
		for _, special := range specialNetworks {
			if netip.MustParsePrefix(special.CIDR).Overlaps(prefix) {
				return fmt.Errorf("%s %s overlaps the %s range %s", network.Field, network.CIDR, special.Name, special.CIDR)
			}
		}
		for j, other := range named[:i] {
			if prefixes[j].Overlaps(prefix) {
				return fmt.Errorf("%s %s overlaps the %s network %s; the pod, service and join networks must not overlap", network.Field, network.CIDR, other.Name, other.CIDR)
			}
		}
		prefixes[i] = prefix
		for _, key := range planeSettings {
			def, _ := settings.Lookup(key)
			if plane, err := netip.ParsePrefix(def.Default); err == nil && plane.Overlaps(prefix) {
				return fmt.Errorf("%s %s overlaps %s, the default of the setting %s; choose another range", network.Field, network.CIDR, def.Default, key)
			}
		}
	}
	return nil
}

// Overlap refuses a host or provider network that overlaps one of the
// cluster networks: pods could not reach it.
func (n Networks) Overlap(field, cidr string) error {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return fmt.Errorf("%s %q: %w", field, cidr, err)
	}
	for _, network := range n.Named() {
		cluster, err := netip.ParsePrefix(network.CIDR)
		if err != nil {
			continue
		}
		if cluster.Overlaps(prefix) {
			return fmt.Errorf("%s %s overlaps the %s network %s of the cluster (%s); use another network, or choose other cluster networks in spec.network.fabric before the install", field, prefix.Masked(), network.Name, network.CIDR, n)
		}
	}
	return nil
}

// Containing returns the cluster network that holds the address.
func (n Networks) Containing(address string) (NamedNetwork, bool) {
	addr, err := netip.ParseAddr(address)
	if err != nil {
		return NamedNetwork{}, false
	}
	for _, network := range n.Named() {
		if prefix, err := netip.ParsePrefix(network.CIDR); err == nil && prefix.Contains(addr) {
			return network, true
		}
	}
	return NamedNetwork{}, false
}

// ChangedFrom refuses networks that differ from those of an installed
// cluster. The networks are fixed at install.
func (n Networks) ChangedFrom(installed Networks) error {
	if n == installed {
		return nil
	}
	return fmt.Errorf("the cluster networks are set at install and cannot change: the cluster has %s, the config asks for %s; set spec.network.fabric back to the installed values", installed, n)
}
