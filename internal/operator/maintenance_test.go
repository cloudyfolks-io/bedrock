package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// maintWorld is a 3-host cluster n1, n2, n3: each host a controller with
// one OSD (osd.0, osd.1, osd.2) and one monitor (a, b, c), pools of size 3
// and min_size 2. Its ceph answers from the fields.
type maintWorld struct {
	t        *testing.T
	ctx      context.Context
	c        client.Client
	r        *MaintenanceReconciler
	now      time.Time
	health   string
	checks   []string
	unclean  int
	quorum   []string
	down     map[int]bool
	noout    map[int]bool
	minSize  int
	cephFail string
	commands []string
}

func newMaintWorld(t *testing.T) *maintWorld {
	t.Helper()
	w := &maintWorld{t: t, ctx: context.Background(), now: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC), health: "HEALTH_OK", quorum: []string{"a", "b", "c"}, down: map[int]bool{}, noout: map[int]bool{}, minSize: 2}
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{removalPod("rook-ceph-operator-1", storageNamespace, rookOperatorContainer, "n3"), removalPod("rook-ceph-operator-2", storageNamespace, rookOperatorContainer, "n1")}
	for i, mon := range []string{"a", "b", "c"} {
		name := fmt.Sprintf("n%d", i+1)
		host := removalHost(name, true, v1alpha1.RoleControlPlane, v1alpha1.RoleCephOSD)
		host.Status.ReportedAt = &metav1.Time{Time: w.now}
		node := removalNode(name, fmt.Sprintf("10.0.0.%d", i+1), true)
		deployment := removalDeployment("rook-ceph-mon-"+mon, rookMonApp, name)
		deployment.Labels["mon"] = mon
		deployment.Labels["ceph_daemon_id"] = mon
		objects = append(objects, &host, &node, deployment)
	}
	w.c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.Host{}).Build()
	cephCluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace}}}
	must(t, w.c.Create(w.ctx, cephCluster))
	w.r = w.reconciler()
	return w
}

// reconciler is a new operator: it keeps nothing in memory.
func (w *maintWorld) reconciler() *MaintenanceReconciler {
	return &MaintenanceReconciler{Client: w.c, Exec: w.exec, Now: func() time.Time { return w.now }}
}

func (w *maintWorld) exec(_ context.Context, namespace, pod, container string, command []string) ([]byte, error) {
	if namespace != storageNamespace || container != rookOperatorContainer {
		return nil, fmt.Errorf("exec in %s/%s %s", namespace, pod, container)
	}
	args := slices.DeleteFunc(slices.Clone(command[1:]), func(arg string) bool { return strings.HasPrefix(arg, "--") })
	line := strings.Join(args, " ")
	w.commands = append(w.commands, pod+": "+line)
	if w.cephFail != "" {
		return nil, fmt.Errorf("%s", w.cephFail)
	}
	switch {
	case line == "status json" || line == "status --format json" || strings.HasPrefix(line, "status"):
		return w.statusJSON(), nil
	case strings.HasPrefix(line, "osd tree"):
		return w.treeJSON(), nil
	case strings.HasPrefix(line, "osd pool ls detail"):
		return []byte(fmt.Sprintf(`[{"pool_name":"bedrock-block","size":3,"min_size":%d},{"pool_name":".mgr","size":3,"min_size":2}]`, w.minSize)), nil
	case strings.HasPrefix(line, "osd dump"):
		return w.dumpJSON(), nil
	case strings.HasPrefix(line, "osd add-noout"), strings.HasPrefix(line, "osd rm-noout"):
		for _, name := range args[2:] {
			id, err := strconv.Atoi(strings.TrimPrefix(name, "osd."))
			if err != nil {
				return nil, err
			}
			w.noout[id] = args[1] == "add-noout"
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected ceph command %q", line)
}

func (w *maintWorld) statusJSON() []byte {
	checks := map[string]any{}
	for _, check := range w.checks {
		checks[check] = map[string]any{"severity": "HEALTH_WARN"}
	}
	states := []map[string]any{{"state_name": "active+clean", "count": 64 - w.unclean}}
	if w.unclean > 0 {
		states = append(states, map[string]any{"state_name": "active+undersized+degraded", "count": w.unclean})
	}
	up := 0
	for id := range 3 {
		if !w.down[id] {
			up++
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"health":       map[string]any{"status": w.health, "checks": checks},
		"osdmap":       map[string]any{"num_up_osds": up},
		"pgmap":        map[string]any{"num_pgs": 64, "misplaced_objects": 0, "pgs_by_state": states},
		"quorum_names": w.quorum,
		"monmap":       map[string]any{"num_mons": 3},
	})
	return raw
}

func (w *maintWorld) treeJSON() []byte {
	nodes := []map[string]any{{"id": -1, "name": "default", "type": "root", "children": []int{-2, -3, -4}}}
	for id := range 3 {
		nodes = append(nodes, map[string]any{"id": -2 - id, "name": fmt.Sprintf("n%d", id+1), "type": "host", "children": []int{id}})
	}
	for id := range 3 {
		status := "up"
		if w.down[id] {
			status = "down"
		}
		nodes = append(nodes, map[string]any{"id": id, "name": fmt.Sprintf("osd.%d", id), "type": "osd", "status": status, "reweight": 1})
	}
	raw, _ := json.Marshal(map[string]any{"nodes": nodes})
	return raw
}

func (w *maintWorld) dumpJSON() []byte {
	var osds []map[string]any
	for id := range 3 {
		state := []string{"exists", "up"}
		if w.noout[id] {
			state = append(state, "noout")
		}
		osds = append(osds, map[string]any{"osd": id, "state": state})
	}
	raw, _ := json.Marshal(map[string]any{"osds": osds})
	return raw
}

func (w *maintWorld) reconcile(name string) ctrl.Result {
	w.t.Helper()
	result, err := w.r.Reconcile(w.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		w.t.Fatal(err)
	}
	return result
}

func (w *maintWorld) host(name string) v1alpha1.Host {
	w.t.Helper()
	var host v1alpha1.Host
	must(w.t, w.c.Get(w.ctx, client.ObjectKey{Name: name}, &host))
	return host
}

func (w *maintWorld) node(name string) corev1.Node {
	w.t.Helper()
	var node corev1.Node
	must(w.t, w.c.Get(w.ctx, client.ObjectKey{Name: name}, &node))
	return node
}

func (w *maintWorld) setMaintenance(name string, on bool) {
	w.t.Helper()
	host := w.host(name)
	host.Spec.Maintenance = on
	must(w.t, w.c.Update(w.ctx, &host))
}

func (w *maintWorld) condition(name string) metav1.Condition {
	w.t.Helper()
	condition := meta.FindStatusCondition(w.host(name).Status.Conditions, v1alpha1.ConditionMaintenanceMode)
	if condition == nil {
		w.t.Fatalf("%s has no MaintenanceMode condition", name)
	}
	return *condition
}

func (w *maintWorld) create(objects ...client.Object) {
	w.t.Helper()
	for _, object := range objects {
		must(w.t, w.c.Create(w.ctx, object))
	}
}

func maintVMI(name, node string, migratable bool) *unstructured.Unstructured {
	instance := vmi(name, migratable)
	_ = unstructured.SetNestedField(instance.Object, node, "status", "nodeName")
	_ = unstructured.SetNestedField(instance.Object, "Running", "status", "phase")
	return &instance
}

func maintVM(name string, annotations map[string]any) *unstructured.Unstructured {
	machine := vm(name, annotations)
	return &machine
}

func (w *maintWorld) migrations() []unstructured.Unstructured {
	w.t.Helper()
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(vmimGVK.GroupVersion().WithKind(vmimGVK.Kind + "List"))
	must(w.t, w.c.List(w.ctx, &list))
	return list.Items
}

func (w *maintWorld) finishMigration(migration unstructured.Unstructured, phase string) {
	w.t.Helper()
	must(w.t, unstructured.SetNestedField(migration.Object, phase, "status", "phase"))
	must(w.t, w.c.Update(w.ctx, &migration))
}

func (w *maintWorld) moveVMI(name, node string) {
	w.t.Helper()
	instance := &unstructured.Unstructured{}
	instance.SetGroupVersionKind(vmiGVK)
	must(w.t, w.c.Get(w.ctx, client.ObjectKey{Namespace: "tenant-a", Name: name}, instance))
	must(w.t, unstructured.SetNestedField(instance.Object, node, "status", "nodeName"))
	must(w.t, w.c.Update(w.ctx, instance))
}

func tenantPod(name, node string) *corev1.Pod {
	pod := podOn(name, node)
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning}
	return &pod
}

func (w *maintWorld) podExists(namespace, name string) bool {
	var pod corev1.Pod
	return w.c.Get(w.ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pod) == nil
}

func (w *maintWorld) ran(prefix string) int {
	count := 0
	for _, command := range w.commands {
		if strings.Contains(command, ": "+prefix) {
			count++
		}
	}
	return count
}

// The whole cycle on n3: one VM live-migrates away, the other pods are
// evicted, noout only on osd.2 of n3, and back. A new operator (a restart)
// continues at every step.
func TestMaintenanceEntersAndLeavesAHost(t *testing.T) {
	w := newMaintWorld(t)
	daemon := tenantPod("fabric-node-x", "n3")
	daemon.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "fabric-node", UID: "ds"}}
	launcher := tenantPod("virt-launcher-web-abcde", "n3")
	launcher.Labels = map[string]string{vmNameLabel: "web", "kubevirt.io": "virt-launcher"}
	w.create(maintVMI("web", "n3", true), maintVM("web", nil), maintVMI("db", "n1", false), tenantPod("api-1", "n3"), tenantPod("api-2", "n2"), daemon, launcher)

	w.reconcile("n3")
	if meta.FindStatusCondition(w.host("n3").Status.Conditions, v1alpha1.ConditionMaintenanceMode) != nil {
		t.Fatal("a host that never asked for maintenance gets no condition")
	}

	w.setMaintenance("n3", true)
	w.reconcile("n3")
	host := w.host("n3")
	if host.Status.Maintenance == nil || host.Status.Maintenance.Phase != v1alpha1.MaintenancePhaseEntering || !host.Status.Maintenance.StartedAt.Time.Equal(w.now) {
		t.Fatalf("status after the checks %+v", host.Status.Maintenance)
	}
	if c := w.condition("n3"); c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonEnteringMaintenance {
		t.Fatalf("condition %+v", c)
	}
	if w.node("n3").Spec.Unschedulable || w.ran("osd add-noout") != 0 {
		t.Fatal("the checks write the status before they act")
	}

	w.r = w.reconciler()
	w.now = w.now.Add(10 * time.Second)
	w.reconcile("n3")
	if !w.node("n3").Spec.Unschedulable {
		t.Fatal("the Node must be cordoned")
	}
	if !w.noout[2] || w.noout[0] || w.noout[1] {
		t.Fatalf("noout only on osd.2 of n3: %v", w.noout)
	}
	if got := w.host("n3").Status.Maintenance.NoOutOSDs; !slices.Equal(got, []int32{2}) {
		t.Fatalf("recorded noout OSDs %v", got)
	}
	for _, command := range w.commands {
		if strings.HasPrefix(command, "rook-ceph-operator-1:") {
			t.Fatalf("ceph ran in the rook-ceph-operator pod on n3, which the drain evicts: %s", command)
		}
		if strings.Contains(command, "set noout") || strings.Contains(command, "set-group") {
			t.Fatalf("noout must be per OSD, never cluster-wide or on the CRUSH host (Rook clears that): %s", command)
		}
	}
	migrations := w.migrations()
	if len(migrations) != 1 || migrations[0].GetNamespace() != "tenant-a" || migrations[0].GetLabels()[MaintenanceHostLabel] != "n3" {
		t.Fatalf("migrations %+v", migrations)
	}
	if vmiName, _, _ := unstructured.NestedString(migrations[0].Object, "spec", "vmiName"); vmiName != "web" {
		t.Fatalf("migration of %q", vmiName)
	}
	if c := w.condition("n3"); !strings.Contains(c.Message, "VMs left 1") || !strings.Contains(c.Message, "tenant-a/web migrating") || !strings.Contains(c.Message, "noout on osd.2") {
		t.Fatalf("progress %q", c.Message)
	}
	if !w.podExists("tenant-a", "api-1") {
		t.Fatal("the other pods wait for the VMs")
	}

	w.r = w.reconciler()
	w.reconcile("n3")
	if got := len(w.migrations()); got != 1 {
		t.Fatalf("a running migration must not get a second one: %d", got)
	}

	w.finishMigration(w.migrations()[0], "Succeeded")
	w.moveVMI("web", "n1")
	launcher.Status.Phase = corev1.PodSucceeded
	must(t, w.c.Status().Update(w.ctx, launcher))
	w.reconcile("n3")
	if w.podExists("tenant-a", "api-1") {
		t.Fatal("api-1 must be evicted")
	}
	if !w.podExists("tenant-a", "fabric-node-x") || !w.podExists("tenant-a", "api-2") {
		t.Fatal("DaemonSet pods and pods of other hosts stay")
	}
	w.now = w.now.Add(10 * time.Second)
	w.reconcile("n3")
	host = w.host("n3")
	if host.Status.Maintenance.Phase != v1alpha1.MaintenancePhaseInMaintenance || host.Status.Maintenance.Migrated != 1 || host.Status.Maintenance.EnteredAt == nil {
		t.Fatalf("status %+v", host.Status.Maintenance)
	}
	c := w.condition("n3")
	if c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonInMaintenance || !strings.Contains(c.Message, "1 VM live-migrated") || !strings.Contains(c.Message, "entered in 20s") {
		t.Fatalf("condition %+v", c)
	}
	if !v1alpha1.InMaintenance(host) {
		t.Fatal("InMaintenance")
	}

	// In maintenance a new operator keeps the cordon and the flag.
	w.r = w.reconciler()
	node := w.node("n3")
	node.Spec.Unschedulable = false
	must(t, w.c.Update(w.ctx, &node))
	w.noout[2] = false
	if result := w.reconcile("n3"); result.RequeueAfter != maintenanceHoldInterval {
		t.Fatalf("result %+v", result)
	}
	if !w.node("n3").Spec.Unschedulable || !w.noout[2] {
		t.Fatal("a host in maintenance keeps its cordon and noout")
	}

	// Leaving: uncordon, then noout only after the OSD is up.
	w.down[2] = true
	w.quorum = []string{"a", "b"}
	w.unclean = 20
	w.setMaintenance("n3", false)
	w.now = w.now.Add(time.Hour)
	w.r = w.reconciler()
	w.reconcile("n3")
	host = w.host("n3")
	if host.Status.Maintenance.Phase != v1alpha1.MaintenancePhaseLeaving || w.node("n3").Spec.Unschedulable {
		t.Fatalf("leaving: status %+v, Node cordoned %v", host.Status.Maintenance, w.node("n3").Spec.Unschedulable)
	}
	if len(w.migrations()) != 0 {
		t.Fatal("leaving deletes the migrations of the maintenance")
	}
	if !w.noout[2] || !strings.Contains(w.condition("n3").Message, "waiting for osd.2 of the host to be up before noout is cleared") {
		t.Fatalf("noout %v, message %q", w.noout, w.condition("n3").Message)
	}
	if c := w.condition("n3"); c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonLeavingMaintenance {
		t.Fatalf("condition %+v", c)
	}
	w.down[2] = false
	w.r = w.reconciler()
	w.reconcile("n3")
	if w.noout[2] || w.host("n3").Status.Maintenance.NoOutOSDs != nil {
		t.Fatal("noout must be cleared once osd.2 is up")
	}
	if c := w.condition("n3"); !strings.Contains(c.Message, "mon.c to join the quorum") || !strings.Contains(c.Message, "20 of 64 PGs are not active+clean") {
		t.Fatalf("progress %q", c.Message)
	}
	w.quorum = []string{"a", "b", "c"}
	w.unclean = 0
	w.now = w.now.Add(90 * time.Second)
	w.reconcile("n3")
	host = w.host("n3")
	if host.Status.Maintenance != nil {
		t.Fatalf("status %+v", host.Status.Maintenance)
	}
	if c := w.condition("n3"); c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonNotInMaintenance || !strings.Contains(c.Message, "left maintenance in 1m30s after 1h0m0s in maintenance") {
		t.Fatalf("condition %+v", c)
	}
	before := len(w.commands)
	w.reconcile("n3")
	if len(w.commands) != before {
		t.Fatal("a host out of maintenance needs no ceph command")
	}
}

// An admin uncordons a host in maintenance. The scheduler binds the pods
// that waited for it (the Rook monitor and OSD) at once; the cordon comes
// back, and the host is drained again, so it does not run them while its
// status says drained.
func TestMaintenanceDrainsAgainWhatStartsOnTheHostWhileItWasUncordoned(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 4 {
		w.reconcile("n3")
	}
	if !v1alpha1.InMaintenance(w.host("n3")) {
		t.Fatalf("not in maintenance: %+v", w.host("n3").Status.Maintenance)
	}
	node := w.node("n3")
	node.Spec.Unschedulable = false
	must(t, w.c.Update(w.ctx, &node))
	osd := tenantPod("rook-ceph-osd-2-abcde", "n3")
	osd.Namespace = "rook-ceph"
	w.create(osd)

	result := w.reconcile("n3")
	if !w.node("n3").Spec.Unschedulable {
		t.Fatal("the cordon must come back")
	}
	if w.podExists("rook-ceph", "rook-ceph-osd-2-abcde") {
		t.Fatal("the OSD pod that started while the host was uncordoned must be drained again")
	}
	if c := w.condition("n3"); c.Status != metav1.ConditionTrue || c.Reason != v1alpha1.ReasonInMaintenance || !strings.Contains(c.Message, "draining them again (left 1): rook-ceph/rook-ceph-osd-2-abcde") {
		t.Fatalf("condition %+v", c)
	}
	if result.RequeueAfter != maintenanceStepInterval {
		t.Fatalf("a drain in progress is looked at again soon: %+v", result)
	}
	result = w.reconcile("n3")
	if c := w.condition("n3"); strings.Contains(c.Message, "draining") || result.RequeueAfter != maintenanceHoldInterval {
		t.Fatalf("drained again: %+v, %+v", c, result)
	}
}

// Rook fails over the monitor of a host that is in maintenance for about
// 20 minutes: its canary for the replacement waits Pending (no other host
// can take it) until Rook gives up and scales the old monitor back. A host
// uncordoned in that time takes the canary and loses its monitor to a new
// one, so leaving waits for the canary to go before it uncordons.
func TestMaintenanceLeavesOnlyWhenRookRunsNoMonitorFailover(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 4 {
		w.reconcile("n3")
	}
	if !v1alpha1.InMaintenance(w.host("n3")) {
		t.Fatalf("not in maintenance: %+v", w.host("n3").Status.Maintenance)
	}
	canary := removalDeployment("rook-ceph-mon-d-canary", rookMonApp, "")
	canary.Spec.Template.Spec.NodeSelector = nil
	w.create(canary)

	w.setMaintenance("n3", false)
	w.reconcile("n3")
	if !w.node("n3").Spec.Unschedulable {
		t.Fatal("the host must stay cordoned while Rook places a monitor canary")
	}
	if c := w.condition("n3"); c.Reason != v1alpha1.ReasonLeavingMaintenance || !strings.Contains(c.Message, "waiting for Rook to end its failover of a monitor (rook-ceph-mon-d-canary)") {
		t.Fatalf("condition %+v", c)
	}

	must(t, w.c.Delete(w.ctx, canary))
	w.reconcile("n3")
	if w.node("n3").Spec.Unschedulable {
		t.Fatal("the host is uncordoned once the canary is gone")
	}
	// A canary that appears after the uncordon does not cordon it again.
	w.create(removalDeployment("rook-ceph-mon-e-canary", rookMonApp, ""))
	w.reconcile("n3")
	if w.node("n3").Spec.Unschedulable {
		t.Fatal("leaving never cordons again")
	}
}

func TestMaintenanceProblems(t *testing.T) {
	base := func() maintenanceFacts {
		now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
		hosts, nodes := removalControllers(3, true)
		for i := range hosts {
			hosts[i].Status.ReportedAt = &metav1.Time{Time: now}
		}
		f := maintenanceFacts{Host: hosts[2], Hosts: hosts, Nodes: nodes, Node: &nodes[2], Now: now}
		f.Ceph = &maintenanceCeph{
			Report: cephReport{Health: "HEALTH_OK", PGs: 64, CleanPGs: 64, ActivePGs: 64, UpOSDs: 3},
			Quorum: []string{"a", "b", "c"}, MonmapCount: 3, Mons: []string{"c"}, CrushHost: "n3",
			Tree:  crushTreeOf("n1", "n2", "n3"),
			Pools: []cephPool{{Name: "bedrock-block", Size: 3, MinSize: 2}},
		}
		return f
	}
	cases := map[string]struct {
		change func(*maintenanceFacts)
		want   []string
	}{
		"healthy": {func(*maintenanceFacts) {}, nil},
		"informational ceph warning": {func(f *maintenanceFacts) {
			f.Ceph.Report.Health = "HEALTH_WARN"
			f.Ceph.Checks = []string{"RECENT_CRASH"}
		}, nil},
		"another host in maintenance": {func(f *maintenanceFacts) {
			f.Hosts[0].Status.Maintenance = &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseInMaintenance}
		}, []string{"the host n1 is in maintenance (InMaintenance): one host at a time", "etcd: without the host only 1 of 3 controllers is healthy (n2), etcd needs 2 for its quorum"}},
		"another host leaving maintenance": {func(f *maintenanceFacts) {
			f.Hosts[0].Status.Maintenance = &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseLeaving}
		}, []string{"the host n1 is in maintenance (Leaving): one host at a time", "etcd: without the host only 1 of 3 controllers is healthy (n2), etcd needs 2 for its quorum"}},
		"another host not ready": {func(f *maintenanceFacts) {
			f.Nodes[1].Status.Conditions[0].Status = corev1.ConditionUnknown
			f.Hosts[1].Status.Checks.EtcdHealthy = false
		}, []string{"the Node n2 is not Ready", "etcd: without the host only 1 of 3 controllers is healthy (n1), etcd needs 2 for its quorum"}},
		"another node cordoned": {func(f *maintenanceFacts) { f.Nodes[0].Spec.Unschedulable = true }, []string{"the Node n1 is cordoned"}},
		"another host fenced": {func(f *maintenanceFacts) {
			f.Hosts[0].Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseFenced}
		}, []string{"the host n1 is Fenced"}},
		"another host removed": {func(f *maintenanceFacts) {
			f.Hosts[0].Annotations = map[string]string{HostRemovingAnnotation: "true"}
		}, []string{"bedrock node remove takes the host n1 out of the cluster"}},
		"the host itself not ready": {func(f *maintenanceFacts) { f.Node.Status.Conditions[0].Status = corev1.ConditionFalse }, []string{"the Node of the host is not Ready: its VMs cannot live-migrate and its pods cannot be drained (spec.maintenance still holds automatic fencing; fence the host or bring it back first)"}},
		"the host itself fenced": {func(f *maintenanceFacts) {
			f.Host.Status.Fencing = &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhaseSuspected}
		}, []string{"the host itself is Suspected"}},
		"kured reboots a host": {func(f *maintenanceFacts) { f.KuredLocks = []string{"n1"} }, []string{"kured holds its reboot lock for n1"}},
		"upgrade":              {func(f *maintenanceFacts) { f.Upgrades = []string{"the upgrade to v2 runs"} }, []string{"the upgrade to v2 runs"}},
		"etcd would lose its quorum": {func(f *maintenanceFacts) {
			f.Hosts[0].Status.Checks.EtcdHealthy = false
		}, []string{"etcd: without the host only 1 of 3 controllers is healthy (n2), etcd needs 2 for its quorum"}},
		"stale agent report": {func(f *maintenanceFacts) {
			f.Hosts[0].Status.ReportedAt = &metav1.Time{Time: f.Now.Add(-time.Hour)}
		}, []string{"etcd: without the host only 1 of 3 controllers is healthy (n2), etcd needs 2 for its quorum"}},
		"single controller": {func(f *maintenanceFacts) {
			f.Hosts = []v1alpha1.Host{f.Host}
			f.Nodes = []corev1.Node{*f.Node}
			f.Ceph = nil
		}, []string{"no other Ready and schedulable Node can take the VMs and pods of the host", "etcd: the host is the only controller; the cluster cannot run without it"}},
		"ceph warning": {func(f *maintenanceFacts) {
			f.Ceph.Report.Health = "HEALTH_WARN"
			f.Ceph.Checks = []string{"OSD_DOWN", "RECENT_CRASH"}
		}, []string{"ceph: health is HEALTH_WARN (OSD_DOWN)"}},
		"ceph noout of another maintenance": {func(f *maintenanceFacts) {
			f.Ceph.Report.Health = "HEALTH_WARN"
			f.Ceph.Checks = []string{"OSD_FLAGS"}
		}, []string{"ceph: health is HEALTH_WARN (OSD_FLAGS)"}},
		"ceph error": {func(f *maintenanceFacts) {
			f.Ceph.Report.Health = "HEALTH_ERR"
			f.Ceph.Checks = []string{"RECENT_CRASH"}
		}, []string{"ceph: health is HEALTH_ERR (RECENT_CRASH)"}},
		"PGs not clean":  {func(f *maintenanceFacts) { f.Ceph.Report.CleanPGs = 60 }, []string{"ceph: 4 of 64 PGs are not active+clean"}},
		"monitor quorum": {func(f *maintenanceFacts) { f.Ceph.Quorum = []string{"b", "c"} }, []string{"ceph: without the monitor c the quorum has 1 of 3 monitors, it needs 2"}},
		"min_size": {func(f *maintenanceFacts) {
			f.Ceph.Pools = append(f.Ceph.Pools, cephPool{Name: "triple", Size: 3, MinSize: 3})
		}, []string{"ceph: pool triple needs 3 hosts with OSDs up for min_size 3, only 2 other hosts have them; the I/O would stop"}},
		"min_size of several pools": {func(f *maintenanceFacts) {
			f.Ceph.Pools = append(f.Ceph.Pools, cephPool{Name: "triple", Size: 3, MinSize: 3}, cephPool{Name: "also", Size: 3, MinSize: 3})
		}, []string{"ceph: 2 pools (also, triple) need 3 hosts with OSDs up for min_size 3, only 2 other hosts have them; the I/O would stop"}},
		"min_size with one other host": {func(f *maintenanceFacts) {
			f.Ceph.Tree = crushTreeOf("n1", "n3")
		}, []string{"ceph: pool bedrock-block needs 2 hosts with OSDs up for min_size 2, only 1 other host has them; the I/O would stop"}},
		"min_size ignores a host without OSDs": {func(f *maintenanceFacts) {
			f.Ceph.Pools = append(f.Ceph.Pools, cephPool{Name: "triple", Size: 3, MinSize: 3})
			f.Ceph.CrushHost = "n4"
		}, nil},
		"ceph unreadable": {func(f *maintenanceFacts) {
			f.Ceph = nil
			f.CephError = "no running rook-ceph-operator pod in rook-ceph"
		}, []string{"ceph: cannot read the state: no running rook-ceph-operator pod in rook-ceph"}},
		"vm that cannot migrate": {func(f *maintenanceFacts) {
			f.VMIs = []unstructured.Unstructured{vmi("db", false), vmi("web", true)}
			f.VMs = []unstructured.Unstructured{vm("db", nil)}
		}, []string{"vms: tenant-a/db cannot live-migrate (DisksNotLiveMigratable) and lacks bedrock.cloudyfolks.io/allow-shutdown=true"}},
		"vm that may shut down": {func(f *maintenanceFacts) {
			f.VMIs = []unstructured.Unstructured{vmi("db", false)}
			f.VMs = []unstructured.Unstructured{vm("db", map[string]any{allowShutdownAnnotation: "true"})}
		}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := base()
			tc.change(&f)
			if got := maintenanceProblems(f); !slices.Equal(got, tc.want) {
				t.Fatalf("problems\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// A refused maintenance changes nothing and is checked again; it starts
// by itself once the checks pass, and goes when it is no longer asked for.
func TestMaintenanceRefusesWhileCephIsNotHealthyAndChecksAgain(t *testing.T) {
	w := newMaintWorld(t)
	w.health = "HEALTH_WARN"
	w.checks = []string{"PG_DEGRADED"}
	w.unclean = 3
	w.setMaintenance("n2", true)
	if result := w.reconcile("n2"); result.RequeueAfter != maintenanceRefusedInterval {
		t.Fatalf("result %+v", result)
	}
	c := w.condition("n2")
	want := "refused, checked again every 30 s (set spec.maintenance to false to cancel): ceph: health is HEALTH_WARN (PG_DEGRADED); ceph: 3 of 64 PGs are not active+clean"
	if c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonMaintenanceRefused || c.Message != want {
		t.Fatalf("condition %+v", c)
	}
	if w.host("n2").Status.Maintenance != nil || w.node("n2").Spec.Unschedulable || w.ran("osd add-noout") != 0 {
		t.Fatal("a refusal changes nothing")
	}

	w.setMaintenance("n2", false)
	w.reconcile("n2")
	if c := w.condition("n2"); c.Reason != v1alpha1.ReasonNotInMaintenance || c.Status != metav1.ConditionFalse {
		t.Fatalf("a cancelled refusal: %+v", c)
	}

	w.setMaintenance("n2", true)
	w.reconcile("n2")
	w.health, w.checks, w.unclean = "HEALTH_OK", nil, 0
	w.r = w.reconciler()
	w.reconcile("n2")
	if status := w.host("n2").Status.Maintenance; status == nil || status.Phase != v1alpha1.MaintenancePhaseEntering {
		t.Fatalf("the maintenance must start once Ceph is healthy: %+v", status)
	}
}

// Round-5 lab test (2): while one host is in maintenance, a second one is
// refused, also when both ask at once.
func TestMaintenanceTakesOneHostAtATime(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	w.setMaintenance("n2", true)
	w.reconcile("n3")
	w.reconcile("n2")
	if w.host("n3").Status.Maintenance == nil {
		t.Fatal("n3 enters")
	}
	c := w.condition("n2")
	if c.Reason != v1alpha1.ReasonMaintenanceRefused || !strings.Contains(c.Message, "the host n3 is in maintenance (Entering): one host at a time") {
		t.Fatalf("n2: %+v", c)
	}
	w.reconcile("n3")
	w.reconcile("n3")
	w.reconcile("n2")
	c = w.condition("n2")
	for _, want := range []string{"the host n3 is in maintenance (InMaintenance)", "etcd: without the host only 1 of 3 controllers is healthy (n1)"} {
		if !strings.Contains(c.Message, want) {
			t.Errorf("n2 refusal %q lacks %q", c.Message, want)
		}
	}
	if strings.Contains(c.Message, "the Node n3 is cordoned") {
		t.Errorf("n2 refusal %q repeats the cordon of the host in maintenance", c.Message)
	}
	if w.host("n2").Status.Maintenance != nil || w.node("n2").Spec.Unschedulable {
		t.Fatal("n2 must stay in service")
	}
}

// A controller in maintenance can be powered off at any time: it does not
// count for the etcd majority that another maintenance must keep, even
// while it still reports a healthy etcd member.
func TestMaintenanceEtcdCountsAControllerInMaintenanceAsGone(t *testing.T) {
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	hosts, nodes := removalControllers(3, true)
	for i := range hosts {
		hosts[i].Status.ReportedAt = &metav1.Time{Time: now}
	}
	hosts[2].Status.Maintenance = &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseInMaintenance}
	f := maintenanceFacts{Host: hosts[1], Hosts: hosts, Nodes: nodes, Node: &nodes[1], Now: now}
	if got := maintenanceEtcdProblems(f); len(got) != 1 || !strings.Contains(got[0], "only 1 of 3") {
		t.Fatalf("problems %q", got)
	}
}

// Cancelling while the VMs migrate: the migrations stop, the Node comes
// back, noout goes once the OSD is up (it never went down here).
func TestMaintenanceCancelledWhileEntering(t *testing.T) {
	w := newMaintWorld(t)
	w.create(maintVMI("web", "n3", true), maintVM("web", nil))
	w.setMaintenance("n3", true)
	w.reconcile("n3")
	w.reconcile("n3")
	if len(w.migrations()) != 1 || !w.noout[2] {
		t.Fatal("entering")
	}
	w.setMaintenance("n3", false)
	w.reconcile("n3")
	if len(w.migrations()) != 0 || w.node("n3").Spec.Unschedulable || w.noout[2] {
		t.Fatalf("cancel: migrations %d, cordoned %v, noout %v", len(w.migrations()), w.node("n3").Spec.Unschedulable, w.noout)
	}
	if w.host("n3").Status.Maintenance != nil || w.condition("n3").Reason != v1alpha1.ReasonNotInMaintenance {
		t.Fatalf("status %+v condition %+v", w.host("n3").Status.Maintenance, w.condition("n3"))
	}
}

// Asked for again while leaving: the host never stopped being out of
// service, so it enters again without a new check (which Ceph, degraded
// by this host, would refuse).
func TestMaintenanceAskedAgainWhileLeaving(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	if !v1alpha1.InMaintenance(w.host("n3")) {
		t.Fatal("in maintenance")
	}
	w.down[2] = true
	w.health, w.checks = "HEALTH_WARN", []string{"OSD_DOWN"}
	w.setMaintenance("n3", false)
	w.reconcile("n3")
	if w.host("n3").Status.Maintenance.Phase != v1alpha1.MaintenancePhaseLeaving || !w.noout[2] {
		t.Fatal("leaving, waiting for osd.2")
	}
	w.setMaintenance("n3", true)
	w.reconcile("n3")
	w.reconcile("n3")
	host := w.host("n3")
	if host.Status.Maintenance.Phase != v1alpha1.MaintenancePhaseInMaintenance || !w.node("n3").Spec.Unschedulable || !w.noout[2] {
		t.Fatalf("back in maintenance: %+v", host.Status.Maintenance)
	}
}

// A VM that cannot live-migrate: without the allow-shutdown annotation the
// maintenance is refused; with it the VM is stopped (KubeVirt starts it on
// another host) and the maintenance goes on.
func TestMaintenanceStopsOnlyAVMThatAllowsIt(t *testing.T) {
	w := newMaintWorld(t)
	launcher := tenantPod("virt-launcher-db-abcde", "n3")
	launcher.Labels = map[string]string{vmNameLabel: "db"}
	machine := maintVM("db", nil)
	w.create(maintVMI("db", "n3", false), machine, launcher)
	w.setMaintenance("n3", true)
	w.reconcile("n3")
	if c := w.condition("n3"); c.Reason != v1alpha1.ReasonMaintenanceRefused || !strings.Contains(c.Message, "vms: tenant-a/db cannot live-migrate") {
		t.Fatalf("condition %+v", c)
	}
	machine.SetAnnotations(map[string]string{allowShutdownAnnotation: "true"})
	must(t, w.c.Update(w.ctx, machine))
	w.reconcile("n3")
	w.reconcile("n3")
	if w.podExists("tenant-a", "virt-launcher-db-abcde") {
		t.Fatal("the launcher of a VM that allows a shutdown is deleted")
	}
	if len(w.migrations()) != 0 {
		t.Fatal("no migration for a VM that cannot migrate")
	}
	if c := w.condition("n3"); !strings.Contains(c.Message, "tenant-a/db cannot live-migrate and allows a shutdown") {
		t.Fatalf("progress %q", c.Message)
	}
}

// A migration that fails is tried again up to three times; then the
// maintenance waits and says how to try again.
func TestMaintenanceRetriesAFailedMigrationThreeTimes(t *testing.T) {
	w := newMaintWorld(t)
	w.create(maintVMI("web", "n3", true), maintVM("web", nil))
	w.setMaintenance("n3", true)
	w.reconcile("n3")
	for attempt := 1; attempt <= maintenanceMigrationAttempts; attempt++ {
		w.reconcile("n3")
		migrations := w.migrations()
		if len(migrations) != attempt {
			t.Fatalf("attempt %d: %d migrations", attempt, len(migrations))
		}
		for _, migration := range migrations {
			if phase, _, _ := unstructured.NestedString(migration.Object, "status", "phase"); phase == "" {
				w.finishMigration(migration, "Failed")
			}
		}
	}
	w.reconcile("n3")
	if len(w.migrations()) != maintenanceMigrationAttempts {
		t.Fatal("no fourth migration")
	}
	c := w.condition("n3")
	if c.Reason != v1alpha1.ReasonEnteringMaintenance || !strings.Contains(c.Message, "tenant-a/web: 3 migrations failed") || !strings.Contains(c.Message, "delete the failed ones to try again") {
		t.Fatalf("condition %+v", c)
	}
}

// A PodDisruptionBudget that holds a pod keeps the host entering, with the
// pod in the progress. The real eviction API is tested in TestDrainNode.
func TestMaintenanceReportsThePodsThatAreLeft(t *testing.T) {
	w := newMaintWorld(t)
	terminating := tenantPod("slow", "n3")
	terminating.Finalizers = []string{"example.com/hold"}
	w.create(terminating)
	must(t, w.c.Delete(w.ctx, terminating))
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	c := w.condition("n3")
	if c.Reason != v1alpha1.ReasonEnteringMaintenance || !strings.HasSuffix(c.Message, "VMs left 0; pods left 1 (evictions wait for PodDisruptionBudgets): tenant-a/slow") {
		t.Fatalf("condition %+v", c)
	}
}

// A pod that tolerates the cordon would come straight back after an
// eviction (ovn-central, the fabric controller): it stays and does not hold
// the maintenance.
func TestMaintenanceLeavesThePodsThatTolerateTheCordon(t *testing.T) {
	w := newMaintWorld(t)
	everything := tenantPod("everywhere", "n3")
	everything.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	w.create(everything)
	cordon := tenantPod("cordon", "n3")
	cordon.Spec.Tolerations = []corev1.Toleration{{Key: corev1.TaintNodeUnschedulable, Operator: corev1.TolerationOpExists}}
	w.create(cordon)
	other := tenantPod("other", "n3")
	other.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}, {Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists}}
	w.create(other)
	w.setMaintenance("n3", true)
	for range 4 {
		w.reconcile("n3")
	}
	if !v1alpha1.InMaintenance(w.host("n3")) {
		t.Fatalf("condition %+v", w.condition("n3"))
	}
	for name, kept := range map[string]bool{"everywhere": true, "cordon": true, "other": false} {
		var pod corev1.Pod
		err := w.c.Get(w.ctx, client.ObjectKey{Namespace: "tenant-a", Name: name}, &pod)
		if kept != (err == nil) {
			t.Fatalf("%s: kept %v, get %v", name, kept, err)
		}
	}
}

// bedrock node remove owns a host that it removes: the maintenance does
// not uncordon it or touch its OSDs.
func TestMaintenanceLeavesAHostThatIsRemovedAlone(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	host := w.host("n3")
	host.Annotations = map[string]string{HostRemovingAnnotation: "true"}
	host.Spec.Maintenance = false
	must(t, w.c.Update(w.ctx, &host))
	before := len(w.commands)
	w.reconcile("n3")
	if !w.node("n3").Spec.Unschedulable || len(w.commands) != before || w.host("n3").Status.Maintenance.Phase != v1alpha1.MaintenancePhaseInMaintenance {
		t.Fatal("a removed host is left alone")
	}
}

// Without Ceph the maintenance needs no ceph command; without the Node of
// the host leaving does not wait for its OSDs.
func TestMaintenanceWithoutCeph(t *testing.T) {
	w := newMaintWorld(t)
	cephCluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace}}}
	must(t, w.c.Delete(w.ctx, cephCluster))
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	if !v1alpha1.InMaintenance(w.host("n3")) || len(w.commands) != 0 {
		t.Fatalf("in maintenance %v, ceph commands %v", v1alpha1.InMaintenance(w.host("n3")), w.commands)
	}
	w.setMaintenance("n3", false)
	w.reconcile("n3")
	if w.host("n3").Status.Maintenance != nil {
		t.Fatal("left")
	}
}

func TestMaintenanceLeavesAHostWhoseNodeIsGone(t *testing.T) {
	w := newMaintWorld(t)
	w.setMaintenance("n3", true)
	for range 3 {
		w.reconcile("n3")
	}
	node := w.node("n3")
	must(t, w.c.Delete(w.ctx, &node))
	w.down[2] = true
	w.setMaintenance("n3", false)
	w.reconcile("n3")
	if w.host("n3").Status.Maintenance != nil || w.noout[2] {
		t.Fatalf("a host without a Node leaves at once and drops its flags: %+v %v", w.host("n3").Status.Maintenance, w.noout)
	}
}

func TestParseNoOutOSDs(t *testing.T) {
	got, err := parseNoOutOSDs([]byte(`{"osds":[{"osd":0,"state":["exists","up"]},{"osd":1,"state":["exists","noout","up"]},{"osd":7,"state":["noout"]}]}`))
	if err != nil || !slices.Equal(got, []int32{1, 7}) {
		t.Fatalf("%v %v", got, err)
	}
}

// The agent and the reboot gate write the Host status every few seconds: a
// step decided on a Host whose other status fields changed meanwhile is
// still written, and keeps their values. A step decided on a stale
// status.maintenance is not.
func TestMaintenanceStatusSurvivesOtherWriters(t *testing.T) {
	w := newMaintWorld(t)
	stale := w.host("n3")
	other := w.host("n3")
	other.Status.RebootRequired = true
	must(t, w.c.Status().Update(w.ctx, &other))
	entering := &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseEntering, StartedAt: metav1.NewTime(w.now)}
	must(t, w.r.setStatus(w.ctx, &stale, entering, metav1.ConditionFalse, v1alpha1.ReasonEnteringMaintenance, "the checks passed"))
	got := w.host("n3")
	if !got.Status.RebootRequired || got.Status.Maintenance == nil || w.condition("n3").Reason != v1alpha1.ReasonEnteringMaintenance {
		t.Fatalf("status %+v", got.Status)
	}

	decided := w.host("n3")
	moved := w.host("n3")
	moved.Status.Maintenance = nil
	must(t, w.c.Status().Update(w.ctx, &moved))
	err := w.r.setStatus(w.ctx, &decided, &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseInMaintenance, StartedAt: metav1.NewTime(w.now)}, metav1.ConditionTrue, v1alpha1.ReasonInMaintenance, "done")
	if err == nil || !strings.Contains(err.Error(), "changed while the maintenance stepped") {
		t.Fatalf("a stale step must not be written: %v", err)
	}
	if w.host("n3").Status.Maintenance != nil {
		t.Fatal("status.maintenance overwritten")
	}
}
