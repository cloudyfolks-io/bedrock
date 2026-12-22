package operator

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func TestRoleLabels(t *testing.T) {
	labels := RoleLabels([]string{platformv1.RoleControlPlane, platformv1.RoleFabricGateway})
	if labels["bedrock.cloudyfolks.io/role-control-plane"] != "true" {
		t.Fatal("control-plane label missing")
	}
	if labels["fabric.cloudyfolks.io/external-gw"] != "true" || labels["fabric/role"] != "master" {
		t.Fatal("fabric labels missing")
	}
	if _, ok := labels["bedrock.cloudyfolks.io/role-workload"]; ok {
		t.Fatal("workload label must be absent")
	}
}

func TestRoleTaintsWithoutWorkload(t *testing.T) {
	taints := RoleTaints([]string{platformv1.RoleControlPlane})
	if len(taints) != 1 || taints[0].Key != "bedrock.cloudyfolks.io/no-workload" || taints[0].Effect != corev1.TaintEffectNoSchedule {
		t.Fatalf("taints %v", taints)
	}
	if len(RoleTaints([]string{platformv1.RoleWorkload})) != 0 {
		t.Fatal("workload node must have no taint")
	}
}

func TestApplyRolesIsIdempotentAndClears(t *testing.T) {
	node := &corev1.Node{}
	node.Labels = map[string]string{"kubernetes.io/hostname": "n1", "bedrock.cloudyfolks.io/role-ceph-osd": "true"}
	changed := ApplyRoles(node, []string{platformv1.RoleWorkload}, false)
	if !changed {
		t.Fatal("first apply must report a change")
	}
	if _, ok := node.Labels["bedrock.cloudyfolks.io/role-ceph-osd"]; ok {
		t.Fatal("stale role label must be cleared")
	}
	if node.Labels["kubernetes.io/hostname"] != "n1" {
		t.Fatal("foreign labels must be kept")
	}
	if ApplyRoles(node, []string{platformv1.RoleWorkload}, false) {
		t.Fatal("second apply must report no change")
	}
}

func TestApplyRolesTaintOrderIsIgnored(t *testing.T) {
	node := &corev1.Node{}
	node.Spec.Taints = []corev1.Taint{
		{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
		{Key: "bedrock.cloudyfolks.io/no-workload", Effect: corev1.TaintEffectNoSchedule},
	}
	ApplyRoles(node, []string{platformv1.RoleControlPlane}, false)

	node.Spec.Taints = []corev1.Taint{
		{Key: "bedrock.cloudyfolks.io/no-workload", Effect: corev1.TaintEffectNoSchedule},
		{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
	}
	if ApplyRoles(node, []string{platformv1.RoleControlPlane}, false) {
		t.Fatal("reordered taints must not report a change")
	}
}

func TestApplyRolesGatewayLabelFollowsTheRole(t *testing.T) {
	node := &corev1.Node{}
	if !ApplyRoles(node, []string{platformv1.RoleWorkload, platformv1.RoleFabricGateway}, false) {
		t.Fatal("adding the role must report a change")
	}
	if node.Labels[roles.FabricGWLabel] != "true" {
		t.Fatalf("gateway label missing: %v", node.Labels)
	}
	if !ApplyRoles(node, []string{platformv1.RoleWorkload}, false) {
		t.Fatal("removing the role must report a change")
	}
	if _, ok := node.Labels[roles.FabricGWLabel]; ok {
		t.Fatalf("gateway label must go with the role: %v", node.Labels)
	}
}
