package release

import (
	"context"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VarControlReplicas is the replica count of the leader-elected control
// components. It is not a substitution: SetControlReplicas applies it.
const VarControlReplicas = "BEDROCK_CONTROL_REPLICAS"

const (
	controlPlaneRoleLabel = "bedrock.cloudyfolks.io/role-control-plane"
	HAControllers         = 3
	HAReplicas            = 2
)

// ControlComponent is a workload whose second replica is safe: a Deployment
// with leader election or without state, or a Prometheus or Alertmanager
// whose operator runs every replica on its own volume. Its spec.replicas sets
// the count.
type ControlComponent struct {
	Kind      string
	Namespace string
	Name      string
}

const (
	KindDeployment   = "Deployment"
	KindPrometheus   = "Prometheus"
	KindAlertmanager = "Alertmanager"
)

// ControlComponents run with two replicas once the cluster has three
// controllers. Each has a PodDisruptionBudget of maxUnavailable 1 with the
// eviction policy AlwaysAllow, so a single replica never blocks a drain.
//
// Not listed, on purpose: the Rook operator and the nmstate operator run
// without leader election, so a second replica would reconcile at the same
// time as the first. CDI scales its own Deployments from the CDI resource
// (see the operator's virtualization addon).
var ControlComponents = []ControlComponent{
	{KindDeployment, SystemNamespace, "bedrock-operator"},
	{KindDeployment, "cert-manager", "cert-manager"},
	{KindDeployment, "cert-manager", "cert-manager-webhook"},
	{KindDeployment, "cert-manager", "cert-manager-cainjector"},
	{KindDeployment, "kube-system", "monitoring-metrics-server"},
	{KindDeployment, "cdi", "cdi-operator"},
	{KindPrometheus, "monitoring", "kube-prometheus-stack-prometheus"},
	{KindAlertmanager, "monitoring", "kube-prometheus-stack-alertmanager"},
}

// ControlComponentGVK is the type of a control component.
func ControlComponentGVK(kind string) schema.GroupVersionKind {
	if kind == KindDeployment {
		return schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: kind}
	}
	return schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: kind}
}

// ControlReplicas is 2 with three or more controllers and 1 below. One or
// two hosts keep a single replica, as before.
func ControlReplicas(controllers int) int {
	if controllers >= HAControllers {
		return HAReplicas
	}
	return 1
}

// ControlPlaneNodes counts the Nodes with the control-plane role label.
func ControlPlaneNodes(ctx context.Context, c client.Reader) (int, error) {
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabels{controlPlaneRoleLabel: "true"}); err != nil {
		return 0, err
	}
	return len(nodes.Items), nil
}

// IsControlComponent reports whether obj is one of the control components.
func IsControlComponent(obj *unstructured.Unstructured) bool {
	return slices.Contains(ControlComponents, ControlComponent{obj.GetKind(), obj.GetNamespace(), obj.GetName()})
}

// SetControlReplicas sets the replicas of the control components to
// vars[VarControlReplicas]. Without the var the bundle keeps its values.
func SetControlReplicas(bundle Bundle, vars map[string]string) Bundle {
	replicas, err := strconv.ParseInt(vars[VarControlReplicas], 10, 64)
	if err != nil || replicas < 1 {
		return bundle
	}
	out := bundle
	out.Groups = make([]Group, len(bundle.Groups))
	for i, group := range bundle.Groups {
		out.Groups[i] = group
		if !slices.ContainsFunc(group.Objects, IsControlComponent) {
			continue
		}
		out.Groups[i].Objects = make([]*unstructured.Unstructured, len(group.Objects))
		for j, obj := range group.Objects {
			if !IsControlComponent(obj) {
				out.Groups[i].Objects[j] = obj
				continue
			}
			copied := obj.DeepCopy()
			_ = unstructured.SetNestedField(copied.Object, replicas, "spec", "replicas")
			out.Groups[i].Objects[j] = copied
		}
	}
	return out
}
