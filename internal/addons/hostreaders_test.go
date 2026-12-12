package addons

import (
	"os"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func threeNodes() []corev1.Node {
	var nodes []corev1.Node
	for _, address := range []string{"10.0.0.13", "10.0.0.11", "10.0.0.12"} {
		nodes = append(nodes, corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-" + address},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}}},
		})
	}
	return nodes
}

// The release policy bedrock-metrics-readers admits the join network, which
// host traffic to a pod on another node does not come from. The companion
// admits every node of a 3-node cluster and selects exactly the same pods,
// so it isolates no pod that the release policy leaves open.
func TestHostReadersPolicyAdmitsEveryNodeOfAMultiNodeCluster(t *testing.T) {
	policy := HostReadersPolicy(release.HostSources(threeNodes()))
	if policy.Namespace != "monitoring" || policy.Name != "bedrock-metrics-readers-hosts" {
		t.Fatalf("policy %s/%s", policy.Namespace, policy.Name)
	}
	if len(policy.Spec.Ingress) != 1 || len(policy.Spec.Ingress[0].Ports) != 0 {
		t.Fatalf("ingress %+v", policy.Spec.Ingress)
	}
	var blocks []string
	for _, peer := range policy.Spec.Ingress[0].From {
		if peer.IPBlock == nil || peer.PodSelector != nil || peer.NamespaceSelector != nil || len(peer.IPBlock.Except) != 0 {
			t.Fatalf("peer %+v", peer)
		}
		blocks = append(blocks, peer.IPBlock.CIDR)
	}
	if want := []string{"10.0.0.11/32", "10.0.0.12/32", "10.0.0.13/32"}; !slices.Equal(blocks, want) {
		t.Fatalf("blocks %v, want %v", blocks, want)
	}
	if !slices.Equal(policy.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Fatalf("policyTypes %v", policy.Spec.PolicyTypes)
	}

	raw, err := os.ReadFile("../../manifests/71-kube-prometheus-stack/15-reader-policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var readers networkingv1.NetworkPolicy
	if err := sigyaml.Unmarshal(raw, &readers); err != nil {
		t.Fatal(err)
	}
	if readers.Name != "bedrock-metrics-readers" || readers.Namespace != policy.Namespace || !equality.Semantic.DeepEqual(readers.Spec.PodSelector, policy.Spec.PodSelector) {
		t.Fatalf("the companion selects %+v in %s, the release policy %+v in %s", policy.Spec.PodSelector, policy.Namespace, readers.Spec.PodSelector, readers.Namespace)
	}
}
