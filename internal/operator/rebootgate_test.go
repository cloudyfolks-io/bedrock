package operator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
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
	tree   string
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
		if slices.Contains(command, "tree") {
			return []byte(w.tree), nil
		}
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

// drainedCephStatusJSON is ceph status on the 3-node lab 30 s after
// kubectl drain e2e-2 (here n2): its monitor b and osd.2 are down, Rook set
// noout on the host, and the PGs run undersized but active.
const drainedCephStatusJSON = `{"health":{"status":"HEALTH_WARN","checks":{"MON_DOWN":{"severity":"HEALTH_WARN"},"OSD_DOWN":{"severity":"HEALTH_WARN"},"OSD_FLAGS":{"severity":"HEALTH_WARN"},"OSD_HOST_DOWN":{"severity":"HEALTH_WARN"},"PG_DEGRADED":{"severity":"HEALTH_WARN"}}},"quorum_names":["a","c"],"osdmap":{"num_osds":3,"num_up_osds":2},"pgmap":{"num_pgs":169,"misplaced_objects":0,"pgs_by_state":[{"state_name":"active+undersized+degraded","count":85},{"state_name":"active+undersized","count":84}]}}`

const drainedOSDTreeJSON = `{"nodes":[{"id":-1,"name":"default","type":"root","children":[-7,-5,-3]},{"id":-3,"name":"n1","type":"host","children":[0]},{"id":0,"name":"osd.0","type":"osd","status":"up"},{"id":-5,"name":"n3","type":"host","children":[1]},{"id":1,"name":"osd.1","type":"osd","status":"up"},{"id":-7,"name":"n2","type":"host","children":[2]},{"id":2,"name":"osd.2","type":"osd","status":"down"}]}`

func (w *rebootGateWorld) monitors() {
	w.t.Helper()
	for mon, host := range map[string]string{"a": "n1", "b": "n2", "c": "n3"} {
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-mon-" + mon, Namespace: storageNamespace, Labels: map[string]string{"app": "rook-ceph-mon", "mon": mon}},
			Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{NodeSelector: map[string]string{corev1.LabelHostname: host}}}},
		}
		must(w.t, w.c.Create(context.Background(), deployment))
	}
}

// kured runs the gate after the drain, and the drain stops the monitor and
// the OSDs of the host: Ceph is never HEALTH_OK then. On the 3-node lab
// Ceph showed exactly these checks 30 s after kubectl drain e2e-2, so a
// gate that wants HEALTH_OK holds every reboot of a Ceph host until kured
// gives up after 15 minutes.
func TestRebootGateAllowsTheCephWarningsOfTheOwnDrain(t *testing.T) {
	w := newRebootGateWorld(t)
	w.monitors()
	w.node("n2", pendingReboot)
	w.status, w.tree = drainedCephStatusJSON, drainedOSDTreeJSON
	if gate := w.reconcile("n2"); gate == nil || !gate.Allowed || gate.Message != "" {
		t.Fatalf("the drained host itself must be allowed to reboot: %+v", gate)
	}
}

func TestRebootGateHoldsForCephProblemsOfOtherHosts(t *testing.T) {
	for _, tc := range []struct {
		name, host, status, tree, want string
	}{
		// The same status read for another host: the down OSD and
		// monitor are not its own.
		{name: "monitor of another host", host: "n1", status: drainedCephStatusJSON, tree: drainedOSDTreeJSON, want: "ceph: out of quorum: mon.b on n2"},
		{name: "OSD of another host", host: "n1",
			status: strings.Replace(strings.Replace(drainedCephStatusJSON, `"MON_DOWN":{"severity":"HEALTH_WARN"},`, "", 1), `["a","c"]`, `["a","b","c"]`, 1),
			tree:   drainedOSDTreeJSON, want: "ceph: down: osd.2 on n2"},
		{name: "noout on the whole cluster", host: "n2", status: strings.Replace(drainedCephStatusJSON, `"OSD_FLAGS"`, `"OSDMAP_FLAGS"`, 1), tree: drainedOSDTreeJSON, want: "ceph: health is HEALTH_WARN (OSDMAP_FLAGS)"},
		{name: "inactive PGs", host: "n2", status: strings.Replace(drainedCephStatusJSON, `"active+undersized","count":84`, `"undersized+peered","count":84`, 1), tree: drainedOSDTreeJSON, want: "ceph: 84 of 169 PGs are not active"},
		{name: "a warning without checks", host: "n2", status: warnCephStatusJSON, tree: drainedOSDTreeJSON, want: "ceph: health is HEALTH_WARN"},
		{name: "HEALTH_ERR", host: "n2", status: strings.Replace(drainedCephStatusJSON, `"status":"HEALTH_WARN"`, `"status":"HEALTH_ERR"`, 1), tree: drainedOSDTreeJSON, want: "ceph: health is HEALTH_ERR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRebootGateWorld(t)
			w.monitors()
			w.node(tc.host, pendingReboot)
			w.status, w.tree = tc.status, tc.tree
			gate := w.reconcile(tc.host)
			// The own cordon of the drain does not count; n2 is not
			// cordoned in the cases for n1.
			if gate == nil || gate.Allowed || gate.Message != tc.want {
				t.Fatalf("gate %+v, want the message %q", gate, tc.want)
			}
		})
	}
}

func (w *rebootGateWorld) host(name string, change func(*v1alpha1.Host)) {
	w.t.Helper()
	var host v1alpha1.Host
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Name: name}, &host))
	change(&host)
	must(w.t, w.c.Status().Update(context.Background(), &host))
}

func (w *rebootGateWorld) precheck(name string) *v1alpha1.RebootGateStatus {
	w.t.Helper()
	w.reconcile(name)
	var host v1alpha1.Host
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Name: name}, &host))
	return host.Status.RebootPrecheck
}

func rebootRequired(host *v1alpha1.Host) { host.Status.RebootRequired = true }

// kured 1.23 drains the host before its reboot command runs. A refusal
// there left e2e-2 drained for 15 minutes (VMs moved, OSD down) and kured
// did it again every period. The pre-lock check runs as soon as the agent
// reports the sentinel, before kured annotates the Node or takes its lock.
func TestRebootPrecheckRunsBeforeKuredTakesTheLock(t *testing.T) {
	w := newRebootGateWorld(t)
	w.host("n2", rebootRequired)
	precheck := w.precheck("n2")
	if precheck == nil || !precheck.Allowed || precheck.Message != "" || !precheck.CheckedAt.Time.Equal(w.now) {
		t.Fatalf("precheck %+v", precheck)
	}
	if gate := w.reconcile("n2"); gate != nil {
		t.Fatalf("no post-drain gate without kured's annotation: %+v", gate)
	}
	w.now = w.now.Add(rebootGateInterval)
	w.node("n1", func(node *corev1.Node) { node.Spec.Unschedulable = true })
	if precheck := w.precheck("n2"); precheck.Allowed || precheck.Message != "the Node n1 is cordoned" || !precheck.CheckedAt.Time.Equal(w.now) {
		t.Fatalf("another cordoned host must hold the reboot before the lock: %+v", precheck)
	}
	w.host("n2", func(host *v1alpha1.Host) { host.Status.RebootRequired = false })
	if precheck := w.precheck("n2"); precheck != nil {
		t.Fatalf("the precheck must go with the sentinel: %+v", precheck)
	}
}

// The drain warnings that the post-drain gate accepts (15c327c6) come from
// the drain of the host itself. Before the drain they mean that a host is
// down: the pre-lock check wants HEALTH_OK.
func TestRebootPrecheckWantsHealthOKAndNotTheDrainWarnings(t *testing.T) {
	w := newRebootGateWorld(t)
	w.monitors()
	w.host("n2", rebootRequired)
	w.node("n2", pendingReboot)
	w.status, w.tree = drainedCephStatusJSON, drainedOSDTreeJSON
	gate := w.reconcile("n2")
	var host v1alpha1.Host
	must(t, w.c.Get(context.Background(), client.ObjectKey{Name: "n2"}, &host))
	if gate == nil || !gate.Allowed {
		t.Fatalf("the post-drain gate must still accept the own drain: %+v", gate)
	}
	if precheck := host.Status.RebootPrecheck; precheck == nil || precheck.Allowed || precheck.Message != "ceph: health is HEALTH_WARN" {
		t.Fatalf("precheck %+v", precheck)
	}
	if w.execs != 2 {
		t.Fatalf("both checks must share one ceph status (and the osd tree): %d ceph calls", w.execs)
	}
	w.status = strings.Replace(cleanCephStatusJSON, `"active+clean"`, `"active+clean+remapped"`, 1)
	w.now = w.now.Add(rebootGateInterval)
	if precheck := w.precheck("n2"); precheck.Allowed {
		t.Fatalf("HEALTH_OK with PGs that are not active+clean must hold: %+v", precheck)
	}
}

// An admin cordons a host for maintenance; it may still reboot itself
// when all else is fine. Other hosts wait for it.
func TestRebootPrecheckLetsACordonedHostRebootItself(t *testing.T) {
	w := newRebootGateWorld(t)
	w.node("n2", func(node *corev1.Node) { node.Spec.Unschedulable = true })
	w.host("n2", rebootRequired)
	w.host("n1", rebootRequired)
	if precheck := w.precheck("n2"); precheck == nil || !precheck.Allowed {
		t.Fatalf("the own cordon must not hold the reboot: %+v", precheck)
	}
	if precheck := w.precheck("n1"); precheck == nil || precheck.Allowed || precheck.Message != "the Node n2 is cordoned" {
		t.Fatalf("precheck of another host %+v", precheck)
	}
}

func TestRebootPrecheckHoldsAFencedHostAndForFencedOrDownHosts(t *testing.T) {
	w := newRebootGateWorld(t)
	w.host("n2", func(host *v1alpha1.Host) {
		host.Status.RebootRequired = true
		host.Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseRecovering}
	})
	w.host("n3", func(host *v1alpha1.Host) {
		host.Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseSuspected}
	})
	var down corev1.Node
	must(t, w.c.Get(context.Background(), client.ObjectKey{Name: "n3"}, &down))
	down.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	must(t, w.c.Status().Update(context.Background(), &down))
	want := "the Node n3 is not Ready; the host n3 is Suspected; the host itself is Recovering"
	if precheck := w.precheck("n2"); precheck == nil || precheck.Allowed || precheck.Message != want {
		t.Fatalf("precheck %+v, want %q", precheck, want)
	}
}

func TestRebootPrecheckHoldsWhenCephCannotBeRead(t *testing.T) {
	w := newRebootGateWorld(t)
	w.host("n2", rebootRequired)
	w.status = "not json"
	if precheck := w.precheck("n2"); precheck == nil || precheck.Allowed || !strings.Contains(precheck.Message, "ceph: cannot read the status") {
		t.Fatalf("precheck %+v", precheck)
	}
}

// apt writes the sentinel on every host the same night, and the hosts then
// wait for each other. On the round-5 lab the pre-lock checks of three
// waiting hosts made three ceph status execs per 10 seconds (one per host,
// about a second each in the rook operator pod, one after the other).
// They share one status per interval; the check after the drain still
// reads its own.
func TestRebootPrecheckSharesOneCephStatusBetweenTheWaitingHosts(t *testing.T) {
	w := newRebootGateWorld(t)
	names := []string{"n1", "n2", "n3"}
	for _, name := range names {
		w.host(name, rebootRequired)
	}
	round := func() {
		t.Helper()
		for _, name := range names {
			if precheck := w.precheck(name); precheck == nil || !precheck.Allowed || !precheck.CheckedAt.Time.Equal(w.now) {
				t.Fatalf("precheck of %s %+v", name, precheck)
			}
		}
	}
	round()
	if w.execs != 1 {
		t.Fatalf("three waiting hosts must share one ceph status: %d ceph calls", w.execs)
	}
	w.now = w.now.Add(rebootGateInterval)
	round()
	if w.execs != 2 {
		t.Fatalf("the next interval must read ceph status again: %d ceph calls", w.execs)
	}
	w.now = w.now.Add(time.Second)
	w.node("n2", pendingReboot)
	w.status = warnCephStatusJSON
	if gate := w.reconcile("n2"); gate == nil || gate.Allowed || w.execs != 3 {
		t.Fatalf("the check after the drain must read ceph status itself: %+v, %d ceph calls", gate, w.execs)
	}
}
