package operator

import (
	"maps"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	sigyaml "sigs.k8s.io/yaml"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func TestRoleLabels(t *testing.T) {
	labels := RoleLabels([]string{v1alpha1.RoleControlPlane, v1alpha1.RoleFabricGateway})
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
	taints := RoleTaints([]string{v1alpha1.RoleControlPlane})
	if len(taints) != 1 || taints[0].Key != "bedrock.cloudyfolks.io/no-workload" || taints[0].Effect != corev1.TaintEffectNoSchedule {
		t.Fatalf("taints %v", taints)
	}
	if len(RoleTaints([]string{v1alpha1.RoleWorkload})) != 0 {
		t.Fatal("workload node must have no taint")
	}
}

func TestApplyRolesIsIdempotentAndClears(t *testing.T) {
	node := &corev1.Node{}
	node.Labels = map[string]string{"kubernetes.io/hostname": "n1", "bedrock.cloudyfolks.io/role-ceph-osd": "true"}
	changed := ApplyRoles(node, []string{v1alpha1.RoleWorkload}, false)
	if !changed {
		t.Fatal("first apply must report a change")
	}
	if _, ok := node.Labels["bedrock.cloudyfolks.io/role-ceph-osd"]; ok {
		t.Fatal("stale role label must be cleared")
	}
	if node.Labels["kubernetes.io/hostname"] != "n1" {
		t.Fatal("foreign labels must be kept")
	}
	if ApplyRoles(node, []string{v1alpha1.RoleWorkload}, false) {
		t.Fatal("second apply must report no change")
	}
}

func TestApplyRolesTaintOrderIsIgnored(t *testing.T) {
	node := &corev1.Node{}
	node.Spec.Taints = []corev1.Taint{
		{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
		{Key: "bedrock.cloudyfolks.io/no-workload", Effect: corev1.TaintEffectNoSchedule},
	}
	ApplyRoles(node, []string{v1alpha1.RoleControlPlane}, false)

	node.Spec.Taints = []corev1.Taint{
		{Key: "bedrock.cloudyfolks.io/no-workload", Effect: corev1.TaintEffectNoSchedule},
		{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
	}
	if ApplyRoles(node, []string{v1alpha1.RoleControlPlane}, false) {
		t.Fatal("reordered taints must not report a change")
	}
}

func TestApplyRolesGatewayLabelFollowsTheRole(t *testing.T) {
	node := &corev1.Node{}
	if !ApplyRoles(node, []string{v1alpha1.RoleWorkload, v1alpha1.RoleFabricGateway}, false) {
		t.Fatal("adding the role must report a change")
	}
	if node.Labels[roles.FabricGWLabel] != "true" {
		t.Fatalf("gateway label missing: %v", node.Labels)
	}
	if !ApplyRoles(node, []string{v1alpha1.RoleWorkload}, false) {
		t.Fatal("removing the role must report a change")
	}
	if _, ok := node.Labels[roles.FabricGWLabel]; ok {
		t.Fatalf("gateway label must go with the role: %v", node.Labels)
	}
}

func TestApplyNetworkManagerFollowsTheInventory(t *testing.T) {
	node := &corev1.Node{}
	if !ApplyNetworkManager(node, false) || node.Labels[v1alpha1.LabelNetworkManager] != "false" {
		t.Fatalf("labels %v", node.Labels)
	}
	if ApplyNetworkManager(node, false) {
		t.Fatal("a second apply must report no change")
	}
	if !ApplyNetworkManager(node, true) || node.Labels[v1alpha1.LabelNetworkManager] != "true" {
		t.Fatalf("labels %v", node.Labels)
	}
	if ApplyRoles(node, []string{v1alpha1.RoleWorkload}, true) && node.Labels[v1alpha1.LabelNetworkManager] != "true" {
		t.Fatal("ApplyRoles must keep the NetworkManager label")
	}
	if ApplyNetworkManager(node, true) {
		t.Fatal("ApplyRoles and ApplyNetworkManager must not undo each other")
	}
}

// The NMState object puts the nmstate handler only on managed Nodes whose
// host runs NetworkManager. On the 3-node lab it crash-looped on an Ubuntu
// host with systemd-networkd ("org.freedesktop.NetworkManager was not
// provided").
func TestNMStateHandlerNeedsAManagedNodeWithNetworkManager(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("..", "..", "manifests", "30-nmstate", "60-nmstate.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var nmstate struct {
		Kind string
		Spec struct {
			NodeSelector map[string]string `json:"nodeSelector"`
		}
	}
	if err := sigyaml.Unmarshal(body, &nmstate); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{v1alpha1.LabelManaged: "true", v1alpha1.LabelNetworkManager: "true"}
	if nmstate.Kind != "NMState" || !maps.Equal(nmstate.Spec.NodeSelector, want) {
		t.Fatalf("NMState %+v, want the node selector %v", nmstate, want)
	}
}
