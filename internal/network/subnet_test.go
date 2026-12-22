package network

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

func subnetInput(gateway string, dns []string) SubnetInput {
	return SubnetInput{
		Subnet: networkv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "t1-prod", Name: "default", UID: types.UID("uid-1")},
			Spec:       networkv1.SubnetSpec{NetworkRef: "t1", CIDR: "10.100.1.0/24", Gateway: gateway, DHCP: true, ExcludeIPs: []string{"10.100.1.2..10.100.1.5"}},
		},
		Network:           networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "t1"}},
		Tenant:            "t1",
		Project:           "prod",
		DefaultDNSServers: dns,
	}
}

func TestDesiredFabricSubnet(t *testing.T) {
	in := subnetInput("10.100.1.1", []string{"1.1.1.1", "8.8.8.8"})
	in.DefaultMTU = 1500
	u := DesiredFabricSubnet(in)
	if u.GetName() != FabricName("t1-prod", "default") {
		t.Fatal(u.GetName())
	}
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	want := map[string]any{
		"vpc": "t1", "protocol": "IPv4", "cidrBlock": "10.100.1.0/24", "gateway": "10.100.1.1",
		"excludeIps": []any{"10.100.1.1", "10.100.1.2..10.100.1.5"}, "provider": "default.t1-prod.fabric",
		"gatewayType": "distributed", "natOutgoing": false, "private": false, "disableGatewayCheck": true,
		"enableDHCP": true, "mtu": int64(1500), "dhcpV4Options": "mtu=1500,dns_server=1.1.1.1;8.8.8.8", "acls": []any{},
	}
	for k, v := range want {
		if got := spec[k]; !equalValue(got, v) {
			t.Fatalf("spec[%s] = %v, want %v", k, got, v)
		}
	}
	if len(spec) != len(want) {
		t.Fatalf("spec %v", spec)
	}
	labels := u.GetLabels()
	if labels[commonv1.LabelKind] != "Subnet" || labels[commonv1.LabelName] != "default" || labels[commonv1.LabelTenant] != "t1" || labels[commonv1.LabelProject] != "prod" || labels[LabelManaged] != "true" {
		t.Fatalf("labels %v", labels)
	}
	key, uid, ok := OwnerOf(u)
	if !ok || key != (types.NamespacedName{Namespace: "t1-prod", Name: "default"}) || uid != "uid-1" {
		t.Fatalf("owner %v %v", key, uid)
	}
}

func equalValue(a, b any) bool {
	as, aok := a.([]any)
	bs, bok := b.([]any)
	if aok && bok {
		return slices.Equal(as, bs)
	}
	return a == b
}

func TestDesiredFabricSubnetDefaultsTheGateway(t *testing.T) {
	u := DesiredFabricSubnet(subnetInput("", nil))
	if gateway, _, _ := unstructured.NestedString(u.Object, "spec", "gateway"); gateway != "10.100.1.1" {
		t.Fatalf("gateway %q", gateway)
	}
	if options, found, _ := unstructured.NestedString(u.Object, "spec", "dhcpV4Options"); found {
		t.Fatalf("no MTU and no DNS servers mean no DHCP options: %q", options)
	}
}

func TestDesiredFabricSubnetWithoutSettingsAndFieldsHasNoDHCPOptions(t *testing.T) {
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(subnetInput("", nil)).Object, "spec")
	for _, key := range []string{"dhcpV4Options", "mtu"} {
		if _, found := spec[key]; found {
			t.Fatalf("%s must stay out of the spec: %v", key, spec)
		}
	}
}

func TestDesiredFabricSubnetWithOnlyDNSServersKeepsTheOldOptions(t *testing.T) {
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(subnetInput("", []string{"1.1.1.1", "8.8.8.8"})).Object, "spec")
	if spec["dhcpV4Options"] != "dns_server=1.1.1.1;8.8.8.8" {
		t.Fatalf("spec %v", spec)
	}
	if _, found := spec["mtu"]; found {
		t.Fatalf("no mtu expected: %v", spec)
	}
}

func TestDesiredFabricSubnetWithoutAnyMTULeavesItToFabric(t *testing.T) {
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(subnetInput("", []string{"1.1.1.1"})).Object, "spec")
	if _, found := spec["mtu"]; found {
		t.Fatalf("no mtu expected: %v", spec)
	}
	if spec["dhcpV4Options"] != "dns_server=1.1.1.1" {
		t.Fatalf("no mtu option expected: %v", spec)
	}
}

func TestDesiredFabricSubnetSubnetMTUNeedsNoSetting(t *testing.T) {
	in := subnetInput("", nil)
	in.Subnet.Spec.MTU = ptr.To(int32(1400))
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(in).Object, "spec")
	if spec["mtu"] != int64(1400) || spec["dhcpV4Options"] != "mtu=1400" {
		t.Fatalf("spec %v", spec)
	}
}

func TestDesiredFabricSubnetLeavesTheRouterToFabric(t *testing.T) {
	u := DesiredFabricSubnet(subnetInput("10.100.1.254", nil))
	spec, _, _ := unstructured.NestedMap(u.Object, "spec")
	if spec["gateway"] != "10.100.1.254" {
		t.Fatalf("gateway %v", spec["gateway"])
	}
	if _, found := spec["dhcpV4Options"]; found {
		t.Fatalf("Fabric derives the router option from the gateway: %v", spec)
	}
}

func TestDesiredFabricSubnetSubnetFieldsWinOverTheSettings(t *testing.T) {
	in := subnetInput("", []string{"1.1.1.1", "8.8.8.8"})
	in.DefaultMTU = 9000
	in.Subnet.Spec.MTU = ptr.To(int32(1400))
	in.Subnet.Spec.DNSServers = []string{"100.66.0.53", "100.66.0.54"}
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(in).Object, "spec")
	if spec["mtu"] != int64(1400) || spec["dhcpV4Options"] != "mtu=1400,dns_server=100.66.0.53;100.66.0.54" {
		t.Fatalf("spec %v", spec)
	}
}

func TestDesiredFabricSubnetFallsBackToTheSettingsForUnsetFields(t *testing.T) {
	in := subnetInput("", []string{"1.1.1.1"})
	in.DefaultMTU = 9000
	in.Subnet.Spec.DNSServers = []string{}
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(in).Object, "spec")
	if spec["mtu"] != int64(9000) || spec["dhcpV4Options"] != "mtu=9000,dns_server=1.1.1.1" {
		t.Fatalf("spec %v", spec)
	}
}

func TestDesiredFabricSubnetSubnetDNSNeedsNoSetting(t *testing.T) {
	in := subnetInput("", nil)
	in.Subnet.Spec.DNSServers = []string{"100.66.0.53"}
	if options, _, _ := unstructured.NestedString(DesiredFabricSubnet(in).Object, "spec", "dhcpV4Options"); options != "dns_server=100.66.0.53" {
		t.Fatalf("options %q", options)
	}
}

func TestDesiredFabricSubnetWithoutDHCP(t *testing.T) {
	in := subnetInput("", []string{"1.1.1.1"})
	in.DefaultMTU = 1500
	in.Subnet.Spec.DHCP = false
	spec, _, _ := unstructured.NestedMap(DesiredFabricSubnet(in).Object, "spec")
	if spec["enableDHCP"] != false {
		t.Fatalf("spec %v", spec)
	}
	if _, found := spec["dhcpV4Options"]; found {
		t.Fatalf("no DHCP means no DHCP options: %v", spec)
	}
	if spec["mtu"] != int64(1500) {
		t.Fatalf("the Subnet keeps its MTU without DHCP: %v", spec)
	}
}

func TestDesiredAttachment(t *testing.T) {
	u := DesiredAttachment(subnetInput("", nil))
	if u.GetKind() != "NetworkAttachmentDefinition" || u.GetAPIVersion() != "k8s.cni.cncf.io/v1" || u.GetNamespace() != "t1-prod" || u.GetName() != "default" {
		t.Fatalf("identity %v", u.Object)
	}
	if config, _, _ := unstructured.NestedString(u.Object, "spec", "config"); config != AttachmentConfig("t1-prod", "default") {
		t.Fatalf("config %q", config)
	}
	refs := u.GetOwnerReferences()
	if len(refs) != 1 || refs[0].Kind != "Subnet" || refs[0].UID != "uid-1" || refs[0].Controller == nil || !*refs[0].Controller || refs[0].BlockOwnerDeletion == nil || !*refs[0].BlockOwnerDeletion {
		t.Fatalf("owner references %+v", refs)
	}
	if u.GetLabels()[LabelManaged] != "true" {
		t.Fatalf("labels %v", u.GetLabels())
	}
}

func TestDHCPv4Options(t *testing.T) {
	cases := map[string]struct {
		mtu     int
		servers []string
		want    string
	}{
		"nothing":      {0, nil, ""},
		"only servers": {0, []string{"1.1.1.1"}, "dns_server=1.1.1.1"},
		"only mtu":     {1500, nil, "mtu=1500"},
		"one server":   {1500, []string{"1.1.1.1"}, "mtu=1500,dns_server=1.1.1.1"},
		"two servers":  {9000, []string{"1.1.1.1", "8.8.8.8"}, "mtu=9000,dns_server=1.1.1.1;8.8.8.8"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := DHCPv4Options(tc.mtu, tc.servers); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}
