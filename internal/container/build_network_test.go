package container

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

func managedBuildSubnet() *unstructured.Unstructured {
	return fabric.Subnet(fabric.Meta{
		Name: network.EgressManagedSubnetName, Labels: map[string]string{network.LabelComponent: network.ComponentUnderlay},
	}, fabric.SubnetSpec{
		Vpc: network.EgressVpcName, CIDR: "100.88.0.0/16", Gateway: "100.88.0.1",
		Provider: network.SubnetProvider(network.EgressAttachmentNamespace, network.EgressAttachmentName),
	})
}

func setBuildEgressSettings(t *testing.T, c client.Client) {
	t.Helper()
	setSetting(t, c, "network.eip-mode", "bgp")
	setSetting(t, c, "network.provider-networks", `[
		{"name":"transit","interface":"b","vlan":30,"cidr":"100.65.0.0/16","gateway":"100.65.0.1"},
		{"name":"public","interface":"b","cidr":"198.51.100.0/24","gateway":"198.51.100.1","excludeIPs":["198.51.100.9"]},
		{"name":"services","role":"services","interface":"b","vlan":20,"cidr":"100.66.0.0/15","gateway":"100.66.0.1","excludeIPs":["100.66.0.1..100.66.0.255","100.67.0.0..100.67.255.254"]}
	]`)
	setSetting(t, c, "network.bgp.transit-network", "transit")
	setSetting(t, c, "network.bgp.local-asn", "65001")
	setSetting(t, c, "network.bgp.peers", "10.0.0.1@65000")
	setSetting(t, c, "network.services.provider-network", "services")
	setSetting(t, c, "network.services.identity-range", "100.67.0.0/24")
	setSetting(t, c, "network.egress.addresses", "198.51.100.9")
	setSetting(t, c, "network.egress.provider-network", "public")
	setSetting(t, c, "network.egress.router-address", "100.66.0.2")
	setSetting(t, c, "network.egress.vrf-id", "1201")
}

func buildNetworkClient(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&computev1.Build{}, &platformv1.Addon{}, &networkv1.Network{}, &networkv1.Subnet{}, managedBuildSubnet(),
			buildNetworkObject(fabric.VpcGVK), buildNetworkObject(fabric.OvnEipGVK), buildNetworkObject(fabric.OvnSnatRuleGVK)).Build()
}

func seedBuildRouter(t *testing.T, c client.Client, pending string) {
	t.Helper()
	ctx := t.Context()
	cfg, err := network.LoadConfig(ctx, c)
	must(t, err)
	transit := network.ExternalSubnetName(cfg.BGP.Transit)
	name := network.ServicesPortName(network.EgressVpcName, transit)
	createObject(t, c, fabric.OvnEipLRP(fabric.Meta{Name: name}, transit))
	if name != pending {
		must(t, fabrictest.MarkEipAllocated(ctx, c, name, "100.65.0.2"))
	}
	for _, obj := range network.EgressObjects(cfg) {
		switch obj.GroupVersionKind() {
		case fabric.VpcGVK, fabric.OvnEipGVK, fabric.OvnSnatRuleGVK:
			createObject(t, c, obj)
		default:
			continue
		}
		if obj.GetName() == pending {
			continue
		}
		switch obj.GroupVersionKind() {
		case fabric.VpcGVK:
			must(t, fabrictest.MarkVpcStandby(ctx, c, obj.GetName()))
			must(t, fabrictest.SetVpcSubnets(ctx, c, obj.GetName(), network.EgressManagedSubnetName))
		case fabric.OvnEipGVK:
			address, _, err := unstructured.NestedString(obj.Object, "spec", "v4Ip")
			must(t, err)
			must(t, fabrictest.MarkEipAllocated(ctx, c, obj.GetName(), address))
		case fabric.OvnSnatRuleGVK:
			must(t, fabrictest.MarkSnatRuleReady(ctx, c, obj.GetName()))
		}
	}
}

func buildWorkloadSubnet(t *testing.T, c client.Client) *unstructured.Unstructured {
	t.Helper()
	cfg, err := network.LoadConfig(t.Context(), c)
	must(t, err)
	for _, subnet := range network.TenantManagementSubnets(cfg, network.DefaultClusterRanges()) {
		if subnet.GetName() == network.TenantWorkloadSubnet {
			return subnet
		}
	}
	t.Fatal("missing tenant workload subnet")
	return nil
}

func seedBuildWithoutNetwork(t *testing.T, c client.Client) string {
	t.Helper()
	ns := uniqueNamespace(t, c)
	setSetting(t, c, SettingBuildEnabled, "true")
	ensureRuntimeClass(t, c, "kata")
	setKataAddon(t, c, metav1.ConditionTrue)
	createBuildSecrets(t, c, ns)
	return ns
}

func withoutSubnet(s *computev1.BuildSpec) { s.Network.SubnetRef = "" }

func requireBuildGate(t *testing.T, r *BuildReconciler, ns, name, reason, message string) {
	t.Helper()
	reconcileBuild(t, r, ns, name)
	build := getBuild(t, r.Client, ns, name)
	requireBuildState(t, build, computev1.BuildPhasePending, reason)
	ready := meta.FindStatusCondition(build.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, message) {
		t.Fatalf("ready %+v, want false with %q", ready, message)
	}
	requireNoJob(t, r.Client, ns, name)
}

func TestBuildWithoutSubnetUsesManagedEgress(t *testing.T) {
	c := buildNetworkClient(t)
	ns := seedBuildWithoutNetwork(t, c)
	setBuildEgressSettings(t, c)
	createObject(t, c, managedBuildSubnet())
	must(t, fabrictest.MarkSubnetReady(context.Background(), c, network.EgressManagedSubnetName))
	createObject(t, c, &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{ManagementCIDR: "192.0.2.0/24"}})
	setSetting(t, c, "network.tenant-management.enabled", "true")
	setSetting(t, c, "network.services.resolver", "100.66.0.53")
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	seedBuildRouter(t, c, "")
	createBuild(t, c, ns, "shop", withoutSubnet)
	r := newBuildReconciler(c)
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, network.TenantWorkloadSubnet)
	createObject(t, c, buildWorkloadSubnet(t, c))
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, "not ready")
	must(t, fabrictest.MarkSubnetReady(t.Context(), c, network.TenantWorkloadSubnet))
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, "kube-system/vpc")
	createObject(t, c, network.VPCAttachment())
	reconcileBuild(t, r, ns, "shop")
	pod := getJob(t, c, ns, "shop").Spec.Template
	if pod.Labels[network.NetworkClassLabel] != network.NetworkClassWorkload || pod.Labels[commonv1.LabelKind] != BuildKind {
		t.Fatalf("labels %v", pod.Labels)
	}
	const eth0 = "fabric.cloudyfolks.io/"
	const net1 = "vpc.kube-system.fabric.cloudyfolks.io/"
	want := map[string]string{
		"k8s.v1.cni.cncf.io/networks": "kube-system/vpc",
		eth0 + "logical_switch":       "tenant-workload",
		eth0 + "port_security":        "true",
		eth0 + "default_route":        "false",
		eth0 + "routes":               `[{"dst":"192.0.2.0/24","gw":"100.72.0.1"},{"dst":"100.64.0.0/16","gw":"100.72.0.1"},{"dst":"10.16.0.0/16","gw":"100.72.0.1"}]`,
		net1 + "logical_switch":       "bedrock-egress-managed",
		net1 + "port_security":        "true",
		net1 + "default_route":        "true",
	}
	if !maps.Equal(pod.Annotations, want) {
		t.Fatalf("annotations %v, want %v", pod.Annotations, want)
	}
	if pod.Spec.DNSPolicy != corev1.DNSNone || pod.Spec.DNSConfig == nil || !slices.Equal(pod.Spec.DNSConfig.Nameservers, []string{"10.100.0.2"}) {
		t.Fatalf("dns %s %+v", pod.Spec.DNSPolicy, pod.Spec.DNSConfig)
	}
}

func TestBuildWithoutSubnetWaitsForEgress(t *testing.T) {
	c := buildNetworkClient(t)
	ns := seedBuildWithoutNetwork(t, c)
	setBuildEgressSettings(t, c)
	createBuild(t, c, ns, "shop", withoutSubnet)
	r := newBuildReconciler(c)
	setSetting(t, c, SettingBuildEnabled, "false")
	requireBuildGate(t, r, ns, "shop", ReasonBuildDisabled, SettingBuildEnabled)
	setSetting(t, c, SettingBuildEnabled, "true")
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, "bedrock-egress-managed")
	createObject(t, c, managedBuildSubnet())
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, "not ready")
	must(t, fabrictest.MarkSubnetReady(context.Background(), c, network.EgressManagedSubnetName))
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, "kube-system/egress-managed")
	createObject(t, c, network.EgressAttachment(network.Config{}))
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, network.EgressVpcName)
	const rule = "bedrock-egress-snat-100-67-0-0-26-198-51-100-9"
	seedBuildRouter(t, c, rule)
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, rule)
	must(t, fabrictest.MarkSnatRuleReady(t.Context(), c, rule))
	const port = "bedrock-egress-provider-services"
	must(t, fabrictest.MarkEipAllocated(t.Context(), c, port, "100.66.0.3"))
	requireBuildGate(t, r, ns, "shop", ReasonManagedEgressNotConfigured, port)
	must(t, fabrictest.MarkEipAllocated(t.Context(), c, port, "100.66.0.2"))
	requireBuildGate(t, r, ns, "shop", ReasonNoDNSServers, "network.dns-servers")
	setSetting(t, c, "network.services.resolver", "100.66.0.53")
	reconcileBuild(t, r, ns, "shop")
	pod := getJob(t, c, ns, "shop").Spec.Template
	want := map[string]string{
		"v1.multus-cni.io/default-network":                                "kube-system/egress-managed",
		"egress-managed.kube-system.fabric.cloudyfolks.io/logical_switch": "bedrock-egress-managed",
		"egress-managed.kube-system.fabric.cloudyfolks.io/port_security":  "true",
	}
	if _, ok := pod.Labels[network.NetworkClassLabel]; ok || !maps.Equal(pod.Annotations, want) {
		t.Fatalf("labels %v, annotations %v, want no class and %v", pod.Labels, pod.Annotations, want)
	}
	dns := pod.Spec.DNSConfig
	if dns == nil || !slices.Equal(dns.Nameservers, []string{"100.66.0.53"}) {
		t.Fatalf("dns %+v", dns)
	}
}

func TestBuildWithoutSubnetRejectsStaleEgress(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setting  string
		unlabel  string
		deleting string
		message  string
	}{
		{name: "disabled", setting: "network.egress.addresses", message: "network.egress.addresses"},
		{name: "incomplete", setting: "network.egress.router-address", message: "network.egress.router-address"},
		{name: "missing ASN", setting: "network.bgp.local-asn", message: "network.bgp.local-asn"},
		{name: "missing peers", setting: "network.bgp.peers", message: "network.bgp.peers"},
		{name: "deleting VPC attachment", deleting: network.VPCAttachmentName, message: "kube-system/vpc"},
		{name: "deleting workload subnet", deleting: network.TenantWorkloadSubnet, message: network.TenantWorkloadSubnet},
		{name: "foreign subnet", unlabel: network.EgressManagedSubnetName, message: network.LabelComponent},
		{name: "deleting subnet", deleting: network.EgressManagedSubnetName, message: "being deleted"},
		{name: "foreign attachment", unlabel: network.EgressAttachmentName, message: network.LabelComponent},
		{name: "deleting attachment", deleting: network.EgressAttachmentName, message: "being deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := buildNetworkClient(t)
			setBuildEgressSettings(t, c)
			setSetting(t, c, "network.services.resolver", "100.66.0.53")
			seedBuildRouter(t, c, "")
			if tc.setting != "" {
				setSetting(t, c, tc.setting, "")
			}
			objects := []*unstructured.Unstructured{managedBuildSubnet(), network.EgressAttachment(network.Config{})}
			if tc.deleting == network.VPCAttachmentName || tc.deleting == network.TenantWorkloadSubnet {
				setSetting(t, c, "network.tenant-management.enabled", "true")
				objects = append(objects, network.VPCAttachment(), buildWorkloadSubnet(t, c))
			}
			for _, obj := range objects {
				if obj.GetName() == tc.unlabel {
					obj.SetLabels(nil)
				}
				if obj.GetName() == tc.deleting {
					obj.SetFinalizers([]string{"example.com/hold"})
				}
				createObject(t, c, obj)
				if obj.GroupVersionKind() == fabric.SubnetGVK {
					must(t, fabrictest.MarkSubnetReady(t.Context(), c, obj.GetName()))
				}
				if obj.GetName() == tc.deleting {
					must(t, c.Delete(t.Context(), obj))
				}
			}
			_, gate, err := (BuildResolver{Client: c}).managedEgress(t.Context(), BuildInput{})
			must(t, err)
			if gate == nil || gate.Reason != ReasonManagedEgressNotConfigured || !strings.Contains(gate.Message, tc.message) {
				t.Fatalf("gate %+v, want %s with %q", gate, ReasonManagedEgressNotConfigured, tc.message)
			}
		})
	}
}

func TestBuildWithSubnetUnchanged(t *testing.T) {
	c := buildNetworkClient(t)
	ns := seedBuildWithoutNetwork(t, c)
	ensureNetwork(t, c)
	createSubnet(t, c, ns, "default", metav1.ConditionTrue)
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	createBuild(t, c, ns, "shop", noBuildMutation)
	r := newBuildReconciler(c)
	reconcileBuild(t, r, ns, "shop")
	requireBuildState(t, getBuild(t, c, ns, "shop"), computev1.BuildPhasePending, ReasonWaitingForDefaultGroup)
	ensureDefaultGroup(t, c, ns)
	reconcileBuild(t, r, ns, "shop")
	pod := getJob(t, c, ns, "shop").Spec.Template
	want := network.PodAttachment(network.NIC{Namespace: ns, Subnet: "default"})
	if !maps.Equal(pod.Annotations, want.Annotations) {
		t.Fatalf("annotations %v, want %v", pod.Annotations, want.Annotations)
	}
}
