package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/bmc/bmctest"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// fenceCephFake is a Ceph cluster as the fencing sees it through the
// rook-ceph-operator pod.
type fenceCephFake struct {
	osdUp     map[string]bool
	quorum    []string
	blocklist []string
	calls     []string
	fail      error
}

func (f *fenceCephFake) exec(_ context.Context, namespace, pod, container string, command []string) ([]byte, error) {
	line := strings.Join(command, " ")
	f.calls = append(f.calls, pod+": "+line)
	if f.fail != nil {
		return nil, f.fail
	}
	if namespace != storageNamespace || container != rookOperatorContainer || !slices.Contains(command, rookConfFlag) {
		return nil, fmt.Errorf("unexpected target %s/%s/%s", namespace, pod, container)
	}
	switch {
	case strings.HasPrefix(line, "ceph osd blocklist ls"):
		var entries []map[string]string
		for _, address := range f.blocklist {
			entries = append(entries, map[string]string{"addr": address, "until": "2036-12-10T00:00:00.000000+0000"})
		}
		// Ceph 20 writes the address blocklist and then the range blocklist.
		listed, err := json.Marshal(entries)
		return append(append([]byte("\n"), listed...), "\n[]\n"...), err
	case strings.HasPrefix(line, "ceph osd blocklist add "):
		if command[5] != blocklistExpire {
			return nil, fmt.Errorf("expire %q", command[5])
		}
		f.blocklist = append(f.blocklist, command[4])
		return []byte("blocklisting " + command[4]), nil
	case strings.HasPrefix(line, "ceph osd blocklist rm "):
		f.blocklist = slices.DeleteFunc(f.blocklist, func(a string) bool { return a == command[4] })
		return nil, nil
	case strings.HasPrefix(line, "ceph osd tree"):
		var nodes []map[string]any
		id := 0
		for _, host := range []string{"n1", "n2", "n3"} {
			status := "down"
			if f.osdUp[host] {
				status = "up"
			}
			nodes = append(nodes, map[string]any{"id": -1 - id, "name": host, "type": "host", "children": []int{id}}, map[string]any{"id": id, "name": fmt.Sprintf("osd.%d", id), "type": "osd", "status": status, "reweight": 1})
			id++
		}
		return json.Marshal(map[string]any{"nodes": nodes})
	case strings.HasPrefix(line, "ceph status"):
		return json.Marshal(map[string]any{"quorum_names": f.quorum, "monmap": map[string]any{"num_mons": 3}})
	}
	return nil, fmt.Errorf("unexpected command %q", line)
}

type fenceWorld struct {
	dead   map[string]bool
	t      *testing.T
	ctx    context.Context
	now    time.Time
	c      client.Client
	r      *FencingReconciler
	bmc    *bmctest.Server
	ceph   *fenceCephFake
	events *record.FakeRecorder
}

const fenceVIP = "172.31.250.250"

func fenceNode(name string, index int, now time.Time) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{hostnameLabel: name}, Annotations: map[string]string{fabricJoinAddressAnnotation: fmt.Sprintf("100.64.0.%d", 10+index)}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: fmt.Sprintf("10.0.0.%d", 10+index)}, {Type: corev1.NodeHostName, Address: name}},
			NodeInfo:   corev1.NodeSystemInfo{BootID: "boot-" + name},
		},
	}
}

func fenceHost(name string, index int, now time.Time, withBMC bool, server *bmctest.Server) *v1alpha1.Host {
	reported := metav1.NewTime(now)
	host := &v1alpha1.Host{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec:       v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane, v1alpha1.RoleCephOSD, v1alpha1.RoleWorkload}},
		Status: v1alpha1.HostStatus{
			ReportedAt: &reported,
			Checks:     &v1alpha1.HostChecks{EtcdHealthy: true, EtcdMembers: 3},
			Inventory: v1alpha1.Inventory{
				Firmware: v1alpha1.FirmwareInfo{SystemUUID: fmt.Sprintf("00000000-0000-0000-0000-00000000000%d", index)},
				NICs:     []v1alpha1.NICInfo{{Name: "enp1s0", MAC: fmt.Sprintf("b4:96:91:00:00:0%d", index)}},
				Links: []v1alpha1.LinkInfo{
					{Name: "enp1s0", Addresses: []string{fmt.Sprintf("10.0.0.%d", 10+index), "fe80::1"}},
					{Name: "ovn0", Addresses: []string{fmt.Sprintf("100.64.0.%d", 10+index)}},
					{Name: "lo", Addresses: []string{"127.0.0.1"}},
				},
			},
		},
	}
	if withBMC {
		host.Spec.BMC = &v1alpha1.BMCSpec{Address: server.URL, SecretRef: "bmc-" + name, InsecureSkipVerify: true}
	}
	return host
}

func fenceLease(name string, renewed time.Time) *coordinationv1.Lease {
	renew := metav1.NewMicroTime(renewed)
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: nodeLeaseNamespace, Name: name}, Spec: coordinationv1.LeaseSpec{RenewTime: &renew}}
}

type fenceOptions struct {
	nodes       int
	noBMC       bool
	rookOnDead  bool
	ignoreReset bool
}

func newFenceWorld(t *testing.T, opts fenceOptions) *fenceWorld {
	t.Helper()
	if opts.nodes == 0 {
		opts.nodes = 3
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	server := bmctest.New(true, &bmctest.System{ID: "1", UUID: "00000000-0000-0000-0000-000000000003", MACs: []string{"B4:96:91:00:00:03"}, AllowedResets: []string{"On", "ForceOff"}, IgnoreReset: opts.ignoreReset})
	t.Cleanup(server.Close)
	scheme := newTestScheme(t)
	objects := []client.Object{
		&v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{API: v1alpha1.APISpec{VIP: fenceVIP}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "bmc-n3"}, Data: map[string][]byte{"username": []byte(server.Username), "password": []byte(server.Password)}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "lb"}, Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "10.0.0.200"}}}}},
	}
	rookNode := "n1"
	if opts.rookOnDead {
		rookNode = "n3"
	}
	objects = append(objects, removalPod("rook-ceph-operator-1", storageNamespace, "rook-ceph-operator", rookNode))
	for i := 1; i <= opts.nodes; i++ {
		name := fmt.Sprintf("n%d", i)
		objects = append(objects, fenceNode(name, i, now), fenceHost(name, i, now, name == "n3" && !opts.noBMC, server), fenceLease(name, now),
			removalDeployment("rook-ceph-mon-"+string(rune('a'+i-1)), rookMonApp, name))
	}
	if opts.nodes >= 3 {
		host := objects[len(objects)-3].(*v1alpha1.Host)
		host.Status.Inventory.Links = append(host.Status.Inventory.Links, v1alpha1.LinkInfo{Name: "mgmt0", Addresses: []string{fenceVIP + "/32", "10.0.0.200"}})
		objects = append(objects,
			removalPod("virt-launcher-vm1-abcde", "tenant", "virt-launcher", "n3"),
			removalPod("ovs-ovn-xyz", "kube-system", "ovs", "n3"),
			&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "csi-n3"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "rook-ceph.rbd.csi.ceph.com", NodeName: "n3"}},
			&storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "csi-n1"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "rook-ceph.rbd.csi.ceph.com", NodeName: "n1"}},
		)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Host{}, &corev1.Node{}, &corev1.Pod{}).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		Build()
	ctx := context.Background()
	cephCluster := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster", "metadata": map[string]any{"name": storageNamespace, "namespace": storageNamespace}}}
	if err := c.Create(ctx, cephCluster); err != nil {
		t.Fatal(err)
	}
	vmi := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance", "metadata": map[string]any{"name": "vm1", "namespace": "tenant"}, "status": map[string]any{"nodeName": "n3", "phase": "Running"}}}
	if err := c.Create(ctx, vmi); err != nil {
		t.Fatal(err)
	}
	w := &fenceWorld{dead: map[string]bool{}, t: t, ctx: ctx, now: now, c: c, bmc: server, ceph: &fenceCephFake{osdUp: map[string]bool{"n1": true, "n2": true, "n3": true}, quorum: []string{"a", "b", "c"}}, events: record.NewFakeRecorder(200)}
	w.r = &FencingReconciler{Client: c, APIReader: c, Exec: w.ceph.exec, Recorder: w.events, Now: func() time.Time { return w.now }, Sleep: func(time.Duration) {}}
	return w
}

// advance moves the clock; the hosts that are alive report and renew
// their lease, as their agent and kubelet do.
func (w *fenceWorld) advance(d time.Duration) {
	w.t.Helper()
	w.now = w.now.Add(d)
	var hosts v1alpha1.HostList
	must(w.t, w.c.List(w.ctx, &hosts))
	for _, host := range hosts.Items {
		if w.dead[host.Name] {
			continue
		}
		reported := metav1.NewTime(w.now)
		host.Status.ReportedAt = &reported
		must(w.t, w.c.Status().Update(w.ctx, &host))
		w.renew(host.Name, w.now)
	}
}

func (w *fenceWorld) reconcile(name string) ctrl.Result {
	w.t.Helper()
	result, err := w.r.Reconcile(w.ctx, ctrl.Request{NamespacedName: client.ObjectKey{Name: name}})
	if err != nil {
		w.t.Fatalf("reconcile %s: %v", name, err)
	}
	return result
}

func (w *fenceWorld) host(name string) v1alpha1.Host {
	w.t.Helper()
	var host v1alpha1.Host
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: name}, &host); err != nil {
		w.t.Fatal(err)
	}
	return host
}

func (w *fenceWorld) node(name string) corev1.Node {
	w.t.Helper()
	var node corev1.Node
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: name}, &node); err != nil {
		w.t.Fatal(err)
	}
	return node
}

func (w *fenceWorld) phase(name string) string {
	return fencePhase(w.host(name))
}

// kill makes the host dead since the given time: Node not Ready, no lease
// renewal, no agent report.
func (w *fenceWorld) kill(name string, since time.Time) {
	w.t.Helper()
	node := w.node(name)
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown, LastTransitionTime: metav1.NewTime(since)}}
	if err := w.c.Status().Update(w.ctx, &node); err != nil {
		w.t.Fatal(err)
	}
	w.renew(name, since)
	host := w.host(name)
	reported := metav1.NewTime(since)
	host.Status.ReportedAt = &reported
	if err := w.c.Status().Update(w.ctx, &host); err != nil {
		w.t.Fatal(err)
	}
	w.dead[name] = true
	w.ceph.osdUp[name] = false
	w.ceph.quorum = slices.DeleteFunc(w.ceph.quorum, func(mon string) bool { return mon == string(rune('a'+int(name[1]-'1'))) })
}

func (w *fenceWorld) renew(name string, at time.Time) {
	w.t.Helper()
	var lease coordinationv1.Lease
	if err := w.c.Get(w.ctx, client.ObjectKey{Namespace: nodeLeaseNamespace, Name: name}, &lease); err != nil {
		w.t.Fatal(err)
	}
	renew := metav1.NewMicroTime(at)
	lease.Spec.RenewTime = &renew
	if err := w.c.Update(w.ctx, &lease); err != nil {
		w.t.Fatal(err)
	}
}

// revive brings the Node back Ready with the boot ID.
func (w *fenceWorld) revive(name, bootID string) {
	w.t.Helper()
	node := w.node(name)
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(w.now)}}
	node.Status.NodeInfo.BootID = bootID
	if err := w.c.Status().Update(w.ctx, &node); err != nil {
		w.t.Fatal(err)
	}
	w.dead[name] = false
	w.renew(name, w.now)
}

func (w *fenceWorld) annotate(name, key, value string) {
	w.t.Helper()
	host := w.host(name)
	if host.Annotations == nil {
		host.Annotations = map[string]string{}
	}
	host.Annotations[key] = value
	if err := w.c.Update(w.ctx, &host); err != nil {
		w.t.Fatal(err)
	}
}

func (w *fenceWorld) setting(key, value string) {
	w.t.Helper()
	if err := w.c.Create(w.ctx, &v1alpha1.Setting{ObjectMeta: metav1.ObjectMeta{Name: key}, Spec: v1alpha1.SettingSpec{Value: value}}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *fenceWorld) podsOn(name string) []string {
	var pods corev1.PodList
	if err := w.c.List(w.ctx, &pods, client.MatchingFields{"spec.nodeName": name}); err != nil {
		w.t.Fatal(err)
	}
	var out []string
	for _, pod := range pods.Items {
		out = append(out, pod.Name)
	}
	return out
}

func (w *fenceWorld) drainEvents() []string {
	var out []string
	for {
		select {
		case event := <-w.events.Events:
			out = append(out, event)
		default:
			return out
		}
	}
}

func (w *fenceWorld) condition(name, kind string) *metav1.Condition {
	return meta.FindStatusCondition(w.host(name).Status.Conditions, kind)
}

func (w *fenceWorld) mustPhase(name, want string) {
	w.t.Helper()
	if got := w.phase(name); got != want {
		w.t.Fatalf("phase %q, want %q; fencing %+v; events %v", got, want, w.host(name).Status.Fencing, w.drainEvents())
	}
}

func TestFenceAutomaticBMCFencesAndReleasesAfterARestart(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "IdentityMatched" {
		t.Fatalf("BMCVerified %+v", c)
	}
	w.mustPhase("n3", "")

	w.kill("n3", w.now)
	w.advance(time.Minute)
	result := w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseSuspected)
	if result.RequeueAfter <= 0 {
		t.Fatal("a suspected host must be checked again")
	}
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseSuspected)
	if resets := w.bmc.SystemState("1").Resets; len(resets) != 0 {
		t.Fatalf("no power-off inside the grace period: %v", resets)
	}

	w.advance(5 * time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	if resets := w.bmc.SystemState("1").Resets; !slices.Equal(resets, []string{"ForceOff"}) {
		t.Fatalf("resets %v", resets)
	}
	if fencing := w.host("n3").Status.Fencing; fencing.PowerOffAt == nil || fencing.LeaseVersion == "" {
		t.Fatalf("fencing %+v", fencing)
	}

	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	fencing := w.host("n3").Status.Fencing
	if fencing.ConfirmedBy != confirmedByBMC || fencing.BootID != "boot-n3" {
		t.Fatalf("fencing %+v", fencing)
	}
	if want := []string{"10.0.0.13:0/0", "100.64.0.13:0/0"}; !slices.Equal(fencing.Blocklist, want) {
		t.Fatalf("blocklist %v, want %v (no VIP, no LoadBalancer IP, no link-local)", fencing.Blocklist, want)
	}
	if hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("no taint before the blocklist")
	}

	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	if !slices.Equal(w.ceph.blocklist, []string{"10.0.0.13:0/0", "100.64.0.13:0/0"}) {
		t.Fatalf("ceph blocklist %v", w.ceph.blocklist)
	}
	if !hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("the out-of-service taint is missing")
	}
	if pods := w.podsOn("n3"); len(pods) != 0 {
		t.Fatalf("pods left on n3: %v", pods)
	}
	if pods := w.podsOn("n1"); len(pods) != 1 {
		t.Fatalf("pods of n1 must stay: %v", pods)
	}
	var attachment storagev1.VolumeAttachment
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: "csi-n3"}, &attachment); !apierrors.IsNotFound(err) {
		t.Fatalf("the VolumeAttachment of n3 must be deleted: %v", err)
	}
	if err := w.c.Get(w.ctx, client.ObjectKey{Name: "csi-n1"}, &attachment); err != nil {
		t.Fatalf("the VolumeAttachment of n1 must stay: %v", err)
	}
	if c := w.condition("n3", v1alpha1.ConditionFenced); c == nil || c.Status != metav1.ConditionTrue || !strings.Contains(c.Message, "tenant/vm1") {
		t.Fatalf("Fenced %+v", c)
	}
	for _, call := range w.ceph.calls {
		if !strings.HasPrefix(call, "rook-ceph-operator-1: ") {
			t.Fatalf("ceph call through an unexpected pod: %s", call)
		}
	}

	w.advance(20 * time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)

	w.revive("n3", "boot-n3-new")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseRecovering)
	w.reconcile("n3")
	w.mustPhase("n3", "")
	if len(w.ceph.blocklist) != 0 {
		t.Fatalf("blocklist left: %v", w.ceph.blocklist)
	}
	if hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("the taint must be gone")
	}
	if c := w.condition("n3", v1alpha1.ConditionFenced); c == nil || c.Status != metav1.ConditionFalse || c.Reason != reasonFenceRecovered {
		t.Fatalf("Fenced %+v", c)
	}
	events := strings.Join(w.drainEvents(), "\n")
	for _, reason := range []string{"FenceSuspected", "FencePowerOff", "FenceConfirmed", "Fenced", "FenceRecovering", "FenceRecovered"} {
		if !strings.Contains(events, " "+reason+" ") {
			t.Errorf("event %s missing in\n%s", reason, events)
		}
	}
}

func TestFenceKeepsAHostThatCameBackWithoutARestart(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)

	w.advance(time.Minute)
	w.revive("n3", "boot-n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	if c := w.condition("n3", v1alpha1.ConditionFenced); c.Reason != reasonSameBoot {
		t.Fatalf("Fenced %+v", c)
	}
	if !hasOutOfServiceTaint(w.node("n3")) || len(w.ceph.blocklist) != 2 {
		t.Fatal("a host that did not restart keeps the taint and the blocklist")
	}

	w.annotate("n3", v1alpha1.AnnotationUnfence, w.now.Format(time.RFC3339))
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseRecovering)
	w.reconcile("n3")
	w.mustPhase("n3", "")
	host := w.host("n3")
	for _, key := range []string{v1alpha1.AnnotationUnfence, v1alpha1.AnnotationFenceConfirmedOff} {
		if _, ok := host.Annotations[key]; ok {
			t.Errorf("annotation %s must be removed", key)
		}
	}
}

func TestFenceWithoutBMCWaitsForTheAdmin(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Minute)
	w.kill("n3", w.now)
	w.advance(6 * time.Minute)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseAwaitingConfirmation)
	if c := w.condition("n3", v1alpha1.ConditionFenced); c.Reason != v1alpha1.FencePhaseAwaitingConfirmation || !strings.Contains(c.Message, "no BMC") {
		t.Fatalf("Fenced %+v", c)
	}
	if !strings.Contains(strings.Join(w.drainEvents(), "\n"), "older than the outage") {
		t.Fatal("a confirmation from before the outage must be refused with an event")
	}
	if hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("no taint without a confirmation")
	}

	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedBy, "root@n1")
	w.advance(time.Second)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	if by := w.host("n3").Status.Fencing.ConfirmedBy; by != "admin root@n1" {
		t.Fatalf("confirmed by %q", by)
	}
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	if len(w.bmc.Requests()) != 0 {
		t.Fatalf("no BMC on this host: %v", w.bmc.Requests())
	}
}

func TestFenceConfirmationOlderThanTheLastLeaseRenewalIsRefused(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.kill("n3", w.now)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Add(time.Minute).Format(time.RFC3339))
	w.renew("n3", w.now.Add(2*time.Minute))
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseAwaitingConfirmation)
	if !strings.Contains(strings.Join(w.drainEvents(), "\n"), "older than the last lease renewal") {
		t.Fatal("the refusal must say why")
	}
}

func TestFenceHoldsWhenSeveralHostsAreDown(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n2", w.now)
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseAwaitingConfirmation)
	if message := w.host("n3").Status.Fencing.Message; !strings.Contains(message, "2 hosts are not Ready (n2, n3)") {
		t.Fatalf("message %q", message)
	}
	if len(w.bmc.SystemState("1").Resets) != 0 {
		t.Fatal("no power-off while two hosts are down")
	}
}

func TestFenceAutomaticGates(t *testing.T) {
	cases := map[string]struct {
		prepare func(w *fenceWorld)
		want    string
		planned bool
	}{
		"setting off": {func(w *fenceWorld) { w.setting(settings.FencingAutomatic, "false") }, "automatic fencing is off", false},
		"maintenance": {func(w *fenceWorld) { h := w.host("n3"); h.Spec.Maintenance = true; must(w.t, w.c.Update(w.ctx, &h)) }, "in maintenance", true},
		"leaving maintenance": {func(w *fenceWorld) {
			h := w.host("n3")
			h.Status.Maintenance = &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseLeaving}
			must(w.t, w.c.Status().Update(w.ctx, &h))
		}, "leaves maintenance", true},
		"cordoned":      {func(w *fenceWorld) { n := w.node("n3"); n.Spec.Unschedulable = true; must(w.t, w.c.Update(w.ctx, &n)) }, "cordoned", true},
		"osd up":        {func(w *fenceWorld) { w.ceph.osdUp["n3"] = true }, "OSDs [2] of the host are up", false},
		"mon in quorum": {func(w *fenceWorld) { w.ceph.quorum = []string{"a", "b", "c"} }, "monitor c of the host is in quorum", false},
		"upgrade": {func(w *fenceWorld) {
			must(w.t, w.c.Create(w.ctx, &v1alpha1.NodeUpgrade{ObjectMeta: metav1.ObjectMeta{Name: "u-n3"}, Spec: v1alpha1.NodeUpgradeSpec{Node: "n3"}, Status: v1alpha1.NodeUpgradeStatus{Steps: []v1alpha1.NodeUpgradeStepStatus{{Name: v1alpha1.StepK0sUpdate, State: v1alpha1.StepRunning}}}}))
		}, "NodeUpgrade step runs", true},
		"bmc identity": {func(w *fenceWorld) {
			h := w.host("n3")
			h.Status.Inventory.Firmware.SystemUUID = "11111111-0000-0000-0000-000000000003"
			h.Status.BMCCheckedAt = nil
			must(w.t, w.c.Status().Update(w.ctx, &h))
		}, "is not the host UUID", false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := newFenceWorld(t, fenceOptions{})
			w.kill("n3", w.now)
			tc.prepare(w)
			w.advance(10 * time.Minute)
			w.reconcile("n3")
			w.reconcile("n3")
			want := v1alpha1.FencePhaseAwaitingConfirmation
			if tc.planned {
				want = v1alpha1.FencePhaseSuspected
			}
			w.mustPhase("n3", want)
			if message := w.host("n3").Status.Fencing.Message; !strings.Contains(message, tc.want) {
				t.Fatalf("message %q lacks %q", message, tc.want)
			}
			if len(w.bmc.SystemState("1").Resets) != 0 {
				t.Fatal("no power-off")
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestFenceRequestedPowersOffAtOnceButKeepsTheQuorumGates(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.setting(settings.FencingAutomatic, "false")
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(2 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceRequested, w.now.Format(time.RFC3339))
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)

	w = newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n2", w.now)
	w.kill("n3", w.now)
	w.advance(2 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceRequested, w.now.Format(time.RFC3339))
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseAwaitingConfirmation)
	if message := w.host("n3").Status.Fencing.Message; !strings.Contains(message, "etcd: only 1 other controllers") {
		t.Fatalf("message %q", message)
	}
}

func TestFenceBMCThatDoesNotStopTheHostFails(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	w.renew("n3", w.now)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFailed)
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c.Status != metav1.ConditionFalse || c.Reason != reasonPowerOffMismatch {
		t.Fatalf("BMCVerified %+v", c)
	}
	if c := w.condition("n3", v1alpha1.ConditionFenced); c.Reason != reasonBMCMismatch {
		t.Fatalf("Fenced %+v", c)
	}
	if hasOutOfServiceTaint(w.node("n3")) || len(w.ceph.blocklist) != 0 {
		t.Fatal("nothing may be isolated")
	}
	w.advance(2 * time.Hour)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFailed)
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c.Reason != reasonPowerOffMismatch {
		t.Fatalf("the mismatch must stay until spec.bmc changes: %+v", c)
	}
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
}

func TestFenceBMCFailuresBackOffAndRetry(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.bmc.FailNext(500, 500)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	fencing := w.host("n3").Status.Fencing
	if fencing.Failures != 1 || fencing.NextAttemptAt == nil || fencing.PowerOffAt != nil || !strings.Contains(fencing.Message, "--confirm-powered-off") {
		t.Fatalf("fencing %+v", fencing)
	}
	if c := w.condition("n3", v1alpha1.ConditionFenced); c.Reason != reasonPowerOffFailed {
		t.Fatalf("Fenced %+v", c)
	}
	result := w.reconcile("n3")
	if w.host("n3").Status.Fencing.Failures != 1 || result.RequeueAfter <= 0 {
		t.Fatal("no attempt before NextAttemptAt")
	}
	w.advance(fenceStepRetry)
	w.reconcile("n3")
	if fencing := w.host("n3").Status.Fencing; fencing.Failures != 2 {
		t.Fatalf("fencing %+v", fencing)
	}
	w.advance(2 * fenceStepRetry)
	w.reconcile("n3")
	if fencing := w.host("n3").Status.Fencing; fencing.PowerOffAt == nil {
		t.Fatalf("the third attempt must reach the BMC: %+v", fencing)
	}
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
}

func TestFenceSlowBMCTimesOut(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{ignoreReset: true})
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	w.reconcile("n3")
	if fencing := w.host("n3").Status.Fencing; fencing.Failures != 0 || fencing.PowerOffAt == nil {
		t.Fatalf("fencing %+v", fencing)
	}
	w.advance(powerOffTimeout + time.Second)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	if fencing := w.host("n3").Status.Fencing; fencing.Failures != 1 || !strings.Contains(fencing.Message, "still On") {
		t.Fatalf("fencing %+v", fencing)
	}
	if hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("no taint while the power is on")
	}
}

func TestFenceNeverOnASingleNode(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{nodes: 1, noBMC: true})
	w.kill("n1", w.now)
	w.advance(time.Hour)
	w.annotate("n1", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n1")
	w.reconcile("n1")
	w.mustPhase("n1", v1alpha1.FencePhaseAwaitingConfirmation)
	if message := w.host("n1").Status.Fencing.Message; !strings.Contains(message, "single-node") {
		t.Fatalf("message %q", message)
	}
	if hasOutOfServiceTaint(w.node("n1")) {
		t.Fatal("a single node is never tainted")
	}
}

func TestFenceSuspicionEndsWhenTheNodeIsReady(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseSuspected)
	w.revive("n3", "boot-n3")
	w.reconcile("n3")
	w.mustPhase("n3", "")
	if c := w.condition("n3", v1alpha1.ConditionFenced); c.Reason != reasonNotFenced {
		t.Fatalf("a suspicion that ends is not a cancelled fence: Fenced %+v", c)
	}
	for _, event := range w.drainEvents() {
		if strings.Contains(event, "FenceCancelled") {
			t.Fatalf("event %q", event)
		}
	}
}

// On the 3-node lab a host that joined showed Fenced=False reason=Cancelled:
// its new Node was not Ready while Fabric and the images came up, the
// fencing suspected it and cancelled the suspicion once it was Ready. A
// Node whose kubelet renews its lease is alive and never suspected.
func TestFenceDoesNotSuspectAJoiningHost(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	node := w.node("n3")
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady", LastTransitionTime: metav1.NewTime(w.now)}}
	must(t, w.c.Status().Update(w.ctx, &node))
	for range 20 {
		w.advance(30 * time.Second)
		if result := w.reconcile("n3"); result.RequeueAfter <= 0 {
			t.Fatal("a not Ready Node must be checked again")
		}
		if phase := w.phase("n3"); phase != "" {
			t.Fatalf("phase %q for a Node whose kubelet renews its lease", phase)
		}
		if c := w.condition("n3", v1alpha1.ConditionFenced); c != nil {
			t.Fatalf("a host that was never suspected has no Fenced condition: %+v", c)
		}
	}
	w.revive("n3", "boot-n3")
	w.reconcile("n3")
	if c := w.condition("n3", v1alpha1.ConditionFenced); c != nil {
		t.Fatalf("Fenced %+v after the join", c)
	}
	if events := w.drainEvents(); slices.ContainsFunc(events, func(e string) bool { return strings.Contains(e, "Fence") }) {
		t.Fatalf("events %v", events)
	}
}

// A Node without a lease yet counts from its creation, so a Node that
// never renewed one is still suspected once that is old enough.
func TestFenceSuspectsANodeWithoutALeaseAfterTheSilence(t *testing.T) {
	created := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	node := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n3", CreationTimestamp: metav1.NewTime(created)}}
	in := fenceInput{Now: node.CreationTimestamp.Add(10 * time.Second), Node: &node}
	if silent, wait := kubeletSilent(in); silent || wait != 30*time.Second {
		t.Fatalf("silent %v wait %v", silent, wait)
	}
	in.Now = node.CreationTimestamp.Add(kubeletSilentAge)
	if silent, _ := kubeletSilent(in); !silent {
		t.Fatal("a Node without a lease past the silence must count as silent")
	}
}

func TestFenceMovesTheRookOperatorOffTheFencedHost(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true, rookOnDead: true})
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	if fencing := w.host("n3").Status.Fencing; !strings.Contains(fencing.Message, "restarting on another host") || hasOutOfServiceTaint(w.node("n3")) {
		t.Fatalf("fencing %+v", fencing)
	}
	var pod corev1.Pod
	if err := w.c.Get(w.ctx, client.ObjectKey{Namespace: storageNamespace, Name: "rook-ceph-operator-1"}, &pod); !apierrors.IsNotFound(err) {
		t.Fatalf("the operator pod on the fenced host must be force-deleted: %v", err)
	}
	must(t, w.c.Create(w.ctx, removalPod("rook-ceph-operator-2", storageNamespace, "rook-ceph-operator", "n2")))
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
}

func TestFenceRestoresARemovedTaint(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	node := w.node("n3")
	node.Spec.Taints = nil
	must(t, w.c.Update(w.ctx, &node))
	w.reconcile("n3")
	if !hasOutOfServiceTaint(w.node("n3")) {
		t.Fatal("the taint must come back while the host is fenced")
	}
}

func TestFenceCephFailureHoldsTheTaint(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.ceph.fail = fmt.Errorf("timed out connecting to the monitors")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	if fencing := w.host("n3").Status.Fencing; fencing.Failures != 1 || hasOutOfServiceTaint(w.node("n3")) || len(w.podsOn("n3")) == 0 {
		t.Fatalf("no taint and no pod deletion without the blocklist: %+v", fencing)
	}
	w.ceph.fail = nil
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
}

func TestFenceStatusMetrics(t *testing.T) {
	host := v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Status: v1alpha1.HostStatus{Fencing: &v1alpha1.HostFencingStatus{Phase: v1alpha1.FencePhasePoweringOff, Failures: 2}}}
	var phase, failures bool
	for _, s := range hostSamples([]v1alpha1.Host{host}) {
		switch s.desc {
		case fencePhaseDesc:
			phase = s.value == 1 && slices.Equal(s.labels, []string{"n3", v1alpha1.FencePhasePoweringOff})
		case fenceFailDesc:
			failures = s.value == 2
		}
	}
	if !phase || !failures {
		t.Fatalf("phase %v failures %v", phase, failures)
	}
}

func TestBlocklistAddressesLeaveSharedAddressesOut(t *testing.T) {
	now := time.Now()
	in := fenceInput{
		Host:  *fenceHost("n3", 3, now, false, nil),
		Node:  fenceNode("n3", 3, now),
		Hosts: []v1alpha1.Host{*fenceHost("n1", 1, now, false, nil)},
		Nodes: []corev1.Node{*fenceNode("n1", 1, now)},
	}
	in.Host.Status.Inventory.Links = append(in.Host.Status.Inventory.Links, v1alpha1.LinkInfo{Name: "mgmt0", Addresses: []string{"172.31.250.250/32", "10.0.0.11", "fd00::13/64", "224.0.0.1"}})
	in.Node.Annotations[fabricJoinAddressAnnotation] = "100.64.0.13,fd00:100::13"
	got := blocklistAddresses(in, []string{"172.31.250.250", ""})
	want := []string{"10.0.0.13:0/0", "100.64.0.13:0/0", "[fd00:100::13]:0/0", "[fd00::13]:0/0"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestDeadForNeedsAllThreeSignals(t *testing.T) {
	now := time.Now()
	grace := 5 * time.Minute
	in := fenceInput{Now: now, Host: *fenceHost("n3", 3, now.Add(-10*time.Minute), false, nil), Node: fenceNode("n3", 3, now), Lease: fenceLease("n3", now.Add(-10*time.Minute))}
	in.Node.Status.Conditions[0].Status = corev1.ConditionFalse
	in.Node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-10 * time.Minute))
	if dead, why, _ := deadFor(in, grace); !dead {
		t.Fatalf("dead host: %s", why)
	}
	fresh := metav1.NewTime(now.Add(-time.Minute))
	in.Host.Status.ReportedAt = &fresh
	if dead, why, wait := deadFor(in, grace); dead || !strings.Contains(why, "agent") || wait != 4*time.Minute {
		t.Fatalf("a fresh agent report keeps the host alive: %v %s %s", dead, why, wait)
	}
	in.Host.Status.ReportedAt = nil
	in.Lease = fenceLease("n3", now.Add(-2*time.Minute))
	if dead, why, _ := deadFor(in, grace); dead || !strings.Contains(why, "lease") {
		t.Fatalf("a fresh lease keeps the host alive: %s", why)
	}
	in.Lease = nil
	in.Node.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-time.Minute))
	if dead, _, _ := deadFor(in, grace); dead {
		t.Fatal("not dead inside the grace period")
	}
}

func TestQuorumProblemsForTheMonitors(t *testing.T) {
	in := fenceInput{Host: v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n3"}}}
	if problems := quorumProblems(in, &storageLiveness{Mons: []string{"c"}, Quorum: []string{"b", "c"}, MonmapCount: 3}); len(problems) != 1 || !strings.Contains(problems[0], "quorum has 1 of 3") {
		t.Fatalf("problems %v", problems)
	}
	if problems := quorumProblems(in, &storageLiveness{Mons: []string{"c"}, Quorum: []string{"a", "b", "c"}, MonmapCount: 3}); len(problems) != 0 {
		t.Fatalf("3 of 3 in quorum may lose one: %v", problems)
	}
	if problems := quorumProblems(in, &storageLiveness{Mons: []string{"c"}, Quorum: []string{"a", "b"}, MonmapCount: 3}); len(problems) != 0 {
		t.Fatalf("a monitor out of quorum does not count: %v", problems)
	}
}

func TestParseFenceSettings(t *testing.T) {
	got := parseFenceSettings(map[string]string{settings.FencingAutomatic: "false", settings.FencingGracePeriod: "10m", settings.FencingMaxUnhealthyHosts: "2"})
	if got.Automatic || got.Grace != 10*time.Minute || got.MaxUnhealthy != 2 {
		t.Fatalf("settings %+v", got)
	}
	got = parseFenceSettings(map[string]string{settings.FencingGracePeriod: "5s", settings.FencingMaxUnhealthyHosts: "0"})
	if !got.Automatic || got.Grace != defaultFenceGrace || got.MaxUnhealthy != 1 {
		t.Fatalf("invalid values fall back to the defaults: %+v", got)
	}
}

func TestFenceSkipsAHostThatIsBeingRemoved(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.annotate("n3", HostRemovingAnnotation, "2026-12-10T00:00:00Z")
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", "")
}

func TestRemoveHostLiftsTheBlocklistOfAFencedHost(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{noBMC: true})
	w.kill("n3", w.now)
	w.advance(10 * time.Minute)
	w.annotate("n3", v1alpha1.AnnotationFenceConfirmedOff, w.now.Format(time.RFC3339))
	w.advance(time.Second)
	w.reconcile("n3")
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	if len(w.ceph.blocklist) != 2 {
		t.Fatalf("blocklist %v", w.ceph.blocklist)
	}
	var logs []string
	env := RemoveEnv{Client: w.c, Exec: w.ceph.exec, Log: func(line string) { logs = append(logs, line) }}
	must(t, liftFenceBlocklist(w.ctx, env, removalTarget{Name: "n3"}))
	if len(w.ceph.blocklist) != 0 || len(logs) != 1 {
		t.Fatalf("blocklist %v logs %v", w.ceph.blocklist, logs)
	}
	must(t, liftFenceBlocklist(w.ctx, env, removalTarget{Name: "gone"}))
}

// Ceph 20.2.4 printed this for ceph osd blocklist ls --format json on the
// 3-node lab: the address blocklist, then the range blocklist. A fence hung
// in Isolating while the parser expected one array.
func TestParseBlocklistReadsTheAddressAndTheRangeBlocklists(t *testing.T) {
	raw := "\n" + `[{"addr":"10.200.0.78:0/2879808603","until":"2026-12-12T00:09:26.158906+0000"},{"addr":"10.0.0.12:0/0","until":"2036-12-09T02:16:31.000000+0000"}]` +
		"\n" + `[{"range":"10.9.0.0:0/24","until":"2036-12-09T02:16:31.000000+0000"}]` + "\n"
	got, err := parseBlocklist([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"10.200.0.78:0/2879808603", "10.0.0.12:0/0"}; !slices.Equal(got, want) {
		t.Fatalf("addresses %v, want %v", got, want)
	}
	if got, err := parseBlocklist([]byte("\n[]\n[]\n")); err != nil || len(got) != 0 {
		t.Fatalf("empty lists: %v, %v", got, err)
	}
	if _, err := parseBlocklist([]byte(`[{"addr":`)); err == nil {
		t.Fatal("a cut output must fail")
	}
}

// The DaemonSets, and ovn-central whose pods tolerate every taint, put a new
// pod on the fenced Node as soon as the fencing deletes the old one. On the
// 3-node lab the fence of e2e-1 stayed in Isolating ("waiting for 8 pods of
// the Node to go") for ever. A pod created after the power-off never ran on
// the host: the fence keeps it and goes on.
func TestFenceDoesNotWaitForPodsCreatedAfterThePowerOff(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	w.reconcile("n3")
	w.kill("n3", w.now)
	w.advance(time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseSuspected)
	w.advance(5 * time.Minute)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhasePoweringOff)
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseIsolating)
	confirmed := w.host("n3").Status.Fencing.ConfirmedAt
	if confirmed == nil {
		t.Fatal("no power-off time")
	}

	recreated := removalPod("ovs-ovn-new", "kube-system", "ovs", "n3")
	recreated.CreationTimestamp = metav1.NewTime(confirmed.Add(time.Second))
	recreated.Status = corev1.PodStatus{Phase: corev1.PodPending}
	if err := w.c.Create(w.ctx, recreated); err != nil {
		t.Fatal(err)
	}
	w.reconcile("n3")
	w.mustPhase("n3", v1alpha1.FencePhaseFenced)
	if pods := w.podsOn("n3"); !slices.Equal(pods, []string{"ovs-ovn-new"}) {
		t.Fatalf("pods on n3 %v: the old pods must be gone and the new one kept", pods)
	}
}

func TestBMCCredentialDropsOneTrailingNewline(t *testing.T) {
	for in, want := range map[string]string{
		"secret":     "secret",
		"secret\n":   "secret",
		"secret\r\n": "secret",
		"secret\n\n": "secret\n",
		" secret ":   " secret ",
		"secret\t":   "secret\t",
		"":           "",
		"\n":         "",
	} {
		if got := credential([]byte(in)); got != want {
			t.Errorf("credential(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBMCSecretMapsToTheHostsThatReferenceIt(t *testing.T) {
	hosts := []v1alpha1.Host{
		{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: v1alpha1.HostSpec{BMC: &v1alpha1.BMCSpec{SecretRef: "bmc"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Spec: v1alpha1.HostSpec{BMC: &v1alpha1.BMCSpec{SecretRef: "bmc-n2"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Spec: v1alpha1.HostSpec{BMC: &v1alpha1.BMCSpec{SecretRef: "bmc"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n4"}},
	}
	if got := hostsWithBMCSecret(hosts, release.SystemNamespace, "bmc"); !slices.Equal(got, []string{"n1", "n3"}) {
		t.Fatalf("hosts %v", got)
	}
	if got := hostsWithBMCSecret(hosts, "tenant", "bmc"); len(got) != 0 {
		t.Fatalf("a Secret of another namespace is never a BMC Secret: %v", got)
	}
}

// A changed Secret makes the next reconcile check the BMC at once, before
// the retry interval.
func TestFenceChecksTheBMCAgainAfterTheSecretChanged(t *testing.T) {
	w := newFenceWorld(t, fenceOptions{})
	var secret corev1.Secret
	must(t, w.c.Get(w.ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: "bmc-n3"}, &secret))
	secret.Data["password"] = []byte("wrong")
	must(t, w.c.Update(w.ctx, &secret))
	w.reconcile("n3")
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("BMCVerified %+v", c)
	}
	secret.Data["password"] = []byte(w.bmc.Password + "\n")
	must(t, w.c.Update(w.ctx, &secret))
	w.advance(time.Second)
	w.reconcile("n3")
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c.Status != metav1.ConditionFalse {
		t.Fatalf("without a Secret event the retry interval holds: %+v", c)
	}
	w.r.bmcSecretChanged(hostsWithBMCSecret([]v1alpha1.Host{w.host("n3")}, release.SystemNamespace, "bmc-n3"))
	w.reconcile("n3")
	if c := w.condition("n3", v1alpha1.ConditionBMCVerified); c.Status != metav1.ConditionTrue {
		t.Fatalf("the changed Secret must be checked at once: %+v", c)
	}
}
