package operator

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

const warnCephStatusJSON = `{"health":{"status":"HEALTH_WARN"},"osdmap":{"num_up_osds":3},"pgmap":{"num_pgs":64,"misplaced_objects":0,"pgs_by_state":[{"state_name":"active+clean","count":64}]}}`

type rebootGateWorld struct {
	t      *testing.T
	c      client.Client
	r      *RebootGateReconciler
	now    time.Time
	status string
	execs  int
}

func newRebootGateWorld(t *testing.T) *rebootGateWorld {
	t.Helper()
	w := &rebootGateWorld{t: t, now: time.Date(2026, 12, 11, 7, 20, 0, 0, time.UTC), status: cleanCephStatusJSON}
	objects := []client.Object{removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", "n1")}
	for _, name := range []string{"n1", "n2", "n3"} {
		node := removalNode(name, "10.0.0.1", true)
		objects = append(objects, &node, &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}})
	}
	w.c = fake.NewClientBuilder().WithScheme(newTestScheme(t)).WithObjects(objects...).WithStatusSubresource(&v1alpha1.Host{}).Build()
	cephCluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace}}}
	must(t, w.c.Create(context.Background(), cephCluster))
	w.r = &RebootGateReconciler{Client: w.c, Now: func() time.Time { return w.now }, Exec: func(_ context.Context, _, _, _ string, command []string) ([]byte, error) {
		w.execs++
		return []byte(w.status), nil
	}}
	return w
}

func (w *rebootGateWorld) node(name string, change func(*corev1.Node)) {
	w.t.Helper()
	var node corev1.Node
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Name: name}, &node))
	change(&node)
	must(w.t, w.c.Update(context.Background(), &node))
}

func (w *rebootGateWorld) reconcile(name string) *v1alpha1.RebootGateStatus {
	w.t.Helper()
	if _, err := w.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: name}}); err != nil {
		w.t.Fatal(err)
	}
	var host v1alpha1.Host
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Name: name}, &host))
	return host.Status.RebootGate
}

func pendingReboot(node *corev1.Node) {
	node.Annotations = map[string]string{KuredRebootInProgressAnnotation: "2026-12-11T07:19:57Z"}
	node.Spec.Unschedulable = true
}

// On the 3-node lab kured on e2e-2 took the lock 4-30 s after noout made
// Ceph HEALTH_WARN, before the Prometheus alert fired, and rebooted. The
// gate reads ceph status itself when kured is about to reboot.
func TestRebootGateHoldsWhileCephIsNotHealthyNow(t *testing.T) {
	w := newRebootGateWorld(t)
	if gate := w.reconcile("n2"); gate != nil || w.execs != 0 {
		t.Fatalf("no pending reboot: gate %+v, %d ceph calls", gate, w.execs)
	}
	w.node("n2", pendingReboot)
	w.status = warnCephStatusJSON
	gate := w.reconcile("n2")
	if gate == nil || gate.Allowed || !strings.Contains(gate.Message, "ceph: health is HEALTH_WARN") || !gate.CheckedAt.Time.Equal(w.now) {
		t.Fatalf("gate %+v", gate)
	}
	w.status = cleanCephStatusJSON
	w.now = w.now.Add(time.Second)
	if gate := w.reconcile("n2"); gate.Allowed || w.execs != 1 {
		t.Fatalf("a check within %s must not run ceph again: gate %+v, %d calls", rebootGateInterval, gate, w.execs)
	}
	w.now = w.now.Add(rebootGateInterval)
	if gate := w.reconcile("n2"); !gate.Allowed || gate.Message != "" || !gate.CheckedAt.Time.Equal(w.now) {
		t.Fatalf("gate %+v", gate)
	}
	w.node("n2", func(node *corev1.Node) { node.Annotations = nil; node.Spec.Unschedulable = false })
	if gate := w.reconcile("n2"); gate != nil {
		t.Fatalf("the gate must go with the pending reboot: %+v", gate)
	}
}

func TestRebootGateHoldsWhileAnotherHostIsDownCordonedOrFenced(t *testing.T) {
	w := newRebootGateWorld(t)
	w.node("n2", pendingReboot)
	w.node("n1", func(node *corev1.Node) { node.Spec.Unschedulable = true })
	var down corev1.Node
	must(t, w.c.Get(context.Background(), client.ObjectKey{Name: "n3"}, &down))
	down.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	must(t, w.c.Status().Update(context.Background(), &down))
	var host v1alpha1.Host
	must(t, w.c.Get(context.Background(), client.ObjectKey{Name: "n3"}, &host))
	host.Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseSuspected}
	must(t, w.c.Status().Update(context.Background(), &host))
	gate := w.reconcile("n2")
	want := "the Node n1 is cordoned; the Node n3 is not Ready; the host n3 is Suspected"
	if gate == nil || gate.Allowed || gate.Message != want {
		t.Fatalf("gate %+v, want the message %q (the own cordon of the drain does not count)", gate, want)
	}
}

func TestRebootGateHoldsWhenCephCannotBeRead(t *testing.T) {
	w := newRebootGateWorld(t)
	w.node("n2", pendingReboot)
	w.status = "not json"
	if gate := w.reconcile("n2"); gate == nil || gate.Allowed || !strings.Contains(gate.Message, "ceph: cannot read the status") {
		t.Fatalf("gate %+v", gate)
	}
}
