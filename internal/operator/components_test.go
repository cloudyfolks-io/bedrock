package operator

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func ovsPod(name, node, revision string, ready bool) corev1.Pod {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fabricNamespace, Labels: map[string]string{ovsPodLabel: ovsPodLabelValue, revisionHashLabel: revision}},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "openvswitch", Image: "ghcr.io/cloudyfolks-io/fabric:v1.2.1"}}},
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	return pod
}

func TestOVSAction(t *testing.T) {
	terminating := ovsPod("ovs-a", "node-a", "old", true)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	outdated := ovsPod("ovs-a", "node-a", "old", true)
	starting := ovsPod("ovs-a", "node-a", "new", false)
	current := ovsPod("ovs-a", "node-a", "new", true)
	cases := map[string]struct {
		pod  *corev1.Pod
		want string
	}{
		"no pod yet":  {nil, ovsWait},
		"terminating": {&terminating, ovsWait},
		"outdated":    {&outdated, ovsDelete},
		"starting":    {&starting, ovsWait},
		"current":     {&current, ovsDone},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ovsAction(tc.pod, "new"); got != tc.want {
				t.Fatalf("action %s, want %s", got, tc.want)
			}
		})
	}
}

func TestLatestRevision(t *testing.T) {
	owned := func(name string, revision int64, owner types.UID) appsv1.ControllerRevision {
		return appsv1.ControllerRevision{ObjectMeta: metav1.ObjectMeta{Name: name, OwnerReferences: []metav1.OwnerReference{{UID: owner}}}, Revision: revision}
	}
	revisions := []appsv1.ControllerRevision{owned("r1", 1, "ds"), owned("r3", 3, "other"), owned("r2", 2, "ds")}
	got, ok := latestRevision(revisions, "ds")
	if !ok || got.Name != "r2" {
		t.Fatalf("latest %s %v", got.Name, ok)
	}
	if _, ok := latestRevision(revisions, "none"); ok {
		t.Fatal("no revision belongs to none")
	}
}

func createOVSDaemonSet(t *testing.T, ctx context.Context, c client.Client) appsv1.DaemonSet {
	t.Helper()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fabricNamespace}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	labels := map[string]string{ovsPodLabel: ovsPodLabelValue}
	daemonSet := appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: ovsDaemonSet, Namespace: fabricNamespace},
		Spec: appsv1.DaemonSetSpec{
			Selector:       &metav1.LabelSelector{MatchLabels: labels},
			UpdateStrategy: appsv1.DaemonSetUpdateStrategy{Type: appsv1.OnDeleteDaemonSetStrategyType},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "openvswitch", Image: "ghcr.io/cloudyfolks-io/fabric:v1.2.1"}}},
			},
		},
	}
	if err := c.Create(ctx, &daemonSet); err != nil {
		t.Fatal(err)
	}
	daemonSet.Status.ObservedGeneration = daemonSet.Generation
	if err := c.Status().Update(ctx, &daemonSet); err != nil {
		t.Fatal(err)
	}
	for revision, hash := range []string{"old", "new"} {
		history := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Name: ovsDaemonSet + "-" + hash, Namespace: fabricNamespace,
				Labels:          map[string]string{ovsPodLabel: ovsPodLabelValue, revisionHashLabel: hash},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: ovsDaemonSet, UID: daemonSet.UID}},
			},
			Data:     runtime.RawExtension{Raw: []byte(`{}`)},
			Revision: int64(revision + 1),
		}
		if err := c.Create(ctx, history); err != nil {
			t.Fatal(err)
		}
	}
	return daemonSet
}

func createPod(t *testing.T, ctx context.Context, c client.Client, pod corev1.Pod) {
	t.Helper()
	status := pod.Status
	if err := c.Create(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = status
	if err := c.Status().Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
}

type fakeDaemonSetController struct {
	mu       sync.Mutex
	replaced []string
}

func (f *fakeDaemonSetController) run(ctx context.Context, c client.Client, nodes []string) {
	for ctx.Err() == nil {
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.InNamespace(fabricNamespace)); err == nil {
			for _, node := range nodes {
				f.replace(ctx, c, pods.Items, node)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fakeDaemonSetController) replace(ctx context.Context, c client.Client, pods []corev1.Pod, node string) {
	live := 0
	for _, pod := range pods {
		switch {
		case pod.Spec.NodeName != node:
		case pod.DeletionTimestamp != nil:
			_ = c.Delete(ctx, &pod, client.GracePeriodSeconds(0))
		default:
			live++
		}
	}
	if live > 0 {
		return
	}
	replacement := ovsPod("ovs-ovn-"+node+"-new", node, "new", true)
	if err := c.Create(ctx, &replacement); err != nil {
		return
	}
	// The rollout can end as soon as the pod is ready, so this comes first.
	f.mu.Lock()
	f.replaced = append(f.replaced, node)
	f.mu.Unlock()
	replacement.Status = ovsPod("", node, "new", true).Status
	_ = c.Status().Update(ctx, &replacement)
}

func (f *fakeDaemonSetController) order() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.replaced)
}

func TestCycleOVS(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	createOVSDaemonSet(t, ctx, c)
	for _, node := range []string{"node-a", "node-b", "node-c"} {
		createNode(t, ctx, c, node, nil)
	}
	createPod(t, ctx, c, ovsPod("ovs-ovn-b", "node-b", "old", true))
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "old", true))
	createPod(t, ctx, c, ovsPod("ovs-ovn-c", "node-c", "new", true))
	controller := &fakeDaemonSetController{}
	go controller.run(ctx, c, []string{"node-a", "node-b", "node-c"})

	if err := cycleOVS(ctx, c, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got := controller.order(); !slices.Equal(got, []string{"node-a", "node-b"}) {
		t.Fatalf("replaced %v; node-c already runs the current revision", got)
	}
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(fabricNamespace)); err != nil {
		t.Fatal(err)
	}
	for _, pod := range pods.Items {
		if pod.Labels[revisionHashLabel] != "new" {
			t.Fatalf("pod %s still runs revision %s", pod.Name, pod.Labels[revisionHashLabel])
		}
	}
}

func TestApplyReplacesOVSBeforeWaitingForFabricPinger(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	addMasterNode(t, c, "node-a", "10.0.10.11")
	ovs := createOVSDaemonSet(t, ctx, c)
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "old", true))
	controller := &fakeDaemonSetController{}
	go controller.run(ctx, c, []string{"node-a"})

	bundle := fabricAgentBundle(t)
	pinger := bundle.Groups[0].Objects[0]
	pinger.SetName("fabric-pinger")
	central := ovnCentralBundle(t).Groups[0].Objects[0]
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&ovs.Spec)
	if err != nil {
		t.Fatal(err)
	}
	ovsManifest := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "DaemonSet", "spec": spec,
		"metadata": map[string]any{"name": ovs.Name, "namespace": ovs.Namespace},
	}}
	bundle.Groups[0].Objects = []*unstructured.Unstructured{central, pinger, ovsManifest}
	centralChecks, ovsChecks := 0, 0
	pingerReady := false
	gates := release.Gates{
		{Group: "apps", Kind: "Deployment"}: func(*unstructured.Unstructured) release.Readiness {
			centralChecks++
			if centralChecks <= 2 && len(controller.order()) != 0 {
				t.Fatal("OVS restarted before ovn-central was ready")
			}
			return release.Readiness{Ready: centralChecks >= 2}
		},
		{Group: "apps", Kind: "DaemonSet"}: func(obj *unstructured.Unstructured) release.Readiness {
			if obj.GetName() == ovsDaemonSet {
				ovsChecks++
				if ovsChecks <= 3 && len(controller.order()) != 0 {
					t.Fatal("OVS restarted before its DaemonSet was ready")
				}
				return release.Readiness{Ready: ovsChecks >= 3}
			}
			pingerReady = slices.Equal(controller.order(), []string{"node-a"})
			return release.Readiness{Ready: pingerReady, Message: "fabric-pinger requires the current OVS revision"}
		},
	}
	r := &ClusterReconciler{Client: c, APIReader: c, Bundle: bundle, Gates: gates, Interval: 50 * time.Millisecond, GroupTimeout: 5 * time.Second}
	if _, err := r.reconcileRelease(ctx, getCluster(t, ctx, c), "v0.0.9"); err != nil || !pingerReady {
		t.Fatalf("Fabric rollout: pinger ready %t, error %v", pingerReady, err)
	}
}

func TestCycleOVSTimesOutNamingTheNode(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", nil)
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "old", true))
	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err := cycleOVS(short, c, 50*time.Millisecond)
	if err == nil || !strings.HasPrefix(err.Error(), "ovs-ovn on node-a: waiting for the new pod: ") {
		t.Fatalf("error %v", err)
	}
}

func TestCycleOVSWaitsForAnIdentifiedRevision(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := t.Context()
	ds := createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", nil)
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "old", true))
	ds.Status.ObservedGeneration = 0
	if err := c.Status().Update(ctx, &ds); err != nil {
		t.Fatal(err)
	}
	done, message, err := cycleOVSOn(ctx, c, "node-a")
	if err != nil || done || !strings.Contains(message, "has not observed generation") {
		t.Fatalf("unexpected response for an unobserved generation: %t %s %v", done, message, err)
	}
	var revision appsv1.ControllerRevision
	if err := c.Get(ctx, client.ObjectKey{Namespace: fabricNamespace, Name: ovsDaemonSet + "-new"}, &revision); err != nil {
		t.Fatal(err)
	}
	delete(revision.Labels, revisionHashLabel)
	if err := c.Update(ctx, &revision); err != nil {
		t.Fatal(err)
	}
	ds.Status.ObservedGeneration = ds.Generation
	if err := c.Status().Update(ctx, &ds); err != nil {
		t.Fatal(err)
	}
	done, message, err = cycleOVSOn(ctx, c, "node-a")
	if err != nil || done || !strings.Contains(message, "has no controller revision hash") {
		t.Fatalf("unexpected response for a missing revision hash: %t %s %v", done, message, err)
	}
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: fabricNamespace, Name: "ovs-ovn-a"}, &pod); err != nil || pod.DeletionTimestamp != nil {
		t.Fatalf("the running OVS pod must remain available: %v", err)
	}
}

func TestCycleOVSWithoutFabric(t *testing.T) {
	c, _ := StartTestEnv(t)
	if err := cycleOVS(context.Background(), c, 50*time.Millisecond); err != nil {
		t.Fatalf("a cluster without the ovs-ovn daemonset has nothing to cycle: %v", err)
	}
}

func failingGate(conditionType string) func(AddonInput) (Rendered, error) {
	return func(AddonInput) (Rendered, error) {
		obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "addon-failed", "namespace": release.SystemNamespace}}}
		gate := func(*unstructured.Unstructured) release.Readiness {
			return release.Readiness{Failed: true, Message: conditionType + " reports HEALTH_ERR"}
		}
		probe := Probe{GVK: schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, Key: client.ObjectKey{Namespace: release.SystemNamespace, Name: "addon-failed"}, Gate: gate}
		return Rendered{Objects: []*unstructured.Unstructured{obj}, Probes: []Probe{probe}}, nil
	}
}

func TestWaitForAddon(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	cluster := getCluster(t, ctx, c)
	env := rolloutEnv{Client: c, PollInterval: 50 * time.Millisecond}

	if err := waitForAddon(ctx, env, cluster, Addon{Name: "skip", Condition: "SkipReady", Render: skipAlways}); err != nil {
		t.Fatalf("a skipped addon passes: %v", err)
	}
	if err := waitForAddon(ctx, env, cluster, Addon{Name: "broken", Condition: "BrokenReady", Render: failingGate("ceph")}); err == nil || err.Error() != "broken addon: ceph reports HEALTH_ERR" {
		t.Fatalf("a failed probe fails at once: %v", err)
	}
	var done atomic.Bool
	go func() {
		time.Sleep(500 * time.Millisecond)
		var cm corev1.ConfigMap
		for c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: "addon-probe"}, &cm) != nil {
			time.Sleep(50 * time.Millisecond)
		}
		cm.Data["ready"] = "true"
		done.Store(c.Update(ctx, &cm) == nil)
	}()
	short, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := waitForAddon(short, env, cluster, Addon{Name: "probe", Condition: "ProbeReady", Render: probeConfigMap}); err != nil || !done.Load() {
		t.Fatalf("err %v marked %v", err, done.Load())
	}
}

// A VM that cannot live-migrate keeps its old launcher until it is restarted,
// so a release must not wait for the launchers.
func TestKubeVirtRolloutFinishesWithAnOutdatedLauncher(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, "../../manifests/50-kubevirt")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, name := range []string{kubevirtNamespace, "outdated-launcher"} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	createPod(t, ctx, c, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "virt-launcher-db-abcde", Namespace: "outdated-launcher", Labels: map[string]string{"kubevirt.io/outdatedLauncherImage": ""}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "compute", Image: "quay.io/kubevirt/virt-launcher:v1.8.0"}}}})
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	go deployVirtualization(ctx, c)

	env := rolloutEnv{Client: c, PollInterval: 50 * time.Millisecond}
	if err := componentHook(env, getCluster(t, ctx, c))(ctx, release.Group{Name: "kubevirt"}); err != nil {
		t.Fatal(err)
	}
}

// deployVirtualization stands in for virt-operator and cdi-operator.
func deployVirtualization(ctx context.Context, c client.Client) {
	for ctx.Err() == nil {
		for gvk, key := range map[schema.GroupVersionKind]client.ObjectKey{kubeVirtGVK: {Namespace: kubevirtNamespace, Name: "kubevirt"}, cdiGVK: {Name: "cdi"}} {
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(gvk)
			if c.Get(ctx, key, obj) != nil {
				continue
			}
			if unstructured.SetNestedField(obj.Object, "Deployed", "status", "phase") == nil && c.Status().Update(ctx, obj) != nil {
				_ = c.Update(ctx, obj)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestApplyReleaseUsesThePodMTUOfTheCluster(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	createClusterWithStatus(t, ctx, c, platformv1.ClusterStatus{Version: "v0.0.9"})
	cluster := getCluster(t, ctx, c)
	cluster.Spec.PodMTU = 1500
	if err := c.Update(ctx, &cluster); err != nil {
		t.Fatal(err)
	}
	ready := func(*unstructured.Unstructured) release.Readiness { return release.Readiness{Ready: true} }
	gates := release.Gates{schema.GroupKind{Group: "apps", Kind: "DaemonSet"}: ready}
	r := &ClusterReconciler{Client: c, APIReader: c, Bundle: fabricAgentBundle(t), Gates: gates, Interval: 100 * time.Millisecond, GroupTimeout: 10 * time.Second}
	if _, err := r.reconcileRelease(ctx, getCluster(t, ctx, c), "v0.0.9"); err != nil {
		t.Fatal(err)
	}
	var agent appsv1.DaemonSet
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "fabric-cni"}, &agent); err != nil {
		t.Fatal(err)
	}
	want := []string{"--service-cluster-ip-range=10.96.0.0/12", "--mtu=1500", "--iface=eth0"}
	if got := agent.Spec.Template.Spec.Containers[0].Args; !slices.Equal(got, want) {
		t.Fatalf("agent args %v, want %v", got, want)
	}
}

func createNode(t *testing.T, ctx context.Context, c client.Client, name string, labels map[string]string) {
	t.Helper()
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	if err := c.Create(ctx, &node); err != nil {
		t.Fatal(err)
	}
}

func nodeLabel(t *testing.T, ctx context.Context, c client.Client, name, key string) string {
	t.Helper()
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		t.Fatal(err)
	}
	return node.Labels[key]
}

// TestCycleOVSHoldsTheGatewaysOfTheNode is the regression test of the U1
// gateway flap: the upgrade restarted ovs-ovn on the gateway node, the
// gateway moved away and straight back to the restarted node before it was
// ready, and the EIPs were lost for 15.6 s. The upgrade must put the gateway
// hold on a gateway node before it deletes the node's ovs-ovn pod, and hand
// it to fabric-daemon once the new pod is ready.
func TestCycleOVSHoldsTheGatewaysOfTheNode(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	saved, savedReturn := gatewayMoveWait, gatewayReturnWait
	gatewayMoveWait, gatewayReturnWait = 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { gatewayMoveWait, gatewayReturnWait = saved, savedReturn })
	createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", map[string]string{roles.FabricGWLabel: "true"})
	createNode(t, ctx, c, "node-b", nil)
	createNode(t, ctx, c, "node-c", map[string]string{roles.FabricGWLabel: "true", gatewayHoldLabel: gatewayHoldNotReady})
	createPod(t, ctx, c, ovsPod("ovs-ovn-a", "node-a", "old", true))
	createPod(t, ctx, c, ovsPod("ovs-ovn-b", "node-b", "old", true))
	createPod(t, ctx, c, ovsPod("ovs-ovn-c", "node-c", "old", true))

	done, _, err := cycleOVSOn(ctx, c, "node-a")
	if err != nil || done {
		t.Fatalf("the first pass replaces the pod: %t %v", done, err)
	}
	if got := nodeLabel(t, ctx, c, "node-a", gatewayHoldLabel); got != gatewayHoldRollout {
		t.Fatalf("gateway hold of node-a when its ovs-ovn pod is deleted: %q", got)
	}
	var pod corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: fabricNamespace, Name: "ovs-ovn-a"}, &pod); err == nil && pod.DeletionTimestamp == nil {
		t.Fatal("the ovs-ovn pod of node-a was not deleted")
	}

	controller := &fakeDaemonSetController{}
	go controller.run(ctx, c, []string{"node-a", "node-b", "node-c"})
	if err := cycleOVS(ctx, c, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	for node, want := range map[string]string{"node-a": gatewayHoldNotReady, "node-b": "", "node-c": gatewayHoldNotReady} {
		if got := nodeLabel(t, ctx, c, node, gatewayHoldLabel); got != want {
			t.Fatalf("gateway hold of %s after the cycle: %q, want %q", node, got, want)
		}
	}
}

// TestCycleOVSReleasesTheHoldOfANodeWithoutAPod starts a rollout again where
// the operator stopped before: the old ovs-ovn pod of the gateway node is gone
// and the new one is not there yet.
func TestCycleOVSReleasesTheHoldOfANodeWithoutAPod(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	savedReturn := gatewayReturnWait
	gatewayReturnWait = 200 * time.Millisecond
	t.Cleanup(func() { gatewayReturnWait = savedReturn })
	createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", map[string]string{roles.FabricGWLabel: "true", gatewayHoldLabel: gatewayHoldRollout})
	createNode(t, ctx, c, "node-b", nil)
	createPod(t, ctx, c, ovsPod("ovs-ovn-b", "node-b", "new", true))

	controller := &fakeDaemonSetController{}
	time.AfterFunc(500*time.Millisecond, func() { controller.run(ctx, c, []string{"node-a"}) })
	if err := cycleOVS(ctx, c, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if got := nodeLabel(t, ctx, c, "node-a", gatewayHoldLabel); got != gatewayHoldNotReady {
		t.Fatalf("gateway hold of node-a after the cycle: %q, want %q", got, gatewayHoldNotReady)
	}
}

// A node can leave the cluster during the rollout.
func TestCycleOVSDoesNotWaitForANodeThatIsGone(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	createOVSDaemonSet(t, ctx, c)
	createNode(t, ctx, c, "node-a", nil)
	if done, status, err := cycleOVSOn(ctx, c, "node-a"); done || err != nil {
		t.Fatalf("a node without a pod: done %t, %q, %v", done, status, err)
	}
	if done, status, err := cycleOVSOn(ctx, c, "node-b"); !done || err != nil {
		t.Fatalf("a node that is gone: done %t, %q, %v", done, status, err)
	}
}

// TestAwaitGatewayReturn checks that the next node waits until fabric-daemon
// lifted the hold of the node that was replaced, and goes on after the bound
// when nobody lifts it (a Fabric without the hold). In the U3 upgrade of S1-B
// the next node was held while the previous one still was: the cached Node
// showed the hold of the upgrade, not yet the hand-over.
func TestAwaitGatewayReturn(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	saved := gatewayReturnWait
	gatewayReturnWait = 5 * time.Second
	t.Cleanup(func() { gatewayReturnWait = saved })
	// The Node still shows the hold of the upgrade, as a cached read right
	// after the hand-over does: that counts as held.
	createNode(t, ctx, c, "node-a", map[string]string{roles.FabricGWLabel: "true", gatewayHoldLabel: gatewayHoldRollout})
	go func() {
		time.Sleep(time.Second)
		var node corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: "node-a"}, &node); err == nil {
			base := node.DeepCopy()
			delete(node.Labels, gatewayHoldLabel)
			_ = c.Patch(ctx, &node, client.MergeFrom(base))
		}
	}()
	start := time.Now()
	if err := awaitGatewayReturn(ctx, c, "node-a", 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < 900*time.Millisecond || waited > 4*time.Second {
		t.Fatalf("waited %s for the hold that was lifted after 1 s", waited)
	}
	createNode(t, ctx, c, "node-b", map[string]string{roles.FabricGWLabel: "true", gatewayHoldLabel: gatewayHoldNotReady})
	gatewayReturnWait = 300 * time.Millisecond
	start = time.Now()
	if err := awaitGatewayReturn(ctx, c, "node-b", 50*time.Millisecond); err != nil {
		t.Fatalf("a hold that nobody lifts must not fail the upgrade: %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("waited %s past the bound", waited)
	}
}
