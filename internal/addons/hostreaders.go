package addons

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

// HostReadersPolicyName is the companion of the release policy
// monitoring/bedrock-metrics-readers. That policy admits the join network,
// the source of host traffic to a Service address. This one admits the
// InternalIP of each node, the source of host traffic straight to a pod on
// another node, such as the service proxy of the API server to Prometheus
// and Loki (see release.HostSources). The node list changes after the
// release is rendered, so the operator keeps it.
const HostReadersPolicyName = "bedrock-metrics-readers-hosts"

// HostReadersPolicy admits the host sources to the pods that
// bedrock-metrics-readers selects. It selects no other pod, so it isolates
// none that the release policy leaves open. It must not be applied without
// sources: an ingress rule without peers admits every source.
func HostReadersPolicy(sources []string) *networkingv1.NetworkPolicy {
	peers := make([]networkingv1.NetworkPolicyPeer, 0, len(sources))
	for _, cidr := range sources {
		peers = append(peers, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Namespace: monitoringNamespace, Name: HostReadersPolicyName},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "app.kubernetes.io/name", Operator: metav1.LabelSelectorOpIn, Values: []string{"prometheus", "loki"},
			}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: peers}},
		},
	}
}

func applyHostReaders(ctx context.Context, c client.Client) error {
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return err
	}
	sources := release.HostSources(nodes.Items)
	if len(sources) == 0 {
		stale := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Namespace: monitoringNamespace, Name: HostReadersPolicyName}}
		return client.IgnoreNotFound(c.Delete(ctx, stale))
	}
	return ssa.Apply(ctx, c, HostReadersPolicy(sources), platformv1.AddonsFieldManager)
}
