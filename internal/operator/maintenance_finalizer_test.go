package operator

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func (w *maintWorld) hasFinalizer(name string) bool {
	w.t.Helper()
	host := w.host(name)
	return controllerutil.ContainsFinalizer(&host, MaintenanceFinalizer)
}

func (w *maintWorld) hostGone(name string) bool {
	err := w.c.Get(w.ctx, client.ObjectKey{Name: name}, &platformv1.Host{})
	return apierrors.IsNotFound(err)
}

// deleteHost deletes the Host and returns when it was deleted.
func (w *maintWorld) deleteHost(name string) time.Time {
	w.t.Helper()
	host := w.host(name)
	must(w.t, w.c.Delete(w.ctx, &host))
	host = w.host(name)
	if host.DeletionTimestamp == nil {
		w.t.Fatal("the finalizer must hold the Host")
	}
	return host.DeletionTimestamp.Time
}

// enterWithMigration takes n3 into maintenance and leaves a running
// migration of the maintenance behind, as a deletion while entering would.
func (w *maintWorld) enterWithMigration() {
	w.t.Helper()
	w.create(maintVMI("web", "n3", true), maintVM("web", nil))
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	if len(w.migrations()) != 1 || !w.node("n3").Spec.Unschedulable || !w.noout[2] {
		w.t.Fatalf("entering: migrations %d, cordoned %v, noout %v", len(w.migrations()), w.node("n3").Spec.Unschedulable, w.noout)
	}
}

// The finalizer is on the Host exactly while it has status.maintenance.
func TestMaintenanceFinalizerFollowsTheMaintenance(t *testing.T) {
	w := newMaintWorld(t)
	w.reconcile("n3")
	if w.hasFinalizer("n3") {
		t.Fatal("a Host out of maintenance has no finalizer")
	}
	w.health, w.checks = "HEALTH_WARN", []string{"OSD_DOWN"}
	w.setMaintenance("n3", true)
	w.reconcile("n3")
	if w.hasFinalizer("n3") || w.condition("n3").Reason != platformv1.ReasonMaintenanceRefused {
		t.Fatal("a refused maintenance has nothing to undo")
	}
	w.health, w.checks = "HEALTH_OK", nil
	w.reconcile("n3")
	if !w.hasFinalizer("n3") || w.host("n3").Status.Maintenance == nil {
		t.Fatal("the finalizer comes before status.maintenance")
	}
	for range 3 {
		w.reconcile("n3")
	}
	if !platformv1.InMaintenance(w.host("n3")) || !w.hasFinalizer("n3") {
		t.Fatal("in maintenance with the finalizer")
	}
	w.setMaintenance("n3", false)
	for range 2 {
		w.reconcile("n3")
	}
	if w.host("n3").Status.Maintenance != nil || w.hasFinalizer("n3") {
		t.Fatalf("left: status %+v, finalizer %v", w.host("n3").Status.Maintenance, w.hasFinalizer("n3"))
	}
}

// A Host that entered maintenance under an operator without the finalizer
// gets it from the new one.
func TestMaintenanceFinalizerOnAHostFromAnOlderOperator(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	host := w.host("n3")
	controllerutil.RemoveFinalizer(&host, MaintenanceFinalizer)
	must(t, w.c.Update(w.ctx, &host))
	w.r = w.reconciler()
	w.reconcile("n3")
	if !w.hasFinalizer("n3") {
		t.Fatal("the new operator adds the finalizer")
	}
}

// A Host deleted during its maintenance goes once its cordon, its noout
// flags and the migrations of the maintenance are undone.
func TestMaintenanceDeletedHostUndoesTheMaintenance(t *testing.T) {
	w := newMaintWorld(t)
	w.enterWithMigration()
	w.deleteHost("n3")
	w.r = w.reconciler()
	if result := w.reconcile("n3"); result.RequeueAfter != 0 {
		t.Fatalf("result %+v", result)
	}
	if !w.hostGone("n3") {
		t.Fatal("the Host goes")
	}
	if w.node("n3").Spec.Unschedulable || w.noout[2] || len(w.migrations()) != 0 {
		t.Fatalf("cordoned %v, noout %v, migrations %d", w.node("n3").Spec.Unschedulable, w.noout, len(w.migrations()))
	}
}

// Ceph does not answer: the deleted Host waits, at most
// maintenanceFinalizerTimeout, then goes with a Warning event that names
// the flags left behind.
func TestMaintenanceDeletedHostGivesUpOnAnUnreachableCeph(t *testing.T) {
	w := newMaintWorld(t)
	w.enterWithMigration()
	recorder := record.NewFakeRecorder(10)
	w.cephFail = "no running rook-ceph-operator pod"
	deleted := w.deleteHost("n3")
	r := w.reconciler()
	r.Recorder = recorder
	w.now = deleted.Add(time.Minute)
	if result, err := r.Reconcile(w.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "n3"}}); err != nil || result.RequeueAfter != maintenanceStepInterval {
		t.Fatalf("result %+v, err %v", result, err)
	}
	if w.hostGone("n3") {
		t.Fatal("the Host waits for Ceph")
	}
	if w.node("n3").Spec.Unschedulable || len(w.migrations()) != 0 {
		t.Fatal("what does not need Ceph is undone at once")
	}
	w.now = deleted.Add(maintenanceFinalizerTimeout + time.Second)
	if _, err := r.Reconcile(w.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "n3"}}); err != nil {
		t.Fatal(err)
	}
	if !w.hostGone("n3") {
		t.Fatal("after the timeout the Host goes")
	}
	if !w.noout[2] {
		t.Fatal("the flag could not be cleared")
	}
	select {
	case event := <-recorder.Events:
		if !strings.HasPrefix(event, "Warning "+ReasonMaintenanceLeftovers) || !strings.Contains(event, "ceph osd rm-noout osd.2") {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("no event names what is left")
	}
}

// bedrock node remove deletes a Host whose Node and OSDs are gone: only the
// migrations are undone, without Ceph.
func TestMaintenanceDeletedHostThatIsRemoved(t *testing.T) {
	w := newMaintWorld(t)
	w.enterWithMigration()
	host := w.host("n3")
	host.Annotations = map[string]string{HostRemovingAnnotation: "true"}
	must(t, w.c.Update(w.ctx, &host))
	before := len(w.commands)
	w.deleteHost("n3")
	w.reconcile("n3")
	if !w.hostGone("n3") || len(w.migrations()) != 0 || len(w.commands) != before {
		t.Fatalf("gone %v, migrations %d, ceph %v", w.hostGone("n3"), len(w.migrations()), w.commands[before:])
	}
}

// The removal drops the finalizer itself, also without an operator.
func TestRemovalDeletesAHostInMaintenance(t *testing.T) {
	w := newMaintWorld(t)
	w.enterWithMigration()
	env := RemoveEnv{Client: w.c, Interval: time.Millisecond, Log: func(string) {}}
	if err := deleteHostObjects(w.ctx, env, removalTarget{Name: "n3"}); err != nil {
		t.Fatal(err)
	}
	if !w.hostGone("n3") || len(w.migrations()) != 0 {
		t.Fatalf("gone %v, migrations %d", w.hostGone("n3"), len(w.migrations()))
	}
}

// The finalizer against a real API server: the deletion waits for it, and
// a new operator undoes the cordon and deletes the migration.
func TestMaintenanceFinalizerAgainstTheAPIServer(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, filepath.Join("..", "..", "test", "crds", "kubevirt"), filepath.Join("..", "..", "test", "crds", "rook", "1.21"))
	ctx := context.Background()
	now := time.Now()
	must(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-a"}}))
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
	reconcile := func() {
		t.Helper()
		operator := &MaintenanceReconciler{Client: c, APIReader: c, Exec: func(context.Context, string, string, string, []string) ([]byte, error) {
			t.Fatal("no ceph command without a CephCluster")
			return nil, nil
		}}
		if _, err := operator.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: "n3"}}); err != nil {
			t.Fatal(err)
		}
	}
	var host platformv1.Host
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &host))
	host.Spec.Maintenance = true
	must(t, c.Update(ctx, &host))
	reconcile()
	reconcile()
	var migrations unstructured.UnstructuredList
	migrations.SetGroupVersionKind(vmimGVK.GroupVersion().WithKind(vmimGVK.Kind + "List"))
	must(t, c.List(ctx, &migrations, client.InNamespace("tenant-a")))
	var node corev1.Node
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &node))
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &host))
	if len(migrations.Items) != 1 || !node.Spec.Unschedulable || !slices.Contains(host.Finalizers, MaintenanceFinalizer) {
		t.Fatalf("entering: migrations %d, cordoned %v, finalizers %v", len(migrations.Items), node.Spec.Unschedulable, host.Finalizers)
	}

	must(t, c.Delete(ctx, &host))
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &host))
	if host.DeletionTimestamp == nil {
		t.Fatal("the API server keeps the Host for the finalizer")
	}
	reconcile()
	if err := c.Get(ctx, client.ObjectKey{Name: "n3"}, &host); !apierrors.IsNotFound(err) {
		t.Fatalf("the Host goes: %v", err)
	}
	must(t, c.Get(ctx, client.ObjectKey{Name: "n3"}, &node))
	must(t, c.List(ctx, &migrations, client.InNamespace("tenant-a")))
	if node.Spec.Unschedulable || len(migrations.Items) != 0 {
		t.Fatalf("undone: cordoned %v, migrations %d", node.Spec.Unschedulable, len(migrations.Items))
	}
}
