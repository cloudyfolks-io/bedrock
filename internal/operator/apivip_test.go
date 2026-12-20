package operator

import (
	"context"
	"slices"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func ensureKubeSystem(t *testing.T, ctx context.Context, c client.Client) {
	t.Helper()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: apiVIPLeaseNamespace}}); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

var isController = true

func kubeVIPPod(t *testing.T, ctx context.Context, c client.Client, node string, ready bool) {
	t.Helper()
	ensureKubeSystem(t, ctx, c)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	createPod(t, ctx, c, corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-vip-" + node, Namespace: apiVIPLeaseNamespace, Labels: map[string]string{"app": kubeVIPAppLabel}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "kube-vip", UID: "kube-vip-uid", Controller: &isController}}},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "kube-vip", Image: "ghcr.io/kube-vip/kube-vip:v1.2.3"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	})
}

func apiVIPLease(t *testing.T, ctx context.Context, c client.Client, holder string) {
	t.Helper()
	ensureKubeSystem(t, ctx, c)
	seconds, transitions := int32(10), int32(4)
	renewed := metav1.NewMicroTime(time.Now())
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: apiVIPLeaseName, Namespace: apiVIPLeaseNamespace},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &seconds, LeaseTransitions: &transitions, AcquireTime: &renewed, RenewTime: &renewed},
	}
	if err := c.Create(ctx, lease); err != nil {
		t.Fatal(err)
	}
}

func apiVIPHolder(t *testing.T, ctx context.Context, c client.Client) (string, int32) {
	t.Helper()
	var lease coordinationv1.Lease
	if err := c.Get(ctx, client.ObjectKey{Namespace: apiVIPLeaseNamespace, Name: apiVIPLeaseName}, &lease); err != nil {
		t.Fatal(err)
	}
	return *lease.Spec.HolderIdentity, *lease.Spec.LeaseTransitions
}

// The 8.4 s API VIP blip of an upgrade on the simulated fabric came from the
// k0s restart of the controller that held the kube-vip lease. The phase now
// names another controller as the holder before it gives the holder its
// K0sUpdate, and waits one lease duration until the old holder let go.
func TestControlPlanePhaseMovesTheAPIVIPOffTheHolderBeforeItsK0sUpdate(t *testing.T) {
	c, ctx, run := controlPlaneWorld(t)
	for _, name := range []string{"node-a", "node-b", "node-c"} {
		createDepotHost(t, ctx, c, name, v1alpha1.RoleControlPlane, v1alpha1.RoleWorkload)
		setEtcd(t, ctx, c, name, 3, true)
		preloadedNodeUpgrade(t, ctx, c, name)
	}
	kubeVIPPod(t, ctx, c, "node-a", true)
	kubeVIPPod(t, ctx, c, "node-b", false)
	kubeVIPPod(t, ctx, c, "node-c", true)
	apiVIPLease(t, ctx, c, "node-a")

	run(phaseResult{Message: "controlplane: node-a cordoned"})
	run(phaseResult{Message: "controlplane: moving the API VIP from node-a to node-c"})
	if holder, transitions := apiVIPHolder(t, ctx, c); holder != "node-c" || transitions != 5 {
		t.Fatalf("lease holder %s transitions %d, want node-c (the ready kube-vip) and 5", holder, transitions)
	}
	if steps := getNodeUpgrade(t, ctx, c, "node-a").Spec.Steps; !slices.Equal(steps, []string{v1alpha1.StepPreload}) {
		t.Fatalf("node-a must not restart k0s while it may still announce the VIP: %v", steps)
	}
	run(phaseResult{Message: "controlplane: waiting for node-a to release the API VIP to node-c"})
	if steps := getNodeUpgrade(t, ctx, c, "node-a").Spec.Steps; !slices.Equal(steps, []string{v1alpha1.StepPreload}) {
		t.Fatalf("node-a must wait one lease duration: %v", steps)
	}

	key := apiVIPMovedAnnotation(controlPlaneFlow())
	if err := setNodeUpgradeAnnotation(ctx, c, v1alpha1.NodeUpgradeName("v2", "node-a"), key, time.Now().Add(-11*time.Second).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	run(phaseResult{Message: "controlplane: node-a drained"})
	if steps := getNodeUpgrade(t, ctx, c, "node-a").Spec.Steps; !slices.Equal(steps, []string{v1alpha1.StepPreload, v1alpha1.StepK0sUpdate}) {
		t.Fatalf("node-a steps %v", steps)
	}
}

func TestControlPlanePhaseRestartsTheHolderWhenNoOtherKubeVIPIsReady(t *testing.T) {
	c, ctx, run := controlPlaneWorld(t)
	for _, name := range []string{"node-a", "node-b"} {
		createDepotHost(t, ctx, c, name, v1alpha1.RoleControlPlane, v1alpha1.RoleWorkload)
		setEtcd(t, ctx, c, name, 2, true)
		preloadedNodeUpgrade(t, ctx, c, name)
	}
	kubeVIPPod(t, ctx, c, "node-a", true)
	kubeVIPPod(t, ctx, c, "node-b", false)
	apiVIPLease(t, ctx, c, "node-a")

	run(phaseResult{Message: "controlplane: node-a cordoned"})
	run(phaseResult{Message: "controlplane: node-a drained"})
	if holder, _ := apiVIPHolder(t, ctx, c); holder != "node-a" {
		t.Fatalf("the lease must stay with node-a when no other kube-vip is ready, got %s", holder)
	}
}

func TestWorkersPhaseMovesTheAPIVIPOffAController(t *testing.T) {
	if !workersFlow().HandOffAPIVIP || !controlPlaneFlow().HandOffAPIVIP {
		t.Fatal("both flows restart k0s on controllers (K0sUpdate, K0sReconfigure, Reboot) and must move the API VIP first")
	}
}

func TestMergeRulesKeepsARuleForNamedObjectsApart(t *testing.T) {
	merged := mergeRules(fixedRules())
	var named, leases []string
	for _, rule := range merged {
		if !slices.Contains(rule.APIGroups, "coordination.k8s.io") {
			continue
		}
		if len(rule.ResourceNames) > 0 {
			named = append(named, rule.ResourceNames...)
			if !slices.Equal(rule.Verbs, []string{"patch"}) {
				t.Fatalf("the named lease rule grants %v", rule.Verbs)
			}
			continue
		}
		leases = append(leases, rule.Verbs...)
	}
	if !slices.Equal(named, []string{apiVIPLeaseName}) {
		t.Fatalf("named lease rules %v", named)
	}
	if slices.Contains(leases, "patch") || slices.Contains(leases, "update") {
		t.Fatalf("the operator must not patch every lease: %v", leases)
	}
}
