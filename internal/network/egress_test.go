package network

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

func egressValues() map[string]string {
	pools := strings.TrimSuffix(publicNetworks, "]") + `,{"name":"transit","interface":"b","vlan":30,"cidr":"100.65.0.0/16","gateway":"100.65.0.1"},` + servicesPool + `]`
	return servicesValues(pools, map[string]string{
		keyServicesIdentityRange: "100.67.0.0/24",
		keyEgressAddresses:       "91.246.31.9,91.246.31.2",
		keyEgressProviderNetwork: "public",
		keyEgressRouterAddress:   "100.66.0.2",
		keyEgressVrfID:           "1201",
		keyEgressBlockedPorts:    "25,587",
	})
}

func TestEgressObjectsDisabled(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	cfg.Egress.Addresses = nil
	if got := EgressObjects(cfg); got != nil {
		t.Fatalf("disabled egress rendered %d objects", len(got))
	}
}

func TestEgressObjectsIncomplete(t *testing.T) {
	for _, key := range []string{keyEgressRouterAddress, keyEgressVrfID, keyServicesIdentityRange, keyBGPTransit, keyBGPLocalASN, keyBGPPeers} {
		values := bgpValues(egressValues())
		delete(values, key)
		if got := EgressObjects(configOf(t, values)); got != nil {
			t.Errorf("rendered %d objects without %s", len(got), key)
		}
	}
	for _, transit := range []string{"public", "services"} {
		values := bgpValues(egressValues())
		values[keyBGPTransit] = transit
		if got := EgressObjects(configOf(t, values)); got != nil {
			t.Errorf("rendered %d objects with %s as the transit network", len(got), transit)
		}
	}
}

func TestManagedEgressCIDROverlap(t *testing.T) {
	values := bgpValues(egressValues())
	values[keyProviderNetwork] = strings.NewReplacer("100.65.0.0/16", "198.18.0.0/24", "100.65.0.1", "198.18.0.1").Replace(values[keyProviderNetwork])
	cfg := configOf(t, values)
	cluster := ClusterRanges{Pod: "10.40.0.0/16", Service: "10.41.0.0/16", Join: "10.42.0.0/16"}
	for _, tc := range []struct{ cidr, conflict string }{
		{"198.18.0.0/24", "provider network transit"},
		{"100.66.1.0/24", "provider network services"},
		{"91.246.0.0/16", "provider network public"},
		{"10.40.1.0/24", "pod"},
		{"10.41.1.0/24", "service"},
		{"10.42.1.0/24", "join"},
		{"100.72.1.0/24", "workload"},
		{"100.80.1.0/24", "tenant management managed"},
	} {
		t.Run(tc.conflict, func(t *testing.T) {
			cfg := cfg
			cfg.Egress.ManagedCIDR = netip.MustParsePrefix(tc.cidr)
			objects, missing := egressObjects(cfg, cluster)
			if len(objects) != 0 || len(missing) != 1 || !strings.Contains(missing[0], keyEgressManagedCIDR+"="+tc.cidr) || !strings.Contains(missing[0], tc.conflict) {
				t.Fatalf("rendered %d objects, issues %v", len(objects), missing)
			}
		})
	}
	cfg.Egress.ManagedCIDR = netip.MustParsePrefix(DefaultClusterRanges().Pod)
	if objects, missing := egressObjects(cfg, cluster); len(objects) == 0 || len(missing) != 0 {
		t.Fatalf("the custom pod range leaves %s available: %v", cfg.Egress.ManagedCIDR, missing)
	}
	if objects := EgressObjects(cfg); len(objects) != 0 {
		t.Fatal("the default pod range was accepted")
	}
}

func TestEgressObjectsBGP(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	objects := EgressObjects(cfg)
	got := byKindAndName(objects)
	if !reflect.DeepEqual(objects, EgressObjects(cfg)) {
		t.Fatal("the same egress settings must produce identical objects")
	}
	if len(objects) < 2 || identity(objects[0]) != "OvnEip/bedrock-egress-provider-services" || identity(objects[1]) != "Vpc/bedrock-egress" {
		t.Fatal("expected the pinned services port followed by the egress Vpc")
	}
	for _, obj := range objects {
		labels := obj.GetLabels()
		if labels[LabelComponent] != ComponentUnderlay || labels[LabelManaged] != "true" || labels[commonv1.LabelKind] != obj.GetKind() || labels[commonv1.LabelName] != obj.GetName() {
			t.Errorf("%s labels %v", identity(obj), labels)
		}
	}
	want := map[string]map[string]any{
		"OvnEip/bedrock-egress-provider-services": {"type": "lrp", "externalSubnet": "provider-services", "v4Ip": "100.66.0.2"},
		"Vpc/bedrock-egress": {
			"enableExternal": true, "enableBfd": true,
			"extraExternalSubnets": []any{"provider-services", "provider-transit"},
			"staticRoutes":         []any{map[string]any{"policy": "policyDst", "cidr": "0.0.0.0/0", "nextHopIP": "100.65.0.1"}},
			"dynamicRouting":       map[string]any{"enabled": true, "vrfId": int64(1201), "externalSubnet": "provider-transit", "redistribute": []any{"nat"}, "localOnly": true},
			"policyRoutes":         []any{map[string]any{"priority": int64(31000), "action": "drop", "match": "ip4.src == {100.67.0.0/24, 100.88.0.0/16} && tcp.dst == {25, 587}"}},
		},
		"OvnEip/bedrock-egress-91-246-31-9":                           {"type": "nat", "externalSubnet": "provider-public", "v4Ip": "91.246.31.9"},
		"OvnEip/bedrock-egress-91-246-31-2":                           {"type": "nat", "externalSubnet": "provider-public", "v4Ip": "91.246.31.2"},
		"OvnSnatRule/bedrock-egress-snat-100-67-0-0-26-91-246-31-9":   {"ovnEip": "bedrock-egress-91-246-31-9", "vpc": "bedrock-egress", "v4IpCidr": "100.67.0.0/26"},
		"OvnSnatRule/bedrock-egress-snat-100-67-0-64-26-91-246-31-2":  {"ovnEip": "bedrock-egress-91-246-31-2", "vpc": "bedrock-egress", "v4IpCidr": "100.67.0.64/26"},
		"OvnSnatRule/bedrock-egress-snat-100-67-0-128-26-91-246-31-9": {"ovnEip": "bedrock-egress-91-246-31-9", "vpc": "bedrock-egress", "v4IpCidr": "100.67.0.128/26"},
		"OvnSnatRule/bedrock-egress-snat-100-67-0-192-26-91-246-31-2": {"ovnEip": "bedrock-egress-91-246-31-2", "vpc": "bedrock-egress", "v4IpCidr": "100.67.0.192/26"},
		"Subnet/bedrock-egress-managed": {
			"vpc": "bedrock-egress", "cidrBlock": "100.88.0.0/16", "gateway": "100.88.0.1", "provider": "egress-managed.kube-system.fabric",
		},
		"NetworkAttachmentDefinition/egress-managed": {
			"config": `{"cniVersion":"0.3.1","provider":"egress-managed.kube-system.fabric","server_socket":"/run/openvswitch/fabric-daemon.sock","type":"fabric"}`,
		},
		"OvnSnatRule/bedrock-egress-managed-services-snat":    {"vpc": "bedrock-egress", "v4IpCidr": "100.88.0.0/16", "ovnEip": "bedrock-egress-provider-services"},
		"OvnSnatRule/bedrock-egress-managed-snat-91-246-31-9": {"vpcSubnet": "bedrock-egress-managed", "ovnEip": "bedrock-egress-91-246-31-9"},
	}
	if len(objects) != len(want) || len(got) != len(want) {
		t.Fatalf("got %d objects, want %d distinct objects", len(objects), len(want))
	}
	for name, fields := range want {
		obj := got[name]
		if obj == nil {
			t.Fatalf("missing %s", name)
		}
		for key, value := range fields {
			if field := specOf(obj, key); !reflect.DeepEqual(field, value) {
				t.Errorf("%s spec.%s = %v, want %v", name, key, field, value)
			}
		}
	}
	if ns := got["NetworkAttachmentDefinition/egress-managed"].GetNamespace(); ns != "kube-system" {
		t.Errorf("attachment namespace %q", ns)
	}
	cfg.TenantManagement.Enabled = true
	cfg.TenantManagement.WorkloadCIDR = cfg.Egress.ManagedCIDR
	workload := TenantManagementSubnets(cfg, DefaultClusterRanges())[0]
	wantACLs := append(aclsOf(t, workload), map[string]any{
		"direction": "from-lport", "priority": int64(3501), "action": "allow-related",
		"match": "ct.new && ip4.src == 100.88.0.0/16 && ip4.dst == {100.66.0.0/24}",
	})
	if acls := aclsOf(t, got["Subnet/bedrock-egress-managed"]); !reflect.DeepEqual(acls, wantACLs) {
		t.Errorf("managed subnet workload ACLs %v", acls)
	}
}

func TestEgressObjectsManagedAddress(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	cfg.Egress.ManagedAddress = netip.MustParseAddr("91.246.31.10")
	got := byKindAndName(EgressObjects(cfg))
	eip := got["OvnEip/bedrock-egress-managed-91-246-31-10"]
	rule := got["OvnSnatRule/bedrock-egress-managed-snat-91-246-31-10"]
	if eip == nil || specOf(eip, "type") != "nat" || specOf(eip, "externalSubnet") != "provider-public" || specOf(eip, "v4Ip") != "91.246.31.10" {
		t.Fatalf("managed address %v", eip)
	}
	if rule == nil || specOf(rule, "ovnEip") != eip.GetName() || specOf(rule, "vpcSubnet") != "bedrock-egress-managed" {
		t.Fatalf("managed SNAT %v", rule)
	}
}

func TestEgressObjectsNoBlockedPorts(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	cfg.Egress.BlockedPorts = nil
	vpc := byKindAndName(EgressObjects(cfg))["Vpc/bedrock-egress"]
	if vpc == nil || specOf(vpc, "policyRoutes") != nil {
		t.Fatalf("want no policyRoutes, got %v", vpc)
	}
}

func TestManagedEgressACLsIncludeResolverOutsideVIPRange(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	cfg.Services.Resolver = "100.66.1.53"
	subnet := byKindAndName(EgressObjects(cfg))["Subnet/bedrock-egress-managed"]
	acls := aclsOf(t, subnet)
	want := map[string]any{
		"direction": "from-lport", "priority": int64(3501), "action": "allow-related",
		"match": "ct.new && ip4.src == 100.88.0.0/16 && ip4.dst == {100.66.0.0/24, 100.66.1.53}",
	}
	if len(acls) != 6 || !reflect.DeepEqual(acls[5], want) || acls[0]["priority"] != int64(3500) || acls[0]["action"] != "drop" || !strings.Contains(acls[0]["match"].(string), "100.66.0.0/15") {
		t.Fatalf("managed services ACLs %v", acls)
	}
}

func TestEgressAddressChangesReplaceProgrammedObjects(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	before := byKindAndName(EgressObjects(cfg))
	cfg.Egress.Addresses[0], cfg.Egress.Addresses[1] = cfg.Egress.Addresses[1], cfg.Egress.Addresses[0]
	after := byKindAndName(EgressObjects(cfg))
	for _, name := range []string{"OvnEip/bedrock-egress-91-246-31-2", "OvnEip/bedrock-egress-91-246-31-9", "OvnSnatRule/bedrock-egress-managed-services-snat"} {
		if before[name] == nil || !reflect.DeepEqual(before[name], after[name]) {
			t.Errorf("%s changed on reorder", name)
		}
	}
	for _, prefix := range []string{"OvnSnatRule/bedrock-egress-snat-100-67-0-0-26-", "OvnSnatRule/bedrock-egress-managed-snat-"} {
		old, next := prefix+"91-246-31-9", prefix+"91-246-31-2"
		if before[old] == nil || after[old] != nil || after[next] == nil || specOf(after[next], "ovnEip") != "bedrock-egress-91-246-31-2" {
			t.Errorf("expected %s to be replaced by %s", old, next)
		}
	}
}

func TestEgressBlockPrefixReplacesRules(t *testing.T) {
	cfg := configOf(t, bgpValues(egressValues()))
	before := byKindAndName(EgressObjects(cfg))
	cfg.Egress.BlockPrefix = 25
	after := byKindAndName(EgressObjects(cfg))
	for _, name := range []string{"OvnSnatRule/bedrock-egress-snat-100-67-0-0-25-91-246-31-9", "OvnSnatRule/bedrock-egress-snat-100-67-0-128-25-91-246-31-2"} {
		if before[name] != nil || after[name] == nil {
			t.Errorf("expected a new rule %s", name)
		}
	}
	for name := range before {
		if strings.HasPrefix(name, "OvnSnatRule/bedrock-egress-snat-") && after[name] != nil {
			t.Errorf("reused rule %s after changing the block prefix", name)
		}
	}
	block := EgressBlock{CIDR: netip.MustParsePrefix("255.255.255.252/30"), Address: netip.MustParseAddr("255.255.255.254")}
	if name := egressBlockRuleName(block); len(name) > labelValueMax {
		t.Errorf("rule name %q exceeds the label limit", name)
	}
}
