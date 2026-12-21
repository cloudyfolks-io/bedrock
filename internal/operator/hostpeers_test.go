package operator

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// threeNodes is the shape of a 3-node cluster whose kubelets took the
// address of the default route (10.0.0.0/24) while the management network
// that holds the VIP is another one: Fabric gives host traffic to a pod the
// InternalIP as the source, whatever the management network is.
func threeNodes() []corev1.Node {
	var nodes []corev1.Node
	for name, address := range map[string]string{"e2e-0": "10.0.0.11", "e2e-1": "10.0.0.12", "e2e-2": "10.0.0.13"} {
		nodes = append(nodes, corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}}},
		})
	}
	return nodes
}

func ipBlocks(t *testing.T, rule map[string]any) []string {
	t.Helper()
	from, _, _ := unstructured.NestedSlice(rule, "from")
	var blocks []string
	for _, item := range from {
		if cidr, found, _ := unstructured.NestedString(item.(map[string]any), "ipBlock", "cidr"); found {
			blocks = append(blocks, cidr)
		}
	}
	return blocks
}

// Every policy that admits the join network for host traffic also admits the
// InternalIP of every node, in the same rule and on the same port: the API
// server reaches a pod on another node from its InternalIP.
func TestHostPoliciesAdmitEveryNodeOfAMultiNodeCluster(t *testing.T) {
	in := proxyInput("lab.example", "SelfSigned")
	in.Cluster.Spec.JoinCIDR = "100.96.0.0/16"
	in.Cluster.Spec.ManagementCIDR = "172.31.250.0/24"
	in.HostSources = release.HostSources(threeNodes())
	authn, err := RenderAuthn(in)
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := RenderProxy(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"100.96.0.0/16", "10.0.0.11/32", "10.0.0.12/32", "10.0.0.13/32"}
	checked := 0
	for _, policy := range []*unstructured.Unstructured{findObject(authn.Objects, "NetworkPolicy", "bedrock-authn"), findObject(proxy.Objects, "NetworkPolicy", "bedrock-proxy")} {
		ingress, _, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress")
		for _, item := range ingress {
			rule := item.(map[string]any)
			blocks := ipBlocks(t, rule)
			if len(blocks) == 0 {
				continue
			}
			checked++
			if !slices.Equal(blocks, want) {
				t.Fatalf("%s admits %v, want %v", policy.GetName(), blocks, want)
			}
			ports, _, _ := unstructured.NestedSlice(rule, "ports")
			if len(ports) != 1 || ports[0].(map[string]any)["port"] != "https" {
				t.Fatalf("%s host rule ports %v", policy.GetName(), ports)
			}
		}
	}
	if checked != 2 {
		t.Fatalf("found %d host rules, want one in each policy", checked)
	}
}

// Before any node reports an address the policies still admit the join
// network and nothing wider.
func TestHostPoliciesWithoutNodesAdmitTheJoinNetworkOnly(t *testing.T) {
	out, err := RenderAuthn(authnInput("lab.example", "SelfSigned"))
	if err != nil {
		t.Fatal(err)
	}
	ingress, _, _ := unstructured.NestedSlice(findObject(out.Objects, "NetworkPolicy", "bedrock-authn").Object, "spec", "ingress")
	if blocks := ipBlocks(t, ingress[1].(map[string]any)); !slices.Equal(blocks, []string{"100.64.0.0/16"}) {
		t.Fatalf("blocks %v", blocks)
	}
}
