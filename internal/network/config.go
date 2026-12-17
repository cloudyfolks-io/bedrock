package network

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	EIPModeL2  = "l2"
	EIPModeBGP = "bgp"

	SettingProviderNetworks = "network.provider-networks"

	keyEIPMode         = "network.eip-mode"
	keyProviderNetwork = SettingProviderNetworks
	keyBGPLocalASN     = "network.bgp.local-asn"
	keyBGPPeers        = "network.bgp.peers"
	keyBGPTransit      = "network.bgp.transit-network"
	keyDNSServers      = "network.dns-servers"
	keyMTU             = "network.mtu"
	keyPeeringRange    = "network.peering.range"

	keyServicesProviderNetwork = "network.services.provider-network"
	keyServicesIdentityRange   = "network.services.identity-range"
	keyServicesResolver        = "network.services.resolver"

	keyDatabaseVIPRange = "database.vip-range"

	keyLBCIDR    = "network.load-balancer.cidr"
	keyLBGateway = "network.load-balancer.gateway"

	keyTenantManagementEnabled      = "network.tenant-management.enabled"
	keyTenantManagementWorkloadCIDR = "network.tenant-management.workload-cidr"
	keyTenantManagementManagedCIDR  = "network.tenant-management.managed-cidr"
	keyOVNTLS                       = "network.ovn-tls"
	keyTunnelBFDMultiplier          = "network.tunnel-bfd-detect-multiplier"
	keyTunnelBFDReceive             = "network.tunnel-bfd-receive-interval-ms"
	keyTunnelBFDTransmit            = "network.tunnel-bfd-transmit-interval-ms"

	keyReservedCIDRs       = "network.reserved-cidrs"
	keySubnetAllowedRanges = "network.subnet-allowed-ranges"

	keyBGPBFD                = "network.bgp.bfd"
	keyBGPHoldTime           = "network.bgp.hold-time"
	keyBGPKeepaliveTime      = "network.bgp.keepalive-time"
	keyBGPGracefulRestart    = "network.bgp.graceful-restart"
	keyBGPAdvertiseFilter    = "network.bgp.advertise-filter"
	keyBGPRedistributeTables = "network.bgp.redistribute-tables"
	keyBGPBFDMultiplier      = "network.bgp.bfd-detect-multiplier"
	keyBGPBFDReceive         = "network.bgp.bfd-receive-interval-ms"
	keyBGPBFDTransmit        = "network.bgp.bfd-transmit-interval-ms"
	keyBGPPasswordSecret     = "network.bgp.password-secret"
)

type Peer = settings.BGPPeer

type BGP struct {
	LocalASN           uint32
	Peers              []Peer
	Transit            string
	BFD                bool
	HoldTime           time.Duration
	KeepaliveTime      time.Duration
	GracefulRestart    bool
	AdvertiseFilter    []string
	RedistributeTables []uint32
	// BFDTimers are the BFD timers of the peers; a zero field keeps the
	// FRR default.
	BFDTimers fabric.BFDTimers
	// PasswordSecret names the Secret in bedrock-system with the TCP-MD5
	// password of the peers. The reconciler reads it into Password; it is
	// never a Setting value.
	PasswordSecret string
	Password       Password
	// PasswordProblem says why the password could not be read; the
	// BgpConf is then left as it is.
	PasswordProblem string
}

type LoadBalancerPlane struct {
	CIDR    netip.Prefix
	Gateway netip.Addr
}

type TenantManagement struct {
	Enabled      bool
	WorkloadCIDR netip.Prefix
	ManagedCIDR  netip.Prefix
}

type Config struct {
	EIPMode          string
	ProviderNetworks []v1alpha1.ProviderNetworkSpec
	BGP              BGP
	DNSServers       []string
	MTU              int
	PeeringRange     string
	Services         Services
	DatabaseVIPRange string
	LoadBalancer     LoadBalancerPlane
	TenantManagement TenantManagement
	OVNTLS           bool

	ReservedCIDRs       []string
	SubnetAllowedRanges []string
}

func ParseConfig(values map[string]string) (Config, error) {
	if err := settings.RangeConflict(values); err != nil {
		return Config{}, err
	}
	effective := make(map[string]string)
	for _, key := range networkKeys {
		def, _ := settings.Lookup(key)
		value := values[key]
		if value == "" {
			value = def.Default
		}
		if err := def.Validate(value); err != nil {
			return Config{}, err
		}
		effective[key] = value
	}
	networks, err := settings.DecodeProviderNetworks(effective[keyProviderNetwork])
	if err != nil {
		return Config{}, err
	}
	bgp, err := parseBGP(effective)
	if err != nil {
		return Config{}, err
	}
	mtu, _ := strconv.Atoi(effective[keyMTU])
	plane, err := parseLoadBalancerPlane(effective)
	if err != nil {
		return Config{}, err
	}
	tenantManagement := parseTenantManagement(effective)
	ovnTLS, _ := strconv.ParseBool(effective[keyOVNTLS])
	return Config{
		EIPMode:          effective[keyEIPMode],
		ProviderNetworks: networks,
		BGP:              bgp,
		DNSServers:       defaultDNSServers(effective),
		MTU:              mtu,
		PeeringRange:     effective[keyPeeringRange],
		Services:         Services{ProviderNetwork: effective[keyServicesProviderNetwork], IdentityRange: effective[keyServicesIdentityRange], Resolver: effective[keyServicesResolver]},
		LoadBalancer:     plane,
		TenantManagement: tenantManagement,
		OVNTLS:           ovnTLS,
		DatabaseVIPRange: values[keyDatabaseVIPRange],

		ReservedCIDRs:       splitList(effective[keyReservedCIDRs]),
		SubnetAllowedRanges: splitList(effective[keySubnetAllowedRanges]),
	}, nil
}

func parseLoadBalancerPlane(effective map[string]string) (LoadBalancerPlane, error) {
	prefix, _ := netip.ParsePrefix(effective[keyLBCIDR])
	gateway, _ := netip.ParseAddr(effective[keyLBGateway])
	if !prefix.Contains(gateway) || isNetworkOrBroadcast(prefix, gateway) {
		return LoadBalancerPlane{}, fmt.Errorf("the setting %s %q must be a host address inside %s %q", keyLBGateway, effective[keyLBGateway], keyLBCIDR, effective[keyLBCIDR])
	}
	return LoadBalancerPlane{CIDR: prefix, Gateway: gateway}, nil
}

func parseTenantManagement(effective map[string]string) TenantManagement {
	enabled, _ := strconv.ParseBool(effective[keyTenantManagementEnabled])
	workload, _ := netip.ParsePrefix(effective[keyTenantManagementWorkloadCIDR])
	managed, _ := netip.ParsePrefix(effective[keyTenantManagementManagedCIDR])
	return TenantManagement{Enabled: enabled, WorkloadCIDR: workload, ManagedCIDR: managed}
}

func parseBGP(effective map[string]string) (BGP, error) {
	peers, err := settings.ParseBGPPeers(effective[keyBGPPeers])
	if err != nil {
		return BGP{}, err
	}
	filter, err := settings.ParseAdvertiseFilter(effective[keyBGPAdvertiseFilter])
	if err != nil {
		return BGP{}, err
	}
	tables, err := settings.ParseTableIDs(effective[keyBGPRedistributeTables])
	if err != nil {
		return BGP{}, err
	}
	asn, _ := strconv.ParseUint(effective[keyBGPLocalASN], 10, 32)
	bfd, _ := strconv.ParseBool(effective[keyBGPBFD])
	graceful, _ := strconv.ParseBool(effective[keyBGPGracefulRestart])
	hold, _ := time.ParseDuration(effective[keyBGPHoldTime])
	keepalive, _ := time.ParseDuration(effective[keyBGPKeepaliveTime])
	number := func(key string) uint32 {
		n, _ := strconv.ParseUint(effective[key], 10, 32)
		return uint32(n)
	}
	return BGP{
		LocalASN: uint32(asn), Peers: peers, Transit: effective[keyBGPTransit],
		BFD: bfd, HoldTime: hold, KeepaliveTime: keepalive, GracefulRestart: graceful, AdvertiseFilter: filter, RedistributeTables: tables,
		PasswordSecret: effective[keyBGPPasswordSecret],
		BFDTimers:      fabric.BFDTimers{DetectMultiplier: number(keyBGPBFDMultiplier), ReceiveIntervalMs: number(keyBGPBFDReceive), TransmitIntervalMs: number(keyBGPBFDTransmit)},
	}, nil
}

var networkKeys = []string{
	keyEIPMode, keyProviderNetwork, keyBGPLocalASN, keyBGPPeers, keyBGPTransit, keyDNSServers, keyMTU,
	keyBGPBFD, keyBGPHoldTime, keyBGPKeepaliveTime, keyBGPGracefulRestart, keyBGPAdvertiseFilter, keyBGPRedistributeTables,
	keyBGPBFDMultiplier, keyBGPBFDReceive, keyBGPBFDTransmit, keyBGPPasswordSecret,
	keyReservedCIDRs, keySubnetAllowedRanges, keyPeeringRange, keyLBCIDR, keyLBGateway,
	keyServicesProviderNetwork, keyServicesIdentityRange, keyServicesResolver, SettingDefaultHealthCheck,
	keyTenantManagementEnabled, keyTenantManagementWorkloadCIDR, keyTenantManagementManagedCIDR, keyOVNTLS,
	keyTunnelBFDMultiplier, keyTunnelBFDReceive, keyTunnelBFDTransmit,
}

func defaultDNSServers(effective map[string]string) []string {
	if servers := splitList(effective[keyDNSServers]); len(servers) > 0 {
		return servers
	}
	if resolver := effective[keyServicesResolver]; resolver != "" {
		return []string{resolver}
	}
	return nil
}

func splitList(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

func LoadConfig(ctx context.Context, c client.Reader) (Config, error) {
	var list v1alpha1.SettingList
	if err := c.List(ctx, &list); err != nil {
		return Config{}, err
	}
	values := make(map[string]string, len(list.Items))
	for _, setting := range list.Items {
		values[setting.Name] = setting.Spec.Value
	}
	return ParseConfig(values)
}

func ProviderOf(c Config, name string) (v1alpha1.ProviderNetworkSpec, bool) {
	index := slices.IndexFunc(c.ProviderNetworks, func(pn v1alpha1.ProviderNetworkSpec) bool { return pn.Name == name })
	if index < 0 {
		return v1alpha1.ProviderNetworkSpec{}, false
	}
	return c.ProviderNetworks[index], true
}

func MissingBGPSettings(c Config) []string {
	var missing []string
	if c.BGP.LocalASN == 0 {
		missing = append(missing, keyBGPLocalASN)
	}
	if len(c.BGP.Peers) == 0 {
		missing = append(missing, keyBGPPeers)
	}
	if c.BGP.Transit == "" {
		return append(missing, keyBGPTransit)
	}
	if _, found := ProviderOf(c, c.BGP.Transit); !found {
		missing = append(missing, keyBGPTransit+"="+c.BGP.Transit+" (not a provider network)")
	}
	return missing
}
