package operator

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func testBundle(t *testing.T) release.Bundle {
	t.Helper()
	bundle, err := release.Load(os.DirFS(filepath.Join("..", "release", "testdata", "good")))
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

func testBundleUsingMasterIPs(t *testing.T) release.Bundle {
	t.Helper()
	bundle := testBundle(t)
	for _, group := range bundle.Groups {
		for _, obj := range group.Objects {
			if obj.GetKind() == "ConfigMap" && obj.GetName() == "beta" {
				if err := unstructured.SetNestedField(obj.Object, "${BEDROCK_MASTER_IPS}", "data", "key"); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return bundle
}

func newCluster() *platformv1.Cluster {
	return &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}}}
}

func createClusterWithStatus(t *testing.T, ctx context.Context, c client.Client, status platformv1.ClusterStatus) {
	t.Helper()
	cluster := newCluster()
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status = status
	if err := c.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
}

func getCluster(t *testing.T, ctx context.Context, c client.Client) platformv1.Cluster {
	t.Helper()
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	return cluster
}

func createMasterNode(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "master-1", Labels: map[string]string{"fabric/role": "master"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.10.11"}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

func TestClusterReconcilerInstallsEmbeddedRelease(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	r := &ClusterReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Bundle: testBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	createMasterNode(t, ctx, c)
	if err := c.Create(ctx, newCluster()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &got); err != nil {
			return false
		}
		return got.Status.Version == "v0.1.0-test" && commonv1.IsConditionTrue(got.Status.Conditions, platformv1.ConditionAvailable)
	})
	var got platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Components) != 2 || !got.Status.Components[0].Available || !got.Status.Components[1].Available {
		t.Fatalf("components %+v", got.Status.Components)
	}
	if got.Status.Release == nil || got.Status.Release.Version != "v0.1.0-test" || got.Status.Release.K0sVersion != testBundle(t).Spec.K0sVersion {
		t.Fatalf("published release %+v", got.Status.Release)
	}
	var alpha corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "release-test", Name: "alpha"}, &alpha); err != nil {
		t.Fatalf("release objects not applied: %v", err)
	}
	inv, err := release.ReadInventory(ctx, c)
	if err != nil || len(inv) != 4 {
		t.Fatalf("inventory %v %v", inv, err)
	}
}

func fabricAgentBundle(t *testing.T) release.Bundle {
	t.Helper()
	agent := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]any{"name": "fabric-cni", "namespace": "kube-system"},
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "fabric-cni"}},
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": "fabric-cni"}},
				"spec": map[string]any{"containers": []any{map[string]any{
					"name": "cni-server", "image": "example.com/cni:1",
					"args": []any{"--service-cluster-ip-range=10.96.0.0/12", "--iface=eth0"},
				}}},
			},
		},
	}}
	return release.Bundle{Spec: testBundle(t).Spec, Groups: []release.Group{{Order: 20, Name: "fabric", Objects: []*unstructured.Unstructured{agent}}}}
}

func TestClusterReconcilerInstallsTheFabricAgentWithThePodMTU(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	r := &ClusterReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Bundle: fabricAgentBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	createMasterNode(t, ctx, c)
	cluster := newCluster()
	cluster.Spec.PodMTU = 1500
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var agent appsv1.DaemonSet
		if err := c.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "fabric-cni"}, &agent); err != nil {
			return false
		}
		args := agent.Spec.Template.Spec.Containers[0].Args
		return slices.Equal(args, []string{"--service-cluster-ip-range=10.96.0.0/12", "--mtu=1500", "--iface=eth0"})
	})
}

func startClusterReconciler(t *testing.T, ctx context.Context, cfg *rest.Config, r *ClusterReconciler) {
	t.Helper()
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	r.Client, r.APIReader = mgr.GetClient(), mgr.GetAPIReader()
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
}

func TestRouteFollowsTheRecordedVersion(t *testing.T) {
	for _, c := range []struct{ recorded, embedded, want string }{
		{"", "v0.1.0", routeInstall},
		{"v0.1.0", "v0.1.0", routeSteady},
		{"v0.1.0", "v0.2.0", routeApply},
		{"v0.2.0", "v0.1.0", routeOlder},
		{"v0.1.0-rc.1", "v0.1.0", routeApply},
		{"v0.1.0", "v0.1.0-rc.1", routeOlder},
	} {
		cluster := platformv1.Cluster{Status: platformv1.ClusterStatus{Version: c.recorded}}
		if got := route(cluster, c.embedded); got != c.want {
			t.Errorf("recorded %q, embedded %q: route %s, want %s", c.recorded, c.embedded, got, c.want)
		}
	}
}

func TestClusterReconcilerLeavesASteadyClusterAlone(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.1.0-test"})
	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: testBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second})
	waitFor(t, func() bool {
		return commonv1.IsConditionTrue(getCluster(t, ctx, c).Status.Conditions, platformv1.ConditionAvailable)
	})
	var alpha corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "release-test", Name: "alpha"}, &alpha); err == nil {
		t.Fatal("a cluster at the embedded version must not have its groups applied again")
	}
}

func TestClusterReconcilerAppliesANewerEmbeddedRelease(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: rbacBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second})
	waitFor(t, func() bool { return getCluster(t, ctx, c).Status.Version == "v0.1.0-test" })
	got := getCluster(t, ctx, c)
	if got.Status.Release == nil || got.Status.Release.Version != "v0.1.0-test" {
		t.Fatalf("published release %+v", got.Status.Release)
	}
	progressing := meta.FindStatusCondition(got.Status.Conditions, commonv1.ConditionProgressing)
	if progressing == nil || progressing.Status != metav1.ConditionFalse || got.ReleaseBeingApplied() {
		t.Fatalf("Progressing %+v", progressing)
	}
	if len(got.Status.Components) != 2 || !got.Status.Components[0].Available || !got.Status.Components[1].Available {
		t.Fatalf("components %+v", got.Status.Components)
	}
	var alpha corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "release-test", Name: "alpha"}, &alpha); err != nil {
		t.Fatalf("release objects not applied: %v", err)
	}
	var role rbacv1.ClusterRole
	if err := c.Get(ctx, client.ObjectKey{Name: operatorDeployment}, &role); err != nil {
		t.Fatalf("the operator role of the release is applied before its groups: %v", err)
	}
}

func TestClusterReconcilerRefusesAnOlderEmbeddedRelease(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.2.0"})
	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: rbacBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second})
	waitFor(t, func() bool {
		progressing := meta.FindStatusCondition(getCluster(t, ctx, c).Status.Conditions, commonv1.ConditionProgressing)
		return progressing != nil && progressing.Status == metav1.ConditionFalse && progressing.Reason == platformv1.ReasonOlderOperator && strings.Contains(progressing.Message, "v0.2.0")
	})
	if got := getCluster(t, ctx, c).Status.Version; got != "v0.2.0" {
		t.Fatalf("the recorded version changed to %s", got)
	}
	var alpha corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "release-test", Name: "alpha"}, &alpha); err == nil {
		t.Fatal("an older operator must apply nothing")
	}
}

func TestClusterReconcilerResumesAnApplyAfterARestart(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	var blocked atomic.Bool
	blocked.Store(true)
	gate := func(*unstructured.Unstructured) release.Readiness {
		if blocked.Load() {
			return release.Readiness{Message: "blocked by test"}
		}
		return release.Readiness{Ready: true}
	}
	operator := func() *ClusterReconciler {
		return &ClusterReconciler{Client: c, APIReader: c, Bundle: rbacBundle(t), Gates: release.Gates{schema.GroupKind{Kind: "ConfigMap"}: gate}, Interval: 100 * time.Millisecond, GroupTimeout: time.Second}
	}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Name: platformv1.ClusterName}}
	if _, err := operator().Reconcile(ctx, request); err == nil {
		t.Fatal("a group that never gets ready must fail the apply")
	}
	failed := getCluster(t, ctx, c)
	if failed.Status.Version != "v0.0.9" || !failed.ReleaseBeingApplied() || !commonv1.IsConditionTrue(failed.Status.Conditions, commonv1.ConditionDegraded) {
		t.Fatalf("a failed apply keeps the recorded version and says it is applying: %+v", failed.Status)
	}
	if len(failed.Status.Components) != 2 || !failed.Status.Components[1].Degraded {
		t.Fatalf("components %+v", failed.Status.Components)
	}

	blocked.Store(false)
	if _, err := operator().Reconcile(ctx, request); err != nil {
		t.Fatalf("the restarted operator finishes the apply: %v", err)
	}
	done := getCluster(t, ctx, c)
	if done.Status.Version != "v0.1.0-test" || done.ReleaseBeingApplied() || commonv1.IsConditionTrue(done.Status.Conditions, commonv1.ConditionDegraded) {
		t.Fatalf("status %+v", done.Status)
	}
	if _, err := operator().Reconcile(ctx, request); err != nil {
		t.Fatalf("a steady reconcile after the apply: %v", err)
	}
}

func TestClusterReconcilerBacksOffAnApplyThatKeepsFailing(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	gate := func(*unstructured.Unstructured) release.Readiness {
		return release.Readiness{Message: "blocked by test"}
	}
	operator := &ClusterReconciler{Client: c, APIReader: c, Bundle: rbacBundle(t), Gates: release.Gates{schema.GroupKind{Kind: "ConfigMap"}: gate}, Interval: 50 * time.Millisecond, GroupTimeout: 500 * time.Millisecond}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Name: platformv1.ClusterName}}
	for range 2 {
		if result, err := operator.Reconcile(ctx, request); err == nil || result.RequeueAfter != 0 {
			t.Fatalf("a failing apply must return the error, so the controller backs off: %+v %v", result, err)
		}
	}
	settled := getCluster(t, ctx, c)
	if len(settled.Status.Components) != 2 || !settled.Status.Components[1].Degraded {
		t.Fatalf("components %+v", settled.Status.Components)
	}
	if _, err := operator.Reconcile(ctx, request); err == nil {
		t.Fatal("the apply still fails")
	}
	if again := getCluster(t, ctx, c); again.ResourceVersion != settled.ResourceVersion {
		t.Fatalf("a retry that fails the same way rewrote the status (resourceVersion %s to %s): every write re-enqueues the Cluster without backoff", settled.ResourceVersion, again.ResourceVersion)
	}
}

func TestClusterReconcilerRecordsTheReleaseOfASteadyCluster(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.1.0-test"})
	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: testBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second})
	waitFor(t, func() bool {
		published := getCluster(t, ctx, c).Status.Release
		return published != nil && published.Version == "v0.1.0-test"
	})
}

func TestSettleResetsTheOlderOperatorCondition(t *testing.T) {
	var status platformv1.ClusterStatus
	setCondition(&status, commonv1.ConditionProgressing, metav1.ConditionFalse, platformv1.ReasonOlderOperator, "this operator carries release v0.1.0", 1)
	got := settle(status, 2)
	progressing := meta.FindStatusCondition(got.Conditions, commonv1.ConditionProgressing)
	if progressing == nil || progressing.Status != metav1.ConditionFalse || progressing.Reason != reasonInstalled || progressing.Message != "" {
		t.Fatalf("Progressing %+v", progressing)
	}
}

func TestClusterReconcilerRetriesAnInstallThatFailed(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	var blocked atomic.Bool
	blocked.Store(true)
	gate := func(*unstructured.Unstructured) release.Readiness {
		if blocked.Load() {
			return release.Readiness{Message: "blocked by test"}
		}
		return release.Readiness{Ready: true}
	}
	startClusterReconciler(t, ctx, cfg, &ClusterReconciler{Bundle: testBundle(t), Gates: release.Gates{schema.GroupKind{Kind: "ConfigMap"}: gate}, Interval: 100 * time.Millisecond, GroupTimeout: 1 * time.Second})

	createMasterNode(t, ctx, c)
	if err := c.Create(ctx, newCluster()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		failed := getCluster(t, ctx, c)
		return commonv1.IsConditionTrue(failed.Status.Conditions, commonv1.ConditionDegraded) && len(failed.Status.Components) == 2 && failed.Status.Components[1].Degraded
	})
	if failed := getCluster(t, ctx, c); failed.Status.Version != "" {
		t.Fatalf("status %+v", failed.Status)
	}

	blocked.Store(false)
	waitFor(t, func() bool {
		got := getCluster(t, ctx, c)
		return got.Status.Version == "v0.1.0-test" && !commonv1.IsConditionTrue(got.Status.Conditions, commonv1.ConditionDegraded)
	})
}

func TestClusterReconcilerWaitsForMasterNodes(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	r := &ClusterReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Bundle: testBundleUsingMasterIPs(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	if err := c.Create(ctx, newCluster()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &got); err != nil {
			return false
		}
		for _, cond := range got.Status.Conditions {
			if cond.Type == commonv1.ConditionProgressing && cond.Status == metav1.ConditionTrue && cond.Reason == "WaitingForMasterNodes" {
				return true
			}
		}
		return false
	})
	var alpha corev1.ConfigMap
	if err := c.Get(ctx, client.ObjectKey{Namespace: "release-test", Name: "alpha"}, &alpha); err == nil {
		t.Fatal("nothing must be applied while waiting for master nodes")
	}
}

func TestClusterReconcilerInstallsWithoutMasterNodesWhenBundleDoesNotNeedThem(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	r := &ClusterReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Bundle: testBundle(t), Gates: release.Gates{}, Interval: 200 * time.Millisecond, GroupTimeout: 20 * time.Second}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	if err := c.Create(ctx, newCluster()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &got); err != nil {
			return false
		}
		return commonv1.IsConditionTrue(got.Status.Conditions, platformv1.ConditionAvailable)
	})
	var got platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &got); err != nil {
		t.Fatal(err)
	}
	for _, cond := range got.Status.Conditions {
		if cond.Reason == "WaitingForMasterNodes" {
			t.Fatal("bundle without the master placeholder must not wait for master nodes")
		}
	}
}

func TestWriteClusterStatusKeepsAnAdoptedReason(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	adopted := metav1.Condition{Type: platformv1.ConditionStorageAdopted, Status: metav1.ConditionTrue, Reason: platformv1.ReasonAdopted, LastTransitionTime: metav1.Now()}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v1", Conditions: []metav1.Condition{adopted}})
	stale := metav1.Condition{Type: platformv1.ConditionStorageAdopted, Status: metav1.ConditionFalse, Reason: platformv1.ReasonWaitingForQuorum, Message: "stale"}
	ready := metav1.Condition{Type: platformv1.ConditionStorageReady, Status: metav1.ConditionFalse, Reason: "Progressing"}
	err := writeClusterStatus(ctx, c, func(s *platformv1.ClusterStatus) {
		commonv1.SetCondition(&s.Conditions, stale)
		commonv1.SetCondition(&s.Conditions, ready)
	})
	if err != nil {
		t.Fatal(err)
	}
	conditions := getCluster(t, ctx, c).Status.Conditions
	got := meta.FindStatusCondition(conditions, platformv1.ConditionStorageAdopted)
	if got == nil || got.Status != metav1.ConditionTrue || got.Reason != platformv1.ReasonAdopted || got.Message != "" {
		t.Fatalf("StorageAdopted %+v", got)
	}
	if other := meta.FindStatusCondition(conditions, platformv1.ConditionStorageReady); other == nil || other.Reason != "Progressing" {
		t.Fatalf("StorageReady %+v", other)
	}
}

func TestWriteClusterStatusMovesAnUnadoptedReason(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	waiting := metav1.Condition{Type: platformv1.ConditionStorageAdopted, Status: metav1.ConditionFalse, Reason: platformv1.ReasonWaitingForQuorum, LastTransitionTime: metav1.Now()}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v1", Conditions: []metav1.Condition{waiting}})
	next := metav1.Condition{Type: platformv1.ConditionStorageAdopted, Status: metav1.ConditionTrue, Reason: platformv1.ReasonAdopted}
	if err := writeClusterStatus(ctx, c, func(s *platformv1.ClusterStatus) { commonv1.SetCondition(&s.Conditions, next) }); err != nil {
		t.Fatal(err)
	}
	got := meta.FindStatusCondition(getCluster(t, ctx, c).Status.Conditions, platformv1.ConditionStorageAdopted)
	if got == nil || got.Reason != platformv1.ReasonAdopted {
		t.Fatalf("StorageAdopted %+v", got)
	}
}
