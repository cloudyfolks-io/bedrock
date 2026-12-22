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

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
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

	keyEgressAddresses       = "network.egress.addresses"
	keyEgressProviderNetwork = "network.egress.provider-network"
	keyEgressRouterAddress   = "network.egress.router-address"
	keyEgressBlockPrefix     = "network.egress.block-prefix"
	keyEgressVrfID           = "network.egress.vrf-id"
	keyEgressManagedCIDR     = "network.egress.managed-cidr"
	keyEgressManagedAddress  = "network.egress.managed-address"
	keyEgressBlockedPorts    = "network.egress.blocked-ports"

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

type Egress struct {
	Addresses       []netip.Addr
	ProviderNetwork string
	RouterAddress   netip.Addr
	BlockPrefix     int
	VrfID           uint32
	ManagedCIDR     netip.Prefix
	ManagedAddress  netip.Addr
	BlockedPorts    []int
}

func (e Egress) Enabled() bool {
	return len(e.Addresses) > 0
}

type Config struct {
	EIPMode          string
	ProviderNetworks []platformv1.ProviderNetworkSpec
	BGP              BGP
	DNSServers       []string
	MTU              int
	PeeringRange     string
	Services         Services
	Egress           Egress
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
		Egress:           parseEgress(effective),
		LoadBalancer:     plane,
		TenantManagement: tenantManagement,
		OVNTLS:           ovnTLS,
		DatabaseVIPRange: values[keyDatabaseVIPRange],

		ReservedCIDRs:       splitList(effective[keyReservedCIDRs]),
		SubnetAllowedRanges: splitList(effective[keySubnetAllowedRanges]),
	}, nil
}

func parseEgress(effective map[string]string) Egress {
	egress := Egress{ProviderNetwork: effective[keyEgressProviderNetwork]}
	for _, value := range splitList(effective[keyEgressAddresses]) {
		addr, _ := netip.ParseAddr(value)
		egress.Addresses = append(egress.Addresses, addr)
	}
	egress.RouterAddress, _ = netip.ParseAddr(effective[keyEgressRouterAddress])
	egress.BlockPrefix, _ = strconv.Atoi(effective[keyEgressBlockPrefix])
	id, _ := strconv.ParseUint(effective[keyEgressVrfID], 10, 16)
	egress.VrfID = uint32(id)
	egress.ManagedCIDR, _ = netip.ParsePrefix(effective[keyEgressManagedCIDR])
	egress.ManagedAddress, _ = netip.ParseAddr(effective[keyEgressManagedAddress])
	if ports := effective[keyEgressBlockedPorts]; ports != "none" {
		for _, value := range splitList(ports) {
			port, _ := strconv.Atoi(value)
			egress.BlockedPorts = append(egress.BlockedPorts, port)
		}
	}
	return egress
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
	keyEgressAddresses, keyEgressProviderNetwork, keyEgressRouterAddress, keyEgressBlockPrefix,
	keyEgressVrfID, keyEgressManagedCIDR, keyEgressManagedAddress, keyEgressBlockedPorts,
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
	var list platformv1.SettingList
	if err := c.List(ctx, &list); err != nil {
		return Config{}, err
	}
	values := make(map[string]string, len(list.Items))
	for _, setting := range list.Items {
		values[setting.Name] = setting.Spec.Value
	}
	return ParseConfig(values)
}

func ProviderOf(c Config, name string) (platformv1.ProviderNetworkSpec, bool) {
	index := slices.IndexFunc(c.ProviderNetworks, func(pn platformv1.ProviderNetworkSpec) bool { return pn.Name == name })
	if index < 0 {
		return platformv1.ProviderNetworkSpec{}, false
	}
	return c.ProviderNetworks[index], true
}

func MissingEgressSettings(cfg Config) []string {
	return missingEgressSettings(cfg, ClusterRanges{})
}

func missingEgressSettings(cfg Config, cluster ClusterRanges) []string {
	e := cfg.Egress
	if !e.Enabled() {
		return nil
	}
	var missing []string
	if cfg.EIPMode != EIPModeBGP {
		missing = append(missing, keyEIPMode+"="+cfg.EIPMode+" (unsupported for shared egress, use bgp)")
	}
	missing = append(missing, missingEgressProviderSettings(cfg)...)
	ranges := append(providerAndClusterRanges(cfg, cluster), tenantManagementRanges(cfg)...)
	if other, found := firstOverlap(e.ManagedCIDR, ranges); found {
		missing = append(missing, fmt.Sprintf("%s=%s (overlaps the %s range %s)", keyEgressManagedCIDR, e.ManagedCIDR, other.Name, other.CIDR))
	}
	if cfg.Services.ProviderNetwork == "" {
		missing = append(missing, keyServicesProviderNetwork)
	} else {
		missing = append(missing, MissingServicesSettings(cfg)...)
	}
	if !e.RouterAddress.IsValid() {
		missing = append(missing, keyEgressRouterAddress)
	} else if pool, found := ProviderOf(cfg, cfg.Services.ProviderNetwork); found {
		prefix, _ := netip.ParsePrefix(pool.CIDR)
		first := servicesVIPRange(prefix)
		router := e.RouterAddress.String()
		switch {
		case !first.Contains(e.RouterAddress):
			missing = append(missing, keyEgressRouterAddress+"="+router+" (outside the first /24 of the services provider network)")
		case router == pool.Gateway || router == cfg.Services.Resolver:
			missing = append(missing, keyEgressRouterAddress+"="+router+" (already used by the gateway or resolver)")
		}
	}
	if identity, err := netip.ParsePrefix(cfg.Services.IdentityRange); err == nil {
		switch {
		case e.BlockPrefix < identity.Bits():
			missing = append(missing, fmt.Sprintf("%s=%d (shorter than %s)", keyEgressBlockPrefix, e.BlockPrefix, keyServicesIdentityRange))
		case e.BlockPrefix-identity.Bits() > maxEgressBlockBits:
			missing = append(missing, fmt.Sprintf("%s=%d (more than %d blocks in %s)", keyEgressBlockPrefix, e.BlockPrefix, 1<<maxEgressBlockBits, keyServicesIdentityRange))
		}
	}
	if e.VrfID == 0 {
		missing = append(missing, keyEgressVrfID)
	} else if slices.Contains(cfg.BGP.RedistributeTables, e.VrfID) {
		missing = append(missing, fmt.Sprintf("%s=%d (in %s)", keyEgressVrfID, e.VrfID, keyBGPRedistributeTables))
	}
	return missing
}

func missingEgressProviderSettings(cfg Config) []string {
	e := cfg.Egress
	pool, found := ProviderOf(cfg, e.ProviderNetwork)
	switch {
	case e.ProviderNetwork == "":
		return []string{keyEgressProviderNetwork}
	case !found:
		return []string{keyEgressProviderNetwork + "=" + e.ProviderNetwork + " (not a provider network)"}
	case !IsTenantPool(pool):
		return []string{keyEgressProviderNetwork + "=" + e.ProviderNetwork + " (its role is not tenant)"}
	}
	var missing []string
	prefix, _ := netip.ParsePrefix(pool.CIDR)
	for _, addr := range e.Addresses {
		if !prefix.Contains(addr) {
			missing = append(missing, keyEgressAddresses+"="+addr.String()+" (outside the provider network cidr)")
		} else if !excluded(pool.ExcludeIPs, addr) {
			missing = append(missing, keyEgressAddresses+"="+addr.String()+" (not in the provider network excludeIPs)")
		}
	}
	if e.ManagedAddress.IsValid() {
		switch {
		case slices.Contains(e.Addresses, e.ManagedAddress):
			missing = append(missing, keyEgressManagedAddress+"="+e.ManagedAddress.String()+" (also in "+keyEgressAddresses+")")
		case !excluded(pool.ExcludeIPs, e.ManagedAddress):
			missing = append(missing, keyEgressManagedAddress+"="+e.ManagedAddress.String()+" (not in the provider network excludeIPs)")
		}
	}
	return missing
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
