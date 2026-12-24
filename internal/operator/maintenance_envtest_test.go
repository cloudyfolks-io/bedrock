package operator

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// The maintenance against a real API server: the Host CRD takes
// status.maintenance, KubeVirt's CRD takes the migration, the eviction API
// honours a PodDisruptionBudget, and a new operator resumes from the
// status alone. The cluster has no Ceph.
func TestMaintenanceAgainstTheAPIServer(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "kubevirt"), filepath.Join("..", "..", "test", "crds", "rook", "1.21"))
	ctx := context.Background()
	now := time.Now()
	for _, namespace := range []string{"tenant-a", storageNamespace} {
		must(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))
	}
	for _, name := range []string{"n1", "n2", "n3"} {
		createNodeWithStatus(t, ctx, c, readyNode(name, "amd64"))
		host := platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane, platformv1.RoleWorkload}}}
		must(t, c.Create(ctx, &host))
		host.Status = platformv1.HostStatus{Checks: &platformv1.HostChecks{EtcdHealthy: true, EtcdMembers: 3}, ReportedAt: &metav1.Time{Time: now}}
		must(t, c.Status().Update(ctx, &host))
	}
	instance := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"name": "web", "namespace": "tenant-a"},
		"spec":     map[string]any{"domain": map[string]any{"devices": map[string]any{}}},
	}}
	must(t, c.Create(ctx, instance))
	must(t, unstructured.SetNestedField(instance.Object, "n3", "status", "nodeName"))
	must(t, unstructured.SetNestedField(instance.Object, "Running", "status", "phase"))
	must(t, unstructured.SetNestedSlice(instance.Object, []any{map[string]any{"type": "LiveMigratable", "status": "True"}}, "status", "conditions"))
	must(t, c.Update(ctx, instance))
	for _, name := range []string{"web-1", "guarded"} {
		pod := podOn(name, "n3")
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		createPod(t, ctx, c, pod)
	}
	zero := intstr.FromInt32(0)
	budget := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: "guarded", Namespace: "tenant-a"},
		Spec:       policyv1.PodDisruptionBudgetSpec{MaxUnavailable: &zero, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "guarded"}}},
	}
	must(t, c.Create(ctx, budget))
	budget.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: budget.Generation, DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1}
	must(t, c.Status().Update(ctx, budget))

	newOperator := func() *MaintenanceReconciler {
		return &MaintenanceReconciler{Client: c, APIReader: c, Exec: func(context.Context, string, string, string, []string) ([]byte, error) {
			t.Fatal("no ceph command without a CephCluster")
			return nil, nil
		}}
	}
	reconcile := func() {
		t.Helper()
		if _, err := newOperator().Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "n3"}}); err != nil {
			t.Fatal(err)
		}
	}
	host := func() platformv1.Host {
		t.Helper()
		var host platformv1.Host
		must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &host))
		return host
	}
	message := func() string {
		t.Helper()
		condition := meta.FindStatusCondition(host().Status.Conditions, platformv1.ConditionMaintenanceMode)
		if condition == nil {
			t.Fatal("no MaintenanceMode condition")
		}
		return condition.Reason + ": " + condition.Message
	}
	migrations := func() []unstructured.Unstructured {
		t.Helper()
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(vmimGVK.GroupVersion().WithKind(vmimGVK.Kind + "List"))
		must(t, c.List(ctx, &list, client.InNamespace("tenant-a")))
		return list.Items
	}

	h := host()
	h.Spec.Maintenance = true
	must(t, c.Update(ctx, &h))
	reconcile()
	if status := host().Status.Maintenance; status == nil || status.Phase != platformv1.MaintenancePhaseEntering {
		t.Fatalf("status %+v (%s)", status, message())
	}
	reconcile()
	if got := message(); !strings.HasPrefix(got, "EnteringMaintenance: Node cordoned; VMs left 1: tenant-a/web migrating (attempt 1)") {
		t.Fatalf("progress %q", got)
	}
	if list := migrations(); len(list) != 1 || !strings.HasPrefix(list[0].GetName(), "maintenance-n3-") {
		t.Fatalf("migrations %+v", list)
	}

	// KubeVirt moves the VM.
	migration := migrations()[0]
	must(t, unstructured.SetNestedField(migration.Object, "Succeeded", "status", "phase"))
	must(t, c.Status().Update(ctx, &migration))
	must(t, c.Get(ctx, client.ObjectKey{Namespace: "tenant-a", Name: "web"}, instance))
	must(t, unstructured.SetNestedField(instance.Object, "n1", "status", "nodeName"))
	must(t, c.Update(ctx, instance))
	reconcile()
	reconcile()
	if got := message(); !strings.HasSuffix(got, "pods left 2 (evictions wait for PodDisruptionBudgets): tenant-a/guarded, tenant-a/web-1") {
		t.Fatalf("progress %q", got)
	}
	var evicted corev1.Pod
	must(t, c.Get(ctx, client.ObjectKey{Namespace: "tenant-a", Name: "web-1"}, &evicted))
	if evicted.DeletionTimestamp == nil {
		t.Fatal("web-1 must be evicted")
	}
	var guarded corev1.Pod
	must(t, c.Get(ctx, client.ObjectKey{Namespace: "tenant-a", Name: "guarded"}, &guarded))
	if guarded.DeletionTimestamp != nil {
		t.Fatal("the budget must hold guarded")
	}

	// The budget allows it now; the pods finish (no kubelet here).
	must(t, c.Delete(ctx, budget))
	reconcile()
	for _, name := range []string{"web-1", "guarded"} {
		must(t, client.IgnoreNotFound(c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: name}}, client.GracePeriodSeconds(0))))
	}
	reconcile()
	if !platformv1.InMaintenance(host()) || host().Status.Maintenance.Migrated != 1 {
		t.Fatalf("status %+v (%s)", host().Status.Maintenance, message())
	}
	var node corev1.Node
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &node))
	if !node.Spec.Unschedulable {
		t.Fatal("cordoned")
	}

	h = host()
	h.Spec.Maintenance = false
	must(t, c.Update(ctx, &h))
	reconcile()
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &node))
	if node.Spec.Unschedulable || host().Status.Maintenance != nil || len(migrations()) != 0 {
		t.Fatalf("left: cordoned %v, status %+v, migrations %d", node.Spec.Unschedulable, host().Status.Maintenance, len(migrations()))
	}
	if got := message(); !strings.HasPrefix(got, "NotInMaintenance: left maintenance") {
		t.Fatalf("condition %q", got)
	}
	if columns := host().Status.Conditions; !slices.ContainsFunc(columns, func(condition metav1.Condition) bool { return condition.Type == platformv1.ConditionMaintenanceMode }) {
		t.Fatal("the condition stays, False")
	}
}
