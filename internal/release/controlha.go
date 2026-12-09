package release

import (
	"context"
	"slices"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// ControlComponent is a Deployment that runs with leader election, so a
// second replica is a hot standby.
type ControlComponent struct {
	Namespace string
	Name      string
}

// ControlComponents run with two replicas once the cluster has three
// controllers. Each has a PodDisruptionBudget of maxUnavailable 1 with the
// eviction policy AlwaysAllow, so a single replica never blocks a drain.
var ControlComponents = []ControlComponent{
	{SystemNamespace, "bedrock-operator"},
	{"cert-manager", "cert-manager"},
	{"cert-manager", "cert-manager-webhook"},
	{"cert-manager", "cert-manager-cainjector"},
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

func isControlComponent(obj *unstructured.Unstructured) bool {
	return obj.GetKind() == "Deployment" && slices.Contains(ControlComponents, ControlComponent{obj.GetNamespace(), obj.GetName()})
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
		if !slices.ContainsFunc(group.Objects, isControlComponent) {
			continue
		}
		out.Groups[i].Objects = make([]*unstructured.Unstructured, len(group.Objects))
		for j, obj := range group.Objects {
			if !isControlComponent(obj) {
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
