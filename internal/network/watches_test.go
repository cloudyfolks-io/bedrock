package network

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

func request(namespace, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}}
}

func TestOwnerRequestsReadsOwnerAnnotations(t *testing.T) {
	obj := fabric.OvnEip(fabric.Meta{Name: "e", Annotations: map[string]string{AnnotationOwnerNamespace: "ns", AnnotationOwnerName: "ip1", AnnotationOwnerUID: "u"}}, "s", "")
	got := OwnerRequests(obj)
	if len(got) != 1 || got[0] != request("ns", "ip1") {
		t.Fatalf("requests %v", got)
	}
}

func TestOwnerRequestsIgnoresObjectsWithoutOwner(t *testing.T) {
	if got := OwnerRequests(fabric.OvnEip(fabric.Meta{Name: "e"}, "s", "")); len(got) != 0 {
		t.Fatalf("requests %v", got)
	}
}

func subnetOfNetwork(namespace, name, network, zone string) networkv1.Subnet {
	return networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: networkv1.SubnetSpec{NetworkRef: network, DNSZoneRef: zone}}
}

func TestNetworkOfSubnetUsesNetworkRef(t *testing.T) {
	got := NetworkOfSubnet(subnetOfNetwork("ns", "s", "net1", ""))
	if len(got) != 1 || got[0] != request("", "net1") {
		t.Fatalf("requests %v", got)
	}
}

func TestSubnetsOfNetworkSelectsByNetworkRef(t *testing.T) {
	subnets := []networkv1.Subnet{subnetOfNetwork("a", "one", "net1", ""), subnetOfNetwork("b", "two", "net2", ""), subnetOfNetwork("c", "three", "net1", "")}
	got := SubnetsOfNetwork(subnets, "net1")
	if len(got) != 2 || got[0] != request("a", "one") || got[1] != request("c", "three") {
		t.Fatalf("requests %v", got)
	}
}

func TestZonesOfSubnetUsesNamespaceAndRef(t *testing.T) {
	got := ZonesOfSubnet(subnetOfNetwork("ns", "s", "net1", "internal"))
	if len(got) != 1 || got[0] != request("ns", "internal") {
		t.Fatalf("requests %v", got)
	}
	if len(ZonesOfSubnet(subnetOfNetwork("ns", "s", "net1", ""))) != 0 {
		t.Fatal("no reference, no request")
	}
}

func TestSecurityGroupsOfNamespaceListsAll(t *testing.T) {
	groups := []networkv1.SecurityGroup{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "a"}}, {ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "b"}}}
	if got := SecurityGroupsOfNamespace(groups); len(got) != 2 || got[1] != request("ns", "b") {
		t.Fatalf("requests %v", got)
	}
}

func TestReferrersOfGroup(t *testing.T) {
	groups := []networkv1.SecurityGroup{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "db"}, Spec: networkv1.SecurityGroupSpec{Ingress: []networkv1.SecurityGroupRule{{SecurityGroupRef: "web"}}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "cache"}, Spec: networkv1.SecurityGroupSpec{Egress: []networkv1.SecurityGroupRule{{SecurityGroupRef: "web"}}}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "other"}},
	}
	got := ReferrersOfGroup(groups, "web")
	if len(got) != 2 || got[0] != request("ns", "db") || got[1] != request("ns", "cache") {
		t.Fatalf("requests %v", got)
	}
}

func TestGroupsOfVirtualMachineListsEveryGroup(t *testing.T) {
	vm := virtualMachineUsing("ns", "vm1", "web", "db")
	vm.Spec.Networks = append(vm.Spec.Networks, computev1.VMNetwork{SubnetRef: "x", SecurityGroups: []string{"web", "cache"}})
	got := GroupsOfVirtualMachine(*vm)
	if len(got) != 3 {
		t.Fatalf("requests %v", got)
	}
}

func elasticIPAt(namespace, name, provider, address string) networkv1.ElasticIP {
	return networkv1.ElasticIP{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(namespace + name)}, Spec: networkv1.ElasticIPSpec{ProviderNetwork: provider, Address: address}}
}

func TestAddressWaitersSelectsElasticIPsAskingForTheSameAddress(t *testing.T) {
	gone := elasticIPAt("a", "old", "public", "192.0.2.50")
	all := []networkv1.ElasticIP{
		gone, elasticIPAt("b", "young", "public", "192.0.2.50"), elasticIPAt("c", "other-address", "public", "192.0.2.51"),
		elasticIPAt("d", "other-network", "backup", "192.0.2.50"), elasticIPAt("e", "floating", "public", ""),
	}
	got := AddressWaiters(all, gone)
	if len(got) != 1 || got[0] != request("b", "young") {
		t.Fatalf("requests %v", got)
	}
}

func TestAddressWaitersUsesTheAllocatedAddressOfTheGoneElasticIP(t *testing.T) {
	gone := elasticIPAt("a", "old", "public", "")
	gone.Status.Address = "192.0.2.60"
	got := AddressWaiters([]networkv1.ElasticIP{elasticIPAt("b", "young", "public", "192.0.2.60")}, gone)
	if len(got) != 1 {
		t.Fatalf("requests %v", got)
	}
}

func TestTargetWaitersSelectsElasticIPsOnTheSameTarget(t *testing.T) {
	gone := elasticIPAt("a", "old", "public", "")
	gone.Spec.Target = &networkv1.ElasticIPTarget{Kind: "VirtualMachine", Name: "vm1"}
	same := elasticIPAt("a", "young", "public", "")
	same.Spec.Target = &networkv1.ElasticIPTarget{Kind: "VirtualMachine", Name: "vm1"}
	other := elasticIPAt("a", "other", "public", "")
	other.Spec.Target = &networkv1.ElasticIPTarget{Kind: "VirtualMachine", Name: "vm2"}
	elsewhere := elasticIPAt("b", "elsewhere", "public", "")
	elsewhere.Spec.Target = &networkv1.ElasticIPTarget{Kind: "VirtualMachine", Name: "vm1"}
	got := HolderWaiters([]networkv1.ElasticIP{gone, same, other, elsewhere, elasticIPAt("a", "bare", "public", "")}, gone)
	if len(got) != 1 || got[0] != request("a", "young") {
		t.Fatalf("requests %v", got)
	}
}
