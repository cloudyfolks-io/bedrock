package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

const imageListCall = k0s.DefaultBinary + " ctr --namespace k8s.io images ls"

type restartFixture struct {
	t         *testing.T
	client    client.Client
	deps      Deps
	fake      *host.FakeExec
	unhealthy string
	moved     string
	leader    string
	dead      bool
	vipDead   bool
}

// renewVIP does what the kube-vip that the Lease names does at its next retry.
func (f *restartFixture) renewVIP(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := c.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	lease, ok := obj.(*coordinationv1.Lease)
	if !ok || f.vipDead {
		return nil
	}
	renewed := lease.DeepCopy()
	at := metav1.NewMicroTime(lease.Spec.RenewTime.Add(time.Millisecond))
	renewed.Spec.RenewTime = &at
	return c.Update(ctx, renewed)
}

func (f *restartFixture) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := f.fake.Run(ctx, name, args...)
	if name == "systemctl" && err == nil && strings.HasPrefix(args[1], "k0s") && !f.dead {
		f.heartbeat("node-a", time.Now().Add(time.Second))
	}
	return out, err
}

func (f *restartFixture) heartbeat(node string, at time.Time) {
	f.t.Helper()
	var lease coordinationv1.Lease
	if err := f.client.Get(context.Background(), client.ObjectKey{Namespace: "kube-node-lease", Name: node}, &lease); err != nil {
		f.t.Fatal(err)
	}
	renewed := metav1.NewMicroTime(at)
	lease.Spec.RenewTime = &renewed
	if err := f.client.Update(context.Background(), &lease); err != nil {
		f.t.Fatal(err)
	}
}

func (f *restartFixture) etcd() *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case etcdStatusPath:
			_, _ = io.WriteString(w, `{"header":{"member_id":"11"},"leader":"`+f.leader+`"}`)
		case etcdMemberListPath:
			members := []string{`{"ID":"11","name":"node-a","clientURLs":["` + srv.URL + `/a"]}`}
			if f.leader != "" {
				members = append(members, `{"ID":"22","name":"node-b","clientURLs":["`+srv.URL+`/b"]}`, `{"ID":"33","name":"node-c","clientURLs":["`+srv.URL+`/c"]}`)
			}
			_, _ = io.WriteString(w, `{"members":[`+strings.Join(members, ",")+`]}`)
		case "/a" + etcdHealthPath, "/b" + etcdHealthPath, "/c" + etcdHealthPath:
			healthy := "true"
			if strings.HasPrefix(r.URL.Path, "/"+f.unhealthy+"/") {
				healthy = "false"
			}
			_, _ = io.WriteString(w, `{"health":"`+healthy+`"}`)
		case etcdTransferLeadershipPath:
			body, _ := io.ReadAll(r.Body)
			f.moved = string(body)
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	f.t.Cleanup(srv.Close)
	return srv
}

func restartNode(name string) []client.Object {
	duration := int32(1)
	renewed := metav1.NewMicroTime(time.Now().Add(-time.Minute))
	return []client.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: name}, Spec: coordinationv1.LeaseSpec{LeaseDurationSeconds: &duration, RenewTime: &renewed}},
	}
}

func maintainedHost(name string, controller, maintenance bool) *platformv1.Host {
	role := platformv1.RoleWorkload
	if controller {
		role = platformv1.RoleControlPlane
	}
	h := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{role}, Maintenance: maintenance}}
	if maintenance {
		h.Status.Maintenance = &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance}
	}
	return h
}

func vipPod(node string, ready corev1.ConditionStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-vip-" + node, Labels: map[string]string{"app": "kube-vip"}},
		Spec:       corev1.PodSpec{NodeName: node},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}},
	}
}

func vipLease(holder string, acquired time.Time) *coordinationv1.Lease {
	duration := int32(1)
	at, renewed := metav1.NewMicroTime(acquired), metav1.NewMicroTime(acquired.Add(time.Millisecond))
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "plndr-cp-lock"}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, AcquireTime: &at, RenewTime: &renewed, LeaseDurationSeconds: &duration}}
}

func newRestartFixture(t *testing.T, controllers int, objects ...client.Object) *restartFixture {
	t.Helper()
	f := &restartFixture{t: t}
	names := []string{"node-a", "node-b", "node-c"}[:max(controllers, 1)]
	base := []client.Object{}
	for i, name := range names {
		base = append(base, restartNode(name)...)
		base = append(base, maintainedHost(name, controllers > 0, i == 0))
		if controllers > 0 {
			base = append(base, vipPod(name, corev1.ConditionTrue))
		}
	}
	if controllers > 1 {
		f.leader = "11"
		base = append(base, vipLease("node-a", time.Now().Add(-time.Hour)))
	}
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), bedrockapi.AddToScheme(scheme)); err != nil {
		t.Fatal(err)
	}
	byName := map[string]client.Object{}
	for _, object := range append(base, objects...) {
		byName[strings.Join([]string{typeName(object), object.GetNamespace(), object.GetName()}, "/")] = object
	}
	merged := []client.Object{}
	for _, object := range byName {
		merged = append(merged, object)
	}
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(merged...).
		WithInterceptorFuncs(interceptor.Funcs{Patch: f.renewVIP}).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		Build()
	srv := f.etcd()
	root := t.TempDir()
	writeEtcdPKI(t, root, srv)
	f.fake = &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/k0s version":          "v1.37.1+k0s.0\n",
		"/usr/local/bin/k0s status -o json":   `{"Version":"v1.37.1+k0s.0"}`,
		"systemctl restart k0sworker.service": "", "systemctl restart k0scontroller.service": "",
		"systemctl restart bedrock-agent.service":                                      "",
		adminKubectlKey(root, "--request-timeout=10s", "get", "--raw", "/readyz"):      "ok",
		adminKubectlKey(root, "--request-timeout=10s", "get", "--raw", "/readyz/etcd"): "ok",
	}}
	f.deps = Deps{Exec: f, Root: root, Node: "node-a", Now: time.Now, K0sTimeout: 200 * time.Millisecond, K0sPoll: 10 * time.Millisecond, ProbeTimeout: time.Second}
	f.deps.EtcdEndpoint = srv.URL
	return f
}

func typeName(object client.Object) string {
	switch object.(type) {
	case *corev1.Node:
		return "node"
	case *corev1.Pod:
		return "pod"
	case *coordinationv1.Lease:
		return "lease"
	default:
		return "host"
	}
}

func (f *restartFixture) restart(controller, force bool) (string, error) {
	var out bytes.Buffer
	err := RestartK0s(context.Background(), f.client, f.deps, controller, force, &out)
	return out.String(), err
}

func (f *restartFixture) systemctl() []string {
	return slices.DeleteFunc(slices.Clone(f.fake.Calls), func(call string) bool { return !strings.HasPrefix(call, "systemctl") })
}

func (f *restartFixture) vipHolder() string {
	f.t.Helper()
	var lease coordinationv1.Lease
	if err := f.client.Get(context.Background(), client.ObjectKey{Namespace: "kube-system", Name: "plndr-cp-lock"}, &lease); err != nil {
		f.t.Fatal(err)
	}
	return *lease.Spec.HolderIdentity
}

var (
	workerRestart     = []string{"systemctl restart k0sworker.service", "systemctl restart bedrock-agent.service"}
	controllerRestart = []string{"systemctl restart k0scontroller.service", "systemctl restart bedrock-agent.service"}
)

func TestRestartK0sOnAWorker(t *testing.T) {
	f := newRestartFixture(t, 0)
	out, err := f.restart(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.systemctl(), workerRestart) || !strings.Contains(out, "bedrock node maintenance off node-a --wait") {
		t.Fatalf("calls %v out %q", f.systemctl(), out)
	}
}

func TestRestartK0sHandsOffOnOneOfThreeControllers(t *testing.T) {
	f := newRestartFixture(t, 3, vipPod("node-b", corev1.ConditionFalse))
	if _, err := f.restart(true, false); err != nil {
		t.Fatal(err)
	}
	if holder := f.vipHolder(); holder != "node-c" {
		t.Fatalf("API VIP holder %s, want the controller with a Ready kube-vip", holder)
	}
	if !strings.Contains(f.moved, `"targetID":"22"`) {
		t.Fatalf("etcd leadership: %q", f.moved)
	}
	if !slices.Equal(f.systemctl(), controllerRestart) {
		t.Fatalf("calls %v", f.systemctl())
	}
	if _, err := f.restart(true, false); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if f.vipHolder() != "node-c" {
		t.Fatalf("second run moved the VIP to %s", f.vipHolder())
	}
}

func TestRestartK0sOnTheOnlyController(t *testing.T) {
	f := newRestartFixture(t, 1)
	f.unhealthy = "a"
	if _, err := f.restart(true, true); err != nil {
		t.Fatal(err)
	}
	if f.moved != "" || !slices.Equal(f.systemctl(), controllerRestart) {
		t.Fatalf("moved %q calls %v", f.moved, f.systemctl())
	}
}

func TestRestartK0sDoesNotBlockOnItsOwnUnhealthyMember(t *testing.T) {
	f := newRestartFixture(t, 3)
	f.unhealthy = "a"
	if _, err := f.restart(true, false); err != nil {
		t.Fatal(err)
	}
}

func TestRestartK0sRefuses(t *testing.T) {
	vm := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "virt-launcher-web", Labels: map[string]string{"kubevirt.io": "virt-launcher"}}, Spec: corev1.PodSpec{NodeName: "node-a"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	entering := maintainedHost("node-a", true, true)
	entering.Status.Maintenance.Phase = platformv1.MaintenancePhaseEntering
	notReady := restartNode("node-b")[0].(*corev1.Node)
	notReady.Status.Conditions[0].Status = corev1.ConditionUnknown
	cases := map[string]struct {
		objects   []client.Object
		unhealthy string
		message   string
	}{
		"not in maintenance":     {objects: []client.Object{maintainedHost("node-a", true, false)}, message: "not in maintenance"},
		"not drained yet":        {objects: []client.Object{entering}, message: "not in maintenance"},
		"a VM still runs":        {objects: []client.Object{vm}, message: "tenant/virt-launcher-web"},
		"controller not Ready":   {objects: []client.Object{notReady}, message: "controller node-b is not Ready"},
		"etcd member":            {unhealthy: "c", message: "etcd member node-c is not healthy"},
		"no kube-vip to move to": {objects: []client.Object{vipPod("node-b", corev1.ConditionFalse), vipPod("node-c", corev1.ConditionFalse)}, message: "no other controller has a Ready kube-vip"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRestartFixture(t, 3, c.objects...)
			f.unhealthy = c.unhealthy
			_, err := f.restart(true, false)
			if err == nil || !strings.Contains(err.Error(), c.message) {
				t.Fatalf("err %v, want %q", err, c.message)
			}
			if len(f.systemctl()) != 0 || f.vipHolder() != "node-a" || f.moved != "" {
				t.Fatalf("changed something: %v holder %s moved %q", f.systemctl(), f.vipHolder(), f.moved)
			}
		})
	}
}

func TestRestartK0sWithoutMaintenanceKeepsTheQuorumChecks(t *testing.T) {
	worker := newRestartFixture(t, 0, maintainedHost("node-a", false, false))
	out, err := worker.restart(false, true)
	if err != nil || !strings.Contains(out, "can stop") || strings.Contains(out, "maintenance off") {
		t.Fatalf("out %q err %v", out, err)
	}
	controller := newRestartFixture(t, 3, maintainedHost("node-a", true, false))
	controller.unhealthy = "b"
	if _, err := controller.restart(true, true); err == nil || len(controller.systemctl()) != 0 {
		t.Fatalf("err %v calls %v", err, controller.systemctl())
	}
}

func TestRestartK0sWaitsForAVIPThatARunCutOffHadMoved(t *testing.T) {
	acquired := time.Now()
	f := newRestartFixture(t, 3, vipLease("node-b", acquired))
	if _, err := f.restart(true, false); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(acquired); waited < time.Second {
		t.Fatalf("restarted %s after the move, before the old holder let go", waited)
	}
}

func TestRestartK0sStopsWhenTheOtherKubeVIPDoesNotTakeTheVIP(t *testing.T) {
	f := newRestartFixture(t, 3)
	f.vipDead = true
	for range 2 {
		if _, err := f.restart(true, false); err == nil || !strings.Contains(err.Error(), "node-b has not taken the API VIP") {
			t.Fatalf("err %v", err)
		}
		if len(f.systemctl()) != 0 {
			t.Fatalf("calls %v", f.systemctl())
		}
	}
}

func TestRestartK0sWaitsForTheImagesOfTheArchive(t *testing.T) {
	pause := imageListing([]string{pauseRef, "quay.io/k0sproject/pause@sha256:aa"}, nil)
	cases := map[string]struct {
		listing string
		linked  bool
		message string
	}{
		"not imported":     {listing: imageListing(nil, nil), message: "k0s-airgap.tar"},
		"still linked":     {listing: pause, linked: true, message: "k0s-airgap.tar"},
		"all imported":     {listing: pause},
		"k0s does not run": {},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newRestartFixture(t, 3)
			writeFixtureFile(t, archiveFile(f.deps.Root, "v0.3.0", airgapFile), string(k0sAirgapIndex(t)))
			if c.listing == "" {
				f.fake.Errors = map[string]error{imageListCall: errors.New("containerd is down")}
			} else {
				f.fake.Responses[imageListCall] = c.listing
			}
			if c.linked {
				if err := recordLinks(f.deps.Root, []string{"v0.3.0-" + airgapFile}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := f.restart(true, false)
			if c.message == "" {
				if err != nil || !slices.Equal(f.systemctl(), controllerRestart) {
					t.Fatalf("err %v calls %v", err, f.systemctl())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.message) || !strings.Contains(err.Error(), "systemctl restart k0scontroller.service") || len(f.systemctl()) != 0 || f.vipHolder() != "node-a" {
				t.Fatalf("err %v calls %v holder %s", err, f.systemctl(), f.vipHolder())
			}
		})
	}
}

func TestRestartK0sNamesWhatIsMissingAndKeepsTheAgent(t *testing.T) {
	f := newRestartFixture(t, 1)
	f.dead = true
	f.fake.Responses["/usr/local/bin/k0s status -o json"] = `{"Version":"v1.36.3+k0s.0"}`
	f.fake.Errors = map[string]error{adminKubectlKey(f.deps.Root, "--request-timeout=10s", "get", "--raw", "/readyz/etcd"): errors.New("refused")}
	_, err := f.restart(true, false)
	for _, want := range []string{"k0s runs v1.36.3+k0s.0, not v1.37.1+k0s.0", "/readyz/etcd", "the kubelet of node-a has not reported", "bedrock-agent was not restarted", "systemctl restart bedrock-agent.service"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("err %v, want %q", err, want)
		}
	}
	if !slices.Equal(f.systemctl(), controllerRestart[:1]) {
		t.Fatalf("calls %v", f.systemctl())
	}
}

func TestRestartK0sKeepsTheAgentWhenTheRestartFails(t *testing.T) {
	f := newRestartFixture(t, 0)
	f.fake.Errors = map[string]error{"systemctl restart k0sworker.service": errors.New("unit failed")}
	if _, err := f.restart(false, false); err == nil || !slices.Equal(f.systemctl(), workerRestart[:1]) {
		t.Fatalf("err %v calls %v", err, f.systemctl())
	}
}
