package operator

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var spreadNow = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

func spreadNode(name string, ready bool, taints ...corev1.Taint) *corev1.Node {
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"kubernetes.io/os": "linux"}},
		Spec:       corev1.NodeSpec{Taints: taints},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}

func authnDeployment(replicas int32) *appsv1.Deployment {
	labels := map[string]string{"app": authnName}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: authnName, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(replicas),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: replicas, UpdatedReplicas: replicas, AvailableReplicas: replicas},
	}
}

func authnPod(name, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: name, Labels: map[string]string{"app": authnName}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func runSpread(t *testing.T, objects ...client.Object) (client.Client, *SpreadReconciler) {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(objects...).WithStatusSubresource(&appsv1.Deployment{}).Build()
	r := &SpreadReconciler{Client: c, Interval: time.Minute, Cooldown: time.Hour, Now: func() time.Time { return spreadNow }}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: release.SystemNamespace, Name: authnName}}); err != nil {
		t.Fatal(err)
	}
	return c, r
}

func podExists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: release.SystemNamespace, Name: name}, &corev1.Pod{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// The two authn replicas of bedrock init run on the first node. Once a second
// node is ready, one of them is evicted so that the scheduler places it there.
func TestSpreadEvictsOneReplicaWhenAllShareANode(t *testing.T) {
	c, r := runSpread(t, authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"),
		spreadNode("e2e-0", true), spreadNode("e2e-1", true), spreadNode("e2e-2", true))
	if podExists(t, c, "authn-b") || !podExists(t, c, "authn-a") {
		t.Fatal("one replica must be evicted, the other must stay")
	}
	var deployment appsv1.Deployment
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: release.SystemNamespace, Name: authnName}, &deployment); err != nil {
		t.Fatal(err)
	}
	if deployment.Annotations[AnnotationSpreadEvicted] != "2026-12-11T08:00:00Z" {
		t.Fatalf("annotations %v", deployment.Annotations)
	}
	// Within the cooldown, a replica that came back to the same node stays.
	if err := c.Create(context.Background(), authnPod("authn-c", "e2e-0")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: release.SystemNamespace, Name: authnName}}); err != nil {
		t.Fatal(err)
	}
	if !podExists(t, c, "authn-c") {
		t.Fatal("the cooldown must stop a second eviction")
	}
}

func TestSpreadLeavesTheReplicasAlone(t *testing.T) {
	importing := corev1.Taint{Key: "bedrock.cloudyfolks.io/images-importing", Effect: corev1.TaintEffectNoSchedule}
	cordoned := spreadNode("e2e-1", true)
	cordoned.Spec.Unschedulable = true
	rolling := authnDeployment(2)
	rolling.Status.UpdatedReplicas = 1
	for name, objects := range map[string][]client.Object{
		"spread over two nodes": {authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-1"), spreadNode("e2e-0", true), spreadNode("e2e-1", true)},
		"single node":           {authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true)},
		"other node not ready":  {authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true), spreadNode("e2e-1", false)},
		"other node importing":  {authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true), spreadNode("e2e-1", true, importing)},
		"other node cordoned":   {authnDeployment(2), authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true), cordoned},
		"rollout in progress":   {rolling, authnPod("authn-a", "e2e-0"), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true), spreadNode("e2e-1", true)},
		"one replica":           {authnDeployment(1), authnPod("authn-b", "e2e-0"), spreadNode("e2e-0", true), spreadNode("e2e-1", true)},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := runSpread(t, objects...)
			if !podExists(t, c, "authn-b") {
				t.Fatal("no replica must be evicted")
			}
		})
	}
}

func TestSpreadTargetsTheSharedDeploymentsButNotTheOperator(t *testing.T) {
	targets := SpreadTargets()
	for _, want := range []types.NamespacedName{
		{Namespace: "kube-system", Name: "coredns"},
		{Namespace: release.SystemNamespace, Name: "bedrock-authn"},
		{Namespace: release.SystemNamespace, Name: "bedrock-proxy"},
		{Namespace: "kube-system", Name: "snapshot-controller"},
		{Namespace: "cert-manager", Name: "cert-manager"},
		// On the 3-node lab both replicas of each stayed on e2e-0 after
		// the joins.
		{Namespace: "cdi", Name: "cdi-apiserver"},
		{Namespace: "cdi", Name: "cdi-deployment"},
		{Namespace: "cdi", Name: "cdi-uploadproxy"},
		// Round 4: two replicas from bedrock init, both on e2e-0 after
		// the joins.
		{Namespace: "kubevirt", Name: "virt-controller"},
		{Namespace: "kubevirt", Name: "virt-exportproxy"},
		{Namespace: "aaq", Name: "aaq-controller"},
		{Namespace: "aaq", Name: "aaq-server"},
		// S1-A csi-1replica: a drain of the host of both stops every attach.
		{Namespace: "rook-ceph", Name: "rook-ceph.rbd.csi.ceph.com-ctrlplugin"},
		{Namespace: "rook-ceph", Name: "rook-ceph.cephfs.csi.ceph.com-ctrlplugin"},
	} {
		found := false
		for _, target := range targets {
			found = found || target == want
		}
		if !found {
			t.Errorf("%s is not a spread target", want)
		}
	}
	for _, target := range targets {
		if target.Name == "bedrock-operator" {
			t.Fatal("the operator must not evict itself")
		}
	}
}

func TestCanTakeHonoursTheRequiredNodeAffinity(t *testing.T) {
	controlPlaneOnly := corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.NodeSelectorOpExists}}}},
	}}}}
	worker := spreadNode("worker", true)
	controller := spreadNode("controller", true)
	controller.Labels["node-role.kubernetes.io/control-plane"] = "true"
	if canTake(*worker, controlPlaneOnly) || !canTake(*controller, controlPlaneOnly) {
		t.Fatal("the required node affinity must decide")
	}
	notThere := corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpNotIn, Values: []string{"worker"}}}}},
	}}}}
	if canTake(*worker, notThere) || !canTake(*controller, notThere) {
		t.Fatal("the fields of the required node affinity must decide")
	}
	tolerated := corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}
	tainted := spreadNode("tainted", true, tolerated)
	if canTake(*tainted, corev1.PodSpec{}) || !canTake(*tainted, corev1.PodSpec{Tolerations: []corev1.Toleration{{Key: tolerated.Key, Operator: corev1.TolerationOpExists}}}) {
		t.Fatal("the tolerations must decide")
	}
}
