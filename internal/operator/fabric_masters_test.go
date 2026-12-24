package operator

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func ovnCentralBundle(t *testing.T) release.Bundle {
	t.Helper()
	central := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": ovnCentralDeployment, "namespace": fabricNamespace},
		"spec": map[string]any{
			"replicas": int64(0),
			"selector": map[string]any{"matchLabels": map[string]any{"app": "ovn-central"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": "ovn-central"}},
				"spec": map[string]any{"containers": []any{map[string]any{
					"name": "ovn-central", "image": "example.com/ovn:1",
					"env": []any{map[string]any{"name": "NODE_IPS", "value": "${BEDROCK_MASTER_IPS}"}},
				}}},
			},
		},
	}}
	hook := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1", "kind": "Job",
		"metadata": map[string]any{
			"name": "fabric-post-upgrade-hook", "namespace": fabricNamespace,
			"annotations": map[string]any{"helm.sh/hook": "post-upgrade"},
		},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{
				"name": "hook", "image": "example.com/ovn:1",
				"env": []any{map[string]any{"name": "OVN_DB_IPS", "value": "${BEDROCK_MASTER_IPS}"}},
			}},
		}}},
	}}
	return release.Bundle{Spec: testBundle(t).Spec, Groups: []release.Group{{Order: 20, Name: "fabric", Objects: []*unstructured.Unstructured{central, hook}}}}
}

func addMasterNode(t *testing.T, c client.Client, name, ip string) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"fabric/role": "master"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

func deleteMasterNode(t *testing.T, c client.Client, name string) {
	t.Helper()
	if err := c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		t.Fatal(err)
	}
}

func liveCentralIPs(t *testing.T, c client.Client) (string, int64) {
	t.Helper()
	var deployment appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: fabricNamespace, Name: ovnCentralDeployment}, &deployment); err != nil {
		t.Fatal(err)
	}
	return deployment.Spec.Template.Spec.Containers[0].Env[0].Value, deployment.Generation
}

var (
	gateCalls atomic.Int32
	gateFails atomic.Bool
	gateSeen  centralSteps
)

type centralSteps struct {
	mu    sync.Mutex
	steps []string
}

func (s *centralSteps) add(step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.steps) == 0 || s.steps[len(s.steps)-1] != step {
		s.steps = append(s.steps, step)
	}
}

func (s *centralSteps) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.steps = nil
}

func (s *centralSteps) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.steps)
}

func centralNodeIPs(obj *unstructured.Unstructured) string {
	containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	for _, container := range containers {
		env, _, _ := unstructured.NestedSlice(container.(map[string]any), "env")
		for _, entry := range env {
			if entry.(map[string]any)["name"] == "NODE_IPS" {
				return entry.(map[string]any)["value"].(string)
			}
		}
	}
	return ""
}

func fabricMastersReconciler(t *testing.T, c client.Client) *ClusterReconciler {
	t.Helper()
	if err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), newCluster()); err != nil {
		t.Fatal(err)
	}
	gateSeen.reset()
	return &ClusterReconciler{Client: c, APIReader: c, Bundle: ovnCentralBundle(t), Gates: release.Gates{
		schema.GroupKind{Group: "apps", Kind: "Deployment"}: func(obj *unstructured.Unstructured) release.Readiness {
			gateCalls.Add(1)
			gateSeen.add(centralNodeIPs(obj))
			return release.Readiness{Ready: !gateFails.Load(), Failed: gateFails.Load()}
		},
		schema.GroupKind{Group: "batch", Kind: "Job"}: func(*unstructured.Unstructured) release.Readiness {
			return release.Readiness{Ready: true}
		},
	}, Interval: 50 * time.Millisecond, GroupTimeout: 5 * time.Second}
}

func TestFabricMastersFollowTheControlPlaneNodes(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	r := fabricMastersReconciler(t, c)
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if _, err := r.applyRelease(ctx, platformv1.Cluster{}, "", map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11"}); err != nil {
		t.Fatal(err)
	}
	reconcile := func() {
		t.Helper()
		if err := r.reconcileFabricMasters(ctx); err != nil {
			t.Fatal(err)
		}
	}

	reconcile()
	ips, generation := liveCentralIPs(t, c)
	if ips != "10.0.10.11" {
		t.Fatalf("unchanged set: NODE_IPS %q", ips)
	}

	addMasterNode(t, c, "host-2", "10.0.10.12")
	addMasterNode(t, c, "host-3", "10.0.10.13")
	reconcile()
	grown, grownGeneration := liveCentralIPs(t, c)
	if grown != "10.0.10.11,10.0.10.12,10.0.10.13" {
		t.Fatalf("after the joins: NODE_IPS %q", grown)
	}

	reconcile()
	if _, again := liveCentralIPs(t, c); again != grownGeneration || grownGeneration == generation {
		t.Fatalf("an unchanged set must not apply again: generation %d, %d, %d", generation, grownGeneration, again)
	}

	deleteMasterNode(t, c, "host-3")
	reconcile()
	if shrunk, _ := liveCentralIPs(t, c); shrunk != "10.0.10.11,10.0.10.12" {
		t.Fatalf("after the removal: NODE_IPS %q", shrunk)
	}
}

func TestFabricMastersWaitForTheInstall(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	r := fabricMastersReconciler(t, c)
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: fabricNamespace, Name: ovnCentralDeployment}, &deployment); err == nil {
		t.Fatal("nothing must be applied before the install")
	}
}

func TestFabricMastersRetryTheWaitUntilItSucceeds(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if _, err := r.applyRelease(ctx, platformv1.Cluster{}, "", map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11"}); err != nil {
		t.Fatal(err)
	}
	addMasterNode(t, c, "host-2", "10.0.10.12")
	gateFails.Store(true)
	if err := r.reconcileFabricMasters(ctx); err == nil {
		t.Fatal("a failed wait must fail the reconcile")
	}
	if ips, _ := liveCentralIPs(t, c); ips != "10.0.10.11,10.0.10.12" {
		t.Fatalf("the apply must have happened: NODE_IPS %q", ips)
	}
	if condition := clusterConditionOf(t, c, conditionFabricMastersApplied); condition == nil || condition.Status != metav1.ConditionFalse {
		t.Fatalf("condition %+v", condition)
	}

	gateFails.Store(false)
	before := gateCalls.Load()
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if gateCalls.Load() == before {
		t.Fatal("the next reconcile must retry the wait")
	}
	if condition := clusterConditionOf(t, c, conditionFabricMastersApplied); condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", condition)
	}

	settled := gateCalls.Load()
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if gateCalls.Load() != settled {
		t.Fatal("a completed set must not run the apply again")
	}
}

// settleCentral makes the one replica of ovn-central ready.
func settleCentral(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	var deployment appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: fabricNamespace, Name: ovnCentralDeployment}, &deployment); err != nil {
		t.Fatal(err)
	}
	replicas := int32(1)
	deployment.Spec.Replicas = &replicas
	if err := c.Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Status = appsv1.DeploymentStatus{ObservedGeneration: deployment.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}
	if err := c.Status().Update(ctx, &deployment); err != nil {
		t.Fatal(err)
	}
}

func TestFabricMastersRecordWithoutApplyWhenTheLiveSetMatches(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if _, err := r.applyRelease(ctx, platformv1.Cluster{}, "", map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11"}); err != nil {
		t.Fatal(err)
	}
	settleCentral(t, c)
	before := gateCalls.Load()
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if gateCalls.Load() != before {
		t.Fatal("a matching ready Deployment must not be applied")
	}
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Annotations[fabricMastersAppliedAnnotation] != "10.0.10.11" {
		t.Fatalf("annotations %v", cluster.Annotations)
	}
	if condition := clusterConditionOf(t, c, conditionFabricMastersApplied); condition == nil || condition.Status != metav1.ConditionTrue {
		t.Fatalf("condition %+v", condition)
	}
}

// The operator stopped while it replaced the ovs-ovn pods for new masters:
// ovn-central has them already, a gateway node still has the hold of the
// rollout and another node still has its old pod.
func TestFabricMastersFinishARolloutThatStopped(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	savedReturn := gatewayReturnWait
	gatewayReturnWait = 200 * time.Millisecond
	t.Cleanup(func() { gatewayReturnWait = savedReturn })
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if _, err := r.applyRelease(ctx, platformv1.Cluster{}, "", map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11"}); err != nil {
		t.Fatal(err)
	}
	settleCentral(t, c)
	createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", map[string]string{roles.FabricGWLabel: "true", gatewayHoldLabel: gatewayHoldRollout})
	createNode(t, ctx, c, "node-b", nil)
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "new", true))
	createPod(t, ctx, c, ovsPod("ovs-ovn-b", "node-b", "old", true))
	controller := &fakeDaemonSetController{}
	go controller.run(ctx, c, []string{"node-a", "node-b"})

	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	if got := nodeLabel(t, ctx, c, "node-a", gatewayHoldLabel); got != gatewayHoldNotReady {
		t.Errorf("gateway hold of node-a: %q, want %q", got, gatewayHoldNotReady)
	}
	if got := controller.order(); !slices.Equal(got, []string{"node-b"}) {
		t.Errorf("replaced the pods of %v, want node-b", got)
	}
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	if cluster.Annotations[fabricMastersAppliedAnnotation] != "10.0.10.11" {
		t.Errorf("annotations %v", cluster.Annotations)
	}
}

func installedOneMasterThenJoined(t *testing.T, c client.Client, r *ClusterReconciler, joined ...string) {
	t.Helper()
	addMasterNode(t, c, "host-1", "10.0.10.11")
	if _, err := r.applyRelease(context.Background(), platformv1.Cluster{}, "", map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11"}); err != nil {
		t.Fatal(err)
	}
	for i, ip := range joined {
		addMasterNode(t, c, "host-"+string(rune('2'+i)), ip)
	}
}

func TestFabricMastersLeaveTheUpgradeHooksAlone(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	installedOneMasterThenJoined(t, c, r, "10.0.10.12")
	key := client.ObjectKey{Namespace: fabricNamespace, Name: "fabric-post-upgrade-hook"}
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	var hook batchv1.Job
	if err := c.Get(ctx, key, &hook); !apierrors.IsNotFound(err) {
		t.Fatalf("a join must not run the upgrade hooks of the chart: %v", err)
	}
	if ips, _ := liveCentralIPs(t, c); ips != "10.0.10.11,10.0.10.12" {
		t.Fatalf("NODE_IPS %q", ips)
	}

	vars := map[string]string{release.VarVIP: "10.0.0.10", release.VarMasterIPs: "10.0.10.11,10.0.10.12"}
	if err := release.UpgradeGroups(ctx, c, r.Bundle, vars, r.Gates, r.Interval, r.GroupTimeout, func(release.Group, error) {}, release.SkipHook, release.SkipHook, release.SkipHook); err != nil {
		t.Fatal(err)
	}
	var upgraded batchv1.Job
	if err := c.Get(ctx, key, &upgraded); err != nil {
		t.Fatalf("an upgrade runs the hooks: %v", err)
	}
	addMasterNode(t, c, "host-3", "10.0.10.13")
	if err := r.reconcileFabricMasters(ctx); err != nil {
		t.Fatal(err)
	}
	var after batchv1.Job
	if err := c.Get(ctx, key, &after); err != nil || after.UID != upgraded.UID {
		t.Fatalf("the next join must leave the hook Job of the last upgrade alone: %v", err)
	}
	if ips, _ := liveCentralIPs(t, c); ips != "10.0.10.11,10.0.10.12,10.0.10.13" {
		t.Fatalf("NODE_IPS %q", ips)
	}
}

func TestFabricMastersGrowOneMemberAtATime(t *testing.T) {
	c, _ := StartTestEnv(t)
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	installedOneMasterThenJoined(t, c, r, "10.0.10.12", "10.0.10.13")
	gateSeen.reset()
	if err := r.reconcileFabricMasters(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"10.0.10.11,10.0.10.12", "10.0.10.11,10.0.10.12,10.0.10.13"}
	if got := gateSeen.list(); !slices.Equal(got, want) {
		t.Fatalf("members waited for in order: %v, want %v", got, want)
	}
}

func TestFabricMastersStopGrowingWhenAMemberDoesNotJoin(t *testing.T) {
	c, _ := StartTestEnv(t)
	gateFails.Store(false)
	r := fabricMastersReconciler(t, c)
	installedOneMasterThenJoined(t, c, r, "10.0.10.12", "10.0.10.13")
	gateFails.Store(true)
	if err := r.reconcileFabricMasters(context.Background()); err == nil {
		t.Fatal("a member that does not become ready must fail the reconcile")
	}
	if ips, _ := liveCentralIPs(t, c); ips != "10.0.10.11,10.0.10.12" {
		t.Fatalf("the next member must wait for the previous one: NODE_IPS %q", ips)
	}
	var hook batchv1.Job
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: fabricNamespace, Name: "fabric-post-upgrade-hook"}, &hook); !apierrors.IsNotFound(err) {
		t.Fatalf("the upgrade Job must wait until the database grows: %v", err)
	}
	if condition := clusterConditionOf(t, c, conditionFabricMastersApplied); condition == nil || condition.Status != metav1.ConditionFalse {
		t.Fatalf("condition %+v", condition)
	}
}
