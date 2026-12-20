package network

import (
	"net/netip"
	"slices"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fabricRange ports ipam.IPRange from Fabric v1.2.7 for the subnet formatting below.
type fabricRange struct{ start, end netip.Addr }

// fabricFormatExcludeIPs ports formatExcludeIPs of Fabric v1.2.7 pkg/controller/subnet.go.
func fabricFormatExcludeIPs(gateway string, excludeIPs []string) []string {
	gateways := strings.Split(gateway, ",")
	sort.Strings(gateways)
	if len(excludeIPs) == 0 {
		return gateways
	}
	excludeIPs = fabricFormatExcludeIPRanges(excludeIPs)
	for _, gw := range gateways {
		gwExists := false
		for _, excludeIP := range excludeIPs {
			if fabricContainsIPs(excludeIP, gw) {
				gwExists = true
				break
			}
		}
		if !gwExists {
			excludeIPs = append(excludeIPs, gw)
			sort.Strings(excludeIPs)
		}
	}
	return excludeIPs
}

// fabricFormatExcludeIPRanges ports formatExcludeIPRanges of Fabric v1.2.7.
func fabricFormatExcludeIPRanges(in []string) []string {
	var excludeIPs []string
	mapIPs := make(map[string]*fabricRange, len(in))
	for _, excludeIP := range in {
		if _, ok := mapIPs[excludeIP]; !ok {
			ips := strings.Split(excludeIP, "..")
			start, _ := netip.ParseAddr(ips[0])
			end := start
			if len(ips) != 1 {
				end, _ = netip.ParseAddr(ips[1])
			}
			mapIPs[excludeIP] = &fabricRange{start, end}
		}
	}
	newMap := fabricFilterRepeatIPRange(mapIPs)
	for _, v := range newMap {
		if v.start == v.end {
			excludeIPs = append(excludeIPs, v.start.String())
		} else {
			excludeIPs = append(excludeIPs, v.start.String()+".."+v.end.String())
		}
	}
	sort.Strings(excludeIPs)
	return excludeIPs
}

// fabricFilterRepeatIPRange ports filterRepeatIPRange of Fabric v1.2.7.
func fabricFilterRepeatIPRange(mapIPs map[string]*fabricRange) map[string]*fabricRange {
	for ka, a := range mapIPs {
		for kb, b := range mapIPs {
			if ka == kb && a == b {
				continue
			}
			if b.end.Less(a.start) || a.end.Less(b.start) {
				continue
			}
			if !a.start.Less(b.start) && !b.end.Less(a.end) {
				delete(mapIPs, ka)
				continue
			}
			if !a.start.Less(b.start) && b.end.Less(a.end) {
				delete(mapIPs, ka)
				mapIPs[kb] = &fabricRange{b.start, a.end}
				continue
			}
			if !b.end.Less(a.end) && a.start.Less(b.start) {
				delete(mapIPs, ka)
				mapIPs[kb] = &fabricRange{a.start, b.end}
				continue
			}
			mapIPs[kb] = a
			delete(mapIPs, ka)
		}
	}
	return mapIPs
}

// fabricContainsIPs ports util.ContainsIPs of Fabric v1.2.7.
func fabricContainsIPs(excludeIP, ip string) bool {
	if strings.Contains(excludeIP, "..") {
		parts := strings.Split(excludeIP, "..")
		s, _ := netip.ParseAddr(parts[0])
		e, _ := netip.ParseAddr(parts[1])
		v, _ := netip.ParseAddr(ip)
		return !v.Less(s) && !e.Less(v)
	}
	return excludeIP == ip
}

func TestDesiredFabricSubnetExcludeIPsAreAFabricFixedPoint(t *testing.T) {
	cases := map[string]struct {
		gateway  string
		excludes []string
	}{
		"gateway uncovered":    {"10.100.1.1", []string{"10.100.1.2..10.100.1.5"}},
		"gateway covered":      {"10.100.1.1", []string{"10.100.1.1..10.100.1.5"}},
		"default gateway":      {"", []string{"10.100.1.200..10.100.1.250"}},
		"unsorted 9 and 10":    {"10.100.1.1", []string{"10.100.1.10", "10.100.1.9"}},
		"single address range": {"10.100.1.254", []string{"10.100.1.7..10.100.1.7", "10.100.1.100..10.100.1.120"}},
		"overlapping":          {"10.100.1.1", []string{"10.100.1.9..10.100.1.20", "10.100.1.2..10.100.1.9", "10.100.1.5", "10.100.1.5", "10.100.1.21", "10.100.1.30..10.100.1.40", "10.100.1.25..10.100.1.35"}},
		"ipv6 gateway":         {"fd00:0::1", []string{"fd00::5"}},
		"ipv6 gateway covered": {"fd00:0::1", []string{"fd00::1..fd00::5"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := subnetInput(tc.gateway, nil)
			in.Subnet.Spec.ExcludeIPs = tc.excludes
			if strings.Contains(tc.gateway, ":") {
				in.Subnet.Spec.CIDR = "fd00::/64"
			}
			if v := CheckExcludeIPs(in.Subnet.Spec.CIDR, tc.excludes); v != nil {
				t.Fatalf("input refused: %v", v)
			}
			u := DesiredFabricSubnet(in)
			written, _, _ := unstructured.NestedStringSlice(u.Object, "spec", "excludeIps")
			gateway, _, _ := unstructured.NestedString(u.Object, "spec", "gateway")
			if stored := fabricFormatExcludeIPs(gateway, slices.Clone(written)); !slices.Equal(stored, written) {
				t.Fatalf("Fabric rewrites %v to %v", written, stored)
			}
		})
	}
}
