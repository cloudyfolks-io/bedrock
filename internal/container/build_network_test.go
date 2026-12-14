package container

import (
	"context"
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

func managedBuildSubnet() *unstructured.Unstructured {
	return fabric.Subnet(fabric.Meta{Name: network.EgressManagedSubnetName}, fabric.SubnetSpec{
		Vpc: network.EgressVpcName, CIDR: "100.88.0.0/16", Gateway: "100.88.0.1",
		Provider: network.SubnetProvider(network.EgressAttachmentNamespace, network.EgressAttachmentName),
	})
}

func buildNetworkClient(t *testing.T) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&v1alpha1.Build{}, &v1alpha1.Addon{}, &v1alpha1.Network{}, &v1alpha1.Subnet{}, managedBuildSubnet()).Build()
}

func seedBuildWithoutNetwork(t *testing.T, c client.Client) string {
	t.Helper()
	ns := uniqueNamespace(t, c)
	ensureRuntimeClass(t, c, "kata")
	setKataAddon(t, c, metav1.ConditionTrue)
	createBuildSecrets(t, c, ns)
	return ns
}

func withoutSubnet(s *v1alpha1.BuildSpec) { s.Network.SubnetRef = "" }

func TestBuildWithoutSubnetUsesManagedEgress(t *testing.T) {
	c := buildNetworkClient(t)
	ns := seedBuildWithoutNetwork(t, c)
	createObject(t, c, managedBuildSubnet())
	must(t, fabrictest.MarkSubnetReady(context.Background(), c, network.EgressManagedSubnetName))
	setSetting(t, c, "network.tenant-management.enabled", "true")
	setSetting(t, c, "network.services.resolver", "100.66.0.53")
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	createBuild(t, c, ns, "shop", withoutSubnet)
	reconcileBuild(t, newBuildReconciler(c), ns, "shop")
	pod := getJob(t, c, ns, "shop").Spec.Template
	want := map[string]string{
		"v1.multus-cni.io/default-network":                                "kube-system/egress-managed",
		"egress-managed.kube-system.fabric.cloudyfolks.io/logical_switch": "bedrock-egress-managed",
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
	createBuild(t, c, ns, "shop", withoutSubnet)
	r := newBuildReconciler(c)
	requireGate := func(reason string) {
		t.Helper()
		reconcileBuild(t, r, ns, "shop")
		build := getBuild(t, c, ns, "shop")
		requireBuildState(t, build, v1alpha1.BuildPhasePending, reason)
		if !meta.IsStatusConditionFalse(build.Status.Conditions, v1alpha1.ConditionReady) {
			t.Fatalf("conditions %+v", build.Status.Conditions)
		}
		requireNoJob(t, c, ns, "shop")
	}
	requireGate(ReasonManagedEgressNotConfigured)
	createObject(t, c, managedBuildSubnet())
	requireGate(ReasonManagedEgressNotConfigured)
	must(t, fabrictest.MarkSubnetReady(context.Background(), c, network.EgressManagedSubnetName))
	requireGate(ReasonNoDNSServers)
	setSetting(t, c, "network.services.resolver", "100.66.0.53")
	reconcileBuild(t, r, ns, "shop")
	dns := getJob(t, c, ns, "shop").Spec.Template.Spec.DNSConfig
	if dns == nil || !slices.Equal(dns.Nameservers, []string{"100.66.0.53"}) {
		t.Fatalf("dns %+v", dns)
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
	requireBuildState(t, getBuild(t, c, ns, "shop"), v1alpha1.BuildPhasePending, ReasonWaitingForDefaultGroup)
	ensureDefaultGroup(t, c, ns)
	reconcileBuild(t, r, ns, "shop")
	pod := getJob(t, c, ns, "shop").Spec.Template
	want := network.PodAttachment(network.NIC{Namespace: ns, Subnet: "default"})
	if !maps.Equal(pod.Annotations, want.Annotations) {
		t.Fatalf("annotations %v, want %v", pod.Annotations, want.Annotations)
	}
}
