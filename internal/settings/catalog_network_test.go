package settings

import (
	"strconv"
	"strings"
	"testing"
)

const publicNetwork = `[{"name":"public","interface":"bond0","vlan":100,"cidr":"91.246.31.0/24","gateway":"91.246.31.1","excludeIPs":["91.246.31.2..91.246.31.10"]}]`

func TestNetworkCatalogKeysAndDefaults(t *testing.T) {
	want := map[string]string{
		"network.eip-mode": "l2", "network.provider-networks": "", "network.bgp.local-asn": "", "network.bgp.router-id": "",
		"network.bgp.peers": "", "network.bgp.transit-network": "", "network.dns-servers": "", "network.mtu": "",
		"network.bgp.bfd": "true", "network.bgp.hold-time": "9s", "network.bgp.keepalive-time": "3s",
		"network.bgp.graceful-restart": "true", "network.bgp.advertise-filter": "", "network.bgp.redistribute-tables": "",
		"network.peering.range":  "169.254.0.0/16",
		"network.reserved-cidrs": "100.64.0.0/10", "network.subnet-allowed-ranges": "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16",
		"network.load-balancer.cidr": "100.69.0.0/24", "network.load-balancer.gateway": "100.69.0.1",
		"network.load-balancer.default-health-check": "false",
		"network.tenant-management.enabled":          "false", "network.tenant-management.workload-cidr": "100.72.0.0/13", "network.tenant-management.managed-cidr": "100.80.0.0/13",
		"network.policy-enforcement": "standard", "network.ovn-tls": "false", "tenancy.pod-network-admission": "off",
	}
	for key, def := range want {
		got, ok := Lookup(key)
		if !ok || got.Default != def || got.Description == "" {
			t.Fatalf("setting %q: %+v", key, got)
		}
	}
}

func validates(t *testing.T, key, value string) error {
	t.Helper()
	def, ok := Lookup(key)
	if !ok {
		t.Fatalf("missing %s", key)
	}
	return def.Validate(value)
}

func TestEgressSettingsDefaultsAndValidation(t *testing.T) {
	addresses := make([]string, 17)
	for i := range addresses {
		addresses[i] = "192.0.2." + strconv.Itoa(i+1)
	}
	cases := map[string]struct {
		defaultValue   string
		valid, invalid []string
	}{
		"network.egress.addresses":        {"", []string{"192.0.2.1", strings.Join(addresses[:16], ",")}, []string{"192.0.2.1,", "192.0.2.1,192.0.2.1", "fd00::1", strings.Join(addresses, ",")}},
		"network.egress.provider-network": {"", []string{"public-1"}, []string{"Not_A_Label", "public.example"}},
		"network.egress.router-address":   {"", []string{"100.66.0.2"}, []string{"fd00::1", "router"}},
		"network.egress.block-prefix":     {"26", []string{"20", "30"}, []string{"19", "31", "24.5"}},
		"network.egress.vrf-id":           {"", []string{"1", "252", "256", "65535"}, []string{"0", "253", "254", "255", "65536", "1,2"}},
		"network.egress.managed-cidr":     {"100.88.0.0/16", []string{"100.88.0.0/30"}, []string{"100.88.0.0/31", "100.88.0.1/16", "fd00::/16"}},
		"network.egress.managed-address":  {"", []string{"192.0.2.5"}, []string{"fd00::1", "192.0.2.256"}},
		"network.egress.blocked-ports":    {"25", []string{"none", "1,25,65535"}, []string{"0", "70000", "25,25", "25,025", "none,25", "25,65536", "25,", ",25", "smtp", "-1"}},
	}
	for key, tc := range cases {
		def, ok := Lookup(key)
		if !ok || def.Default != tc.defaultValue || def.Description == "" {
			t.Fatalf("setting %q: %+v", key, def)
		}
		for _, value := range append(tc.valid, "", def.Default) {
			if err := def.Validate(value); err != nil {
				t.Errorf("%s=%q: %v", key, value, err)
			}
		}
		for _, value := range tc.invalid {
			if err := def.Validate(value); err == nil {
				t.Errorf("%s accepted %q", key, value)
			}
		}
	}
}

func TestSubnetRangeSettingsValidation(t *testing.T) {
	cases := map[string]bool{
		"": true, "100.64.0.0/10": true, "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16": true, "0.0.0.0/0": true,
		"10.0.0.5/8": false, "fd00::/64": false, "nonsense": false, "10.0.0.0/8,": false, ",10.0.0.0/8": false, "10.0.0.0/8, 172.16.0.0/12": false, "10.0.0.0/33": false,
	}
	for _, key := range []string{"network.reserved-cidrs", "network.subnet-allowed-ranges"} {
		for value, valid := range cases {
			if (validates(t, key, value) == nil) != valid {
				t.Fatalf("%s %q valid=%v", key, value, valid)
			}
		}
	}
}

func TestLoadBalancerPlaneSettingsValidation(t *testing.T) {
	cidrs := map[string]bool{"": true, "100.69.0.0/24": true, "100.70.0.0/16": true, "100.69.0.5/24": false, "fd00::/64": false, "nonsense": false, "100.69.0.0/24,100.70.0.0/24": false, "100.69.0.0/33": false}
	for value, valid := range cidrs {
		if (validates(t, "network.load-balancer.cidr", value) == nil) != valid {
			t.Fatalf("load-balancer.cidr %q valid=%v", value, valid)
		}
	}
	gateways := map[string]bool{"": true, "100.69.0.1": true, "fd00::1": false, "nonsense": false, "100.69.0.1,100.69.0.2": false}
	for value, valid := range gateways {
		if (validates(t, "network.load-balancer.gateway", value) == nil) != valid {
			t.Fatalf("load-balancer.gateway %q valid=%v", value, valid)
		}
	}
}

func TestEIPModeValidation(t *testing.T) {
	for value, valid := range map[string]bool{"": true, "l2": true, "bgp": true, "arp": false} {
		if (validates(t, "network.eip-mode", value) == nil) != valid {
			t.Fatalf("eip-mode %q valid=%v", value, valid)
		}
	}
}

func TestProviderNetworksValidation(t *testing.T) {
	long := strings.Repeat("a", 31)
	cases := map[string]struct {
		value string
		valid bool
	}{
		"empty":                    {"", true},
		"valid":                    {publicNetwork, true},
		"duplicate names":          {`[{"name":"a","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.0.1"},{"name":"a","interface":"c","cidr":"10.0.1.0/24","gateway":"10.0.1.1"}]`, false},
		"long name":                {`[{"name":"` + long + `","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.0.1"}]`, false},
		"long interface":           {`[{"name":"a","interface":"abcdefghijklmnop","cidr":"10.0.0.0/24","gateway":"10.0.0.1"}]`, false},
		"empty interface":          {`[{"name":"a","interface":"","cidr":"10.0.0.0/24","gateway":"10.0.0.1"}]`, false},
		"vlan too high":            {`[{"name":"a","interface":"b","vlan":4095,"cidr":"10.0.0.0/24","gateway":"10.0.0.1"}]`, false},
		"host bits":                {`[{"name":"a","interface":"b","cidr":"10.0.0.5/24","gateway":"10.0.0.1"}]`, false},
		"ipv6":                     {`[{"name":"a","interface":"b","cidr":"fd00::/64","gateway":"fd00::1"}]`, false},
		"gateway outside":          {`[{"name":"a","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.1.1"}]`, false},
		"backwards range":          {`[{"name":"a","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1","excludeIPs":["91.246.31.10..91.246.31.2"]}]`, false},
		"exclude outside":          {`[{"name":"a","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1","excludeIPs":["91.246.32.5"]}]`, false},
		"range end outside":        {`[{"name":"a","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1","excludeIPs":["91.246.31.5..91.246.32.5"]}]`, false},
		"role platform":            {`[{"name":"a","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.0.1","role":"platform"}]`, true},
		"role unknown":             {`[{"name":"a","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.0.1","role":"public"}]`, false},
		"single address":           {`[{"name":"a","interface":"b","cidr":"91.246.31.0/24","gateway":"91.246.31.1","excludeIPs":["91.246.31.5"]}]`, true},
		"same interface and vlan":  {`[{"name":"a","interface":"bond0","cidr":"91.246.31.0/27","gateway":"91.246.31.1"},{"name":"b","interface":"bond0","cidr":"91.246.31.32/27","gateway":"91.246.31.33"}]`, true},
		"not json":                 {`public`, false},
		"unknown field":            {`[{"name":"a","interface":"b","cidr":"10.0.0.0/24","gateway":"10.0.0.1","color":"red"}]`, false},
		"kept vlan interface":      {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0.10"]}]`, true},
		"vlan interface of other":  {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond1.10"]}]`, false},
		"vlan interface no id":     {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0"]}]`, false},
		"vlan interface id 0":      {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0.0"]}]`, false},
		"vlan interface id 4095":   {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0.4095"]}]`, false},
		"vlan interface too long":  {`[{"name":"a","interface":"enp129s0f0np0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["enp129s0f0np0.10"]}]`, false},
		"vlan interface shares id": {`[{"name":"a","interface":"bond0","vlan":100,"cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0.10"]},{"name":"b","interface":"bond0","vlan":10,"cidr":"10.0.1.0/24","gateway":"10.0.1.1"}]`, false},
		"vlan interface untagged":  {`[{"name":"a","interface":"bond0","cidr":"10.0.0.0/24","gateway":"10.0.0.1","vlanInterfaces":["bond0.10"]}]`, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := validates(t, "network.provider-networks", tc.value); (err == nil) != tc.valid {
				t.Fatalf("valid=%v err=%v", tc.valid, err)
			}
		})
	}
}

func TestBGPPeersValidation(t *testing.T) {
	for value, valid := range map[string]bool{"": true, "10.0.0.1@65000,10.0.0.2@65000": true, "10.0.0.1": false, "x@1": false, "10.0.0.1@0": false, "fd00::1@65000": false} {
		if (validates(t, "network.bgp.peers", value) == nil) != valid {
			t.Fatalf("peers %q valid=%v", value, valid)
		}
	}
}

func TestIPv4ListValidation(t *testing.T) {
	for value, valid := range map[string]bool{"": true, "1.1.1.1": true, "1.1.1.1,8.8.8.8": true, "1.1.1.1,": false, "dns.example": false, "fd00::1": false} {
		if (validates(t, "network.dns-servers", value) == nil) != valid {
			t.Fatalf("dns-servers %q valid=%v", value, valid)
		}
	}
	// P5: one Setting gave every gateway node the same router id.
	if validates(t, "network.bgp.router-id", "") != nil || validates(t, "network.bgp.router-id", "10.0.0.9") == nil {
		t.Fatal("a cluster-wide router id must be refused")
	}
}

func TestMTUValidation(t *testing.T) {
	cases := map[string]bool{
		"": true, "576": true, "1500": true, "9000": true,
		"575": false, "9001": false, "0": false, "-1": false, "1500.5": false, "jumbo": false, " 1500": false,
	}
	for value, valid := range cases {
		if (validates(t, "network.mtu", value) == nil) != valid {
			t.Fatalf("mtu %q valid=%v", value, valid)
		}
	}
}

func TestBGPASNValidation(t *testing.T) {
	for value, valid := range map[string]bool{"": true, "1": true, "4294967295": true, "0": false, "4294967296": false, "x": false} {
		if (validates(t, "network.bgp.local-asn", value) == nil) != valid {
			t.Fatalf("asn %q valid=%v", value, valid)
		}
	}
}

func TestTransitNetworkValidation(t *testing.T) {
	if validates(t, "network.bgp.transit-network", "transit") != nil || validates(t, "network.bgp.transit-network", "Not_A_Label") == nil {
		t.Fatal("transit must be a DNS label")
	}
}

func TestBGPBooleanValidation(t *testing.T) {
	for _, key := range []string{"network.bgp.bfd", "network.bgp.graceful-restart"} {
		for value, valid := range map[string]bool{"": true, "true": true, "false": true, "yes": false, "2": false} {
			if (validates(t, key, value) == nil) != valid {
				t.Fatalf("%s %q valid=%v", key, value, valid)
			}
		}
	}
}

func TestBGPBFDDescriptionNamesTheVpcRule(t *testing.T) {
	def, ok := Lookup("network.bgp.bfd")
	if !ok || !strings.Contains(def.Description, "BGP peer") || !strings.Contains(def.Description, "Vpc") {
		t.Fatalf("description %q", def.Description)
	}
}

func TestBGPTimerValidation(t *testing.T) {
	shared := map[string]bool{
		"": true, "3s": true, "9s": true, "300s": true, "5m": true, "5m0s": true,
		"0s": false, "999ms": false, "1500ms": false, "3500ms": false, "2.5s": false, "301s": false, "5m1s": false, "-3s": false, "9": false, "nine": false,
	}
	cases := map[string]map[string]bool{
		"network.bgp.hold-time":      {"1s": false, "2s": false},
		"network.bgp.keepalive-time": {"1s": true, "2s": true},
	}
	for key, own := range cases {
		for value, valid := range shared {
			if (validates(t, key, value) == nil) != valid {
				t.Fatalf("%s %q valid=%v", key, value, valid)
			}
		}
		for value, valid := range own {
			if (validates(t, key, value) == nil) != valid {
				t.Fatalf("%s %q valid=%v", key, value, valid)
			}
		}
	}
}

func TestBGPAdvertiseFilterValidation(t *testing.T) {
	cases := map[string]bool{
		"": true, "91.246.31.0/24 ge 32 le 32": true, "0.0.0.0/0 ge 0 le 0": true, "10.0.0.0/8 ge 24 le 32": true,
		"10.0.0.0/24 ge 24 le 32": true, "10.0.0.0/24 ge 24 le 24": true,
		"10.0.0.0/24 ge 8 le 32":                            false,
		"10.0.0.0/24 ge 23 le 32":                           false,
		"91.246.31.0/24 ge 0 le 0":                          false,
		"91.246.31.0/24 ge 32 le 32,10.0.0.0/8 ge 24 le 32": true,
		"91.246.31.0/24":                                    false,
		"91.246.31.0/24 ge 32":                              false,
		"91.246.31.0/24 le 32":                              false,
		"91.246.31.0/24 le 32 ge 32":                        false,
		"91.246.31.0/24 ge 32 le 31":                        false,
		"91.246.31.0/24 ge 32 le 33":                        false,
		"91.246.31.0/24 ge -1 le 32":                        false,
		"91.246.31.0/24 ge x le 32":                         false,
		"91.246.31.0/24 gt 32 le 32":                        false,
		"91.246.31.0/24 ge 32 le 32 ge 32":                  false,
		"91.246.31.5/24 ge 32 le 32":                        false,
		"91.246.31.1 ge 32 le 32":                           false,
		"fd00::/64 ge 64 le 128":                            false,
		"bogus ge 1 le 2":                                   false,
		"91.246.31.0/24 ge 32 le 32,":                       false,
		",91.246.31.0/24 ge 32 le 32":                       false,
		"91.246.31.0/24 ge 32 le 32,,":                      false,
		"91.246.31.0/24 ge 32 le 32\nge 1":                  false,
	}
	for value, valid := range cases {
		if (validates(t, "network.bgp.advertise-filter", value) == nil) != valid {
			t.Fatalf("advertise-filter %q valid=%v", value, valid)
		}
	}
}

func TestParseAdvertiseFilterNormalizesSpaces(t *testing.T) {
	entries, err := ParseAdvertiseFilter("91.246.31.0/24  ge 32\tle 32,10.0.0.0/8 ge 24 le 32")
	if err != nil || len(entries) != 2 || entries[0] != "91.246.31.0/24 ge 32 le 32" || entries[1] != "10.0.0.0/8 ge 24 le 32" {
		t.Fatal(entries, err)
	}
	if entries, err := ParseAdvertiseFilter(""); err != nil || entries != nil {
		t.Fatal(entries, err)
	}
}

func TestBGPRedistributeTablesValidation(t *testing.T) {
	cases := map[string]bool{
		"": true, "1": true, "198": true, "198,200": true, "999": true, "252": true, "256": true,
		"1000": false, "1001": false, "65535": false, "198,1000": false,
		"0": false, "65536": false, "4294967295": false, "-1": false, "x": false, "198,": false, ",198": false, "198,,200": false, "1.5": false,
		"253": false, "254": false, "255": false, "198,254": false,
	}
	for value, valid := range cases {
		if (validates(t, "network.bgp.redistribute-tables", value) == nil) != valid {
			t.Fatalf("redistribute-tables %q valid=%v", value, valid)
		}
	}
}

func TestParseTableIDs(t *testing.T) {
	ids, err := ParseTableIDs("198,200")
	if err != nil || len(ids) != 2 || ids[0] != 198 || ids[1] != 200 {
		t.Fatal(ids, err)
	}
	if ids, err := ParseTableIDs(""); err != nil || ids != nil {
		t.Fatal(ids, err)
	}
}

func TestParseAddressRange(t *testing.T) {
	first, last, err := ParseAddressRange("10.0.0.2..10.0.0.9")
	if err != nil || first.String() != "10.0.0.2" || last.String() != "10.0.0.9" {
		t.Fatal(first, last, err)
	}
	first, last, err = ParseAddressRange("10.0.0.2")
	if err != nil || first != last {
		t.Fatal(first, last, err)
	}
}

func TestTenantManagementAndFabricSettingsValidation(t *testing.T) {
	cases := []struct {
		key, value string
		valid      bool
	}{
		{"network.tenant-management.enabled", "true", true}, {"network.tenant-management.enabled", "yes", false},
		{"network.tenant-management.workload-cidr", "100.72.0.0/13", true}, {"network.tenant-management.workload-cidr", "100.72.0.1/13", false},
		{"network.tenant-management.managed-cidr", "fd00::/64", false}, {"network.tenant-management.managed-cidr", "100.80.0.0/31", false},
		{"network.policy-enforcement", "lax", true}, {"network.policy-enforcement", "standard", true}, {"network.policy-enforcement", "strict", false},
		{"network.ovn-tls", "true", true}, {"network.ovn-tls", "on", false},
		{"tenancy.pod-network-admission", "off", true}, {"tenancy.pod-network-admission", "audit", true}, {"tenancy.pod-network-admission", "deny", true}, {"tenancy.pod-network-admission", "warn", false},
	}
	for _, c := range cases {
		if (validates(t, c.key, c.value) == nil) != c.valid {
			t.Fatalf("%s %q valid=%v", c.key, c.value, c.valid)
		}
	}
}

func TestBFDTimerSettingsValidation(t *testing.T) {
	for key, cases := range map[string]map[string]bool{
		"network.bgp.bfd-detect-multiplier":    {"": true, "2": true, "255": true, "1": false, "256": false, "x": false},
		"network.bgp.bfd-receive-interval-ms":  {"": true, "10": true, "60000": true, "9": false, "60001": false, "300ms": false},
		"network.bgp.bfd-transmit-interval-ms": {"": true, "300": true, "0": false},
	} {
		for value, valid := range cases {
			if (validates(t, key, value) == nil) != valid {
				t.Errorf("%s=%q valid=%v", key, value, valid)
			}
		}
	}
}

func TestTunnelBFDSettingsValidation(t *testing.T) {
	for key, cases := range map[string]map[string]bool{
		"network.tunnel-bfd-detect-multiplier":    {"": true, "2": true, "3": true, "255": true, "1": false, "0": false, "256": false, "x": false},
		"network.tunnel-bfd-receive-interval-ms":  {"": true, "100": true, "300": true, "60000": true, "99": false, "10": false, "60001": false, "300ms": false},
		"network.tunnel-bfd-transmit-interval-ms": {"": true, "100": true, "1000": true, "0": false, "99": false},
	} {
		def, ok := Lookup(key)
		if !ok || def.Default != "" || !strings.Contains(def.Description, "applies its component set") {
			t.Fatalf("setting %q: %+v", key, def)
		}
		for value, valid := range cases {
			if (validates(t, key, value) == nil) != valid {
				t.Errorf("%s=%q valid=%v", key, value, valid)
			}
		}
	}
}

func TestBGPPasswordSecretSettingNamesASecret(t *testing.T) {
	for value, valid := range map[string]bool{"": true, "bgp-password": true, "Bad_Name": false, "a b": false} {
		if (validates(t, "network.bgp.password-secret", value) == nil) != valid {
			t.Errorf("%q valid=%v", value, valid)
		}
	}
}

func TestStorageAndMigrationNetworkSettingsAcceptOnlyEmpty(t *testing.T) {
	for _, key := range []string{"storage.network", "migration.network"} {
		if validates(t, key, "") != nil || validates(t, key, "20") == nil {
			t.Errorf("%s must accept only the empty value", key)
		}
	}
}
